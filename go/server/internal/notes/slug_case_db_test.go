package notes

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// Slugs match without case and keep the case they were created with: one
// live note per (namespace, LOWER(slug)). These run on a real Postgres,
// because the rule is the unique index and the SQL that must agree with it.

func liveSlugs(t *testing.T, pool *pgxpool.Pool, namespace string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		"SELECT slug FROM documents WHERE namespace = $1 AND deleted_at IS NULL", namespace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	slugs := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		slugs = append(slugs, s)
	}
	// Byte order in Go: ORDER BY would follow the database collation.
	sort.Strings(slugs)
	return slugs
}

func chunkFiles(t *testing.T, pool *pgxpool.Pool, namespace string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		"SELECT DISTINCT source_file FROM memory_chunks WHERE namespace = $1", namespace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	files := []string{}
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	sort.Strings(files)
	return files
}

// waitChunks waits for the background re-index to leave exactly the chunk
// files want, all holding text. The text tells a finished re-index from the
// chunks it replaces, which may already sit under the same file name. One
// query reads both, so a poll cannot pair file names from before a re-index
// with content from after it.
func waitChunks(t *testing.T, pool *pgxpool.Pool, namespace string, want []string, text string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var got []string
		var stale int
		if err := pool.QueryRow(context.Background(), `
            SELECT COALESCE(array_agg(DISTINCT source_file), '{}'),
                   COUNT(*) FILTER (WHERE chunk_text NOT LIKE '%' || $2 || '%')
            FROM memory_chunks WHERE namespace = $1`,
			namespace, text).Scan(&got, &stale); err != nil {
			t.Fatal(err)
		}
		sort.Strings(got)
		if reflect.DeepEqual(got, want) && stale == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("chunk files %v (%d without %q), want %v", got, stale, text, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// syncSlugs is the actor's sync mappings in the namespace, in byte order.
func syncSlugs(t *testing.T, pool *pgxpool.Pool, actorID int, namespace string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		"SELECT slug FROM note_synchronization WHERE actor_id = $1 AND namespace = $2", actorID, namespace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	slugs := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)
	return slugs
}

func wantStatus(t *testing.T, err error, status int) {
	t.Helper()
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != status {
		t.Fatalf("err %v, want status %d", err, status)
	}
}

// A plain save at a case variant of a live slug is a duplicate. With the
// exact-case index it made a second live note, and a read or delete then
// matched both.
func TestSaveAtACaseVariantIsADuplicate(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	if _, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "notes/a", Title: "A", Content: "first"}); err != nil {
		t.Fatal(err)
	}
	_, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "Notes/A", Title: "A", Content: "second"})
	var dup *DuplicateSlugError
	if !errors.As(err, &dup) {
		t.Fatalf("err %v, want DuplicateSlugError", err)
	}
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"notes/a"}) {
		t.Fatalf("live %v", got)
	}
}

// An upsert or edit that names the note in another case keeps the stored
// slug, and the chunks go under the stored slug too, not the one asked for:
// IngestDocument re-reads the slug from the row by document id. The share
// search and memory cleanup match chunk files to slugs, so they rely on it.
func TestUpsertAndEditInAnotherCaseIndexUnderTheStoredSlug(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	if _, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "notes/a", Title: "A", Content: "first"}); err != nil {
		t.Fatal(err)
	}
	waitChunks(t, pool, "ns", []string{"notes/a"}, "first")

	doc, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "NOTES/A", Title: "A", Content: "second", Upsert: true})
	if err != nil {
		t.Fatal(err)
	}
	if doc.Slug != "notes/a" {
		t.Fatalf("upsert answered slug %q", doc.Slug)
	}
	waitChunks(t, pool, "ns", []string{"notes/a"}, "second")

	replacement := "third"
	if _, err := s.Edit(ctx, EditInput{Namespace: "ns", Slug: "Notes/a", OldString: "second", NewString: &replacement}); err != nil {
		t.Fatal(err)
	}
	waitChunks(t, pool, "ns", []string{"notes/a"}, "third")
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"notes/a"}) {
		t.Fatalf("live %v", got)
	}
}

