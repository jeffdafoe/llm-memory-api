package admin

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run the admin actor delete against a writer of the actor's
// namespace on a real Postgres (LLM-1075). The writer pauses inside its
// transaction, after it took the folder-move lock shared and its first row
// locks; the delete starts in that pause, and the writer then goes on. The
// delete takes the namespace's lock exclusive before any row lock, so it
// waits for the writer to commit and then removes what the writer wrote.

// testDeadline bounds each wait below, so a regression fails the test
// instead of hanging it.
const testDeadline = 20 * time.Second

// pausingDB holds the first statement whose SQL contains pauseOn, in or out
// of a transaction, until Release. reached closes when it is held. It also
// logs the SQL of every statement, in order.
type pausingDB struct {
	db.DB
	pauseOn  string
	reached  chan struct{}
	release  chan struct{}
	pausedAt sync.Once
	released sync.Once
	// pid is the backend of the transaction that holds the paused
	// statement; it is set before reached closes, so a reader that waited
	// on reached sees it.
	pid int32
	mu  sync.Mutex
	log []string
}

func newPausingDB(inner db.DB, pauseOn string) *pausingDB {
	return &pausingDB{DB: inner, pauseOn: pauseOn, reached: make(chan struct{}), release: make(chan struct{})}
}

// Release lets the held statement run. It is safe to call more than once.
func (p *pausingDB) Release() {
	p.released.Do(func() { close(p.release) })
}

// statements returns the logged SQL so far.
func (p *pausingDB) statements() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.log...)
}

// pause logs sql and holds it when it is the statement to pause on. tx is
// the statement's transaction, or nil outside one; its backend id is
// recorded first.
func (p *pausingDB) pause(ctx context.Context, tx pgx.Tx, sql string) {
	p.mu.Lock()
	p.log = append(p.log, sql)
	p.mu.Unlock()
	if !strings.Contains(sql, p.pauseOn) {
		return
	}
	p.pausedAt.Do(func() {
		if tx != nil {
			// Straight on the inner transaction, so it is not logged.
			tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&p.pid)
		}
		close(p.reached)
		// The caller's deadline also ends the pause, so a test that never
		// gets to Release does not leave the transaction open forever.
		select {
		case <-p.release:
		case <-ctx.Done():
		}
	})
}

func (p *pausingDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	p.pause(ctx, nil, sql)
	return p.DB.Exec(ctx, sql, args...)
}

func (p *pausingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	p.pause(ctx, nil, sql)
	return p.DB.Query(ctx, sql, args...)
}

func (p *pausingDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	p.pause(ctx, nil, sql)
	return p.DB.QueryRow(ctx, sql, args...)
}

func (p *pausingDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := p.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return pausingTx{Tx: tx, p: p}, nil
}

// pausingTx is a transaction of a pausingDB; its statements pause and are
// logged the same way.
type pausingTx struct {
	pgx.Tx
	p *pausingDB
}

func (t pausingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.p.pause(ctx, t.Tx, sql)
	return t.Tx.Exec(ctx, sql, args...)
}

func (t pausingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	t.p.pause(ctx, t.Tx, sql)
	return t.Tx.Query(ctx, sql, args...)
}

func (t pausingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	t.p.pause(ctx, t.Tx, sql)
	return t.Tx.QueryRow(ctx, sql, args...)
}

func waitReached(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testDeadline):
		t.Fatalf("%s did not happen", what)
	}
}

// waitDeleteQueued returns once a session waits for the folder-move lock of
// namespace in exclusive mode, blocked by the writer's backend writerPID.
// It fails the test when the delete finishes first (done closes) or never
// queues there.
func waitDeleteQueued(t *testing.T, pool *pgxpool.Pool, writerPID int32, namespace string, done <-chan struct{}) {
	t.Helper()
	if writerPID == 0 {
		t.Fatal("the writer's backend id was not recorded")
	}
	deadline := time.Now().Add(testDeadline)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			t.Fatal("the delete finished without waiting for the writer's folder-move lock")
		default:
		}
		// An advisory lock on two int4 keys shows its first key in classid
		// and its second in objid (both oid, so unsigned), with objsubid 2.
		var queued int
		ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
		err := pool.QueryRow(ctx, `
            SELECT count(*) FROM pg_locks l
             WHERE l.locktype = 'advisory' AND NOT l.granted AND l.mode = 'ExclusiveLock'
               AND l.objsubid = 2 AND l.classid::bigint = $1
               AND l.objid::bigint = (hashtext($2)::bigint & 4294967295)
               AND $3::int = ANY(pg_blocking_pids(l.pid))`,
			memory.MoveFolderLockClass, namespace, writerPID).Scan(&queued)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if queued > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the delete never queued for the folder-move lock behind the writer")
}

