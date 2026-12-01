package notes

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run Move's usage transfer against a real Postgres: the defect is
// the order in which the usage writes of two operations commit, and the
// row locks of the counters, which a mock cannot show. testutil.ScratchDB
// says when they run.

// usageGate holds every namespace_usage write made on the pool, outside a
// transaction, until Open. Writes inside a transaction pass. Every notes
// usage write is now in its transaction (addUsage); the gate holds any
// that runs after a commit, on the pool, so a test that reads the counters
// right after a write fails when the write's usage is not in by then.
type usageGate struct {
	db.DB
	open     chan struct{}
	opened   sync.Once
	entered  atomic.Int32
	finished atomic.Int32
}

func newUsageGate(inner db.DB) *usageGate {
	return &usageGate{DB: inner, open: make(chan struct{})}
}

// Open lets the held writes run, and every later one. It is safe to call
// more than once, so a test can defer it and still open early.
func (g *usageGate) Open() {
	g.opened.Do(func() { close(g.open) })
}

func (g *usageGate) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "namespace_usage") {
		g.entered.Add(1)
		defer g.finished.Add(1)
		<-g.open
	}
	return g.DB.Exec(ctx, sql, args...)
}

// waitSettled returns once want background usage writes have reached the
// gate and all of them have run. It drains a known number of writes; it
// cannot show that no other write is still on its way to the gate.
func (g *usageGate) waitSettled(t *testing.T, want int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if g.entered.Load() >= want && g.finished.Load() == g.entered.Load() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d background usage writes ran, want %d", g.finished.Load(), want)
}

// testContext bounds a test's database calls, so a call stuck on a lock
// fails the test instead of hanging it.
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func usageOf(t *testing.T, pool *pgxpool.Pool, namespace string) [2]int64 {
	t.Helper()
	var u [2]int64
	err := pool.QueryRow(testContext(t),
		"SELECT note_count, total_bytes FROM namespace_usage WHERE namespace = $1", namespace).Scan(&u[0], &u[1])
	if err != nil {
		t.Fatalf("usage of %s: %v", namespace, err)
	}
	return u
}

func wantUsage(t *testing.T, pool *pgxpool.Pool, when string, want map[string][2]int64) {
	t.Helper()
	for namespace, w := range want {
		if got := usageOf(t, pool, namespace); got != w {
			t.Errorf("%s: usage of %s is %v, want %v", when, namespace, got, w)
		}
	}
}

// seedMoveUsage writes one note, src/notes/a with 5 bytes, counted in
// src, and a dst whose counters are at 0.
func seedMoveUsage(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(testContext(t), `
        INSERT INTO documents (namespace, slug, content) VALUES ('src', 'notes/a', 'hello');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('src', 1, 5), ('dst', 0, 0);`); err != nil {
		t.Fatal(err)
	}
}

// A note moved to a namespace whose counters are at 0 and retired there
// at once. The retire is the decay cleanup's (cleanup.Job.retireNote): it
// soft-deletes the note by id and credits the namespace its UPDATE returns,
// in one transaction. With the move's usage transfer in the background,
// the retire's credit could commit first and stop at 0, and the transfer's
// charge after it left dst counting a note it does not hold. The gate holds
// any background usage write, so the check right after the move fails on
// the old order every time. The retire here is retireNote's SQL without
// its chunk delete (the note has no chunks); the cleanup package's
// TestDecayRetiresAMovedNoteAtItsNewKey runs the real writer after a move.
func TestMoveChargesTheTargetBeforeARetireThere(t *testing.T) {
	pool := testutil.ScratchDB(t, moveUsageSchema)
	ctx := testContext(t)
	seedMoveUsage(t, pool)
	gate := newUsageGate(pool)
	defer gate.Open()
	s := &Service{Config: config.NewStore(), DB: gate}

	if _, err := s.Move(ctx, MoveInput{Namespace: "src", Slug: "notes/a", NewSlug: "notes/b", NewNamespace: "dst"}); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the move", map[string][2]int64{"src": {0, 0}, "dst": {1, 5}})

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	var namespace string
	var length int
	if err := tx.QueryRow(ctx,
		"UPDATE documents SET deleted_at = NOW() WHERE namespace = 'dst' AND slug = 'notes/b' AND deleted_at IS NULL RETURNING namespace, LENGTH(content)").Scan(&namespace, &length); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, usageSQL, namespace, -1, -length); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the retire", map[string][2]int64{"src": {0, 0}, "dst": {0, 0}})
}