// Restoring a deleted note while a live note holds the slug in another case
// is a 409, not a second live note (and not a 500).
func TestRestoreUnderALiveCaseVariantIsAConflict(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content, deleted_at) VALUES ('ns', 'Notes/A', 'old', now() - interval '1 day');
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'notes/a', 'live');
    `); err != nil {
		t.Fatal(err)
	}
	_, err := s.Restore(ctx, "ns", "Notes/A")
	wantStatus(t, err, http.StatusConflict)
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"notes/a"}) {
		t.Fatalf("live %v", got)
	}
}

// A move that only changes the case of the slug is allowed: the note is not
// a conflict with itself. Its chunks follow.
func TestMoveCanChangeOnlyTheCase(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'notes/a', 'text');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'notes/a', 'text');
    `); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Move(ctx, MoveInput{Namespace: "ns", Slug: "notes/a", NewSlug: "Notes/A"}); err != nil {
		t.Fatal(err)
	}
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"Notes/A"}) {
		t.Fatalf("live %v", got)
	}
	if got := chunkFiles(t, pool, "ns"); !reflect.DeepEqual(got, []string{"Notes/A"}) {
		t.Fatalf("chunks %v", got)
	}
	// Another note at the target in any case is still a conflict.
	if _, err := pool.Exec(ctx, "INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'notes/b', 'b')"); err != nil {
		t.Fatal(err)
	}
	_, err := s.Move(ctx, MoveInput{Namespace: "ns", Slug: "Notes/A", NewSlug: "NOTES/B"})
	wantStatus(t, err, http.StatusConflict)
}

// move_folder sees a destination note in another case as a conflict. With
// the exact-case scan it saw none and moved the source onto it, which made
// a second live note (and is now a unique violation).
func TestMovePrefixSeesACaseVariantConflict(t *testing.T) {
	setup := func(t *testing.T) (*Service, *pgxpool.Pool) {
		pool := testutil.ScratchDB(t, notesSchema(t)...)
		if _, err := pool.Exec(context.Background(), `
            INSERT INTO documents (namespace, slug, title, content) VALUES ('ns', 'a/x', 'source x', 'x'), ('ns', 'a/y', 'source y', 'y'), ('ns', 'B/x', 'target x', 'bx');
            INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'x'), ('ns', 'a/y', 'y'), ('ns', 'B/x', 'bx');
        `); err != nil {
			t.Fatal(err)
		}
		return newDeletedCopiesService(pool), pool
	}
	ctx := context.Background()

	t.Run("preview lists it", func(t *testing.T) {
		s, _ := setup(t)
		preview, err := s.PreviewMovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/"})
		if err != nil {
			t.Fatal(err)
		}
		if preview.WouldMove != 2 || len(preview.Conflicts) != 1 || preview.Conflicts[0].Slug != "B/x" {
			t.Fatalf("preview %+v", preview)
		}
	})
	t.Run("skip leaves the source", func(t *testing.T) {
		s, pool := setup(t)
		moved, err := s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/"})
		if err != nil {
			t.Fatal(err)
		}
		if moved != (PrefixMoved{Moved: 1, Skipped: 1}) {
			t.Fatalf("moved %+v", moved)
		}
		if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"B/x", "a/x", "b/y"}) {
			t.Fatalf("live %v", got)
		}
		if got := chunkFiles(t, pool, "ns"); !reflect.DeepEqual(got, []string{"B/x", "a/x", "b/y"}) {
			t.Fatalf("chunks %v", got)
		}
	})
	t.Run("overwrite named in another case", func(t *testing.T) {
		s, pool := setup(t)
		moved, err := s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/", OverwriteSlugs: []string{"b/X"}})
		if err != nil {
			t.Fatal(err)
		}
		if moved != (PrefixMoved{Moved: 2, Overwritten: 1}) {
			t.Fatalf("moved %+v", moved)
		}
		if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"b/x", "b/y"}) {
			t.Fatalf("live %v", got)
		}
		if got := chunkFiles(t, pool, "ns"); !reflect.DeepEqual(got, []string{"b/x", "b/y"}) {
			t.Fatalf("chunks %v", got)
		}
	})
}

