package admin

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run the admin actor delete into a deadlock or a late dependent on a
// real Postgres (LLM-1078, LLM-1079). The delete keeps its lock order; when
// Postgres rolls it back, or a row added during the attempt fails its
// foreign keys, it runs again and commits. Each test reads the reason of
// every failed attempt from the admin log, so it checks the SQLSTATE that
// caused the retry, not only the end state.

// logOnly is a pauseOn that no statement contains: the pausingDB then only
// logs the statements.
const logOnly = "\x00"

// deleteAttempts counts the delete's attempts in the logged statements: each
// one starts with the unlocked read of the namespaces.
func deleteAttempts(p *pausingDB) int {
	n := 0
	for _, sql := range p.statements() {
		if strings.Contains(sql, "UNION ALL") {
			n++
		}
	}
	return n
}

// loggedRoutes is dbRoutes with its statements going to inner and its admin
// log written to a file of its own; logFile is that file.
func loggedRoutes(t *testing.T, pool *pgxpool.Pool, inner db.DB) (rt *Routes, logFile string) {
	t.Helper()
	dir := t.TempDir()
	rt = dbRoutes(pool)
	rt.DB = inner
	rt.Log = logger.New(pool, actors.NewCache(pool), dir)
	return rt, filepath.Join(dir, "activity.log")
}

var reasonField = regexp.MustCompile(`"reason":"([a-z_]+)"`)

// retryReasons are the reasons of the failed attempts in logFile, in order:
// one per actor_delete_retry or actor_delete_gave_up line.
func retryReasons(t *testing.T, logFile string) []string {
	t.Helper()
	raw, err := os.ReadFile(logFile)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var reasons []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.Contains(line, "actor_delete_retry:") && !strings.Contains(line, "actor_delete_gave_up:") {
			continue
		}
		m := reasonField.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("no reason in %q", line)
		}
		reasons = append(reasons, m[1])
	}
	return reasons
}

func sameReasons(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("retry reasons %v, want %v", got, want)
	}
}

// joinOnCleanup makes the test, on any exit, release the pauses and then
// wait for the delete that done belongs to, before the database is dropped.
// Cleanups run last-registered first, so this runs before the pool's.
func joinOnCleanup(t *testing.T, done <-chan struct{}, pauses ...*pausingDB) {
	t.Cleanup(func() {
		for _, p := range pauses {
			p.Release()
		}
		select {
		case <-done:
		case <-time.After(testDeadline):
			t.Error("a delete did not end")
		}
	})
}

// deadlockTimeoutDB sets deadlock_timeout in every transaction it begins and
// records the backend id of the last one.
type deadlockTimeoutDB struct {
	db.DB
	timeout string
	pid     atomic.Int32
}

func (d *deadlockTimeoutDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	var pid int32
	if _, err := tx.Exec(ctx, "SELECT set_config('deadlock_timeout', $1, true)", d.timeout); err != nil {
		tx.Rollback(ctx)
		return nil, err
	}
	if err := tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		tx.Rollback(ctx)
		return nil, err
	}
	d.pid.Store(pid)
	return tx, nil
}

