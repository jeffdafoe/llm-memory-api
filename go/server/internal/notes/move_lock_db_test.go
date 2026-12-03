package notes

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run move_folder against a note save or a raw ingest on a real
// Postgres, with notesSchema (deleted_copies_db_test.go). The move
// pauses at its chunk update, after all its checks, and the write starts in
// that pause. The write must wait for the move (it takes the folder-move
// lock, shared), so it lands after the move as if it had started after it.
// Before, it landed in the pause, and the move then moved raw chunks onto
// its key or kept the raw chunks it should have moved.

// pauseMoveAt starts MovePrefix on a service whose DB pauses at the
// statement containing pauseOn, and returns once the move is paused there.
// The caller must call paused.Release (deferred by this helper too) and
// then wait on done.
func pauseMoveAt(t *testing.T, pool *pgxpool.Pool, in MovePrefixInput, pauseOn string) (paused *pausingDB, done <-chan struct{}, moveErr *error) {
	t.Helper()
	mover := newDeletedCopiesService(pool)
	paused = newPausingDB(pool, pauseOn)
	mover.DB = paused
	// Released at cleanup too: a failed assertion must not leave the move
	// paused with its transaction open while the scratch database is
	// dropped. Cleanups run last in, first out, so this runs before the
	// drop that ScratchDB registered earlier.
	t.Cleanup(paused.Release)
	ch := make(chan struct{})
	var err error
	go func() {
		defer close(ch)
		_, err = mover.MovePrefix(context.Background(), in)
	}()
	waitClosed(t, paused.reached, "the move reaching "+pauseOn)
	return paused, ch, &err
}

// waitChunkTexts waits up to five seconds for the chunks of namespace ns to
// equal want (a save indexes its note in the background), and fails with
// the last state seen.
func waitChunkTexts(t *testing.T, pool *pgxpool.Pool, want map[string][]string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := chunkTextsByFile(t, pool, "ns")
		if reflect.DeepEqual(got, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("chunks %v, want %v", got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestMovePrefixHoldsASaveOrIngestUntilItCommits(t *testing.T) {
	const destSeed = `INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'raw');`
	const awaySeed = `INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'shallow'), ('ns', 'a/a/x', 'deep');`
	save := func(s *Service, slug string) error {
		_, err := s.Save(context.Background(), SaveInput{Namespace: "ns", Slug: slug, Title: "N", Content: "note"})
		return err
	}
	ingest := func(s *Service, file string) error {
		_, err := s.Memory.Ingest(context.Background(), "ns", file, "ingested")
		return err
	}
	for _, c := range []struct {
		name string
		seed string
		in   MovePrefixInput
		// key is where the write lands; write is the save or the ingest.
		key       string
		write     func(s *Service, key string) error
		wantNotes []string
		want      map[string][]string
	}{
		// The raw file "a/x" moves to "b/x", where the note is saved. The
		// save waits; the move takes "a/x" to "b/x"; then the note is
		// saved there and its index replaces the chunks at its key, as a
		// save at a raw file does with no move running. Before, the note
		// was saved in the pause and the move put the raw chunk with it:
		// "b/x" held "note" and "raw".
		{
			name: "save at a raw file's destination", seed: destSeed,
			in:  MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/"},
			key: "b/x", write: save, wantNotes: []string{"b/x"},
			want: map[string][]string{"b/x": {"note"}},
		},
		// The raw file "a/x" moves to "x" and the raw file "a/a/x" to
		// "a/x", where the note is saved. Before, the note was saved in
		// the pause: its index removed "shallow", which never reached "x",
		// and the move put "deep" with the note.
		{
			name: "save at a raw file that moves away", seed: awaySeed,
			in:  MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: ""},
			key: "a/x", write: save, wantNotes: []string{"a/x"},
			want: map[string][]string{"x": {"shallow"}, "a/x": {"note"}},
		},
		// The same two shapes for a raw ingest. Before, the ingest wrote
		// "b/x" in the pause and the move added the raw chunk to it.
		{
			name: "ingest at a raw file's destination", seed: destSeed,
			in:  MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/"},
			key: "b/x", write: ingest, wantNotes: []string{},
			want: map[string][]string{"b/x": {"ingested"}},
		},
		// Before, the ingest replaced "shallow" at "a/x" in the pause, the
		// move then took the ingested chunk to "x", and "deep" to "a/x".
		{
			name: "ingest at a raw file that moves away", seed: awaySeed,
			in:  MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: ""},
			key: "a/x", write: ingest, wantNotes: []string{},
			want: map[string][]string{"x": {"shallow"}, "a/x": {"ingested"}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			if _, err := pool.Exec(context.Background(), c.seed); err != nil {
				t.Fatal(err)
			}
			paused, moveDone, moveErr := pauseMoveAt(t, pool, c.in, "SET source_file = x.dest")

			writer := newDeletedCopiesService(pool)
			writeDone := make(chan struct{})
			var writeErr error
			go func() {
				defer close(writeDone)
				writeErr = c.write(writer, c.key)
			}()
			waitDoneOrBlocked(t, pool, writeDone)
			wroteDuringMove := false
			select {
			case <-writeDone:
				wroteDuringMove = true
			default:
			}
			paused.Release()
			waitClosed(t, moveDone, "move_folder")
			waitClosed(t, writeDone, "the write")
			if *moveErr != nil {
				t.Fatalf("move: %v", *moveErr)
			}
			if writeErr != nil {
				t.Fatalf("write: %v", writeErr)
			}
			waitChunkTexts(t, pool, c.want)
			if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, c.wantNotes) {
				t.Errorf("live notes %v, want %v", got, c.wantNotes)
			}
			if wroteDuringMove {
				t.Error("the write finished while the move was paused; it must wait for the move")
			}
		})
	}
}

