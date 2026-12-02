package notes

import (
	"context"
	"reflect"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// Note chunks and raw-file chunks share one key, (namespace,
// LOWER(source_file)): every reader takes all chunks at a note's key as the
// note's. A note move onto the key of a raw file (chunks with no live note)
// would make the raw file's chunks part of the moved note, so Move refuses
// it with a 409, the rule move_folder has (checkLandingOnStationaryRaw).
// These run on a real Postgres, with the slug-case schema.

const moveRawSeed = `
    INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'a/x', 'note');
    INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'a/x', 'note');
`

func TestMoveRefusesALandingOnARawFile(t *testing.T) {
	for _, c := range []struct {
		name, seed string
		in         MoveInput
		message    string
	}{
		{
			name:    "same namespace",
			seed:    `INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'b/x', 'raw');`,
			in:      MoveInput{Namespace: "ns", Slug: "a/x", NewSlug: "b/x"},
			message: `Target slug holds a raw chunk file: ns/b/x`,
		},
		// The key is LOWER(source_file), so a raw file spelled in another
		// case is at the same key. The message names it as stored.
		{
			name:    "raw file in another case",
			seed:    `INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'B/X', 'raw');`,
			in:      MoveInput{Namespace: "ns", Slug: "a/x", NewSlug: "b/x"},
			message: `Target slug holds a raw chunk file: ns/B/X`,
		},
		{
			name:    "other namespace",
			seed:    `INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('other', 'b/x', 'raw');`,
			in:      MoveInput{Namespace: "ns", Slug: "a/x", NewSlug: "b/x", NewNamespace: "other"},
			message: `Target slug holds a raw chunk file: other/b/x`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, slugCaseSchema)
			s := newDeletedCopiesService(pool)
			ctx := context.Background()
			if _, err := pool.Exec(ctx, moveRawSeed+c.seed); err != nil {
				t.Fatal(err)
			}
			wantNs := chunkTextsByFile(t, pool, "ns")
			wantOther := chunkTextsByFile(t, pool, "other")
			_, err := s.Move(ctx, c.in)
			wantRefused(t, "move", err, c.message)
			if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{"a/x"}) {
				t.Errorf("live notes in ns %v, want [a/x]", got)
			}
			if got := liveSlugs(t, pool, "other"); len(got) != 0 {
				t.Errorf("live notes in other %v, want none", got)
			}
			if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, wantNs) {
				t.Errorf("chunks in ns %v, want %v", got, wantNs)
			}
			if got := chunkTextsByFile(t, pool, "other"); !reflect.DeepEqual(got, wantOther) {
				t.Errorf("chunks in other %v, want %v", got, wantOther)
			}
		})
	}
}

// A move to a free key still works, and so does a rename that changes only
// the case: the chunks at the target key are then the note's own.
func TestMoveToAKeyWithNoRawFile(t *testing.T) {
	for _, c := range []struct {
		name   string
		in     MoveInput
		wantNs map[string][]string
	}{
		{
			name:   "free key",
			in:     MoveInput{Namespace: "ns", Slug: "a/x", NewSlug: "c/x"},
			wantNs: map[string][]string{"c/x": {"note"}, "b/x": {"raw"}},
		},
		{
			name:   "case only",
			in:     MoveInput{Namespace: "ns", Slug: "a/x", NewSlug: "A/X"},
			wantNs: map[string][]string{"A/X": {"note"}, "b/x": {"raw"}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, slugCaseSchema)
			s := newDeletedCopiesService(pool)
			ctx := context.Background()
			if _, err := pool.Exec(ctx, moveRawSeed+
				`INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'b/x', 'raw');`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Move(ctx, c.in); err != nil {
				t.Fatalf("move: %v", err)
			}
			if got := liveSlugs(t, pool, "ns"); !reflect.DeepEqual(got, []string{c.in.NewSlug}) {
				t.Errorf("live notes %v, want [%s]", got, c.in.NewSlug)
			}
			if got := chunkTextsByFile(t, pool, "ns"); !reflect.DeepEqual(got, c.wantNs) {
				t.Errorf("chunks %v, want %v", got, c.wantNs)
			}
		})
	}
}
