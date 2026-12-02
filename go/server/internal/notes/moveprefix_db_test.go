package notes

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run move_folder on a real Postgres, with notesSchema and the
// helpers of slug_case_db_test.go.

// A prefix without a trailing "/" can make a destination that is not a
// valid slug: "notes/fo" to "archive/" takes "notes/fo/bar" to
// "archive//bar", and "notes/fo" to the root takes "notes/fo" itself to
// "". The preview and the move refuse the whole request with a 400 that
// names the first such source, and nothing changes. The raw chunks get the
// same check. A raw file whose name is already invalid is not checked.
func TestMovePrefixRefusesAnInvalidDestination(t *testing.T) {
	const seed = `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'notes/fo/bar', 'bar'), ('ns', 'notes/foo', 'foo');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'notes/fo/bar', 'bar'), ('ns', 'notes/foo', 'foo'), ('ns', 'raw/fo/x', 'raw');
    `
	for _, c := range []struct {
		name, seed, oldPrefix, newPrefix, message string
	}{
		{"double slash", seed, "notes/fo", "archive/",
			`Cannot move prefix "notes/fo" to "archive/": "notes/fo/bar" would move to "archive//bar", which is not a valid slug (Slug must not contain //).`},
		{"empty slug", seed + `INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'notes/fo', 'fo');`, "notes/fo", "",
			`Cannot move prefix "notes/fo" to "": "notes/fo" would move to "", which is not a valid slug (Slug is required).`},
		{"leading slash", seed, "notes/fo", "",
			`Cannot move prefix "notes/fo" to "": "notes/fo/bar" would move to "/bar", which is not a valid slug (Slug must not start with /).`},
		{"raw chunk", seed, "raw/fo", "archive/",
			`Cannot move prefix "raw/fo" to "archive/": "raw/fo/x" would move to "archive//x", which is not a valid slug (Slug must not contain //).`},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			s := newDeletedCopiesService(pool)
			ctx := context.Background()
			if _, err := pool.Exec(ctx, c.seed); err != nil {
				t.Fatal(err)
			}
			wantLive := liveSlugs(t, pool, "ns")
			wantChunks := chunkTextsByFile(t, pool, "ns")
			in := MovePrefixInput{Namespace: "ns", OldPrefix: c.oldPrefix, NewPrefix: c.newPrefix}
			_, previewErr := s.PreviewMovePrefix(ctx, in)
			_, moveErr := s.MovePrefix(ctx, in)
			for name, err := range map[string]error{"preview": previewErr, "move": moveErr} {
				var apiErr *apierr.Error
				if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Message != c.message {
					t.Fatalf("%s: err %v, want 400 %q", name, err, c.message)
				}
			}
			if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, wantLive) {
				t.Fatalf("live %v, want %v", got, wantLive)
			}
			if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, wantChunks) {
				t.Fatalf("chunks %v, want %v", got, wantChunks)
			}
		})
	}

	t.Run("raw file already invalid", func(t *testing.T) {
		pool := testutil.ScratchDB(t, notesSchema(t)...)
		s := newDeletedCopiesService(pool)
		ctx := context.Background()
		if _, err := pool.Exec(ctx, `
            INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'odd//x', 'odd');
        `); err != nil {
			t.Fatal(err)
		}
		if _, err := s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "odd/", NewPrefix: "b/"}); err != nil {
			t.Fatal(err)
		}
		if got, want := chunkTextsByFile(t, pool, "ns"), map[string][]string{"b//x": {"odd"}}; !reflect.DeepEqual(got, want) {
			t.Fatalf("chunks %v, want %v", got, want)
		}
	})
}

