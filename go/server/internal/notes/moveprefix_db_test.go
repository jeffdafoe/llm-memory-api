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

// These run move_folder on a real Postgres, with the slug-case schema and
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
			pool := testutil.ScratchDB(t, slugCaseSchema)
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
		pool := testutil.ScratchDB(t, slugCaseSchema)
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
	pool := testutil.ScratchDBICU(t, "en-US", slugCaseSchema)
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
	pool := testutil.ScratchDB(t, slugCaseSchema)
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