// A folder rename that only changes the prefix's case moves every note
// under it; a destination nested under the source in another case is still
// refused.
func TestMovePrefixCanChangeOnlyTheCase(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'notes/x', 'x'), ('ns', 'notes/y', 'y');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'notes/x', 'x');
        INSERT INTO actors (id, name) VALUES (1, 'syncer-1');
        INSERT INTO note_synchronization (actor_id, namespace, slug, local_path) VALUES (1, 'ns', 'notes/x', 'notes/x.md');
    `); err != nil {
		t.Fatal(err)
	}
	moved, err := s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "notes/", NewPrefix: "Notes/"})
	if err != nil {
		t.Fatal(err)
	}
	if moved != (PrefixMoved{Moved: 2}) {
		t.Fatalf("moved %+v", moved)
	}
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"Notes/x", "Notes/y"}) {
		t.Fatalf("live %v", got)
	}
	if got := chunkFiles(t, pool, "ns"); !reflect.DeepEqual(got, []string{"Notes/x"}) {
		t.Fatalf("chunks %v", got)
	}
	var synced string
	if err := pool.QueryRow(ctx, "SELECT slug FROM note_synchronization").Scan(&synced); err != nil || synced != "Notes/x" {
		t.Fatalf("sync mapping %q, %v", synced, err)
	}

	_, err = s.PreviewMovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "notes/", NewPrefix: "NOTES/sub/"})
	wantStatus(t, err, http.StatusBadRequest)
}

// The chunks and sync mappings of a move_folder follow each moved note to
// its exact new slug, whatever case they are stored in. A skipped note keeps
// its mapping even when the mapping spells it in another case. Of two
// mappings of one actor that differ only in case (a case-only rename leaves
// them), the one spelled like the note moves, whichever is older; the other
// stays, so they cannot collide on the exact-case key. Chunks with no note
// (raw ingests) move by the prefix.
func TestMovePrefixChunksAndSyncMappingsFollowTheNote(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/x', 'x'), ('ns', 'a/y', 'y'), ('ns', 'B/x', 'bx');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'x'), ('ns', 'A/Y', 'y'), ('ns', 'a/raw', 'raw');
        INSERT INTO actors (id, name) VALUES (1, 'syncer-1'), (2, 'syncer-2'), (3, 'syncer-3');
        INSERT INTO note_synchronization (actor_id, namespace, slug, local_path) VALUES
            (1, 'ns', 'A/x', 'A/x.md'), (1, 'ns', 'a/y', 'a/y.md'), (1, 'ns', 'A/Y', 'A/Y.md'),
            (2, 'ns', 'A/Y', 'A/Y.md'), (2, 'ns', 'a/y', 'a/y.md'),
            (3, 'ns', 'A/Y', 'A/Y.md');
    `); err != nil {
		t.Fatal(err)
	}
	moved, err := s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/"})
	if err != nil {
		t.Fatal(err)
	}
	if moved != (PrefixMoved{Moved: 1, Skipped: 1}) {
		t.Fatalf("moved %+v", moved)
	}
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"B/x", "a/x", "b/y"}) {
		t.Fatalf("live %v", got)
	}
	if got := chunkFiles(t, pool, "ns"); !reflect.DeepEqual(got, []string{"a/x", "b/raw", "b/y"}) {
		t.Fatalf("chunks %v", got)
	}
	for actor, want := range map[int][]string{
		1: {"A/Y", "A/x", "b/y"},
		2: {"A/Y", "b/y"},
		3: {"b/y"},
	} {
		if got := syncSlugs(t, pool, actor, "ns"); !reflect.DeepEqual(got, want) {
			t.Fatalf("actor %d sync mappings %v, want %v", actor, got, want)
		}
	}
}