// Under the ICU collation "en-US", LOWER is context-sensitive: a sigma at
// the end of a word after a letter lowers to the final form. The live
// "a/Σ" and "a/ς" have the keys "a/σ" and "a/ς", but moved from "a/" to "b"
// they become "bΣ" and "bς", which both lower to "bς". The preview must
// show the clash, and the move must leave both notes where they are and
// move the rest, not fail on the unique index.
func TestMovePrefixReportsTwoSourcesWithOneDestinationKey(t *testing.T) {
	pool := testutil.ScratchDBICU(t, "en-US", notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, title, content) VALUES ('ns', 'a/Σ', 'capital', 's'), ('ns', 'a/ς', 'final', 'f'), ('ns', 'a/z', 'zed', 'z');
    `); err != nil {
		t.Fatal(err)
	}
	preview, err := s.PreviewMovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range preview.Conflicts {
		title := ""
		if c.Title != nil {
			title = *c.Title
		}
		got[c.Slug] = title
	}
	if want := map[string]string{"bΣ": "capital", "bς": "final"}; preview.WouldMove != 3 || len(preview.Conflicts) != 2 || !reflect.DeepEqual(got, want) {
		t.Fatalf("preview %+v, conflicts %v, want %v", preview, got, want)
	}

	// Naming both destinations for overwrite clears nothing: neither holds
	// a live note.
	moved, err := s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b", OverwriteSlugs: []string{"bΣ", "bς"}})
	if err != nil {
		t.Fatal(err)
	}
	if moved != (PrefixMoved{Moved: 1, Skipped: 2}) {
		t.Fatalf("moved %+v", moved)
	}
	if got, want := liveSlugs(t, pool, "ns"), []string{"a/Σ", "a/ς", "bz"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("live %v, want %v", got, want)
	}
}

// Two folder moves over the same raw chunks. The first moves "a/x" to
// "a/y" and pauses before it commits; the second moves "a/" to the root.
// Unserialized, the second worked out "x" from the file name "a/x" before
// the first committed, and the result "x", "a/x" matched neither order.
// It must wait for the first and then move "a/y" to "y".
func TestMovePrefixWaitsForAnotherFolderMove(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'x'), ('ns', 'a/a/x', 'deep');
    `); err != nil {
		t.Fatal(err)
	}

	// The first move pauses at its last statement, after its chunk update.
	first := newDeletedCopiesService(pool)
	paused := newPausingDB(pool, "UPDATE note_synchronization src")
	first.DB = paused
	defer paused.Release()
	firstDone := make(chan struct{})
	var firstErr error
	go func() {
		defer close(firstDone)
		_, firstErr = first.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/x", NewPrefix: "a/y"})
	}()
	waitClosed(t, paused.reached, "the first move reaching its last statement")

	second := newDeletedCopiesService(pool)
	secondDone := make(chan struct{})
	var secondErr error
	go func() {
		defer close(secondDone)
		_, secondErr = second.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: ""})
	}()
	testutil.WaitBlocked(t, pool, secondDone, "the second move")

	paused.Release()
	waitClosed(t, firstDone, "the first move")
	waitClosed(t, secondDone, "the second move")
	if firstErr != nil || secondErr != nil {
		t.Fatalf("first %v, second %v", firstErr, secondErr)
	}
	want := map[string][]string{"y": {"x"}, "a/x": {"deep"}}
	if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
		t.Fatalf("chunks %v, want %v", got, want)
	}
}

// wantRefused checks that err is a 409 with this message.
func wantRefused(t *testing.T, what string, err error, message string) {
	t.Helper()
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict || apiErr.Message != message {
		t.Fatalf("%s: err %v, want 409 %q", what, err, message)
	}
}