// The same with a delete_note of the moved note. Delete's credit is in
// its own transaction, after the move's charge, so it takes dst back to 0.
func TestMoveChargesTheTargetBeforeADeleteThere(t *testing.T) {
	pool := testutil.ScratchDB(t, moveUsageSchema)
	ctx := testContext(t)
	seedMoveUsage(t, pool)
	gate := newUsageGate(pool)
	defer gate.Open()
	s := &Service{Config: config.NewStore(), DB: gate}

	if _, err := s.Move(ctx, MoveInput{Namespace: "src", Slug: "notes/a", NewSlug: "notes/b", NewNamespace: "dst"}); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the move", map[string][2]int64{"src": {0, 0}, "dst": {1, 5}})
	if _, err := s.Delete(ctx, "dst", "notes/b", nil); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the delete", map[string][2]int64{"src": {0, 0}, "dst": {0, 0}})
	noLateUsage(t, gate)
}

// moveUsageSchema adds the storage quota a Move into another namespace
// reads (chargeUsage) to the deleted-copies schema.
const moveUsageSchema = deletedCopiesSchema + `
CREATE TABLE agent_configuration (actor_id integer, storage_quota bigint);`

// usageHookDB calls hook before each namespace_usage write made inside a
// transaction, with the transaction, the write's number in this DB (from
// 1) and its namespace. The hook can read through the transaction, block
// to hold it there, or return an error, which the write then returns
// instead of running.
type usageHookDB struct {
	db.DB
	hook  func(tx pgx.Tx, n int, namespace string) error
	count atomic.Int32
}

func (h *usageHookDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := h.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return usageHookTx{Tx: tx, h: h}, nil
}

type usageHookTx struct {
	pgx.Tx
	h *usageHookDB
}

func (t usageHookTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "namespace_usage") && len(args) > 0 {
		namespace, _ := args[0].(string)
		if err := t.h.hook(t.Tx, int(t.h.count.Add(1)), namespace); err != nil {
			return pgconn.CommandTag{}, err
		}
	}
	return t.Tx.Exec(ctx, sql, args...)
}

// backendPID is the Postgres backend of tx's connection. The query has its
// own bound, so a stuck connection fails the test instead of hanging it.
func backendPID(tx pgx.Tx) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var pid int
	err := tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid)
	return pid, err
}

// waitBlockedBy returns once backend waiter waits on a lock in a
// namespace_usage statement and backend holder is one that blocks it. It
// fails the test when done closes first or the wait does not come.
func waitBlockedBy(t *testing.T, pool *pgxpool.Pool, waiter, holder int, done <-chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			t.Fatal("the second write finished without waiting for the first")
		default:
		}
		var blocked bool
		if err := pool.QueryRow(testContext(t), `
            SELECT EXISTS (
                SELECT 1 FROM pg_stat_activity
                WHERE pid = $1 AND wait_event_type = 'Lock' AND query LIKE '%namespace_usage%'
                  AND $2 = ANY (pg_blocking_pids($1)))`, waiter, holder).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the second write did not wait on the first write's usage row")
}

