package notes

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run a note Move against a raw ingest, and against another Move, at
// the same keys on a real Postgres (move_raw_db_test.go has the serial
// cases and the seed). Each test has its own scratch database, and only
// the workers it starts take locks there.

// workerTimeout bounds every worker a test starts, so a regression that
// leaves a session waiting ends the worker instead of hanging the run.
const workerTimeout = 20 * time.Second

// workers tracks the goroutines a test starts and the pauses they run
// through. newWorkers registers one cleanup, after ScratchDB, so it runs
// before the scratch database is dropped (cleanups run last in, first
// out). It lets every pause go first, then cancels every worker's context,
// then waits for each worker to exit: no worker is left with an open
// transaction, or waiting on a paused one, when a failed assertion ends
// the test early.
type workers struct {
	paused  []*pausingDB
	cancels []context.CancelFunc
	done    []<-chan struct{}
}

func newWorkers(t *testing.T) *workers {
	t.Helper()
	w := &workers{}
	t.Cleanup(func() {
		for _, p := range w.paused {
			p.Release()
		}
		for _, cancel := range w.cancels {
			cancel()
		}
		for _, d := range w.done {
			select {
			case <-d:
			case <-time.After(workerTimeout):
				t.Error("a worker did not exit")
			}
		}
	})
	return w
}

// pause wraps pool in a pausingDB that the cleanup releases.
func (w *workers) pause(pool *pgxpool.Pool, pauseOn string) *pausingDB {
	p := newPausingDB(pool, pauseOn)
	w.paused = append(w.paused, p)
	return p
}

// start runs fn in a goroutine on its own bounded context and returns the
// channel that closes when fn returns, and the context's cancel, so a test
// can end one worker on its own.
func (w *workers) start(fn func(ctx context.Context)) (<-chan struct{}, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), workerTimeout)
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(ctx)
	}()
	w.cancels = append(w.cancels, cancel)
	w.done = append(w.done, done)
	return done, cancel
}

// startMove runs s.Move as a worker; the error is in *err once done closes.
func (w *workers) startMove(s *Service, in MoveInput, err *error) (<-chan struct{}, context.CancelFunc) {
	return w.start(func(ctx context.Context) {
		_, *err = s.Move(ctx, in)
	})
}

// startIngest runs a raw ingest of "ingested" at ns/key as a worker.
func (w *workers) startIngest(m *memory.Service, key string, err *error) <-chan struct{} {
	done, _ := w.start(func(ctx context.Context) {
		_, *err = m.Ingest(ctx, "ns", key, "ingested")
	})
	return done
}

// waitForLockWait polls query (a count over the scratch database) until it
// is above 0, and fails the test if done closes first (the worker that
// should have waited went through) or after five seconds. Each poll has
// its own deadline, so a poll stuck on a connection cannot hang the test.
func waitForLockWait(t *testing.T, pool *pgxpool.Pool, done <-chan struct{}, what, query string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			t.Fatalf("%s went through; it must wait", what)
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		var waiting int
		err := pool.QueryRow(ctx, query).Scan(&waiting)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s neither finished nor waited", what)
}

// waitIngestKeyBlocked waits until a session waits for an ingest per-file
// lock (advisory, first key 919001, two-key form) that another session
// holds, with that holder among the blockers Postgres reports for it
// (pg_blocking_pids). In a test's scratch database only its two workers
// take these locks, so the pair is the waiter and the holder the test
// named.
func waitIngestKeyBlocked(t *testing.T, pool *pgxpool.Pool, done <-chan struct{}, what string) {
	t.Helper()
	waitForLockWait(t, pool, done, what, `
        SELECT count(*)
        FROM pg_locks w
        JOIN pg_locks h
          ON h.locktype = 'advisory' AND h.granted AND h.pid <> w.pid
         AND h.database = w.database AND h.classid = w.classid
         AND h.objid = w.objid AND h.objsubid = w.objsubid
        WHERE w.locktype = 'advisory' AND NOT w.granted
          AND w.classid = 919001 AND w.objsubid = 2
          AND w.database = (SELECT oid FROM pg_database WHERE datname = current_database())
          AND h.pid = ANY(pg_blocking_pids(w.pid))
    `)
}