// A raw chunk (no live note at its file) must not move onto the key of a
// live note that exists after the move: from then on it would be read as
// part of that note. The preview and the move refuse the whole request
// with a 409, and nothing changes. The preview plans as if nothing is
// overwritten; the move checks its real plan, so an overwrite that lets
// the note at the raw chunk's destination move away lets the move go on.
func TestMovePrefixRefusesARawChunkOntoALiveNote(t *testing.T) {
	t.Run("note outside the folder", func(t *testing.T) {
		pool := testutil.ScratchDB(t, notesSchema(t)...)
		s := newDeletedCopiesService(pool)
		ctx := context.Background()
		if _, err := pool.Exec(ctx, `
            INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'b/x', 'note');
            INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'raw'), ('ns', 'b/x', 'note');
        `); err != nil {
			t.Fatal(err)
		}
		const message = `Cannot move prefix "a/" to "b/": the raw chunk file "a/x" would move to "b/x", onto the note "b/x".`
		in := MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/"}
		_, err := s.PreviewMovePrefix(ctx, in)
		wantRefused(t, "preview", err, message)
		_, err = s.MovePrefix(ctx, in)
		wantRefused(t, "move", err, message)
		want := map[string][]string{"a/x": {"raw"}, "b/x": {"note"}}
		if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
			t.Fatalf("chunks %v, want %v", got, want)
		}
	})

	// A move of "a/" to the root takes the raw "a/a/x" to "a/x", where a
	// source sits. That source moves to "x", which holds a note.
	const chain = `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/x', 'mid'), ('ns', 'x', 'root');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/a/x', 'raw'), ('ns', 'a/x', 'mid'), ('ns', 'x', 'root');
    `
	t.Run("source that stays", func(t *testing.T) {
		pool := testutil.ScratchDB(t, notesSchema(t)...)
		s := newDeletedCopiesService(pool)
		ctx := context.Background()
		if _, err := pool.Exec(ctx, chain); err != nil {
			t.Fatal(err)
		}
		const message = `Cannot move prefix "a/" to "": the raw chunk file "a/a/x" would move to "a/x", onto the note "a/x".`
		in := MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: ""}
		_, err := s.PreviewMovePrefix(ctx, in)
		wantRefused(t, "preview", err, message)
		_, err = s.MovePrefix(ctx, in)
		wantRefused(t, "move", err, message)
		want := map[string][]string{"a/a/x": {"raw"}, "a/x": {"mid"}, "x": {"root"}}
		if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
			t.Fatalf("chunks %v, want %v", got, want)
		}
	})
	t.Run("source that an overwrite lets move away", func(t *testing.T) {
		pool := testutil.ScratchDB(t, notesSchema(t)...)
		s := newDeletedCopiesService(pool)
		ctx := context.Background()
		if _, err := pool.Exec(ctx, chain); err != nil {
			t.Fatal(err)
		}
		moved, err := s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "", OverwriteSlugs: []string{"x"}})
		if err != nil {
			t.Fatal(err)
		}
		if moved != (PrefixMoved{Moved: 1, Overwritten: 1}) {
			t.Fatalf("moved %+v", moved)
		}
		want := map[string][]string{"a/x": {"raw"}, "x": {"mid"}}
		if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
			t.Fatalf("chunks %v, want %v", got, want)
		}
	})
	t.Run("source that moves away", func(t *testing.T) {
		pool := testutil.ScratchDB(t, notesSchema(t)...)
		s := newDeletedCopiesService(pool)
		ctx := context.Background()
		if _, err := pool.Exec(ctx, `
            INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/x', 'mid');
            INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/a/x', 'raw'), ('ns', 'a/x', 'mid');
        `); err != nil {
			t.Fatal(err)
		}
		in := MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: ""}
		if _, err := s.PreviewMovePrefix(ctx, in); err != nil {
			t.Fatal(err)
		}
		if _, err := s.MovePrefix(ctx, in); err != nil {
			t.Fatal(err)
		}
		want := map[string][]string{"a/x": {"raw"}, "x": {"mid"}}
		if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
			t.Fatalf("chunks %v, want %v", got, want)
		}
	})
}

