package admin

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The operator's re-index of named notes (LLM-1080), on the real schema: a
// reindex with ids indexes each named live note again at its current key,
// deletes nothing first, leaves every other key alone, and writes nothing
// for a named note that is not live (retired before the run, or deleted
// while the run embeds it), not even at its old key. Those ids, and an id
// that never was a note, are reported in skipped_ids.
func TestReindexOfNamedNotesDB(t *testing.T) {
	pool := testutil.ScratchDB(t, reindexSchema(t)...)
	ctx := context.Background()
	ids := map[string]int{}
	for _, n := range []struct{ slug, content string }{
		{"notes/a", "# A\n\nalpha fresh"},
		{"notes/b", "# B\n\nbeta fresh"},
		{"notes/c", "# C\n\ngamma fresh"},
		{"notes/retired", "# R\n\nretired"},
		{"notes/goes", "# G\n\ngoes away mid-run"},
		// Not indexed: context/ in a namespace that is no sim NPC's.
		{"context/soul", "# Soul\n\nthe soul"},
	} {
		var id int
		if err := pool.QueryRow(ctx,
			"INSERT INTO documents (namespace, slug, content, kind) VALUES ('ns', $1, $2, 'note') RETURNING id",
			n.slug, n.content).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids[n.slug] = id
	}
	for _, sql := range []string{
		`UPDATE documents SET deleted_at = now() WHERE slug = 'notes/retired'`,
		// Stale chunks at every key, so the test sees which were rewritten.
		`INSERT INTO memory_chunks (namespace, source_file, heading, chunk_text, embedding) VALUES
		    ('ns', 'notes/a', 'A', 'stale', '[0.1,0.2,0.3]'),
		    ('ns', 'notes/b', 'B', 'stale', '[0.1,0.2,0.3]'),
		    ('ns', 'notes/c', 'C', 'stale', '[0.1,0.2,0.3]'),
		    ('ns', 'raw/file', 'Raw', 'raw file', '[0.1,0.2,0.3]')`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	// The run goes on the test's goroutine, bounded by ctx, and the hook
	// uses ctx too: a hang fails the test at the deadline, and no worker is
	// left using the scratch database when it is dropped. The request's
	// parsing is checked in reindex_ids_test.go.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cfg := config.NewStore()
	cfg.Set("note_enrichment_enabled", "false")
	// notes/goes is deleted while the run embeds it.
	embedder := embedHook{hook: func(texts []string) {
		if strings.Contains(strings.Join(texts, " "), "goes away") {
			if _, err := pool.Exec(ctx,
				"UPDATE documents SET deleted_at = now() WHERE slug = 'notes/goes'"); err != nil {
				t.Error(err)
			}
		}
	}}
	mem := &memory.Service{DB: pool, Config: searchStore(), Embedder: embedder}
	rt := &ContentRoutes{Common: dbRoutes(pool).Common, Config: cfg, Memory: mem, Notes: &notes.Service{}}

	never := 999999
	progress := &reindexProgress{running: true, errors: []reindexError{}}
	rt.reindex.state = progress
	rt.runReindex(ctx, progress, 2, "", []int{
		ids["notes/a"], ids["notes/c"], ids["notes/retired"], ids["notes/goes"], never, ids["notes/a"], ids["context/soul"],
	})
	if ctx.Err() != nil {
		t.Fatal("reindex did not finish before the deadline")
	}
	res, ok := progress.result.(reindexResult)
	if !ok {
		t.Fatalf("result %+v", progress.result)
	}

	// The context/ note counts as indexed with 0 chunks, as in a full run.
	if res.ChunksDeleted != 0 || res.DocsIndexed != 3 || res.ChunksCreated != 2 || len(res.Errors) != 0 {
		t.Errorf("result %+v, want 0 deleted, 3 indexed, 2 chunks, no errors", res)
	}
	// The ids read found no live note for: the retired one and the one
	// that never was, in request order; then the one deleted mid-run.
	wantSkipped := []int{ids["notes/retired"], never, ids["notes/goes"]}
	if !reflect.DeepEqual(res.SkippedIDs, wantSkipped) {
		t.Errorf("skipped_ids %v, want %v", res.SkippedIDs, wantSkipped)
	}
	checks := []struct {
		key  string
		want []string
	}{
		{"notes/a", []string{"# A: # A\n\nalpha fresh"}}, // named: rewritten
		{"notes/c", []string{"# C: # C\n\ngamma fresh"}}, // named: rewritten
		{"notes/b", []string{"B: stale"}},                // not named: untouched
		{"raw/file", []string{"Raw: raw file"}},          // not a note: untouched
		{"notes/retired", nil},                           // not live: nothing written
		{"notes/goes", nil},                              // deleted mid-run: nothing written
		{"context/soul", nil},                            // path not indexed: nothing written
	}
	for _, c := range checks {
		got := chunkRows(t, pool, "ns", c.key)
		if len(got) != len(c.want) || (len(got) > 0 && !reflect.DeepEqual(got, c.want)) {
			t.Errorf("%s chunks %q, want %q", c.key, got, c.want)
		}
	}
}

// A full reindex deletes no chunks it cannot build again: those of a raw
// file, which has no note, stay. A note with nothing to index, for its path
// or its text, loses the chunks it has.
func TestReindexKeepsWhatItCannotRebuildDB(t *testing.T) {
	pool := testutil.ScratchDB(t, reindexSchema(t)...)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	seed(t, pool,
		`INSERT INTO documents (namespace, slug, content, kind) VALUES
		    ('ns', 'notes/a', E'# A\n\nalpha fresh', 'note'), ('ns', 'notes/blank', ' ', 'note'),
		    ('ns', 'context/soul', E'# Soul\n\nthe soul', 'context')`,
		`INSERT INTO memory_chunks (namespace, source_file, heading, chunk_text, embedding) VALUES
		    ('ns', 'Notes/A', 'A', 'stale', '[0.1,0.2,0.3]'),
		    ('ns', 'notes/blank', 'B', 'old text', '[0.1,0.2,0.3]'),
		    ('ns', 'context/soul', 'S', 'stale', '[0.1,0.2,0.3]'),
		    ('ns', 'raw/file', 'Raw', 'raw file', '[0.1,0.2,0.3]'),
		    ('gone', 'context/soul', 'Raw', 'another namespace', '[0.1,0.2,0.3]')`)
	cfg := config.NewStore()
	cfg.Set("note_enrichment_enabled", "false")
	mem := &memory.Service{DB: pool, Config: searchStore(), Embedder: embedHook{hook: func([]string) {}}}
	rt := &ContentRoutes{Common: dbRoutes(pool).Common, Config: cfg, Memory: mem, Notes: &notes.Service{}}
	progress := &reindexProgress{running: true, errors: []reindexError{}}
	rt.reindex.state = progress
	rt.runReindex(ctx, progress, 2, "", nil)
	res, ok := progress.result.(reindexResult)
	if !ok || res.ChunksDeleted != 2 || res.DocsIndexed != 2 || len(res.Errors) != 1 {
		t.Fatalf("result %+v", progress.result)
	}
	for _, c := range []struct{ namespace, key, want string }{
		{"ns", "notes/a", "# A: # A\n\nalpha fresh"},
		{"ns", "Notes/A", ""},
		{"ns", "notes/blank", ""},
		{"ns", "context/soul", ""},
		{"ns", "raw/file", "Raw: raw file"},
		{"gone", "context/soul", "Raw: another namespace"},
	} {
		if got := strings.Join(chunkRows(t, pool, c.namespace, c.key), "|"); got != c.want {
			t.Errorf("%s:%s chunks %q, want %q", c.namespace, c.key, got, c.want)
		}
	}
}
