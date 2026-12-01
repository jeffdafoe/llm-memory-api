package memory

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These check the search's background last_accessed stamp
// (stampLastAccessed) against a real Postgres (testutil.ScratchDB says when
// they run).

// stampDoneDB keeps the result of the search's background last_accessed
// stamp and closes done. The service the tests use has no Errors recorder,
// so the stamp's callback does nothing after this Exec returns.
type stampDoneDB struct {
	db.DB
	done   chan struct{}
	result stampDone
}

type stampDone struct {
	rows int64
	err  error
}

// newStampDoneDB wraps d. Its cleanup, which runs after the test's deferred
// calls (so after a lock holder is ended) and before the scratch database
// is dropped (ScratchDB registered its cleanup first), waits a bounded time
// for a stamp that started, so a test that fails early does not drop the
// database under a running stamp.
func newStampDoneDB(t *testing.T, d db.DB) *stampDoneDB {
	h := &stampDoneDB{DB: d, done: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
		}
	})
	return h
}

func (h *stampDoneDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if !strings.Contains(sql, "last_accessed") {
		return h.DB.Exec(ctx, sql, args...)
	}
	defer close(h.done)
	tag, err := h.DB.Exec(ctx, sql, args...)
	h.result = stampDone{rows: tag.RowsAffected(), err: err}
	return tag, err
}

// waitStamp returns the result of the background stamp, or fails the test
// after 5 s. Closing done orders the write of result before this read.
func (h *stampDoneDB) waitStamp(t *testing.T) stampDone {
	t.Helper()
	select {
	case <-h.done:
		return h.result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the search's stamp")
		return stampDone{}
	}
}

// stampTestContext is a context for one test, ended when the test ends.
func stampTestContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// lastAccessedOf is document id's last_accessed; nil when it is NULL.
func lastAccessedOf(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id int) *time.Time {
	t.Helper()
	var at *time.Time
	if err := pool.QueryRow(ctx, "SELECT last_accessed FROM documents WHERE id = $1", id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// The stamp sets last_accessed on the live note a result names (slug
// matched without case), where it was NULL, and not on a soft-deleted copy
// at the same slug.
func TestSearchStampSetsANullStamp(t *testing.T) {
	pool := testutil.ScratchDB(t, fallbackSchema)
	ctx := stampTestContext(t)
	var copyID, id int
	if err := pool.QueryRow(ctx,
		"INSERT INTO documents (namespace, slug, content, deleted_at) VALUES ('ns', 'context/a', 'old', NOW() - INTERVAL '1 day') RETURNING id").Scan(&copyID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		"INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'context/a', 'alpha') RETURNING id").Scan(&id); err != nil {
		t.Fatal(err)
	}

	h := newStampDoneDB(t, pool)
	s := &Service{DB: h}
	s.stampLastAccessed([]SearchResult{{Namespace: "ns", SourceFile: "Context/A"}})
	r := h.waitStamp(t)
	if r.err != nil {
		t.Fatalf("the stamp: %v", r.err)
	}
	if r.rows != 1 {
		t.Errorf("the stamp changed %d rows, want 1", r.rows)
	}
	if at := lastAccessedOf(ctx, t, pool, id); at == nil {
		t.Error("the live note has last_accessed NULL, want a stamp")
	}
	if at := lastAccessedOf(ctx, t, pool, copyID); at != nil {
		t.Errorf("the deleted copy has last_accessed %v, want it unchanged (NULL)", *at)
	}
}

// Another transaction holds a returned note's row when the search's stamp
// runs. The stamp's statement begins (its NOW()), then waits for the row.
// The other transaction stamps the row with a later time and commits. The
// search's stamp then keeps that later time and does not write its own
// earlier one.
func TestSearchStampDoesNotMoveANewerStampBack(t *testing.T) {
	pool := testutil.ScratchDB(t, fallbackSchema)
	ctx := stampTestContext(t)
	var id int
	if err := pool.QueryRow(ctx,
		"INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'context/a', 'alpha') RETURNING id").Scan(&id); err != nil {
		t.Fatal(err)
	}

	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Every path below ends the holder, so the stamp always gets past its
	// wait; a rollback after the commit does nothing.
	defer func() {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rbCancel()
		holder.Rollback(rbCtx)
	}()
	var holderPID int
	if err := holder.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, "UPDATE documents SET content = content WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}

	h := newStampDoneDB(t, pool)
	s := &Service{DB: h}
	s.stampLastAccessed([]SearchResult{{Namespace: "ns", SourceFile: "Context/A"}})
	if err := waitStampBlocked(pool, holderPID); err != nil {
		t.Fatal(err)
	}
	// clock_timestamp() is the time of this statement, after the stamp's
	// statement began, as a stamp by a later read, edit or search would be.
	var newer time.Time
	if err := holder.QueryRow(ctx,
		"UPDATE documents SET last_accessed = clock_timestamp() WHERE id = $1 RETURNING last_accessed", id).Scan(&newer); err != nil {
		t.Fatal(err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	r := h.waitStamp(t)
	if r.err != nil {
		t.Fatalf("the stamp: %v", r.err)
	}
	if r.rows != 1 {
		t.Errorf("the stamp changed %d rows, want 1", r.rows)
	}
	at := lastAccessedOf(ctx, t, pool, id)
	if at == nil || !at.Equal(newer) {
		t.Errorf("last_accessed %v, want the newer stamp %v", at, newer)
	}
}

// waitStampBlocked returns once some backend waits on a lock that backend
// holder holds (pg_blocking_pids), or an error after 5 s. Each poll has its
// own bound.
func waitStampBlocked(pool *pgxpool.Pool, holder int) error {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		var n int
		err := pool.QueryRow(ctx,
			"SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))", holder).Scan(&n)
		cancel()
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return context.DeadlineExceeded
}