// A restore and a note move also make a note live at a slug, so they wait
// for a running folder move too. The move here is paused after its checks;
// each write must not finish until the move is released. The folder move
// takes the raw file "a/x" to "b/x"; the note move, which then runs, finds
// it there and is refused (checkMoveOntoRawFile), so it does not take the
// raw chunks as the note's.
func TestMovePrefixHoldsARestoreAndANoteMove(t *testing.T) {
	for _, c := range []struct {
		name, seed string
		write      func(s *Service) error
		// refused is the 409 message the write must end with; "" means
		// it must succeed.
		refused string
	}{
		{
			name: "restore",
			seed: `INSERT INTO documents (namespace, slug, content, deleted_at) VALUES ('ns', 'b/x', 'old', now());`,
			write: func(s *Service) error {
				_, err := s.Restore(context.Background(), "ns", "b/x")
				return err
			},
		},
		{
			name: "note move into the namespace",
			seed: `INSERT INTO documents (namespace, slug, content) VALUES ('other', 'c/y', 'note');`,
			write: func(s *Service) error {
				_, err := s.Move(context.Background(), MoveInput{Namespace: "other", Slug: "c/y", NewSlug: "b/x", NewNamespace: "ns"})
				return err
			},
			refused: "Target slug holds a raw chunk file: ns/b/x",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			if _, err := pool.Exec(context.Background(),
				`INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'raw');`+c.seed); err != nil {
				t.Fatal(err)
			}
			paused, moveDone, moveErr := pauseMoveAt(t, pool,
				MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/"}, "SET source_file = x.dest")

			writer := newDeletedCopiesService(pool)
			writeDone := make(chan struct{})
			var writeErr error
			go func() {
				defer close(writeDone)
				writeErr = c.write(writer)
			}()
			testutil.WaitBlocked(t, pool, writeDone, "the "+c.name)
			paused.Release()
			waitClosed(t, moveDone, "move_folder")
			waitClosed(t, writeDone, "the "+c.name)
			if *moveErr != nil {
				t.Fatalf("move: %v", *moveErr)
			}
			if c.refused != "" {
				wantRefused(t, c.name, writeErr, c.refused)
				return
			}
			if writeErr != nil {
				t.Fatalf("%s: %v", c.name, writeErr)
			}
		})
	}
}

