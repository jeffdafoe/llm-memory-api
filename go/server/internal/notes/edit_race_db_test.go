package notes

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run Edit against a real Postgres while another write changes the
// note between the edit's read and its update: the defect is which row
// the update matches, which a mock cannot show. testutil.ScratchDB says
// when they run. The notes are under context/, which the ingest does not
// index, so the background re-index touches nothing (memory.Service{} has
// no database).

// editHookDB calls hook before each UPDATE of documents run inside a
// transaction it began, with that transaction and the update's number in
// this DB (from 1). The hook runs before the update takes any row lock, so
// a write it makes on the pool lands between the edit's read and its
// update. A nil hook does nothing. stamps counts the last_accessed stamps
// run outside a transaction (the background stamp of Read). With
// failUsage, the usage write inside a transaction fails (errUsage), after
// the update.
type editHookDB struct {
	db.DB
	hook      func(tx pgx.Tx, n int)
	count     atomic.Int32
	stamps    atomic.Int32
	failUsage bool
}

var errUsage = errors.New("usage write failed (test)")

func (h *editHookDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "last_accessed") {
		h.stamps.Add(1)
	}
	return h.DB.Exec(ctx, sql, args...)
}

func (h *editHookDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := h.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return editHookTx{Tx: tx, h: h}, nil
}

type editHookTx struct {
	pgx.Tx
	h *editHookDB
}

func (t editHookTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "UPDATE documents") {
		n := int(t.h.count.Add(1))
		if t.h.hook != nil {
			t.h.hook(t.Tx, n)
		}
	}
	return t.Tx.Query(ctx, sql, args...)
}

func (t editHookTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if t.h.failUsage && strings.Contains(sql, "namespace_usage") {
		return pgconn.CommandTag{}, errUsage
	}
	return t.Tx.Exec(ctx, sql, args...)
}

// broadcastLog records the operations of the note events a service sends.
type broadcastLog struct {
	mu  sync.Mutex
	ops []string
}

func (b *broadcastLog) Broadcast(_ string, data any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if e, ok := data.(noteEvent); ok {
		b.ops = append(b.ops, e.Operation)
	}
}

func (b *broadcastLog) list() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.ops...)
}

// newEditRaceService is a notes service on db that records its broadcasts.
func newEditRaceService(d db.DB) (*Service, *broadcastLog) {
	events := &broadcastLog{}
	return &Service{DB: d, Config: usageTxConfig(), Memory: &memory.Service{}, Events: events}, events
}