// waitBlockedBy returns once the backend that waiter returns waits on a lock
// that the backend blocker holds. It fails the test when the delete
// finishes first (done closes) or that never happens before the deadline.
func waitBlockedBy(t *testing.T, pool *pgxpool.Pool, waiter func() int32, blocker int32, done <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	for ctx.Err() == nil {
		select {
		case <-done:
			t.Fatal("the delete finished without waiting for the other transaction")
		default:
		}
		var waiting int
		err := pool.QueryRow(ctx, `
            SELECT count(*) FROM pg_stat_activity
             WHERE pid = $1 AND wait_event_type = 'Lock' AND $2::int = ANY(pg_blocking_pids(pid))`,
			waiter(), blocker).Scan(&waiting)
		if err != nil {
			break
		}
		if waiting > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the delete never waited on the other transaction")
}

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// LLM-1078. The creator's transaction locks documents in SHARE mode (as
// actors.ClaimNamespace does) and then inserts an actor with created_by set
// to the creator, which takes a key-share lock on the creator's row. The
// delete of the creator locks that row and waits for documents: a cycle.
// Postgres rolls back the session whose deadlock check runs first; the
// delete's deadlock_timeout (5 s) is far shorter than the creation's (60 s),
// so that is the delete, and the test runs its retry. Before, the delete
// returned "deadlock detected"; now it runs again, sees the new actor and
// clears its created_by.
func TestActorDeleteRetriesAfterADeadlockWithACreationDB(t *testing.T) {
	pool := testutil.ScratchDB(t, fullSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (5, 'victim')`,
		`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, '*', '*')`,
		`INSERT INTO agent_configuration (actor_id, virtual) VALUES (5, false)`)
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()

	creation, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), testDeadline)
		defer rbCancel()
		creation.Rollback(rbCtx)
	}()
	// The INSERT below must close the cycle within the delete's 5 s, which
	// leaves the test seconds of slack after waitBlockedBy returns.
	for _, sql := range []string{
		"SET LOCAL deadlock_timeout = '60s'",
		"LOCK TABLE documents IN SHARE MODE",
	} {
		if _, err := creation.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	var creationPID int32
	if err := creation.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&creationPID); err != nil {
		t.Fatal(err)
	}

	timed := &deadlockTimeoutDB{DB: pool, timeout: "5s"}
	logged := newPausingDB(timed, logOnly)
	rt, logFile := loggedRoutes(t, pool, logged)
	done, result := startDelete(rt, "5")
	joinOnCleanup(t, done)
	// The delete holds the creator's row and waits for documents.
	waitBlockedBy(t, pool, timed.pid.Load, creationPID, done)
	// This waits for the creator's row until Postgres rolls the delete back.
	if _, err := creation.Exec(ctx, `INSERT INTO actors (id, name, created_by) VALUES (9, 'newva', 5)`); err != nil {
		t.Fatalf("creation: %v", err)
	}
	if err := creation.Commit(ctx); err != nil {
		t.Fatalf("creation commit: %v", err)
	}

	r := receive(t, result, "the delete")
	if r.err != nil || r.code != 200 {
		t.Fatalf("delete: %d %s %v (code %s)", r.code, r.body, r.err, pgCode(r.err))
	}
	sameReasons(t, retryReasons(t, logFile), retryDeadlock)
	if n := deleteAttempts(logged); n != 2 {
		t.Errorf("%d attempts, want 2", n)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM actors WHERE id = 5`); n != 0 {
		t.Errorf("the creator is still there")
	}
	if n := countRows(t, pool, `SELECT count(*) FROM actors WHERE id = 9 AND created_by IS NULL`); n != 1 {
		t.Errorf("the new actor is gone or still names its creator")
	}
}

// LLM-1079. Actor a (5) wrote note x in namespace b; actor b (6) wrote note y
// in namespace a. Both deletes pause after clearing their actor's
// attribution, so each holds the other's note. Each then deletes its own
// namespace's notes and waits for the other: a cycle. Before, one delete
// returned "deadlock detected"; now it runs again after the other commits.
func TestActorDeletesRetryAfterADeadlockOverNotesDB(t *testing.T) {
	pool := testutil.ScratchDB(t, fullSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (5, 'a'), (6, 'b')`,
		`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, '*', '*')`,
		`INSERT INTO agent_configuration (actor_id, virtual) VALUES (5, false), (6, false)`,
		`INSERT INTO documents (namespace, slug, content, created_by_actor_id) VALUES
		    ('b', 'notes/x', 'x', 5), ('a', 'notes/y', 'y', 6)`)
	runCrossedDeletes(t, pool, "DELETE FROM discussions WHERE created_by_actor_id")
	if n := countRows(t, pool, `SELECT count(*) FROM documents`); n != 0 {
		t.Errorf("%d notes left, want 0", n)
	}
}

// The same with chat in place of notes: a (5) wrote to b (6) and b to a.
// Each delete first removes the deliveries to its actor, then pauses before
// it removes the deliveries of its actor's texts, which the other delete
// holds.
func TestActorDeletesRetryAfterADeadlockOverChatDB(t *testing.T) {
	pool := testutil.ScratchDB(t, fullSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (5, 'a'), (6, 'b')`,
		`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, '*', '*')`,
		`INSERT INTO agent_configuration (actor_id, virtual) VALUES (5, false), (6, false)`,
		`INSERT INTO chat_message_texts (id, message, from_actor_id) VALUES (51, 'hi', 5), (52, 'yo', 6)`,
		`INSERT INTO chat_messages (id, message_text_id, to_actor_id) VALUES (61, 51, 6), (62, 52, 5)`)
	runCrossedDeletes(t, pool, "DELETE FROM chat_messages WHERE message_text_id")
	if n := countRows(t, pool, `SELECT count(*) FROM chat_message_texts`); n != 0 {
		t.Errorf("%d chat texts left, want 0", n)
	}
}