// Two moves in opposite directions, a → b and b → a, each of its own note.
// The first pauses after its usage write for a and before the one for b,
// so it holds a's usage row. The second must wait on a's row, behind the
// first, before it locks b's: in the other order it would hold b and wait
// for a, the first would then wait for b, and Postgres would end one of
// them with a deadlock error.
func TestOppositeMovesTakeTheUsageRowsInOneOrder(t *testing.T) {
	pool := testutil.ScratchDB(t, moveUsageSchema)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('a', 'notes/x', 'xx'), ('b', 'notes/y', 'yyy');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('a', 1, 2), ('b', 1, 3);`); err != nil {
		t.Fatal(err)
	}

	var firstPID, secondPID int
	var firstPIDErr, secondPIDErr error
	reached := make(chan struct{})
	secondStarted := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	firstDone := make(chan struct{})
	secondDone := make(chan struct{})
	secondLaunched := false
	// On every exit, a failed wait below too: let the first move go on,
	// then wait for both moves to end, so no transaction is still open when
	// ScratchDB drops the database. ctx bounds their database calls.
	defer func() {
		releaseFirst()
		<-firstDone
		if secondLaunched {
			<-secondDone
		}
	}()

	first := &Service{Config: config.NewStore(), DB: &usageHookDB{DB: pool, hook: func(tx pgx.Tx, _ int, namespace string) error {
		if namespace == "b" {
			firstPID, firstPIDErr = backendPID(tx)
			close(reached)
			<-release
		}
		return nil
	}}}
	second := &Service{Config: config.NewStore(), DB: &usageHookDB{DB: pool, hook: func(tx pgx.Tx, n int, _ string) error {
		if n == 1 {
			secondPID, secondPIDErr = backendPID(tx)
			close(secondStarted)
		}
		return nil
	}}}

	var firstErr, secondErr error
	go func() {
		defer close(firstDone)
		_, firstErr = first.Move(ctx, MoveInput{Namespace: "a", Slug: "notes/x", NewSlug: "notes/x", NewNamespace: "b"})
	}()
	select {
	case <-reached:
	case <-firstDone:
		t.Fatalf("the first move ended before its usage write for b: %v", firstErr)
	case <-time.After(5 * time.Second):
		t.Fatal("the first move did not reach its usage write for b")
	}
	if firstPIDErr != nil {
		t.Fatal(firstPIDErr)
	}

	secondLaunched = true
	go func() {
		defer close(secondDone)
		_, secondErr = second.Move(ctx, MoveInput{Namespace: "b", Slug: "notes/y", NewSlug: "notes/y", NewNamespace: "a"})
	}()
	select {
	case <-secondStarted:
	case <-secondDone:
		t.Fatalf("the second move ended before its first usage write: %v", secondErr)
	case <-time.After(5 * time.Second):
		t.Fatal("the second move did not reach its first usage write")
	}
	if secondPIDErr != nil {
		t.Fatal(secondPIDErr)
	}
	waitBlockedBy(t, pool, secondPID, firstPID, secondDone)
	releaseFirst()
	waitClosed(t, firstDone, "the first move")
	waitClosed(t, secondDone, "the second move")

	if firstErr != nil {
		t.Errorf("first move: %v", firstErr)
	}
	if secondErr != nil {
		t.Errorf("second move: %v", secondErr)
	}
	wantUsage(t, pool, "after both moves", map[string][2]int64{"a": {1, 3}, "b": {1, 2}})
}

// querier is what chunkKeys reads through: the pool or a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// chunkKeys lists every chunk as "namespace/source_file", so a duplicate
// shows.
func chunkKeys(ctx context.Context, q querier) ([]string, error) {
	rows, err := q.Query(ctx, "SELECT namespace || '/' || source_file FROM memory_chunks ORDER BY 1")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// The second usage write of a move fails. Just before it, inside the
// move's transaction, the note and its chunk are at the target and the
// first write (dst, first in namespace order) has charged dst. After the
// failure the whole move is rolled back: the note and its chunk are at the
// source again and neither counter changed.
func TestMoveRollsBackWhenAUsageWriteFails(t *testing.T) {
	pool := testutil.ScratchDB(t, moveUsageSchema)
	ctx := testContext(t)
	seedMoveUsage(t, pool)
	if _, err := pool.Exec(ctx, "INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('src', 'notes/a', 'hello')"); err != nil {
		t.Fatal(err)
	}
	failSecond := errors.New("injected usage failure")
	var inside []string
	s := &Service{Config: config.NewStore(), DB: &usageHookDB{DB: pool, hook: func(tx pgx.Tx, n int, _ string) error {
		if n != 2 {
			return nil
		}
		var key string
		var dst [2]int64
		if err := tx.QueryRow(ctx, "SELECT namespace || '/' || slug FROM documents WHERE deleted_at IS NULL").Scan(&key); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, "SELECT note_count, total_bytes FROM namespace_usage WHERE namespace = 'dst'").Scan(&dst[0], &dst[1]); err != nil {
			return err
		}
		chunks, err := chunkKeys(ctx, tx)
		if err != nil {
			return err
		}
		inside = append([]string{"note " + key, fmt.Sprintf("dst %v", dst)}, chunks...)
		return failSecond
	}}}

	_, err := s.Move(ctx, MoveInput{Namespace: "src", Slug: "notes/a", NewSlug: "notes/b", NewNamespace: "dst"})
	if !errors.Is(err, failSecond) {
		t.Fatalf("Move returned %v, want the injected failure", err)
	}
	if want := []string{"note dst/notes/b", "dst [1 5]", "dst/notes/b"}; !slices.Equal(inside, want) {
		t.Errorf("inside the move before the failure: %v, want %v", inside, want)
	}

	if got := liveSlugs(t, pool, "src"); len(got) != 1 || got[0] != "notes/a" {
		t.Errorf("live notes in src %v, want [notes/a]", got)
	}
	if got := liveSlugs(t, pool, "dst"); len(got) != 0 {
		t.Errorf("live notes in dst %v, want none", got)
	}
	chunks, err := chunkKeys(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"src/notes/a"}; !slices.Equal(chunks, want) {
		t.Errorf("chunks %v, want %v", chunks, want)
	}
	wantUsage(t, pool, "after the failed move", map[string][2]int64{"src": {1, 5}, "dst": {0, 0}})
}