// Under a Turkish collation Postgres lowers "I" to dotless "ı", where
// Go's strings.ToLower gives "i". move_folder's nesting guard and its
// overwrite list must follow Postgres, which picks the notes; with Go's rule
// the guard refused this move and the overwrite missed its destination.
func TestMovePrefixFollowsTheDatabaseCollation(t *testing.T) {
	pool := testutil.ScratchDBICU(t, "tr-TR", notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'i/x', 'x'), ('ns', 'a/I', 'source'), ('ns', 'b/ı', 'target');
    `); err != nil {
		t.Fatal(err)
	}

	// "I/sub/" is not under "i/" in Turkish: LOWER gives "ı/sub/".
	moved, err := s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "i/", NewPrefix: "I/sub/"})
	if err != nil {
		t.Fatal(err)
	}
	if moved != (PrefixMoved{Moved: 1}) {
		t.Fatalf("nested move %+v", moved)
	}

	// "b/I" names the live "b/ı" in Turkish.
	moved, err = s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/", OverwriteSlugs: []string{"b/I"}})
	if err != nil {
		t.Fatal(err)
	}
	if moved != (PrefixMoved{Moved: 1, Overwritten: 1}) {
		t.Fatalf("overwrite move %+v", moved)
	}
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"I/sub/x", "b/I"}) {
		t.Fatalf("live %v", got)
	}
}

// chunkTextsByFile maps each chunk file in the namespace to its chunk texts.
func chunkTextsByFile(t *testing.T, pool *pgxpool.Pool, namespace string) map[string][]string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		"SELECT source_file, chunk_text FROM memory_chunks WHERE namespace = $1", namespace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var file, text string
		if err := rows.Scan(&file, &text); err != nil {
			t.Fatal(err)
		}
		out[file] = append(out[file], text)
	}
	for _, texts := range out {
		sort.Strings(texts)
	}
	return out
}

// Which chunks are raw (no live note) is decided before any note moves. A
// move of "a/" to the root takes the note "a/a/x" to "a/x", where a raw
// chunk sits. Decided after the move, the raw chunk passed for the note's
// and stayed at "a/x"; it belongs at "x".
func TestMovePrefixDecidesRawChunksBeforeTheNotesMove(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/a/x', 'note');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/a/x', 'note'), ('ns', 'a/x', 'raw');
    `); err != nil {
		t.Fatal(err)
	}
	moved, err := s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: ""})
	if err != nil {
		t.Fatal(err)
	}
	if moved != (PrefixMoved{Moved: 1}) {
		t.Fatalf("moved %+v", moved)
	}
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"a/x"}) {
		t.Fatalf("live %v", got)
	}
	want := map[string][]string{"a/x": {"note"}, "x": {"raw"}}
	if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
		t.Fatalf("chunks %v, want %v", got, want)
	}
}