// runCrossedDeletes deletes actors 5 and 6 at once, each paused at the first
// statement containing pauseOn until both have reached it, and checks that
// both commit and that exactly one of them ran again, after a deadlock.
// Which one Postgres rolls back does not matter.
func runCrossedDeletes(t *testing.T, pool *pgxpool.Pool, pauseOn string) {
	t.Helper()
	pa := newPausingDB(pool, pauseOn)
	pb := newPausingDB(pool, pauseOn)
	rtA, logA := loggedRoutes(t, pool, pa)
	rtB, logB := loggedRoutes(t, pool, pb)
	doneA, resA := startDelete(rtA, "5")
	joinOnCleanup(t, doneA, pa, pb)
	waitReached(t, pa.reached, "the delete of a reaching its pause")
	doneB, resB := startDelete(rtB, "6")
	joinOnCleanup(t, doneB, pa, pb)
	waitReached(t, pb.reached, "the delete of b reaching its pause")
	pa.Release()
	pb.Release()

	for _, r := range []deleteResult{receive(t, resA, "the delete of a"), receive(t, resB, "the delete of b")} {
		if r.err != nil || r.code != 200 {
			t.Fatalf("delete: %d %s %v (code %s)", r.code, r.body, r.err, pgCode(r.err))
		}
	}
	sameReasons(t, append(retryReasons(t, logA), retryReasons(t, logB)...), retryDeadlock)
	if n := deleteAttempts(pa) + deleteAttempts(pb); n != 3 {
		t.Errorf("%d attempts between the two deletes, want 3", n)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM actors WHERE id IN (5, 6)`); n != 0 {
		t.Errorf("%d of the two actors left, want 0", n)
	}
}

// A late dependent. The delete removes the participants of the victim's
// discussion and pauses before it deletes the discussion; another actor
// joins it and commits. The discussion's delete then fails on the new
// participant's foreign key. Before, the delete returned that error; now the
// next attempt removes the new participant too.
func TestActorDeleteRetriesAfterALateJoinDB(t *testing.T) {
	pool := testutil.ScratchDB(t, fullSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (5, 'victim'), (7, 'other'), (8, 'joiner')`,
		`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, '*', '*')`,
		`INSERT INTO agent_configuration (actor_id, virtual) VALUES (5, false)`,
		`INSERT INTO discussions (id, topic, created_by_actor_id) VALUES (41, 'plans', 5)`,
		`INSERT INTO discussion_participants (discussion_id, actor_id) VALUES (41, 7)`)

	paused := newPausingDB(pool, "DELETE FROM discussions WHERE created_by_actor_id")
	rt, logFile := loggedRoutes(t, pool, paused)
	done, result := startDelete(rt, "5")
	joinOnCleanup(t, done, paused)
	waitReached(t, paused.reached, "the delete reaching the discussions")
	// seed is bounded, so a join that waited for the delete would fail the
	// test, not hang it.
	seed(t, pool, `INSERT INTO discussion_participants (discussion_id, actor_id) VALUES (41, 8)`)
	paused.Release()

	r := receive(t, result, "the delete")
	if r.err != nil || r.code != 200 {
		t.Fatalf("delete: %d %s %v (code %s)", r.code, r.body, r.err, pgCode(r.err))
	}
	sameReasons(t, retryReasons(t, logFile), retryLateDependent)
	if raw, _ := os.ReadFile(logFile); !strings.Contains(string(raw), `"constraint":"discussion_participants_discussion_id_fkey"`) {
		t.Errorf("the retry line does not name the constraint: %s", raw)
	}
	if n := deleteAttempts(paused); n != 2 {
		t.Errorf("%d attempts, want 2", n)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM discussions WHERE id = 41`); n != 0 {
		t.Errorf("the discussion is still there")
	}
	if n := countRows(t, pool, `SELECT count(*) FROM discussion_participants`); n != 0 {
		t.Errorf("%d participants left, want 0", n)
	}
}

// failingDB fails every statement whose SQL contains failOn, in a
// transaction, with err. It counts the failures and the transactions begun.
type failingDB struct {
	db.DB
	failOn string
	err    error
	failed atomic.Int32
	begun  atomic.Int32
}

func (d *failingDB) Begin(ctx context.Context) (pgx.Tx, error) {
	d.begun.Add(1)
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return failingTx{Tx: tx, d: d}, nil
}

type failingTx struct {
	pgx.Tx
	d *failingDB
}

func (t failingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, t.d.failOn) {
		t.d.failed.Add(1)
		return pgconn.CommandTag{}, t.d.err
	}
	return t.Tx.Exec(ctx, sql, args...)
}

// victimWithNote seeds actor 5 with one note in its namespace.
func victimWithNote(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := testutil.ScratchDB(t, fullSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (5, 'victim')`,
		`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, '*', '*')`,
		`INSERT INTO agent_configuration (actor_id, virtual) VALUES (5, false)`,
		`INSERT INTO documents (namespace, slug, content, created_by_actor_id) VALUES ('victim', 'notes/a', 'a', 5)`)
	return pool
}

