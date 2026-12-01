package cleanup

import (
	"context"
	"reflect"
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
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// This runs conversation retention against a note Move to another
// namespace, on a real Postgres: what it checks is the order in which the
// two take the namespace_usage row locks, which a mock cannot show.
// testutil.ScratchDB says when it runs.

// pauseUsageDB calls pause before each namespace_usage write made inside a
// transaction, with the transaction and the write's namespace. pause runs
// on the transaction's goroutine, so it can block to hold the transaction
// at that write.
type pauseUsageDB struct {
	db.DB
	pause func(tx pgx.Tx, namespace string)
}

func (p *pauseUsageDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := p.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return pauseUsageTx{Tx: tx, p: p}, nil
}

type pauseUsageTx struct {
	pgx.Tx
	p *pauseUsageDB
}

func (t pauseUsageTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "namespace_usage") && len(args) > 0 {
		namespace, _ := args[0].(string)
		t.p.pause(t.Tx, namespace)
	}
	return t.Tx.Exec(ctx, sql, args...)
}

// descendingDB hands retireStage the rows of its retention UPDATE in
// descending namespace order: it wraps the statement in a data-modifying
// CTE and orders the outer SELECT. The UPDATE itself, its row locks and
// every later statement are the stage's own. Without an explicit order the
// rows come in whatever order the plan reads them (through the partial
// unique index on (namespace, LOWER(slug)) they come in namespace order,
// and the old code then passed by chance).
//
// It records the backend of the first transaction, retention's stage 1, so
// the test can tell that backend is the one that waits; and the namespace
// of each chunk delete, which retireStage runs in the order of the rows it
// was handed, so the test can check the order it set up.
type descendingDB struct {
	db.DB
	pid     atomic.Int32
	mu      sync.Mutex
	deletes []string
}

func (d *descendingDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if d.pid.Load() == 0 {
		var pid int32
		if err := tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
			// Its own short deadline: ctx may already be cancelled, and a
			// rollback with none could hang the test's final join.
			rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			tx.Rollback(rbCtx)
			return nil, err
		}
		d.pid.Store(pid)
	}
	return descendingTx{Tx: tx, d: d}, nil
}

func (d *descendingDB) chunkDeletes() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.deletes)
}

type descendingTx struct {
	pgx.Tx
	d *descendingDB
}

func (t descendingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.HasPrefix(sql, "UPDATE documents") && strings.Contains(sql, "RETURNING") {
		sql = "WITH retired AS (" + sql + ") SELECT * FROM retired ORDER BY namespace DESC"
	}
	return t.Tx.Query(ctx, sql, args...)
}

func (t descendingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "DELETE FROM memory_chunks") && len(args) > 0 {
		namespace, _ := args[0].(string)
		t.d.mu.Lock()
		t.d.deletes = append(t.d.deletes, namespace)
		t.d.mu.Unlock()
	}
	return t.Tx.Exec(ctx, sql, args...)
}