// A raw chunk file that does not move (no live note at its key, not under
// the moved prefix) must not get a moved file or note on its key. A raw file
// moved onto it would merge the two files, and a later ingest of the key
// would delete both. A note moved onto it would take its chunks as the
// note's own, because chunks belong to a note by LOWER key. The preview and
// the move refuse the whole request with a 409, and nothing changes.
func TestMovePrefixRefusesALandingOnARawFileThatStays(t *testing.T) {
	for _, c := range []struct {
		name, seed, message string
		want                map[string][]string
	}{
		{"raw onto raw", `
            INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'moving'), ('ns', 'b/x', 'staying');
        `, `Cannot move prefix "a/" to "b/": the raw chunk file "a/x" would move to "b/x", onto the raw chunk file "b/x", which does not move.`,
			map[string][]string{"a/x": {"moving"}, "b/x": {"staying"}}},
		{"note onto raw", `
            INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/x', 'note');
            INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'note'), ('ns', 'B/X', 'staying');
        `, `Cannot move prefix "a/" to "b/": the note "a/x" would move to "b/x", onto the raw chunk file "B/X", which does not move.`,
			map[string][]string{"a/x": {"note"}, "B/X": {"staying"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, notesSchema(t)...)
			s := newDeletedCopiesService(pool)
			ctx := context.Background()
			if _, err := pool.Exec(ctx, c.seed); err != nil {
				t.Fatal(err)
			}
			wantLive := liveSlugs(t, pool, "ns")
			in := MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/"}
			_, err := s.PreviewMovePrefix(ctx, in)
			wantRefused(t, "preview", err, c.message)
			_, err = s.MovePrefix(ctx, in)
			wantRefused(t, "move", err, c.message)
			if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("chunks %v, want %v", got, c.want)
			}
			if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, wantLive) {
				t.Fatalf("live %v, want %v", got, wantLive)
			}
		})
	}

	// A raw file that moves is not one that stays. A move of "a/" to the
	// root takes the raw "a/x" to "x", and the raw "a/a/x" and the note
	// "a/a/y" onto keys under "a/" that the move empties.
	t.Run("raw file that moves away", func(t *testing.T) {
		pool := testutil.ScratchDB(t, notesSchema(t)...)
		s := newDeletedCopiesService(pool)
		ctx := context.Background()
		if _, err := pool.Exec(ctx, `
            INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/a/y', 'note');
            INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'shallow'), ('ns', 'a/y', 'raw y'), ('ns', 'a/a/x', 'deep'), ('ns', 'a/a/y', 'note');
        `); err != nil {
			t.Fatal(err)
		}
		in := MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: ""}
		if _, err := s.PreviewMovePrefix(ctx, in); err != nil {
			t.Fatal(err)
		}
		if _, err := s.MovePrefix(ctx, in); err != nil {
			t.Fatal(err)
		}
		want := map[string][]string{"x": {"shallow"}, "y": {"raw y"}, "a/x": {"deep"}, "a/y": {"note"}}
		if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
			t.Fatalf("chunks %v, want %v", got, want)
		}
	})
}

