package notes

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These check which note an edit stamps last_accessed on, against a real
// Postgres (testutil.ScratchDB says when they run). The edit stamps the
// row it writes, in its update, and nothing when it does not commit a
// write. The seeded notes start with last_accessed NULL, so a stamp shows
// as a value.

// stampWindow is how long wantNoStamp watches for a stamp. A read that
// stamps does it on a background goroutine, a few milliseconds after the
// read; no hook tells the test when such a goroutine was started, so the
// window is a bound, not a synchronization point. A stamp that comes
// later than the window would go unseen: the window can miss a stamp, but
// it cannot report one that did not happen.
const stampWindow = 300 * time.Millisecond

// stampOf reports whether document id has last_accessed set, and whether
// it equals the row's updated_at, which only a stamp in the same statement
// (or transaction) as the write gives.
func stampOf(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id int) (set, withWrite bool) {
	t.Helper()
	if err := pool.QueryRow(ctx,
		"SELECT last_accessed IS NOT NULL, COALESCE(last_accessed = updated_at, false) FROM documents WHERE id = $1",
		id).Scan(&set, &withWrite); err != nil {
		t.Fatal(err)
	}
	return set, withWrite
}

// liveID is the id of the live note at ns/context/a.
func liveID(ctx context.Context, t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var id int
	if err := pool.QueryRow(ctx,
		"SELECT id FROM documents WHERE namespace = 'ns' AND slug = 'context/a' AND deleted_at IS NULL").Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// wantNoStamp fails the test when, within stampWindow, one of the notes
// ids gets a last_accessed, or when a stamp ran through h outside a
// transaction (a background stamp, on any note).
func wantNoStamp(ctx context.Context, t *testing.T, pool *pgxpool.Pool, h *editHookDB, ids ...int) {
	t.Helper()
	deadline := time.Now().Add(stampWindow)
	for stamped := false; !stamped && time.Now().Before(deadline); {
		for _, id := range ids {
			if set, _ := stampOf(ctx, t, pool, id); set {
				t.Errorf("note %d has last_accessed set, want it unchanged (NULL)", id)
				stamped = true
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := h.stamps.Load(); n != 0 {
		t.Errorf("%d background last_accessed stamps, want 0", n)
	}
}

// An edit that fails writes nothing, so it stamps nothing: a failed edit
// is no access of the note.
func TestFailedEditDoesNotStamp(t *testing.T) {
	for _, c := range []struct {
		name    string
		content string
		in      EditInput
		// changeEachTime makes another write change the note before each
		// of the edit's updates.
		changeEachTime bool
		wantStatus     int
	}{
		{name: "text not found", content: "alpha beta", in: editIn("zeta", "Z"), wantStatus: http.StatusBadRequest},
		{name: "text found twice", content: "alpha alpha", in: editIn("alpha", "A"), wantStatus: http.StatusBadRequest},
		{name: "too large", content: "alpha beta", in: editIn("alpha", strings.Repeat("x", 600000)), wantStatus: http.StatusInternalServerError},
		{name: "keeps changing", content: "alpha beta", in: editIn("alpha", "A"), changeEachTime: true, wantStatus: http.StatusConflict},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			ctx := testContext(t)
			seedEditNote(t, pool, c.content)
			id := liveID(ctx, t, pool)
			var hookErr error
			h := &editHookDB{DB: pool}
			if c.changeEachTime {
				h.hook = func(pgx.Tx, int) {
					if _, err := pool.Exec(ctx, "UPDATE documents SET content = content || '!' WHERE namespace = 'ns'"); err != nil {
						hookErr = err
					}
				}
			}
			s, _ := newEditRaceService(h)

			_, err := s.Edit(ctx, c.in)
			if statusOf(err) != c.wantStatus {
				t.Fatalf("the edit returned %v, want a %d", err, c.wantStatus)
			}
			if hookErr != nil {
				t.Fatal(hookErr)
			}
			wantNoStamp(ctx, t, pool, h, id)
		})
	}
}

// The usage write fails after the edit's update, so the transaction rolls
// back: the content and last_accessed keep their values from before the
// edit, though the update had already set both.
func TestEditThatDoesNotCommitDoesNotStamp(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	seedEditNote(t, pool, "alpha beta")
	id := liveID(ctx, t, pool)
	h := &editHookDB{DB: pool, failUsage: true}
	s, events := newEditRaceService(h)

	_, err := s.Edit(ctx, editIn("alpha", "A"))
	if !errors.Is(err, errUsage) {
		t.Fatalf("the edit returned %v, want the usage error", err)
	}
	if got := h.count.Load(); got != 1 {
		t.Errorf("%d updates, want 1", got)
	}
	if got := liveContent(t, pool); got != "alpha beta" {
		t.Errorf("content %q, want %q", got, "alpha beta")
	}
	if got := events.list(); len(got) != 0 {
		t.Errorf("the edit broadcast %v, want nothing", got)
	}
	wantNoStamp(ctx, t, pool, h, id)
}

// The note is deleted and saved again at its slug between the edit's read
// and its update. The edit writes neither note (LLM-1085), so it stamps
// neither: not the note it read, and not the new note it then reads at the
// slug and refuses to write. With the same content, only the id tells the
// two notes apart.
func TestEditOfANoteSavedAgainStampsNeither(t *testing.T) {
	for _, content := range []string{"alpha beta again", "alpha beta"} {
		t.Run(content, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			ctx := testContext(t)
			seedEditNote(t, pool, "alpha beta")
			oldID := liveID(ctx, t, pool)
			other, _ := newEditRaceService(pool)
			var changeErr error
			h := &editHookDB{DB: pool, hook: func(_ pgx.Tx, n int) {
				if n != 1 {
					return
				}
				if _, err := other.Delete(ctx, "ns", "context/a", nil); err != nil {
					changeErr = err
					return
				}
				_, changeErr = other.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: content})
			}}
			s, _ := newEditRaceService(h)

			out, err := s.Edit(ctx, editIn("alpha", "ALPHA"))
			if err != nil {
				t.Fatal(err)
			}
			if changeErr != nil {
				t.Fatalf("the change: %v", changeErr)
			}
			if out.changedNote != nil || out.Replacements != 1 {
				t.Fatalf("the edit answered %+v, want 1 replacement and no note", out)
			}
			newID := liveID(ctx, t, pool)
			if newID == oldID {
				t.Fatalf("the note saved again has the old id %d", oldID)
			}
			if got := liveContent(t, pool); got != content {
				t.Errorf("content %q, want %q", got, content)
			}
			wantNoStamp(ctx, t, pool, h, oldID, newID)
		})
	}
}