// waitDocumentsUpdateBlocked waits until a session in the scratch database
// runs an UPDATE of documents and waits on another transaction's id, with a
// blocker: the wait of an insert into a unique index on a key another
// transaction has written and not yet committed.
func waitDocumentsUpdateBlocked(t *testing.T, pool *pgxpool.Pool, done <-chan struct{}, what string) {
	t.Helper()
	waitForLockWait(t, pool, done, what, `
        SELECT count(*) FROM pg_stat_activity
        WHERE datname = current_database()
          AND wait_event_type = 'Lock' AND wait_event = 'transactionid'
          AND query LIKE '%UPDATE documents%'
          AND cardinality(pg_blocking_pids(pid)) > 0
    `)
}

// A raw ingest at the move's target or source key runs while the move is
// paused at its chunk update, after its raw-file check. The ingest takes
// the folder-move lock shared, as the move does, so only the per-file
// ingest lock can make it wait. It must wait for the move to commit:
//
//   - at the target, an ingest in the pause would write its raw chunks at
//     "b/x" after the check found none, and the move would then add the
//     note's chunks to them;
//   - at the source, an ingest in the pause would replace the note's chunks
//     at "a/x" with its own, and the move would carry those to "b/x" as the
//     note's.
//
// After the move, the ingest acts at its key as it does with no move
// running. At "a/x" no note is left, so it writes a raw file there. At
// "b/x" the moved note is now live: a raw ingest at a live note's key
// either replaces the note's chunks or, under the LLM-1080 rule (a live
// note owns its key), is refused with a 409 and the note's chunks stay.
// Either is a serial order; a merge of the two is not.
func TestMoveHoldsARawIngestAtItsKeys(t *testing.T) {
	for _, c := range []struct {
		name, key string
		want      map[string][]string
		// refused is the end state when the ingest is refused with a 409;
		// nil means the ingest must succeed.
		refused map[string][]string
	}{
		{
			name: "target", key: "b/x",
			want:    map[string][]string{"b/x": {"ingested"}},
			refused: map[string][]string{"b/x": {"note"}},
		},
		{name: "source", key: "a/x", want: map[string][]string{"a/x": {"ingested"}, "b/x": {"note"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			if _, err := pool.Exec(context.Background(), moveRawSeed); err != nil {
				t.Fatal(err)
			}
			w := newWorkers(t)
			mover := newDeletedCopiesService(pool)
			paused := w.pause(pool, "UPDATE memory_chunks SET source_file = $1, namespace = $2")
			mover.DB = paused
			var moveErr, ingestErr error
			moveDone, _ := w.startMove(mover, MoveInput{Namespace: "ns", Slug: "a/x", NewSlug: "b/x"}, &moveErr)
			waitClosed(t, paused.reached, "the move reaching its chunk update")

			ingestDone := w.startIngest(newDeletedCopiesService(pool).Memory, c.key, &ingestErr)
			waitIngestKeyBlocked(t, pool, ingestDone, "the ingest at "+c.key)
			paused.Release()
			waitClosed(t, moveDone, "the move")
			waitClosed(t, ingestDone, "the ingest")
			if moveErr != nil {
				t.Fatalf("move: %v", moveErr)
			}
			want := c.want
			if ingestErr != nil {
				var apiErr *apierr.Error
				if c.refused == nil || !errors.As(ingestErr, &apiErr) || apiErr.Status != http.StatusConflict {
					t.Fatalf("ingest: %v", ingestErr)
				}
				want = c.refused
			}
			if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"b/x"}) {
				t.Errorf("live notes %v, want [b/x]", got)
			}
			if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
				t.Errorf("chunks %v, want %v", got, want)
			}
		})
	}
}

