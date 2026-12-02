package memory

import (
	"context"
	"net/http"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/dockind"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These tests cover LLM-1033: a dedicated sim NPC's impressions
// (context/people/<person> in a namespace whose agent has dream_mode 'sim')
// are indexed and found by a recall-style search, and every other context/
// note stays out of search.

// simSearchSchema has what ingest and Search read: memory_chunks with its
// full-text column and trigger, the documents columns the scoring joins
// (kind as the notes service sets it), and the two agent tables policyFor
// reads. pgvector's <=> is replaced by an operator on text that gives
// distance 0, so the tests run on plain Postgres; they check which notes
// come back, not how they rank.
const simSearchSchema = `
CREATE TABLE memory_chunks (
	id serial PRIMARY KEY,
	namespace text NOT NULL,
	source_file text NOT NULL,
	heading text,
	chunk_text text NOT NULL,
	embedding text,
	tsv tsvector
);
CREATE FUNCTION memory_chunks_tsv_trigger() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	NEW.tsv := to_tsvector('english', NEW.chunk_text);
	RETURN NEW;
END $$;
CREATE TRIGGER trg_memory_chunks_tsv BEFORE INSERT OR UPDATE OF chunk_text ON memory_chunks
	FOR EACH ROW EXECUTE FUNCTION memory_chunks_tsv_trigger();
CREATE FUNCTION fake_cosine_distance(text, text) RETURNS double precision
	LANGUAGE sql IMMUTABLE AS 'SELECT 0.0::double precision';
CREATE OPERATOR <=> (LEFTARG = text, RIGHTARG = text, FUNCTION = fake_cosine_distance);
CREATE TABLE documents (
	id serial PRIMARY KEY,
	namespace text NOT NULL,
	slug text NOT NULL,
	content text NOT NULL,
	kind text NOT NULL DEFAULT 'note',
	metadata jsonb,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz,
	last_accessed timestamptz,
	deleted_at timestamptz
);
CREATE TABLE actors (
	id serial PRIMARY KEY,
	name text NOT NULL
);
CREATE TABLE agent_configuration (
	actor_id integer PRIMARY KEY REFERENCES actors (id),
	dream_mode text NOT NULL DEFAULT 'none'
)`

// searchConfigStore holds every key loadSearchConfig reads: the shipped
// defaults, with no decay, no floor and no access boost.
func searchConfigStore() *config.Store {
	store := config.NewStore()
	values := map[string]string{
		"search_pool_multiplier":          "3",
		"search_filename_boost":           "0.15",
		"search_bm25_boost":               "0.1",
		"search_min_similarity":           "0",
		"search_access_boost_max":         "0",
		"search_access_boost_window_days": "0",
		"search_conversation_weight":      "0.7",
		"search_dream_weight":             "1",
	}
	for k, v := range values {
		store.Set(k, v)
	}
	for _, k := range decayKinds {
		store.Set("search_decay_halflife_"+k, "0")
	}
	for _, k := range cognitiveTypes {
		store.Set("search_decay_halflife_"+k, "0")
	}
	return store
}

func seedAgent(t *testing.T, pool *pgxpool.Pool, name, dreamMode string) {
	t.Helper()
	exec(t, pool, `WITH a AS (INSERT INTO actors (name) VALUES ($1) RETURNING id)
		INSERT INTO agent_configuration (actor_id, dream_mode) SELECT id, $2 FROM a`, name, dreamMode)
}

func seedNote(t *testing.T, pool *pgxpool.Pool, namespace, slug, content string) int {
	t.Helper()
	var id int
	if err := pool.QueryRow(context.Background(),
		"INSERT INTO documents (namespace, slug, content, kind) VALUES ($1, $2, $3, $4) RETURNING id",
		namespace, slug, content, dockind.Of(slug)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func chunkCount(t *testing.T, pool *pgxpool.Pool, namespace, sourceFile string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		"SELECT count(*) FROM memory_chunks WHERE namespace = $1 AND source_file = $2",
		namespace, sourceFile).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// recall runs Search the way salem's recall tool does for a dedicated NPC:
// the NPC's own namespace, no slug prefix. It returns "namespace:slug" for
// each hit.
func recall(t *testing.T, s *Service, namespace, query string) []string {
	t.Helper()
	res, err := s.Search(context.Background(), SearchInput{Query: query, Namespace: namespace, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var hits []string
	for _, r := range res.Results {
		hits = append(hits, r.Namespace+":"+r.SourceFile)
	}
	sort.Strings(hits)
	return hits
}

func TestSimImpressionsAreIndexedAndRecalled(t *testing.T) {
	pool := testutil.ScratchDB(t, simSearchSchema)
	seedAgent(t, pool, "zbbs-hannah", "sim")
	seedAgent(t, pool, "zbbs-josiah", "sim")
	seedAgent(t, pool, "wendy", "companion")
	seedAgent(t, pool, "salem-vendor", "sim-shared")
	s := &Service{DB: pool, Config: searchConfigStore(), Embedder: fixedEmbedder{}}
	ctx := context.Background()

	impression := "# Josiah Thorne\n\nThe blacksmith. Gruff.\n\n## Lately\n\nHe paid for the bread in full."
	notes := []struct {
		namespace, slug string
		indexed         bool
	}{
		// A dedicated sim NPC's impressions: indexed.
		{"zbbs-hannah", "context/people/josiah-thorne", true},
		{"zbbs-josiah", "context/people/hannah-boggs", true},
		// Its soul is injected whole: not indexed. Nor is any other
		// context/ folder in a sim namespace.
		{"zbbs-hannah", "context/soul", false},
		{"zbbs-hannah", "context/plans/today", false},
		// A non-sim agent's mail and chat person context, and its soul:
		// not indexed.
		{"wendy", "context/people/josiah-thorne", false},
		{"wendy", "context/soul", false},
		// A sim-shared agent's top-level context/people is not a
		// villager's impression: not indexed.
		{"salem-vendor", "context/people/josiah-thorne", false},
		// A namespace no agent owns: not indexed.
		{"orphan", "context/people/josiah-thorne", false},
		// A shared villager's impression is an ordinary note, indexed as
		// before.
		{"salem-vendor", "lewis-walker/context/people/josiah-thorne", true},
	}
	for i, n := range notes {
		// The notes service indexes a saved note with IngestDocument; the
		// REST ingest route writes a raw file with Ingest. Both paths must
		// apply the rule. A raw file goes to a key with no note, since a
		// live note owns its key (LLM-1080).
		var err error
		if i%2 == 0 {
			id := seedNote(t, pool, n.namespace, n.slug, impression)
			_, err = s.IngestDocument(ctx, id, n.namespace, n.slug, impression)
		} else {
			_, err = s.Ingest(ctx, n.namespace, n.slug, impression)
		}
		if err != nil {
			t.Fatalf("%s:%s: %v", n.namespace, n.slug, err)
		}
		got := chunkCount(t, pool, n.namespace, n.slug)
		// Indexed means chunked by heading: one chunk per section.
		if n.indexed && got != 2 {
			t.Errorf("%s:%s got %d chunks, want 2 (one per heading)", n.namespace, n.slug, got)
		}
		if !n.indexed && got != 0 {
			t.Errorf("%s:%s got %d chunks, want none", n.namespace, n.slug, got)
		}
	}

	// Each NPC's recall finds its own impression and nothing from another
	// namespace, though the other NPC's impression holds the same words.
	cases := map[string][]string{
		"zbbs-hannah": {"zbbs-hannah:context/people/josiah-thorne"},
		"zbbs-josiah": {"zbbs-josiah:context/people/hannah-boggs"},
		"wendy":       nil,
	}
	for namespace, want := range cases {
		got := recall(t, s, namespace, "blacksmith bread")
		if len(got) != len(want) {
			t.Errorf("recall in %s = %q, want %q", namespace, got, want)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("recall in %s = %q, want %q", namespace, got, want)
			}
		}
	}
}

// The agent decides the rule, so a change to its dream mode while a
// re-index is embedding is a change of policy: the write transaction sees
// it and writes nothing for an agent that is no longer a sim NPC.
// Both the guarded IngestDocument (a save, a reindex) and the plain Ingest
// (the REST ingest route) make that check.
func TestSimImpressionNotWrittenWhenTheAgentStopsBeingSimMidIngest(t *testing.T) {
	for _, guarded := range []bool{true, false} {
		pool := testutil.ScratchDB(t, simSearchSchema)
		seedAgent(t, pool, "zbbs-hannah", "sim")
		content := "# Josiah Thorne\n\nThe blacksmith."
		// The plain Ingest writes a raw file, at a key with no note: a live
		// note owns its key (LLM-1080).
		id := 0
		if guarded {
			id = seedNote(t, pool, "zbbs-hannah", "context/people/josiah-thorne", content)
		}
		var once sync.Once
		s := &Service{DB: pool, Embedder: duringEmbed{hook: func() {
			once.Do(func() {
				exec(t, pool, "UPDATE agent_configuration SET dream_mode = 'companion'")
			})
		}}}

		var err error
		if guarded {
			_, err = s.IngestDocument(context.Background(), id, "zbbs-hannah", "context/people/josiah-thorne", content)
		} else {
			_, err = s.Ingest(context.Background(), "zbbs-hannah", "context/people/josiah-thorne", content)
		}
		if err != nil {
			t.Fatal(err)
		}
		if n := chunkCount(t, pool, "zbbs-hannah", "context/people/josiah-thorne"); n != 0 {
			t.Errorf("guarded=%v: %d chunks written for an agent that is no longer a sim NPC", guarded, n)
		}
	}
}

// The same change of policy for a raw ingest at a live impression's key
// (LLM-1080): it writes nothing, as above, and answers 409 NOTE_OWNS_KEY
// as the write path would, and the impression's chunks stay as they were.
func TestRawIngestAtAnImpressionWhenTheAgentStopsBeingSimMidIngest(t *testing.T) {
	pool := testutil.ScratchDB(t, simSearchSchema)
	seedAgent(t, pool, "zbbs-hannah", "sim")
	seedNote(t, pool, "zbbs-hannah", "context/people/josiah-thorne", "# Josiah Thorne\n\nThe blacksmith.")
	exec(t, pool, "INSERT INTO memory_chunks (namespace, source_file, heading, chunk_text) VALUES ('zbbs-hannah', 'context/people/josiah-thorne', 'Josiah Thorne', 'the note')")
	var once sync.Once
	s := &Service{DB: pool, Embedder: duringEmbed{hook: func() {
		once.Do(func() {
			exec(t, pool, "UPDATE agent_configuration SET dream_mode = 'companion'")
		})
	}}}

	_, err := s.Ingest(context.Background(), "zbbs-hannah", "context/people/josiah-thorne", "# Raw\n\nraw text")
	if status, code := apierr.StatusAndCode(err); err == nil || status != http.StatusConflict || code != "NOTE_OWNS_KEY" {
		t.Fatalf("err = %v, want 409 NOTE_OWNS_KEY", err)
	}
	if n := chunkCount(t, pool, "zbbs-hannah", "context/people/josiah-thorne"); n != 1 {
		t.Errorf("%d chunks, want the impression's 1 unchanged", n)
	}
}

// The final check holds the agent's configuration row until the chunks
// commit: a dream mode change that starts after the check waits for the
// commit, so a cleanup that runs after the change sees the chunks.
//
// The test holds the ingest's own advisory lock from another connection,
// so the ingest stops after its final check and before it writes. A mode
// change started then must wait until the ingest commits.
func TestSimModeChangeWaitsForTheChunkWrite(t *testing.T) {
	pool := testutil.ScratchDB(t, simSearchSchema)
	seedAgent(t, pool, "zbbs-hannah", "sim")
	content := "# Josiah Thorne\n\nThe blacksmith."
	id := seedNote(t, pool, "zbbs-hannah", "context/people/josiah-thorne", content)
	s := &Service{DB: pool, Embedder: fixedEmbedder{}}
	ctx := context.Background()

	holder, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	// The same key ingestOnce takes: the namespace, "/", the lowercased
	// source file.
	if _, err := holder.Exec(ctx, "SELECT pg_advisory_lock($1, hashtext('zbbs-hannah/context/people/josiah-thorne'))", ingestLockClass); err != nil {
		t.Fatal(err)
	}

	ingested := make(chan error, 1)
	go func() {
		_, err := s.IngestDocument(ctx, id, "zbbs-hannah", "context/people/josiah-thorne", content)
		ingested <- err
	}()
	// Wait until the ingest is blocked on the advisory lock, which it takes
	// after the final check.
	waitFor(t, pool, "SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())")

	changed := make(chan error, 1)
	go func() {
		_, err := pool.Exec(ctx, "UPDATE agent_configuration SET dream_mode = 'companion'")
		changed <- err
	}()
	// The mode change must be waiting on the row the ingest holds.
	waitFor(t, pool, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'UPDATE agent_configuration%'")
	select {
	case err := <-changed:
		t.Fatalf("mode change finished while the ingest held the agent row: %v", err)
	default:
	}

	if _, err := holder.Exec(ctx, "SELECT pg_advisory_unlock($1, hashtext('zbbs-hannah/context/people/josiah-thorne'))", ingestLockClass); err != nil {
		t.Fatal(err)
	}
	if err := <-ingested; err != nil {
		t.Fatal(err)
	}
	if err := <-changed; err != nil {
		t.Fatal(err)
	}
	// The ingest saw sim and wrote its chunks before the change committed.
	if n := chunkCount(t, pool, "zbbs-hannah", "context/people/josiah-thorne"); n != 1 {
		t.Errorf("%d chunks, want 1", n)
	}
}

// waitFor polls a count query until it is above 0, or fails after 5 s.
func waitFor(t *testing.T, pool *pgxpool.Pool, query string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		if err := pool.QueryRow(context.Background(), query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", query)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