// A successful edit stamps the row it writes, by id, in the write: the
// stamp equals the row's updated_at and is there when Edit returns. A
// soft-deleted copy at the same slug (a restore point) is not stamped,
// and no stamp runs in the background.
func TestEditStampsTheRowItWrote(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, title, content, deleted_at)
        VALUES ('ns', 'context/a', 'A', 'old alpha', NOW() - INTERVAL '1 day')`); err != nil {
		t.Fatal(err)
	}
	var copyID int
	if err := pool.QueryRow(ctx, "SELECT id FROM documents WHERE deleted_at IS NOT NULL").Scan(&copyID); err != nil {
		t.Fatal(err)
	}
	seedEditNote(t, pool, "alpha beta")
	id := liveID(ctx, t, pool)
	h := &editHookDB{DB: pool}
	s, _ := newEditRaceService(h)

	out, err := s.Edit(ctx, editIn("alpha", "A"))
	if err != nil {
		t.Fatal(err)
	}
	if out.changedNote == nil || out.ID != id {
		t.Fatalf("the edit answered %+v, want note %d", out, id)
	}
	if set, withWrite := stampOf(ctx, t, pool, id); !set || !withWrite {
		t.Errorf("edited note: last_accessed set %v, equal to updated_at %v; want both", set, withWrite)
	}
	wantNoStamp(ctx, t, pool, h, copyID)
}

// A read stamps the note after the edit's transaction began and before
// its update. The edit's NOW() is the earlier time (its transaction's
// start), so it keeps the read's stamp and does not move it back.
func TestEditDoesNotMoveTheStampBack(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	seedEditNote(t, pool, "alpha beta")
	id := liveID(ctx, t, pool)
	var readStamp time.Time
	var hookErr error
	h := &editHookDB{DB: pool, hook: func(_ pgx.Tx, n int) {
		if n != 1 {
			return
		}
		// clock_timestamp() is the time of this statement, after the
		// edit's BEGIN, as a read's stamp in its own transaction would be.
		hookErr = pool.QueryRow(ctx,
			"UPDATE documents SET last_accessed = clock_timestamp() WHERE id = $1 RETURNING last_accessed", id).Scan(&readStamp)
	}}
	s, _ := newEditRaceService(h)

	out, err := s.Edit(ctx, editIn("alpha", "A"))
	if err != nil {
		t.Fatal(err)
	}
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if out.changedNote == nil {
		t.Fatalf("the edit answered %+v, want the note", out)
	}
	var accessed, updated time.Time
	if err := pool.QueryRow(ctx, "SELECT last_accessed, updated_at FROM documents WHERE id = $1", id).Scan(&accessed, &updated); err != nil {
		t.Fatal(err)
	}
	if !accessed.Equal(readStamp) {
		t.Errorf("last_accessed %v, want the read's stamp %v (the edit's updated_at is %v)", accessed, readStamp, updated)
	}
	if !updated.Before(readStamp) {
		t.Errorf("the edit's updated_at %v is not before the read's stamp %v; the case is not tested", updated, readStamp)
	}
}

// Another write changes the note (and keeps the search text) between the
// edit's read and its first update. The first update matches no row, the
// edit reads again and its second update writes the note. The note is
// stamped once, by that second update, and no stamp runs in the
// background for either read.
func TestRetriedEditStampsOnce(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	seedEditNote(t, pool, "alpha beta")
	id := liveID(ctx, t, pool)
	var hookErr error
	h := &editHookDB{DB: pool, hook: func(_ pgx.Tx, n int) {
		if n != 1 {
			return
		}
		if _, err := pool.Exec(ctx, "UPDATE documents SET content = 'alpha beta gamma' WHERE namespace = 'ns'"); err != nil {
			hookErr = err
		}
	}}
	s, _ := newEditRaceService(h)

	out, err := s.Edit(ctx, editIn("alpha", "A"))
	if err != nil {
		t.Fatal(err)
	}
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if out.changedNote == nil || out.ID != id {
		t.Fatalf("the edit answered %+v, want note %d", out, id)
	}
	if got := h.count.Load(); got != 2 {
		t.Errorf("%d updates, want 2", got)
	}
	if got := liveContent(t, pool); got != "A beta gamma" {
		t.Errorf("content %q, want %q", got, "A beta gamma")
	}
	if set, withWrite := stampOf(ctx, t, pool, id); !set || !withWrite {
		t.Errorf("edited note: last_accessed set %v, equal to updated_at %v; want both", set, withWrite)
	}
	wantNoStamp(ctx, t, pool, h)
}

// Read, which every other caller uses, still stamps the note it read in
// the background.
func TestReadStillStamps(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	seedEditNote(t, pool, "alpha beta")
	id := liveID(ctx, t, pool)
	h := &editHookDB{DB: pool}
	s, _ := newEditRaceService(h)

	if _, err := s.Read(ctx, "ns", "context/a"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if set, _ := stampOf(ctx, t, pool, id); set {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the read's stamp")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := h.stamps.Load(); got != 1 {
		t.Errorf("%d background stamps, want 1", got)
	}
}