// waitForUsageLock returns once backend waiter waits on a lock in a
// namespace_usage statement and backend holder is one that blocks it.
// waiter is read again on each poll, as it is set when the waiter's
// transaction begins. It fails the test when done closes first or the wait
// does not come within 5 seconds.
func waitForUsageLock(t *testing.T, pool *pgxpool.Pool, waiter *atomic.Int32, holder int, done <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		select {
		case <-done:
			t.Fatal("retention finished without waiting for the move")
		default:
		}
		if pid := waiter.Load(); pid != 0 {
			var blocked bool
			err := pool.QueryRow(ctx, `
                SELECT EXISTS (
                    SELECT 1 FROM pg_stat_activity
                    WHERE pid = $1 AND wait_event_type = 'Lock' AND query LIKE '%namespace_usage%'
                      AND $2 = ANY (pg_blocking_pids($1)))`, pid, holder).Scan(&blocked)
			if err != nil && ctx.Err() == nil {
				t.Fatal(err)
			}
			if blocked {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("retention did not wait on the move's usage row")
}

// waitDone fails the test unless done closes within 10 seconds, longer than
// a deadlock error takes (deadlock_timeout is 1 s by default).
func waitDone(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not finish", what)
	}
}

// A note Move a → b pauses after its usage write for a and before the one
// for b, so it holds a's usage row. Conversation retention then retires one
// conversation in b and one in a, and its UPDATE hands it b's row first
// (descendingDB). Retention must credit a first and wait there, behind the
// move, before it locks b's row: crediting b first, it would hold b and
// wait for a, the move would then wait for b, and Postgres would end one of
// them with "deadlock detected". In namespace order the move commits and
// then retention does.
func TestRetentionAndAMoveTakeTheUsageRowsInOneOrder(t *testing.T) {
	// Move reads the target namespace's actor (LLM-1083) and its storage
	// quota (LLM-1084).
	pool := testutil.ScratchDB(t, retireSchema+`;
CREATE TABLE actors (id integer PRIMARY KEY, name text UNIQUE NOT NULL);
CREATE TABLE agent_configuration (actor_id integer, storage_quota bigint)`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	exec(t, pool, `
        INSERT INTO documents (namespace, slug, content, kind, created_at)
        VALUES ('b', 'conversations/old-b', 'bbb', 'conversation', now() - interval '10 years'),
               ('a', 'conversations/old-a', 'aaaa', 'conversation', now() - interval '10 years');
        INSERT INTO documents (namespace, slug, content) VALUES ('a', 'notes/x', 'xx');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('a', 2, 6), ('b', 1, 3);`)

	var movePID int
	var movePIDErr error
	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseMove := func() { releaseOnce.Do(func() { close(release) }) }
	moveDone := make(chan struct{})
	retentionDone := make(chan struct{})
	retentionLaunched := false
	// On every exit, a failed wait below too: let the move go on, cancel
	// what is still waiting on Postgres, then wait for both to end, so no
	// transaction is still open when ScratchDB drops the database.
	defer func() {
		releaseMove()
		cancel()
		<-moveDone
		if retentionLaunched {
			<-retentionDone
		}
	}()

	mover := &notes.Service{Config: config.NewStore(), DB: &pauseUsageDB{DB: pool, pause: func(tx pgx.Tx, namespace string) {
		if namespace != "b" {
			return
		}
		movePIDErr = tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&movePID)
		close(reached)
		<-release
	}}}
	var moveErr error
	go func() {
		defer close(moveDone)
		_, moveErr = mover.Move(ctx, notes.MoveInput{Namespace: "a", Slug: "notes/x", NewSlug: "notes/x", NewNamespace: "b"})
	}()
	select {
	case <-reached:
	case <-moveDone:
		t.Fatalf("the move ended before its usage write for b: %v", moveErr)
	case <-time.After(5 * time.Second):
		t.Fatal("the move did not reach its usage write for b")
	}
	if movePIDErr != nil {
		t.Fatal(movePIDErr)
	}

	retention := &descendingDB{DB: pool}
	j := &Job{DB: retention, Config: storeOf(map[string]string{"conversation_retention_days": "30"}), Log: &recorder{}}
	retentionLaunched = true
	var retentionErr error
	go func() {
		defer close(retentionDone)
		_, retentionErr = j.RetireConversations(ctx)
	}()
	waitForUsageLock(t, pool, &retention.pid, movePID, retentionDone)
	releaseMove()
	waitDone(t, moveDone, "the move")
	waitDone(t, retentionDone, "retention")

	// The precondition: retireStage was handed b's row first, so crediting
	// in the order of its rows would have taken b's usage row first.
	if got, want := retention.chunkDeletes(), []string{"b", "a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("retention deleted chunks in %v, want %v: the test did not set up the order it checks", got, want)
	}
	if moveErr != nil {
		t.Errorf("move: %v", moveErr)
	}
	if retentionErr != nil {
		t.Errorf("retention: %v", retentionErr)
	}
	if got, want := liveNotes(t, pool), []string{"b/notes/x"}; !reflect.DeepEqual(got, want) {
		t.Errorf("live notes %v, want %v", got, want)
	}
	for namespace, want := range map[string][2]int64{"a": {0, 0}, "b": {1, 2}} {
		if got := usageOf(ctx, t, pool, namespace); got != want {
			t.Errorf("usage of %s %v, want %v", namespace, got, want)
		}
	}
}