// A rename inside the folder commits while move_folder waits for the note.
// move_folder must move the note from its renamed slug, and take the
// chunks and sync mapping at that slug along. A slug read before the wait
// (a self-join's snapshot) still said "a/x", so the follow-up writes looked
// there. The overwrite of "b/x" was approved for "a/x", which no longer
// moves there after the rename: "b/x" and its chunks must stay. A plan made
// before the wait deleted them.
func TestMovePrefixUsesTheSlugAfterAConcurrentRename(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/x', 'body'), ('ns', 'b/x', 'target');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'body'), ('ns', 'b/x', 'target');
        INSERT INTO actors (id, name) VALUES (1, 'syncer-1');
        INSERT INTO note_synchronization (actor_id, namespace, slug, local_path) VALUES (1, 'ns', 'a/y', 'a/y.md');
    `); err != nil {
		t.Fatal(err)
	}

	// The rename a/x → a/y holds the note's row lock, paused before it
	// moves the chunks.
	renamer := newDeletedCopiesService(pool)
	paused := newPausingDB(pool, "UPDATE memory_chunks SET source_file = $1")
	renamer.DB = paused
	defer paused.Release()
	renameDone := make(chan struct{})
	var renameErr error
	go func() {
		defer close(renameDone)
		_, renameErr = renamer.Move(ctx, MoveInput{Namespace: "ns", Slug: "a/x", NewSlug: "a/y"})
	}()
	waitClosed(t, paused.reached, "the rename reaching its chunk move")

	mover := newDeletedCopiesService(pool)
	moveDone := make(chan struct{})
	var moved PrefixMoved
	var moveErr error
	go func() {
		defer close(moveDone)
		moved, moveErr = mover.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/", OverwriteSlugs: []string{"b/x"}})
	}()
	testutil.WaitBlocked(t, pool, moveDone, "move_folder")

	paused.Release()
	waitClosed(t, renameDone, "the rename")
	waitClosed(t, moveDone, "move_folder")
	if renameErr != nil || moveErr != nil {
		t.Fatalf("rename %v, move_folder %v", renameErr, moveErr)
	}
	if moved != (PrefixMoved{Moved: 1}) {
		t.Fatalf("moved %+v", moved)
	}
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"b/x", "b/y"}) {
		t.Fatalf("live %v", got)
	}
	want := map[string][]string{"b/x": {"target"}, "b/y": {"body"}}
	if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
		t.Fatalf("chunks %v, want %v", got, want)
	}
	if got := syncSlugs(t, pool, 1, "ns"); !reflect.DeepEqual(got, []string{"b/y"}) {
		t.Fatalf("sync mappings %v", got)
	}
}

// Under the ICU collation "en-US", LOWER makes two characters of the
// capital dotted I: "İ" lowers to "i" and a combining dot (U+0307). The
// stored "İ/x" is under the prefix "i̇/" (3 characters, the lowered form),
// but its own copy of the prefix is "İ/" (2). Cut at the caller's prefix
// length, the rest of "İ/x" was "", so the note moved to "b/". The note,
// the conflict check and the raw chunk must all cut after the stored copy.
func TestMovePrefixCutsAfterTheStoredCopyOfThePrefix(t *testing.T) {
	pool := testutil.ScratchDBICU(t, "en-US", notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	// Byte escapes, because a combining dot is hard to see in source: U+0130
	// is "\xc4\xb0" and U+0307 is "\xcc\x87" in UTF-8.
	const capitalDottedI = "\xc4\xb0"
	const loweredPrefix = "i\xcc\x87/"
	if _, err := pool.Exec(ctx,
		"INSERT INTO documents (namespace, slug, content) VALUES ('ns', $1, 'x'), ('ns', $2, 'y'), ('ns', 'b/y', 'target')",
		capitalDottedI+"/x", capitalDottedI+"/y"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		"INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', $1, 'x'), ('ns', $2, 'raw')",
		capitalDottedI+"/x", capitalDottedI+"/raw"); err != nil {
		t.Fatal(err)
	}

	in := MovePrefixInput{Namespace: "ns", OldPrefix: loweredPrefix, NewPrefix: "b/"}
	preview, err := s.PreviewMovePrefix(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if preview.WouldMove != 2 || len(preview.Conflicts) != 1 || preview.Conflicts[0].Slug != "b/y" {
		t.Fatalf("preview %+v", preview)
	}

	moved, err := s.MovePrefix(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if moved != (PrefixMoved{Moved: 1, Skipped: 1}) {
		t.Fatalf("moved %+v", moved)
	}
	if got, want := liveSlugs(t, pool, "ns"), []string{"b/x", "b/y", capitalDottedI + "/y"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("live %v, want %v", got, want)
	}
	if got, want := chunkFiles(t, pool, "ns"), []string{"b/raw", "b/x"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("chunks %v, want %v", got, want)
	}
}

// A move of "a/" to the root takes "a/a/x" onto "a/x" and "a/x" onto "x".
// "a/x" is overwritten, so it does not move, so "x" must stay even when the
// caller named it too. With only "a/x" named, "a/x" counts as overwritten,
// not skipped.
func TestMovePrefixOverwriteChain(t *testing.T) {
	for _, c := range []struct {
		name      string
		overwrite []string
	}{
		{"both named", []string{"a/x", "x"}},
		{"one named", []string{"a/x"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			s := newDeletedCopiesService(pool)
			ctx := context.Background()
			if _, err := pool.Exec(ctx, `
                INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/a/x', 'deep'), ('ns', 'a/x', 'mid'), ('ns', 'x', 'root');
                INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/a/x', 'deep'), ('ns', 'a/x', 'mid'), ('ns', 'x', 'root');
            `); err != nil {
				t.Fatal(err)
			}
			moved, err := s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "", OverwriteSlugs: c.overwrite})
			if err != nil {
				t.Fatal(err)
			}
			if moved != (PrefixMoved{Moved: 1, Overwritten: 1}) {
				t.Fatalf("moved %+v", moved)
			}
			if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"a/x", "x"}) {
				t.Fatalf("live %v", got)
			}
			want := map[string][]string{"a/x": {"deep"}, "x": {"root"}}
			if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
				t.Fatalf("chunks %v, want %v", got, want)
			}
		})
	}
}

// The caller named "b/x" for overwrite. While the move waits for its lock,
// another transaction renames that note to "b/y" and creates a new "b/x".
// The move must not delete the new note, which the caller did not see: the
// source stays where it is.
func TestMovePrefixKeepsANoteThatReplacedANamedOverwrite(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/x', 'source'), ('ns', 'b/x', 'old target');
    `); err != nil {
		t.Fatal(err)
	}
	other, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Rollback(ctx)
	if _, err := other.Exec(ctx, "UPDATE documents SET slug = 'b/y' WHERE namespace = 'ns' AND slug = 'b/x'"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, "INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'b/x', 'new target')"); err != nil {
		t.Fatal(err)
	}

	s := newDeletedCopiesService(pool)
	moveDone := make(chan struct{})
	var moved PrefixMoved
	var moveErr error
	go func() {
		defer close(moveDone)
		moved, moveErr = s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/", OverwriteSlugs: []string{"b/x"}})
	}()
	testutil.WaitBlocked(t, pool, moveDone, "move_folder")
	if err := other.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, moveDone, "move_folder")
	if moveErr != nil {
		t.Fatal(moveErr)
	}
	if moved != (PrefixMoved{Skipped: 1}) {
		t.Fatalf("moved %+v", moved)
	}
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"a/x", "b/x", "b/y"}) {
		t.Fatalf("live %v", got)
	}
	var content string
	if err := pool.QueryRow(ctx, "SELECT content FROM documents WHERE slug = 'b/x' AND deleted_at IS NULL").Scan(&content); err != nil || content != "new target" {
		t.Fatalf("b/x holds %q, %v", content, err)
	}
}