// deleteResult is one actorsDelete call's answer.
type deleteResult struct {
	code int
	body string
	err  error
}

// startDelete runs actorsDelete for actorID on rt in a goroutine. done
// closes once it has answered; result then holds the answer.
func startDelete(rt *Routes, actorID string) (done <-chan struct{}, result <-chan deleteResult) {
	d := make(chan struct{})
	ch := make(chan deleteResult, 1)
	go func() {
		req := request(`{"actor_id":` + actorID + `}`)
		// Derived from the request's own context, which carries its state.
		ctx, cancel := context.WithTimeout(req.Context(), testDeadline)
		defer cancel()
		rec := httptest.NewRecorder()
		err := rt.actorsDelete(rec, req.WithContext(ctx))
		ch <- deleteResult{rec.Code, rec.Body.String(), err}
		close(d)
	}()
	return d, ch
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testDeadline):
		t.Fatalf("%s did not finish", what)
	}
	var zero T
	return zero
}

func countRows(t *testing.T, pool *pgxpool.Pool, sql string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func seed(t *testing.T, pool *pgxpool.Pool, sqls ...string) {
	t.Helper()
	// Bounded: in the retry test a fixture INSERT can wait on a row lock
	// the paused delete holds.
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	for _, sql := range sqls {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

// The ticket's interleaving. A re-index of a note in the victim's namespace
// holds the note's row (FOR UPDATE) and pauses before it replaces the
// note's chunks; the delete starts. Before, the delete held the folder-move
// lock shared like the re-index, deleted the namespace's chunks and then
// waited for the note's row, and the re-index's chunk delete then waited
// for the delete: Postgres reported "deadlock detected" and rolled one of
// them back. Now the delete waits for the lock until the re-index commits.
func TestActorDeleteWaitsForAReindexDB(t *testing.T) {
	pool := testutil.ScratchDB(t, reindexSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (5, 'victim')`,
		`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, '*', '*')`,
		`INSERT INTO agent_configuration (actor_id, virtual) VALUES (5, false)`,
		`INSERT INTO documents (id, namespace, slug, content) VALUES (31, 'victim', 'notes/a', 'new text')`,
		`INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('victim', 'notes/a', 'old text')`)

	// The ingest's per-file lock is its first statement after the note's
	// row lock and the policy check.
	paused := newPausingDB(pool, "hashtext($2::text || '/' || LOWER($3::text))")
	t.Cleanup(paused.Release)
	indexer := &memory.Service{DB: paused, Embedder: embedHook{hook: func([]string) {}}}
	ingestDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
		defer cancel()
		_, err := indexer.IngestDocument(ctx, 31, "victim", "notes/a", "new text")
		ingestDone <- err
	}()
	waitReached(t, paused.reached, "the re-index reaching its chunk write")

	done, result := startDelete(dbRoutes(pool), "5")
	waitDeleteQueued(t, pool, paused.pid, "victim", done)
	paused.Release()

	if err := receive(t, ingestDone, "the re-index"); err != nil {
		t.Fatalf("re-index: %v", err)
	}
	r := receive(t, result, "the delete")
	if r.err != nil || r.code != 200 {
		t.Fatalf("delete: %d %s %v", r.code, r.body, r.err)
	}
	// The re-index committed first; the delete then removed its chunks.
	if n := countRows(t, pool, `SELECT count(*) FROM memory_chunks WHERE namespace = 'victim'`); n != 0 {
		t.Errorf("%d chunks left in the namespace, want 0", n)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM documents WHERE namespace = 'victim'`); n != 0 {
		t.Errorf("%d documents left in the namespace, want 0", n)
	}
}

// A save by the victim into its own namespace holds the folder-move lock
// shared and pauses before its INSERT, whose foreign-key check of
// created_by_actor_id waits for any lock on the victim's actors row; the
// delete starts. The delete must wait for the lock before it locks that row:
// it then waits for the save, the save's check goes through, and the delete
// removes the note. Before, the delete held the lock shared too, ran to its
// commit, and the save then failed on the deleted actor. With the exclusive
// lock taken after the actors row, the save would wait for the row and the
// delete for the save: a deadlock.
func TestActorDeleteWaitsForASaveDB(t *testing.T) {
	pool := testutil.ScratchDB(t, reindexSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (5, 'victim')`,
		`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, '*', '*')`,
		`INSERT INTO agent_configuration (actor_id, virtual) VALUES (5, false)`)

	cfg := config.NewStore()
	cfg.Set("note_maximum_size", "512000")
	paused := newPausingDB(pool, "INSERT INTO documents")
	t.Cleanup(paused.Release)
	saver := &notes.Service{
		DB: paused, Config: cfg, Actors: actors.NewCache(pool),
		Memory: &memory.Service{DB: pool, Embedder: embedHook{hook: func([]string) {}}},
	}
	saveDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
		defer cancel()
		_, err := saver.Save(ctx, notes.SaveInput{
			Namespace: "victim", Slug: "notes/new", Title: "New", Content: "text", CreatedBy: "victim",
		})
		saveDone <- err
	}()
	waitReached(t, paused.reached, "the save reaching its INSERT")

	done, result := startDelete(dbRoutes(pool), "5")
	waitDeleteQueued(t, pool, paused.pid, "victim", done)
	paused.Release()

	if err := receive(t, saveDone, "the save"); err != nil {
		t.Fatalf("save: %v", err)
	}
	r := receive(t, result, "the delete")
	if r.err != nil || r.code != 200 {
		t.Fatalf("delete: %d %s %v", r.code, r.body, r.err)
	}
	// The save's background re-index queues behind the delete's exclusive
	// lock and then finds no note. It is not waited for: draining the
	// background runner would stop it for every later test in the package.
	if n := countRows(t, pool, `SELECT count(*) FROM documents WHERE namespace = 'victim'`); n != 0 {
		t.Errorf("%d documents left in the namespace, want 0", n)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM actors WHERE id = 5`); n != 0 {
		t.Errorf("the actor is still there")
	}
}

// A virtual agent created after the delete read the namespaces and before it
// locked the actor's row has a namespace the delete did not lock. The first
// attempt finds it under the row lock and rolls back with no write; the
// second locks both namespaces before any actors row and deletes the new
// agent with the rest.
func TestActorDeleteRetriesForANewVirtualAgentDB(t *testing.T) {
	pool := testutil.ScratchDB(t, reindexSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (5, 'victim')`,
		`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, '*', '*')`,
		`INSERT INTO agent_configuration (actor_id, virtual) VALUES (5, false)`)

	// The first attempt pauses at its exclusive lock (one namespace, so the
	// one-key form), after the unlocked read.
	paused := newPausingDB(pool, "pg_advisory_xact_lock($1, hashtext($2))")
	t.Cleanup(paused.Release)
	rt := dbRoutes(pool)
	rt.DB = paused
	_, result := startDelete(rt, "5")
	waitReached(t, paused.reached, "the delete reaching its lock")
	seed(t, pool,
		`INSERT INTO actors (id, name, created_by) VALUES (6, 'victim-va', 5)`,
		`INSERT INTO agent_configuration (actor_id, virtual) VALUES (6, true)`,
		`INSERT INTO documents (namespace, slug, content, created_by_actor_id) VALUES ('victim-va', 'notes/b', 'y', 6)`)
	paused.Release()

	r := receive(t, result, "the delete")
	if r.err != nil || r.code != 200 {
		t.Fatalf("delete: %d %s %v", r.code, r.body, r.err)
	}
	if want := `{"message":"Actor deleted","deleted":{"actor":"victim","virtual_agents":["victim-va"]}}`; strings.TrimSpace(r.body) != want {
		t.Errorf("body %s, want %s", r.body, want)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM actors WHERE id IN (5, 6)`); n != 0 {
		t.Errorf("%d of the two actors left, want 0", n)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM documents WHERE namespace = 'victim-va'`); n != 0 {
		t.Errorf("%d documents left in the new agent's namespace, want 0", n)
	}

	// The transactions, from the statements: each attempt starts with the
	// unlocked read of the namespaces.
	var attempts [][]string
	for _, sql := range paused.statements() {
		if strings.Contains(sql, "UNION ALL") {
			attempts = append(attempts, nil)
		}
		if len(attempts) > 0 {
			attempts[len(attempts)-1] = append(attempts[len(attempts)-1], sql)
		}
	}
	if len(attempts) != 2 {
		t.Fatalf("%d attempts, want 2", len(attempts))
	}
	for _, sql := range attempts[0] {
		trimmed := strings.TrimSpace(sql)
		if strings.HasPrefix(trimmed, "DELETE") || strings.HasPrefix(trimmed, "UPDATE") {
			t.Errorf("the first attempt wrote before its retry: %s", trimmed)
		}
	}
	// The second attempt: both keys exclusive, then the actors rows.
	var locks int
	for _, sql := range attempts[1] {
		if strings.Contains(sql, "pg_advisory_xact_lock($1, $2::int)") {
			locks++
		}
		if strings.Contains(sql, "FOR UPDATE") {
			break
		}
	}
	if locks != 2 {
		t.Errorf("the second attempt took %d exclusive keys before its first row lock, want 2", locks)
	}
}
