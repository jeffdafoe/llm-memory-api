package cleanup

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run conversation retention against a real Postgres with a new owner
// at a retired conversation's key (LLM-1105). A key is a namespace and a
// slug matched without case. Once a note is deleted, its key is free: a new
// note can be saved there, or a raw file (chunks with no documents row)
// ingested there. Stage 1 deletes a conversation's chunks in the
// transaction that soft-deletes it, while the note is still live.
// Stage 2 (the tombstone) runs a retention window later, when the key may
// belong to someone else, so it must not touch chunks.
// testutil.ScratchDB says when they run.

func TestTombstoneLeavesTheNewOwnersChunks(t *testing.T) {
	pool := testutil.ScratchDB(t, retireSchema(t)...)
	ctx := context.Background()

	// a/x: a conversation soft-deleted 40 days ago (past the 31-day purge
	// window for retention 30); stage 1 took its chunks then. A new live
	// note has since been saved at the same key, with its own chunks.
	// a/y: the same, but a raw file was ingested at the key (in another
	// case: keys match without case), so its chunks have no documents row.
	// a/z: a live conversation past the retention window, with chunks:
	// stage 1 retires it tonight and its chunks go.
	exec(t, pool, `
        INSERT INTO documents (namespace, slug, content, kind, created_at, deleted_at, metadata)
        VALUES ('a', 'x', 'old session x', 'conversation', now() - interval '80 days', now() - interval '40 days', '{}'),
               ('a', 'y', 'old session y', 'conversation', now() - interval '80 days', now() - interval '40 days', '{}'),
               ('a', 'z', 'old session z', 'conversation', now() - interval '80 days', NULL, '{}');
        INSERT INTO documents (namespace, slug, content, kind) VALUES ('a', 'X', 'new note at x', 'note');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES
            ('a', 'X', 'new note one'), ('a', 'X', 'new note two'),
            ('a', 'Y', 'raw file one'),
            ('a', 'z', 'session z one');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('a', 2, 26);`)

	j := &Job{DB: pool, Config: storeOf(map[string]string{"conversation_retention_days": "30"}), Log: &recorder{}}
	wantChunks := map[string][]string{
		"a/X": {"new note one", "new note two"},
		"a/Y": {"raw file one"},
	}

	// The first pass retires z and makes x and y tombstones. The second
	// finds nothing left to do, and must still leave the new owners alone.
	for pass, want := range []map[string]any{
		{"softDeleted": 1, "purged": 2},
		{"softDeleted": 0, "purged": 0},
	} {
		summary, err := j.RetireConversations(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Collect the counts first, so a count missing from the summary
		// fails the test instead of being skipped.
		got := map[string]any{}
		for _, f := range summary {
			if _, ok := want[f.Key]; ok {
				got[f.Key] = f.Value
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("pass %d: summary %v, want %v", pass+1, got, want)
		}

		// The new note's chunks and the raw file's chunks are untouched;
		// the conversation stage 1 retired lost its chunks.
		if got := chunksByFile(t, pool); !reflect.DeepEqual(got, wantChunks) {
			t.Errorf("pass %d: chunks %v, want %v", pass+1, got, wantChunks)
		}
	}

	// Only z is credited back ("old session z", 13 bytes): the tombstones
	// were credited when they were soft-deleted, which the seed's usage
	// already reflects.
	wantLiveUsage(t, pool, "a", [2]int64{1, 13})

	// Both old sessions are tombstones; the new note and its text stay.
	var tombstones int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM documents
        WHERE slug IN ('x', 'y') AND content = '' AND metadata ? 'purged_at'`).Scan(&tombstones); err != nil {
		t.Fatal(err)
	}
	if tombstones != 2 {
		t.Errorf("tombstones %d, want 2", tombstones)
	}
	if got := liveNotes(t, pool); !reflect.DeepEqual(got, []string{"a/X"}) {
		t.Errorf("live notes %v, want [a/X]", got)
	}
}

// The retention age is the earlier of the client's session_date and
// created_at (LLM-1285). session_date comes from the client unchecked, so a
// date in the future must not keep an old conversation past its window; an
// earlier one, or a malformed one, still works as before.
func TestRetentionIgnoresAFutureSessionDate(t *testing.T) {
	pool := testutil.ScratchDB(t, retireSchema(t)...)
	ctx := context.Background()
	exec(t, pool, `
        INSERT INTO documents (namespace, slug, content, kind, created_at, metadata) VALUES
            ('a', 'old-future-date', 's', 'conversation', now() - interval '80 days', '{"session_date": "2099-01-01"}'),
            ('a', 'new-old-date', 's', 'conversation', now() - interval '2 days', '{"session_date": "2020-01-01"}'),
            ('a', 'old-bad-date', 's', 'conversation', now() - interval '80 days', '{"session_date": "not a date"}'),
            ('a', 'new-future-date', 's', 'conversation', now() - interval '2 days', '{"session_date": "2099-01-01"}'),
            ('a', 'new-no-date', 's', 'conversation', now() - interval '2 days', '{}');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('a', 5, 5);`)

	j := &Job{DB: pool, Config: storeOf(map[string]string{"conversation_retention_days": "30"}), Log: &recorder{}}
	if _, err := j.RetireConversations(ctx); err != nil {
		t.Fatal(err)
	}
	if got, want := liveNotes(t, pool), []string{"a/new-future-date", "a/new-no-date"}; !reflect.DeepEqual(got, want) {
		t.Errorf("live notes %v, want %v", got, want)
	}
}

// A save drops the server-owned metadata keys (LLM-1314). A client that
// sends purged_at with a conversation upload once kept the conversation's
// content past retention: stage 2 empties only a note with no purged_at,
// and a restore of a note with one was refused as purged (410). The save
// here is the one the memory-sync conversation upload makes: an upsert with
// the client's metadata as it came.
func TestClientPurgedAtDoesNotStopTheTombstone(t *testing.T) {
	pool := testutil.ScratchDB(t, retireSchema(t)...)
	ctx := context.Background()
	m := &memory.Service{DB: pool, Config: memoryStore(), Embedder: noEmbeddings{}}
	s := &notes.Service{DB: pool, Config: memoryStore(), Memory: m}

	const client, plain = "conversations/2026-01-01-client", "conversations/2026-01-01-plain"
	uploads := map[string]string{
		client: `{"session_id":"client","purged_at":"client says so","cognitive_type":"episodic","_enriched_at":"2099-01-01T00:00:00.000Z"}`,
		plain:  `{"session_id":"plain"}`,
	}
	for slug, meta := range uploads {
		_, err := s.Save(ctx, notes.SaveInput{
			Namespace: "a", Title: "t", Content: "session text", Slug: slug,
			Metadata: json.RawMessage(meta), Upsert: true,
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	// The stored row has only the client's own keys.
	var stored string
	if err := pool.QueryRow(ctx, `SELECT metadata::text FROM documents WHERE slug = $1`, client).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != `{"session_id": "client"}` {
		t.Errorf("stored metadata %s, want only session_id", stored)
	}

	j := &Job{DB: pool, Config: storeOf(map[string]string{"conversation_retention_days": "30"}), Log: &recorder{}}
	retire := func(want map[string]any) {
		t.Helper()
		summary, err := j.RetireConversations(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]any{}
		for _, f := range summary {
			if _, ok := want[f.Key]; ok {
				got[f.Key] = f.Value
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("summary %v, want %v", got, want)
		}
	}

	// Stage 1 soft-deletes both. Before the purge the note is not a
	// tombstone, so a restore brings it back; the next run retires it
	// again.
	exec(t, pool, `UPDATE documents SET created_at = now() - interval '80 days'`)
	retire(map[string]any{"softDeleted": 2, "purged": 0})
	if _, err := s.Restore(ctx, "a", client); err != nil {
		t.Fatalf("restore before the purge: %v", err)
	}
	retire(map[string]any{"softDeleted": 1, "purged": 0})

	// A retention window after the soft delete, stage 2 empties both and
	// sets its own purged_at. A restore is then refused as purged.
	exec(t, pool, `UPDATE documents SET deleted_at = now() - interval '40 days'`)
	retire(map[string]any{"softDeleted": 0, "purged": 2})
	var tombstones int
	err := pool.QueryRow(ctx, `SELECT count(*) FROM documents
        WHERE content = '' AND deleted_at IS NOT NULL
          AND (metadata->>'purged_at')::timestamptz > now() - interval '1 hour'`).Scan(&tombstones)
	if err != nil {
		t.Fatal(err)
	}
	if tombstones != 2 {
		t.Errorf("tombstones %d, want 2 (each emptied, with the server's purged_at)", tombstones)
	}
	for slug := range uploads {
		_, err := s.Restore(ctx, "a", slug)
		if status, _ := apierr.StatusAndCode(err); status != http.StatusGone {
			t.Errorf("restore of the tombstone %s: %v, want 410", slug, err)
		}
	}
}