// nothingDeleted checks that actor 5 and its note are still there: every
// attempt was rolled back whole.
func nothingDeleted(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if n := countRows(t, pool, `SELECT count(*) FROM actors WHERE id = 5`); n != 1 {
		t.Errorf("the actor is gone")
	}
	if n := countRows(t, pool, `SELECT count(*) FROM documents WHERE created_by_actor_id = 5`); n != 1 {
		t.Errorf("the first steps of an attempt were not rolled back")
	}
}

// A delete that loses every attempt answers 409 after the third, and writes
// nothing.
func TestActorDeleteGivesUpAfterThreeDeadlocksDB(t *testing.T) {
	pool := victimWithNote(t)
	failing := &failingDB{DB: pool, failOn: "DELETE FROM discussions WHERE created_by_actor_id",
		err: &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}}
	rt, logFile := loggedRoutes(t, pool, failing)

	done, result := startDelete(rt, "5")
	joinOnCleanup(t, done)
	r := receive(t, result, "the delete")
	if r.err != nil || r.code != 409 {
		t.Fatalf("delete: %d %s %v, want 409", r.code, r.body, r.err)
	}
	if !strings.Contains(r.body, actorDeleteConflictMessages[retryDeadlock]) {
		t.Errorf("body %s, want the deadlock message", r.body)
	}
	if n := failing.failed.Load(); n != maxActorDeleteAttempts {
		t.Errorf("%d attempts, want %d", n, maxActorDeleteAttempts)
	}
	sameReasons(t, retryReasons(t, logFile), retryDeadlock, retryDeadlock, retryDeadlock)
	nothingDeleted(t, pool)
}

// A foreign-key error on a constraint no late dependent can fail is a bug in
// the delete's steps, not a race: the first attempt fails the request.
func TestActorDeleteDoesNotRetryAnUnexpectedForeignKeyErrorDB(t *testing.T) {
	pool := victimWithNote(t)
	failing := &failingDB{DB: pool, failOn: "DELETE FROM discussions WHERE created_by_actor_id",
		err: &pgconn.PgError{Code: "23503", ConstraintName: "fk_mail_to_actor"}}
	rt, logFile := loggedRoutes(t, pool, failing)

	done, result := startDelete(rt, "5")
	joinOnCleanup(t, done)
	r := receive(t, result, "the delete")
	if pgCode(r.err) != "23503" {
		t.Fatalf("delete: %d %s %v, want the 23503 error", r.code, r.body, r.err)
	}
	if n := failing.failed.Load(); n != 1 {
		t.Errorf("%d attempts, want 1", n)
	}
	sameReasons(t, retryReasons(t, logFile))
	nothingDeleted(t, pool)
}

// A request that ends during the pause after a failed attempt starts no
// further attempt.
func TestActorDeleteStopsWhenCancelledBeforeARetryDB(t *testing.T) {
	pool := victimWithNote(t)
	failing := &failingDB{DB: pool, failOn: "DELETE FROM discussions WHERE created_by_actor_id",
		err: &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}}
	rt, _ := loggedRoutes(t, pool, failing)

	req := request(`{"actor_id":5}`)
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		errc <- rt.actorsDelete(httptest.NewRecorder(), req.WithContext(ctx))
	}()
	deadline := time.Now().Add(testDeadline)
	for failing.failed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := receive(t, errc, "the delete"); !errors.Is(err, context.Canceled) {
		t.Fatalf("delete: %v, want context.Canceled", err)
	}
	if n := failing.begun.Load(); n != 1 {
		t.Errorf("%d transactions begun, want 1", n)
	}
	nothingDeleted(t, pool)
}

// The pause before a retry ends as soon as the context does, not when its
// time is up; a context that ended before the pause skips it.
func TestPauseBeforeRetryEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if err := pauseBeforeRetry(ctx, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("pause: %v, want context.Canceled", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the pause took %s after its context ended", took)
	}
	if err := pauseBeforeRetry(ctx, time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("pause on an ended context: %v, want context.Canceled", err)
	}
	if err := pauseBeforeRetry(context.Background(), time.Millisecond); err != nil {
		t.Errorf("full pause: %v", err)
	}
}