func seedEditNote(t *testing.T, pool *pgxpool.Pool, content string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
        INSERT INTO documents (namespace, slug, title, content) VALUES ('ns', 'context/a', 'A', $1);
        `, content); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(),
		"INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 1, $1)", len(content)); err != nil {
		t.Fatal(err)
	}
}

// liveContent is the content of the live note at ns/context/a.
func liveContent(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var content string
	if err := pool.QueryRow(context.Background(),
		"SELECT content FROM documents WHERE namespace = 'ns' AND slug = 'context/a' AND deleted_at IS NULL").Scan(&content); err != nil {
		t.Fatal(err)
	}
	return content
}

func editIn(oldString, newString string) EditInput {
	return EditInput{Namespace: "ns", Slug: "context/a", OldString: oldString, NewString: &newString}
}

func statusOf(err error) int {
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		return apiErr.Status
	}
	return 0
}

// Two edits of one note, with different search texts. The second runs
// whole between the first one's read and its update. The first update
// then finds the note changed, reads it again and applies its replacement
// to the second one's content: both land. Each edit changes the length by
// a different amount, so the bytes show that each delta is counted once,
// and that the retry's delta is from the content it replaced.
func TestConcurrentEditsBothLand(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	seedEditNote(t, pool, "alpha beta")
	second, _ := newEditRaceService(pool)
	var secondErr error
	first, events := newEditRaceService(&editHookDB{DB: pool, hook: func(_ pgx.Tx, n int) {
		if n == 1 {
			_, secondErr = second.Edit(ctx, editIn("beta", "BETA-2"))
		}
	}})

	out, err := first.Edit(ctx, editIn("alpha", "A"))
	if err != nil {
		t.Fatal(err)
	}
	if secondErr != nil {
		t.Fatalf("the second edit: %v", secondErr)
	}
	if out.changedNote == nil || out.Replacements != 1 {
		t.Errorf("the first edit answered %+v, want the note and 1 replacement", out)
	}
	if got := liveContent(t, pool); got != "A BETA-2" {
		t.Errorf("content %q, want %q", got, "A BETA-2")
	}
	if got := events.list(); len(got) != 1 || got[0] != "edited" {
		t.Errorf("the first edit broadcast %v, want [edited]", got)
	}
	wantUsage(t, pool, "after both edits", map[string][2]int64{"ns": {1, 8}})
}

// Another write holds the note's row, with new content not yet committed,
// when the edit's update runs. The update waits for it. When the write
// commits, the update finds the guard false on the row the write left,
// and the edit starts again on the new content. When the write rolls
// back, the update writes the row it read, the first time.
func TestEditWaitsForAWriteThatHoldsItsRow(t *testing.T) {
	for _, c := range []struct {
		name        string
		commit      bool
		wantContent string
		wantUpdates int32
		wantUsage   [2]int64
	}{
		{name: "commit", commit: true, wantContent: "A beta gamma", wantUpdates: 2, wantUsage: [2]int64{1, 12}},
		{name: "rollback", commit: false, wantContent: "A beta", wantUpdates: 1, wantUsage: [2]int64{1, 6}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			ctx := testContext(t)
			seedEditNote(t, pool, "alpha beta")
			// The other write changes the content (and, on commit, the bytes
			// it adds) inside a transaction that stays open until the edit's
			// update waits on it. The hook starts it before the edit's first
			// update; a worker ends it once that update is blocked by it.
			// Every path rolls the write back or commits it, so the edit
			// always gets past its update, and the test joins the worker
			// before the scratch database goes.
			var setupErr, finishErr error
			var workerDone chan struct{}
			hookDB := &editHookDB{DB: pool}
			hookDB.hook = func(editTx pgx.Tx, n int) {
				if n != 1 {
					return
				}
				editPID, err := backendPID(editTx)
				if err != nil {
					setupErr = err
					return
				}
				holder, err := pool.Begin(ctx)
				if err != nil {
					setupErr = err
					return
				}
				holderPID, err := backendPID(holder)
				if err == nil {
					_, err = holder.Exec(ctx, "UPDATE documents SET content = 'alpha beta gamma' WHERE namespace = 'ns'")
				}
				if err != nil {
					setupErr = err
					rollbackBounded(holder)
					return
				}
				workerDone = make(chan struct{})
				go func() {
					defer close(workerDone)
					if err := waitBlockedOn(pool, editPID, holderPID); err != nil {
						finishErr = err
						rollbackBounded(holder)
						return
					}
					if !c.commit {
						finishErr = holder.Rollback(ctx)
						return
					}
					if _, err := holder.Exec(ctx, "UPDATE namespace_usage SET total_bytes = total_bytes + 6 WHERE namespace = 'ns'"); err != nil {
						finishErr = err
						rollbackBounded(holder)
						return
					}
					finishErr = holder.Commit(ctx)
				}()
			}
			s, _ := newEditRaceService(hookDB)

			out, err := s.Edit(ctx, editIn("alpha", "A"))
			if workerDone != nil {
				<-workerDone
			}
			if setupErr != nil {
				t.Fatalf("starting the other write: %v", setupErr)
			}
			if finishErr != nil {
				t.Fatalf("the other write: %v", finishErr)
			}
			if err != nil {
				t.Fatal(err)
			}
			if out.changedNote == nil {
				t.Errorf("the edit answered %+v, want the note", out)
			}
			if got := hookDB.count.Load(); got != c.wantUpdates {
				t.Errorf("%d updates, want %d", got, c.wantUpdates)
			}
			if got := liveContent(t, pool); got != c.wantContent {
				t.Errorf("content %q, want %q", got, c.wantContent)
			}
			wantUsage(t, pool, "at the end", map[string][2]int64{"ns": c.wantUsage})
		})
	}
}

// rollbackBounded rolls tx back with its own time bound, so a cleanup
// cannot hang on a stuck connection.
func rollbackBounded(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx.Rollback(ctx)
}

// waitBlockedOn returns once backend waiter is blocked by backend holder
// (pg_blocking_pids), or an error after 5 s. Each poll has its own bound.
func waitBlockedOn(pool *pgxpool.Pool, waiter, holder int) error {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		var blocked bool
		err := pool.QueryRow(ctx, "SELECT $2::integer = ANY(pg_blocking_pids($1::integer))", waiter, holder).Scan(&blocked)
		cancel()
		if err != nil {
			return err
		}
		if blocked {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("the edit's update was not blocked by the other write")
}

// Two edits of one note started at the same time, many rounds. Each can
// lose the race to the other only once, so both always land.
func TestParallelEditsBothLand(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	seedEditNote(t, pool, "")
	s, _ := newEditRaceService(pool)
	for round := 0; round < 20; round++ {
		if _, err := pool.Exec(ctx, "UPDATE documents SET content = 'alpha beta' WHERE namespace = 'ns'"); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		for _, in := range []EditInput{editIn("alpha", "ALPHA"), editIn("beta", "BETA")} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := s.Edit(ctx, in)
				errs <- err
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
		if got := liveContent(t, pool); got != "ALPHA BETA" {
			t.Fatalf("round %d: content %q, want %q", round, got, "ALPHA BETA")
		}
	}
}

// The second edit removes the first one's search text between the first
// one's read and its update. The first edit then answers as an edit whose
// search text is not in the note, and writes nothing: the second one's
// content stays.
func TestEditWhoseTextWasRemovedAnswersNotFound(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	seedEditNote(t, pool, "alpha beta")
	second, _ := newEditRaceService(pool)
	var secondErr error
	first, events := newEditRaceService(&editHookDB{DB: pool, hook: func(_ pgx.Tx, n int) {
		if n == 1 {
			_, secondErr = second.Edit(ctx, editIn("beta", "gamma"))
		}
	}})

	_, err := first.Edit(ctx, editIn("beta", "BETA"))
	if statusOf(err) != http.StatusBadRequest || err.Error() != "old_string not found in document" {
		t.Fatalf("the first edit returned %v, want the 400 old_string not found", err)
	}
	if secondErr != nil {
		t.Fatalf("the second edit: %v", secondErr)
	}
	if got := liveContent(t, pool); got != "alpha gamma" {
		t.Errorf("content %q, want %q", got, "alpha gamma")
	}
	if got := events.list(); len(got) != 0 {
		t.Errorf("the first edit broadcast %v, want nothing", got)
	}
	wantUsage(t, pool, "after both edits", map[string][2]int64{"ns": {1, 11}})
}

// The note goes away from its slug between the edit's read and its
// update. The edit does not write into any note, the one at the slug now
// or the one it read, and answers as an edit whose note went away: its
// replacements and no note, with nothing broadcast.
func TestEditDoesNotWriteWhenItsNoteIsGone(t *testing.T) {
	for _, c := range []struct {
		name string
		// change makes the note go away, through s.
		change func(ctx context.Context, s *Service) error
		// wantLive is the live content at the slug afterwards, "" for
		// none.
		wantLive  string
		wantUsage [2]int64
	}{
		{
			name: "deleted",
			change: func(ctx context.Context, s *Service) error {
				_, err := s.Delete(ctx, "ns", "context/a", nil)
				return err
			},
			wantUsage: [2]int64{0, 0},
		},
		{
			name: "deleted and saved again",
			change: func(ctx context.Context, s *Service) error {
				if _, err := s.Delete(ctx, "ns", "context/a", nil); err != nil {
					return err
				}
				_, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "alpha beta again"})
				return err
			},
			wantLive:  "alpha beta again",
			wantUsage: [2]int64{1, 16},
		},
		{
			// The new note holds the very content the edit read, so only
			// the id in the guard tells the two notes apart.
			name: "deleted and saved again with the same content",
			change: func(ctx context.Context, s *Service) error {
				if _, err := s.Delete(ctx, "ns", "context/a", nil); err != nil {
					return err
				}
				_, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "alpha beta"})
				return err
			},
			wantLive:  "alpha beta",
			wantUsage: [2]int64{1, 10},
		},
		{
			name: "moved",
			change: func(ctx context.Context, s *Service) error {
				_, err := s.Move(ctx, MoveInput{Namespace: "ns", Slug: "context/a", NewSlug: "context/b"})
				return err
			},
			wantUsage: [2]int64{1, 10},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			ctx := testContext(t)
			seedEditNote(t, pool, "alpha beta")
			other, _ := newEditRaceService(pool)
			var changeErr error
			s, events := newEditRaceService(&editHookDB{DB: pool, hook: func(_ pgx.Tx, n int) {
				if n == 1 {
					changeErr = c.change(ctx, other)
				}
			}})

			out, err := s.Edit(ctx, editIn("alpha", "ALPHA"))
			if err != nil {
				t.Fatal(err)
			}
			if changeErr != nil {
				t.Fatalf("the change: %v", changeErr)
			}
			if out.changedNote != nil || out.Replacements != 1 {
				t.Errorf("the edit answered %+v, want 1 replacement and no note", out)
			}
			var contents []string
			rows, err := pool.Query(ctx, "SELECT content FROM documents ORDER BY id")
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var content string
				if err := rows.Scan(&content); err != nil {
					t.Fatal(err)
				}
				contents = append(contents, content)
			}
			rows.Close()
			for _, content := range contents {
				if strings.Contains(content, "ALPHA") {
					t.Errorf("the edit wrote %q into a note; rows %q", content, contents)
				}
			}
			live := ""
			for _, slug := range liveSlugs(t, pool, "ns") {
				if slug == "context/a" {
					live = liveContent(t, pool)
				}
			}
			if live != c.wantLive {
				t.Errorf("live content at the slug %q, want %q", live, c.wantLive)
			}
			if got := events.list(); len(got) != 0 {
				t.Errorf("the edit broadcast %v, want nothing", got)
			}
			wantUsage(t, pool, "at the end", map[string][2]int64{"ns": c.wantUsage})
		})
	}
}

// Another write changes the note before each of the edit's updates, and
// keeps the search text in it. After maxEditAttempts updates that match
// no row the edit answers 409 and has written nothing.
func TestEditGivesConflictWhenTheNoteKeepsChanging(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	seedEditNote(t, pool, "alpha beta")
	var hookErr error
	s, events := newEditRaceService(&editHookDB{DB: pool, hook: func(pgx.Tx, int) {
		if _, err := pool.Exec(ctx, "UPDATE documents SET content = content || '!' WHERE namespace = 'ns'"); err != nil {
			hookErr = err
		}
	}})

	_, err := s.Edit(ctx, editIn("alpha", "ALPHA"))
	if statusOf(err) != http.StatusConflict {
		t.Fatalf("the edit returned %v, want a 409", err)
	}
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if got := s.DB.(*editHookDB).count.Load(); got != maxEditAttempts {
		t.Errorf("%d updates, want %d", got, maxEditAttempts)
	}
	if got := liveContent(t, pool); got != "alpha beta!!!" {
		t.Errorf("content %q, want %q", got, "alpha beta!!!")
	}
	if got := events.list(); len(got) != 0 {
		t.Errorf("the edit broadcast %v, want nothing", got)
	}
	wantUsage(t, pool, "at the end", map[string][2]int64{"ns": {1, 10}})
}