// A note created at a destination after the move read its conflicts makes
// the move fail on the unique index. The move then leaves everything as it
// was, the overwrite it had already applied included.
func TestMovePrefixRollsBackWhenADestinationAppears(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/x', 'x'), ('ns', 'a/y', 'y'), ('ns', 'b/x', 'target');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'x'), ('ns', 'a/y', 'y'), ('ns', 'b/x', 'target');
        INSERT INTO actors (id, name) VALUES (1, 'syncer-1');
        INSERT INTO note_synchronization (actor_id, namespace, slug, local_path) VALUES (1, 'ns', 'a/y', 'a/y.md');
    `); err != nil {
		t.Fatal(err)
	}

	// The move pauses at its chunk update, after it has soft-deleted "b/x".
	mover := newDeletedCopiesService(pool)
	paused := newPausingDB(pool, "SET source_file = x.dest")
	mover.DB = paused
	defer paused.Release()
	moveDone := make(chan struct{})
	var moveErr error
	go func() {
		defer close(moveDone)
		_, moveErr = mover.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/", OverwriteSlugs: []string{"b/x"}})
	}()
	waitClosed(t, paused.reached, "the move reaching its chunk update")
	if _, err := pool.Exec(ctx, "INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'b/y', 'intruder')"); err != nil {
		t.Fatal(err)
	}
	paused.Release()
	waitClosed(t, moveDone, "move_folder")

	var pgErr *pgconn.PgError
	if !errors.As(moveErr, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("err %v, want a unique violation", moveErr)
	}
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"a/x", "a/y", "b/x", "b/y"}) {
		t.Fatalf("live %v", got)
	}
	want := map[string][]string{"a/x": {"x"}, "a/y": {"y"}, "b/x": {"target"}}
	if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
		t.Fatalf("chunks %v, want %v", got, want)
	}
	if got := syncSlugs(t, pool, 1, "ns"); !reflect.DeepEqual(got, []string{"a/y"}) {
		t.Fatalf("sync mappings %v", got)
	}
}

// Under "en-US", "ΟΣΑ/x" lowers to "οσα/x", which starts with the prefix
// "οσ". But no leading part of the slug lowers to "οσ": "ΟΣ" on its own
// lowers to "ος", with a final sigma. Neither the note nor the raw chunk
// under it has a copy of the prefix to cut, so both stay where they are.
func TestMovePrefixLeavesASlugWithNoCopyOfThePrefix(t *testing.T) {
	pool := testutil.ScratchDBICU(t, "en-US", notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'ΟΣΑ/x', 'x');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'ΟΣΑ/raw', 'raw');
    `); err != nil {
		t.Fatal(err)
	}
	in := MovePrefixInput{Namespace: "ns", OldPrefix: "οσ", NewPrefix: "b/"}
	preview, err := s.PreviewMovePrefix(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if preview.WouldMove != 0 {
		t.Fatalf("preview %+v", preview)
	}
	moved, err := s.MovePrefix(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if moved != (PrefixMoved{}) {
		t.Fatalf("moved %+v", moved)
	}
	if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"ΟΣΑ/x"}) {
		t.Fatalf("live %v", got)
	}
	if got := chunkFiles(t, pool, "ns"); !reflect.DeepEqual(got, []string{"ΟΣΑ/raw"}) {
		t.Fatalf("chunks %v", got)
	}
}