// The other order: a raw ingest at the target key holds its per-file lock
// and has not committed (it is paused before its INSERT, after its DELETE)
// when the move starts. The move must wait for that lock, which the
// ingest's session holds, and its raw-file check, a later statement, must
// then see the chunks the ingest committed: 409, the note stays at "a/x"
// with its chunks, and the raw file stays at "b/x".
func TestMoveSeesARawFileAnIngestCommitsWhileItWaits(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	if _, err := pool.Exec(context.Background(), moveRawSeed); err != nil {
		t.Fatal(err)
	}
	w := newWorkers(t)
	ingester := newDeletedCopiesService(pool).Memory
	paused := w.pause(pool, "INSERT INTO memory_chunks")
	ingester.DB = paused
	var ingestErr, moveErr error
	ingestDone := w.startIngest(ingester, "b/x", &ingestErr)
	waitClosed(t, paused.reached, "the ingest reaching its INSERT")

	moveDone, _ := w.startMove(newDeletedCopiesService(pool), MoveInput{Namespace: "ns", Slug: "a/x", NewSlug: "b/x"}, &moveErr)
	waitIngestKeyBlocked(t, pool, moveDone, "the move")
	paused.Release()
	waitClosed(t, ingestDone, "the ingest")
	waitClosed(t, moveDone, "the move")
	if ingestErr != nil {
		t.Fatalf("ingest: %v", ingestErr)
	}
	wantRefused(t, "move", moveErr, "Target slug holds a raw chunk file: ns/b/x")
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"a/x"}) {
		t.Errorf("live notes %v, want [a/x]", got)
	}
	want := map[string][]string{"a/x": {"note"}, "b/x": {"ingested"}}
	if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
		t.Errorf("chunks %v, want %v", got, want)
	}
}

// Two moves to one free target both pass the conflict check, which runs
// before their transactions. The first, of "c/y" (a note with no chunks),
// is paused at its chunk update with its note already at "b/x"; the second
// then waits in its documents UPDATE on the unique index, before any
// ingest lock. The first then ends:
//
//   - it commits: the second gets the conflict's 409 (not the unique
//     violation), and its note stays at "a/x" with its chunks;
//   - it rolls back (its context is cancelled in the pause, so its chunk
//     update fails): the second goes on and moves "a/x" to "b/x" with its
//     chunks, and "c/y" stays where it was.
func TestMoveRacingAnotherMoveToOneTarget(t *testing.T) {
	for _, c := range []struct {
		name          string
		rollBack      bool
		wantLive      []string
		wantChunks    map[string][]string
		wantSecondErr string
	}{
		{
			name: "first commits", wantLive: []string{"a/x", "b/x"},
			wantChunks:    map[string][]string{"a/x": {"note"}},
			wantSecondErr: "Target slug already exists: ns/b/x",
		},
		{
			name: "first rolls back", rollBack: true, wantLive: []string{"b/x", "c/y"},
			wantChunks: map[string][]string{"b/x": {"note"}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			if _, err := pool.Exec(context.Background(), moveRawSeed+
				`INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'c/y', 'first');`); err != nil {
				t.Fatal(err)
			}
			w := newWorkers(t)
			first := newDeletedCopiesService(pool)
			paused := w.pause(pool, "UPDATE memory_chunks SET source_file = $1, namespace = $2")
			first.DB = paused
			var firstErr, secondErr error
			firstDone, cancelFirst := w.startMove(first, MoveInput{Namespace: "ns", Slug: "c/y", NewSlug: "b/x"}, &firstErr)
			waitClosed(t, paused.reached, "the first move reaching its chunk update")

			secondDone, _ := w.startMove(newDeletedCopiesService(pool), MoveInput{Namespace: "ns", Slug: "a/x", NewSlug: "b/x"}, &secondErr)
			waitDocumentsUpdateBlocked(t, pool, secondDone, "the second move")
			if c.rollBack {
				cancelFirst()
			}
			paused.Release()
			waitClosed(t, firstDone, "the first move")
			waitClosed(t, secondDone, "the second move")
			if c.rollBack {
				if !errors.Is(firstErr, context.Canceled) {
					t.Fatalf("first move: %v, want context.Canceled", firstErr)
				}
			} else if firstErr != nil {
				t.Fatalf("first move: %v", firstErr)
			}
			if c.wantSecondErr != "" {
				wantRefused(t, "second move", secondErr, c.wantSecondErr)
			} else if secondErr != nil {
				t.Fatalf("second move: %v", secondErr)
			}
			if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, c.wantLive) {
				t.Errorf("live notes %v, want %v", got, c.wantLive)
			}
			if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, c.wantChunks) {
				t.Errorf("chunks %v, want %v", got, c.wantChunks)
			}
		})
	}
}