// An ingest takes the folder-move lock before any other lock. Here the
// ingest of the note "a/n" pauses just before it asks for that lock, after
// its transaction has begun. A move of "a/" must then run to its end:
// the ingest holds nothing it needs. Had the ingest locked the note's row
// first, the move would wait for that row, and once released the ingest
// would wait for the move: a deadlock. (The move never takes the ingest's
// per-file lock; this test checks the folder lock against the row lock.)
// Released after the move, the ingest writes the note's chunks where the
// note now is.
func TestMovePrefixRunsWhileAnIngestWaitsForTheFolderLock(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	// Bounded, so a regression that leaves a session waiting ends the
	// test's workers instead of hanging the run.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var id int
	if err := pool.QueryRow(ctx, `INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/n', 'new text') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/n', 'old text')`); err != nil {
		t.Fatal(err)
	}

	paused := newPausingDB(pool, "pg_advisory_xact_lock_shared")
	t.Cleanup(paused.Release)
	ingester := &memory.Service{DB: paused, Embedder: zeroEmbedder{}}
	ingestDone := make(chan struct{})
	var ingestErr error
	go func() {
		defer close(ingestDone)
		_, ingestErr = ingester.IngestDocument(ctx, id, "ns", "a/n", "new text")
	}()
	waitClosed(t, paused.reached, "the ingest reaching the folder-move lock")

	mover := newDeletedCopiesService(pool)
	moveDone := make(chan struct{})
	var moveErr error
	go func() {
		defer close(moveDone)
		_, moveErr = mover.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/"})
	}()
	waitClosed(t, moveDone, "the move finishing while the ingest waits for the folder-move lock")
	if moveErr != nil {
		t.Fatalf("move: %v", moveErr)
	}
	paused.Release()
	waitClosed(t, ingestDone, "the ingest")
	if ingestErr != nil {
		t.Fatalf("ingest: %v", ingestErr)
	}
	want := map[string][]string{"b/n": {"new text"}}
	if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
		t.Errorf("chunks %v, want %v", got, want)
	}
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"b/n"}) {
		t.Errorf("live notes %v, want [b/n]", got)
	}
}

// An upsert looks up the live note at its slug before it takes the
// folder-move lock. The save pauses just before the lock; in the pause the
// note it found moves to another namespace (and in one case is deleted
// there). The save must not write that note, which is no longer at its
// slug and whose namespace it has not locked; it starts again and saves a
// new note at its slug. Before, it updated the note by id wherever it was,
// and revived it when it had been deleted.
func TestSaveUpsertDoesNotWriteANoteMovedAwayFromItsSlug(t *testing.T) {
	for _, c := range []struct {
		name          string
		deleteInOther bool
		wantOther     []string
	}{
		{name: "moved", wantOther: []string{"a/x"}},
		{name: "moved and deleted", deleteInOther: true, wantOther: []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if _, err := pool.Exec(ctx, `INSERT INTO documents (namespace, slug, title, content) VALUES ('ns', 'a/x', 'Old', 'old')`); err != nil {
				t.Fatal(err)
			}
			saver := newDeletedCopiesService(pool)
			paused := newPausingDB(pool, "pg_advisory_xact_lock_shared")
			saver.DB = paused
			t.Cleanup(paused.Release)
			saveDone := make(chan struct{})
			var saveErr error
			go func() {
				defer close(saveDone)
				_, saveErr = saver.Save(ctx, SaveInput{Namespace: "ns", Slug: "a/x", Title: "New", Content: "new", Upsert: true})
			}()
			waitClosed(t, paused.reached, "the save reaching the folder-move lock")

			other := newDeletedCopiesService(pool)
			if _, err := other.Move(ctx, MoveInput{Namespace: "ns", Slug: "a/x", NewSlug: "a/x", NewNamespace: "other"}); err != nil {
				t.Fatal(err)
			}
			if c.deleteInOther {
				if _, err := other.Delete(ctx, "other", "a/x", nil); err != nil {
					t.Fatal(err)
				}
			}
			paused.Release()
			waitClosed(t, saveDone, "the save")
			if saveErr != nil {
				t.Fatalf("save: %v", saveErr)
			}
			if got := liveSlugs(t, pool, "other"); !reflect.DeepEqual(got, c.wantOther) {
				t.Errorf("live notes in other %v, want %v", got, c.wantOther)
			}
			var oldContent string
			if err := pool.QueryRow(ctx, `SELECT content FROM documents WHERE namespace = 'other'`).Scan(&oldContent); err != nil {
				t.Fatal(err)
			}
			if oldContent != "old" {
				t.Errorf("the moved note holds %q, want \"old\"", oldContent)
			}
			var newContent string
			if err := pool.QueryRow(ctx, `SELECT content FROM documents WHERE namespace = 'ns' AND slug = 'a/x' AND deleted_at IS NULL`).Scan(&newContent); err != nil {
				t.Fatalf("no live note at ns/a/x: %v", err)
			}
			if newContent != "new" {
				t.Errorf("ns/a/x holds %q, want \"new\"", newContent)
			}
		})
	}
}

