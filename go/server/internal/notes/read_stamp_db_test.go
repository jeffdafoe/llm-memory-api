package notes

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

// These check Read's background last_accessed stamp against a real
// Postgres (testutil.ScratchDB says when they run): it stamps the row it
// read, by id, and does not move a newer stamp back.

// stampHoldDB runs hold (when set) before the last_accessed stamp that
// Read starts in the background, then keeps the stamp's result and closes
// done. hold runs on the stamp's goroutine, before its statement is sent,
// so a change hold makes lands between the read and the stamp. The service
// the tests use has no Errors recorder, so the stamp's callback does
// nothing after this Exec returns.
type stampHoldDB struct {
	db.DB
	hold   func()
	done   chan struct{}
	result stampResult
}

type stampResult struct {
	rows int64
	err  error
}

// newStampHoldDB wraps d. Its cleanup, which runs after the test's deferred
// calls (so after a lock holder is ended) and before the scratch database
// is dropped (ScratchDB registered its cleanup first), waits a bounded time
// for a stamp that started, so a test that fails early does not drop the
// database under a running stamp.
func newStampHoldDB(t *testing.T, d db.DB, hold func()) *stampHoldDB {
	h := &stampHoldDB{DB: d, hold: hold, done: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
		}
	})
	return h
}

func (h *stampHoldDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if !strings.Contains(sql, "last_accessed") {
		return h.DB.Exec(ctx, sql, args...)
	}
	defer close(h.done)
	if h.hold != nil {
		h.hold()
	}
	tag, err := h.DB.Exec(ctx, sql, args...)
	h.result = stampResult{rows: tag.RowsAffected(), err: err}
	return tag, err
}

// waitStamp returns the result of the background stamp, or fails the test
// after 5 s. Closing done orders the write of result before this read.
func (h *stampHoldDB) waitStamp(t *testing.T) stampResult {
	t.Helper()
	select {
	case <-h.done:
		return h.result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the read's stamp")
		return stampResult{}
	}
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

// The note is deleted and saved again at its slug after the read and
// before its stamp. The new note was not read, so the stamp leaves it
// alone; the deleted note it read is not stamped either.
func TestReadStampSkipsANoteSavedAgain(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	seedEditNote(t, pool, "alpha beta")
	oldID := liveID(ctx, t, pool)
	other, _ := newEditRaceService(pool)
	var changeErr error
	h := newStampHoldDB(t, pool, func() {
		if _, err := other.Delete(ctx, "ns", "context/a", nil); err != nil {
			changeErr = err
			return
		}
		_, changeErr = other.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "alpha beta again"})
	})
	s, _ := newEditRaceService(h)

	n, err := s.Read(ctx, "ns", "context/a")
	if err != nil {
		t.Fatal(err)
	}
	if n.ID != oldID {
		t.Fatalf("the read returned note %d, want %d", n.ID, oldID)
	}
	r := h.waitStamp(t)
	if changeErr != nil {
		t.Fatalf("the change: %v", changeErr)
	}
	if r.err != nil {
		t.Fatalf("the stamp: %v", r.err)
	}
	newID := liveID(ctx, t, pool)
	if newID == oldID {
		t.Fatalf("the note saved again has the old id %d", oldID)
	}
	if r.rows != 0 {
		t.Errorf("the stamp changed %d rows, want 0", r.rows)
	}
	if at := lastAccessedOf(ctx, t, pool, newID); at != nil {
		t.Errorf("the new note has last_accessed %v, want it unchanged (NULL)", *at)
	}
	if at := lastAccessedOf(ctx, t, pool, oldID); at != nil {
		t.Errorf("the deleted note has last_accessed %v, want it unchanged (NULL)", *at)
	}
}

// Another transaction holds the note's row when the read's stamp runs. The
// stamp's statement begins (its NOW()), then waits for the row. The other
// transaction stamps the row with a later time and commits. The read's
// stamp then keeps that later time and does not write its own earlier one.
func TestReadStampDoesNotMoveANewerStampBack(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	seedEditNote(t, pool, "alpha beta")
	id := liveID(ctx, t, pool)

	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Every path below ends the holder, so the stamp always gets past its
	// wait; a rollback after the commit does nothing.
	defer rollbackBounded(holder)
	holderPID, err := backendPID(holder)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, "UPDATE documents SET content = content WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}

	h := newStampHoldDB(t, pool, nil)
	s, _ := newEditRaceService(h)
	if _, err := s.Read(ctx, "ns", "context/a"); err != nil {
		t.Fatal(err)
	}
	if err := waitBlockedByHolder(pool, holderPID); err != nil {
		t.Fatal(err)
	}
	// clock_timestamp() is the time of this statement, after the stamp's
	// statement began, as a stamp by a later edit, read or search would be.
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

// waitBlockedByHolder returns once some backend waits on a lock that
// backend holder holds (pg_blocking_pids), or an error after 5 s. Each poll
// has its own bound.
func waitBlockedByHolder(pool *pgxpool.Pool, holder int) error {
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