// Under the ICU collation "en-US", a raw file that does not move can share a
// LOWER key with one that moves.
func TestMovePrefixLandingOnARawFileThatStaysUnderICU(t *testing.T) {
	// "aΣx" lowers to "aσx", so it is under the prefix "aσ", but "aΣ" alone
	// lowers to "aς", so prefixCut drops it and it stays. "aσx" (the same
	// key, another spelling) moves to "x", and "aσaσx" moves to "aσx", onto
	// the key of "aΣx". The file that stays is told from the one that moves
	// by its exact name.
	t.Run("one key, one spelling stays", func(t *testing.T) {
		pool := testutil.ScratchDBICU(t, "en-US", notesSchema(t)...)
		s := newDeletedCopiesService(pool)
		ctx := context.Background()
		if _, err := pool.Exec(ctx, `
            INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'aΣx', 'stays'), ('ns', 'aσx', 'shallow'), ('ns', 'aσaσx', 'deep');
        `); err != nil {
			t.Fatal(err)
		}
		const message = `Cannot move prefix "aσ" to "": the raw chunk file "aσaσx" would move to "aσx", onto the raw chunk file "aΣx", which does not move.`
		in := MovePrefixInput{Namespace: "ns", OldPrefix: "aσ", NewPrefix: ""}
		_, err := s.PreviewMovePrefix(ctx, in)
		wantRefused(t, "preview", err, message)
		_, err = s.MovePrefix(ctx, in)
		wantRefused(t, "move", err, message)
		want := map[string][]string{"aΣx": {"stays"}, "aσx": {"shallow"}, "aσaσx": {"deep"}}
		if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
			t.Fatalf("chunks %v, want %v", got, want)
		}
	})

	// "a/Σ" and "a/ς" moved from "a/" to "b" both become the key "bς", which
	// a raw file holds. The two notes hold each other in place (an incoming
	// conflict), so neither lands on it, and the check must not refuse.
	t.Run("notes held by an incoming conflict", func(t *testing.T) {
		pool := testutil.ScratchDBICU(t, "en-US", notesSchema(t)...)
		s := newDeletedCopiesService(pool)
		ctx := context.Background()
		if _, err := pool.Exec(ctx, `
            INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/Σ', 'capital'), ('ns', 'a/ς', 'final');
            INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/Σ', 'capital'), ('ns', 'a/ς', 'final'), ('ns', 'bς', 'stays');
        `); err != nil {
			t.Fatal(err)
		}
		in := MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b"}
		preview, err := s.PreviewMovePrefix(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if preview.WouldMove != 2 || len(preview.Conflicts) != 2 {
			t.Fatalf("preview %+v", preview)
		}
		moved, err := s.MovePrefix(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if moved != (PrefixMoved{Skipped: 2}) {
			t.Fatalf("moved %+v", moved)
		}
		want := map[string][]string{"a/Σ": {"capital"}, "a/ς": {"final"}, "bς": {"stays"}}
		if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
			t.Fatalf("chunks %v, want %v", got, want)
		}
	})
}

// Under the ICU collation "en-US", "bΣ" and "bς" both lower to "bς". A raw
// file must not move onto a moved note with that key, and two raw files
// must not merge into one.
func TestMovePrefixRefusesARawChunkOntoOneKeyUnderICU(t *testing.T) {
	for _, c := range []struct {
		name, seed, message string
		want                map[string][]string
	}{
		{"onto a moved note", `
            INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/ς', 'note');
            INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/Σ', 'raw'), ('ns', 'a/ς', 'note');
        `, `Cannot move prefix "a/" to "b": the raw chunk file "a/Σ" would move to "bΣ", onto the note "bς".`,
			map[string][]string{"a/Σ": {"raw"}, "a/ς": {"note"}}},
		{"two raw files", `
            INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/Σ', 'capital'), ('ns', 'a/ς', 'final');
        `, `Cannot move prefix "a/" to "b": the raw chunk files "a/Σ" and "a/ς" would move to "bΣ" and "bς", one file name without case.`,
			map[string][]string{"a/Σ": {"capital"}, "a/ς": {"final"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDBICU(t, "en-US", notesSchema(t)...)
			s := newDeletedCopiesService(pool)
			ctx := context.Background()
			if _, err := pool.Exec(ctx, c.seed); err != nil {
				t.Fatal(err)
			}
			in := MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b"}
			_, err := s.PreviewMovePrefix(ctx, in)
			wantRefused(t, "preview", err, c.message)
			_, err = s.MovePrefix(ctx, in)
			wantRefused(t, "move", err, c.message)
			if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("chunks %v, want %v", got, c.want)
			}
		})
	}
}