// Two saves create the same note at the same time: both look up the slug and
// find no note, and one inserts first. The other save here is paused between
// its lookup and its insert. As an upsert it must start again and overwrite
// the note; before, it answered the 409 that tells the caller to pass upsert.
// A save without upsert still gets that 409 and changes nothing.
func TestSaveWhenAnotherSaveCreatesTheNoteFirst(t *testing.T) {
	for _, c := range []struct {
		name        string
		upsert      bool
		wantContent string
	}{
		{name: "upsert", upsert: true, wantContent: "second, longer"},
		{name: "no upsert", wantContent: "first"},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			saver := newDeletedCopiesService(pool)
			paused := newPausingDB(pool, "pg_advisory_xact_lock_shared")
			saver.DB = paused
			t.Cleanup(paused.Release)
			saveDone := make(chan struct{})
			var saved SavedNote
			var saveErr error
			go func() {
				defer close(saveDone)
				saved, saveErr = saver.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/x", Title: "N", Content: "second, longer", Upsert: c.upsert})
			}()
			waitClosed(t, paused.reached, "the save reaching the folder-move lock")

			first, err := newDeletedCopiesService(pool).Save(ctx, SaveInput{Namespace: "ns", Slug: "context/x", Title: "N", Content: "first", Upsert: true})
			if err != nil {
				t.Fatal(err)
			}
			paused.Release()
			waitClosed(t, saveDone, "the save")

			if c.upsert {
				if saveErr != nil {
					t.Fatalf("upsert: %v", saveErr)
				}
				if saved.ID != first.ID {
					t.Errorf("the upsert wrote note %d, want %d", saved.ID, first.ID)
				}
			} else {
				var dup *DuplicateSlugError
				if !errors.As(saveErr, &dup) {
					t.Fatalf("err %v, want DuplicateSlugError", saveErr)
				}
			}
			wantContent(t, pool, "context/x", c.wantContent)
			// One note, counted once, with the bytes it now holds: the insert
			// that failed must not leave its own count behind.
			wantUsage(t, pool, "after both saves", map[string][2]int64{"ns": {1, int64(len(c.wantContent))}})
		})
	}
}

// An ingest locks the namespace it read before the embedding. When the note
// moves to another namespace before the write, the ingest finds that under
// the row lock, starts again, and indexes the note where it now is. The
// ingest pauses before its first lock, and the note moves in that pause.
func TestIngestDocumentFollowsANoteMovedToAnotherNamespace(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := context.Background()
	var id int
	if err := pool.QueryRow(ctx, `INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/n', 'new text') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/n', 'old text')`); err != nil {
		t.Fatal(err)
	}

	paused := newPausingDB(pool, "pg_advisory_xact_lock_shared")
	t.Cleanup(paused.Release)
	ingester := &memory.Service{DB: paused, Embedder: zeroEmbedder{}}
	ingestDone := make(chan struct{})
	var ingestErr error
	var res memory.IngestResult
	go func() {
		defer close(ingestDone)
		res, ingestErr = ingester.IngestDocument(ctx, id, "ns", "a/n", "new text")
	}()
	waitClosed(t, paused.reached, "the ingest reaching the folder-move lock")
	if _, err := newDeletedCopiesService(pool).Move(ctx, MoveInput{Namespace: "ns", Slug: "a/n", NewSlug: "a/n", NewNamespace: "other"}); err != nil {
		t.Fatal(err)
	}
	paused.Release()
	waitClosed(t, ingestDone, "the ingest")
	if ingestErr != nil {
		t.Fatalf("ingest: %v", ingestErr)
	}
	if res.Namespace != "other" || res.ChunksCreated != 1 {
		t.Errorf("ingest result %+v, want 1 chunk in other", res)
	}
	if got := chunkTextsByFile(t, pool, "ns"); len(got) != 0 {
		t.Errorf("chunks left in ns: %v", got)
	}
	want := map[string][]string{"a/n": {"new text"}}
	if got := chunkTextsByFile(t, pool, "other"); !reflect.DeepEqual(got, want) {
		t.Errorf("chunks in other %v, want %v", got, want)
	}
}