// A note with no copy of the prefix does not move, so it is still at its
// slug after the move. Under "en-US", "aΣx" lowers to "aσx", which starts
// with the prefix "aσ", but "aΣ" alone lowers to "aς", so prefixCut drops
// the note. The raw "aσσx" moves from "aσ" to "a" as "aσx", onto it.
func TestMovePrefixRefusesARawChunkOntoANoteWithNoCopyOfThePrefix(t *testing.T) {
	pool := testutil.ScratchDBICU(t, "en-US", notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'aΣx', 'note');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'aΣx', 'note'), ('ns', 'aσσx', 'raw');
    `); err != nil {
		t.Fatal(err)
	}
	const message = `Cannot move prefix "aσ" to "a": the raw chunk file "aσσx" would move to "aσx", onto the note "aΣx".`
	in := MovePrefixInput{Namespace: "ns", OldPrefix: "aσ", NewPrefix: "a"}
	_, err := s.PreviewMovePrefix(ctx, in)
	wantRefused(t, "preview", err, message)
	_, err = s.MovePrefix(ctx, in)
	wantRefused(t, "move", err, message)
	want := map[string][]string{"aΣx": {"note"}, "aσσx": {"raw"}}
	if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
		t.Fatalf("chunks %v, want %v", got, want)
	}
}

// A note saved at a raw file after the move read it as raw keeps its
// chunks: the chunk update checks again. The move pauses at its chunk
// update, after every check; a note and its chunk are saved at the raw
// file "a/x" and committed; then the move goes on.
func TestMovePrefixLeavesChunksOfANoteSavedAtARawFile(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'raw');
    `); err != nil {
		t.Fatal(err)
	}
	mover := newDeletedCopiesService(pool)
	paused := newPausingDB(pool, "SET source_file = x.dest")
	mover.DB = paused
	defer paused.Release()
	moveDone := make(chan struct{})
	var moveErr error
	go func() {
		defer close(moveDone)
		_, moveErr = mover.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/"})
	}()
	waitClosed(t, paused.reached, "the move reaching its chunk update")
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/x', 'note');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'note');
    `); err != nil {
		t.Fatal(err)
	}
	paused.Release()
	waitClosed(t, moveDone, "move_folder")
	if moveErr != nil {
		t.Fatal(moveErr)
	}
	want := map[string][]string{"a/x": {"note", "raw"}}
	if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
		t.Fatalf("chunks %v, want %v", got, want)
	}
}

// The preview must find a collision that only an overwrite makes. Under
// "en-US", move "bς/" to "b": the note "bς/x" goes to "bx", and the note
// "bς/Σ/x" would go to "bΣ/x", which lowers to "bς/x" and so is blocked by
// "bς/x". With no overwrite, "bς/x" moves away and the raw "bς/ς/x" lands
// on a free "bς/x". With "bς/x" named, "bς/Σ/x" moves onto it, and the raw
// file would land on that note.
func TestMovePrefixPreviewSeesARawCollisionAnOverwriteMakes(t *testing.T) {
	pool := testutil.ScratchDBICU(t, "en-US", notesSchema(t)...)
	s := newDeletedCopiesService(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'bς/x', 'x'), ('ns', 'bς/Σ/x', 'deep');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'bς/x', 'x'), ('ns', 'bς/Σ/x', 'deep'), ('ns', 'bς/ς/x', 'raw');
    `); err != nil {
		t.Fatal(err)
	}
	const message = `Cannot move prefix "bς/" to "b": the raw chunk file "bς/ς/x" would move to "bς/x", onto the note "bΣ/x".`
	_, err := s.PreviewMovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "bς/", NewPrefix: "b"})
	wantRefused(t, "preview", err, message)
	_, err = s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "bς/", NewPrefix: "b", OverwriteSlugs: []string{"bς/x"}})
	wantRefused(t, "move", err, message)
	want := map[string][]string{"bς/x": {"x"}, "bς/Σ/x": {"deep"}, "bς/ς/x": {"raw"}}
	if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, want) {
		t.Fatalf("chunks %v, want %v", got, want)
	}
}
