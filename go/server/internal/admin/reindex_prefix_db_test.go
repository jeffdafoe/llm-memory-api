package admin

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/enrichment"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

// The LLM-1033 deploy step, run against the real schema with enrichment on:
// a reindex scoped to context/people/ indexes a sim NPC's impressions so a
// recall-style search finds them, removes chunks a non-sim agent's person
// context should not have, leaves every other note's chunks alone, does not
// put back the chunks of a note deleted while the run embeds it, and sends
// no impression to the enrichment model.

// recordingEnricher passes each call to the real enricher and records the
// slug, so the test knows the reindex asked for the enrichment.
type recordingEnricher struct {
	next  *enrichment.Enricher
	mu    sync.Mutex
	slugs []string
}

func (r *recordingEnricher) Enrich(ctx context.Context, documentID int, namespace, slug, title, content string, metadata []byte) error {
	r.mu.Lock()
	r.slugs = append(r.slugs, namespace+":"+slug)
	r.mu.Unlock()
	return r.next.Enrich(ctx, documentID, namespace, slug, title, content, metadata)
}

func (r *recordingEnricher) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.slugs...)
}

// modelAgents stands in for the enrichment virtual agent: any lookup means
// a note went on toward a model call.
type modelAgents struct {
	mu      sync.Mutex
	lookups int
}

func (m *modelAgents) LoadAgent(ctx context.Context, name string) (*virtualagent.Agent, error) {
	m.mu.Lock()
	m.lookups++
	m.mu.Unlock()
	return nil, nil
}

func (m *modelAgents) Invoke(ctx context.Context, agentName string, opts virtualagent.InvokeOptions) (*virtualagent.InvokeResult, error) {
	return nil, nil
}

// embedHook answers every embedding call with one fixed vector, after
// running hook on the texts.
type embedHook struct {
	hook func(texts []string)
}

func (e embedHook) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	e.hook(texts)
	out := make([][]float64, len(texts))
	for i := range texts {
		out[i] = []float64{0.1, 0.2, 0.3}
	}
	return out, nil
}

// searchStore holds every key memory.Service.Search reads.
func searchStore() *config.Store {
	store := config.NewStore()
	for k, v := range map[string]string{
		"search_pool_multiplier": "3", "search_filename_boost": "0.15", "search_bm25_boost": "0.1",
		"search_min_similarity": "0", "search_access_boost_max": "0", "search_access_boost_window_days": "0",
		"search_conversation_weight": "0.7", "search_dream_weight": "1",
	} {
		store.Set(k, v)
	}
	for _, k := range []string{"task", "learning", "note", "reference", "instruction", "conversation", "dream",
		"semantic", "episodic", "procedural", "reflective"} {
		store.Set("search_decay_halflife_"+k, "0")
	}
	return store
}

// reindexSchema is fullSchema with the embedding stored as text and
// pgvector's <=> replaced by an operator on text that gives distance 0, so
// ingest and search run on plain Postgres.
func reindexSchema(t *testing.T) []string {
	t.Helper()
	schema := testutil.TextEmbeddings(t, fullSchema(t))
	return append(schema, `
CREATE FUNCTION fake_cosine_distance(text, text) RETURNS double precision
	LANGUAGE sql IMMUTABLE AS 'SELECT 0.0::double precision';
CREATE OPERATOR <=> (LEFTARG = text, RIGHTARG = text, FUNCTION = fake_cosine_distance);`)
}

func chunkRows(t *testing.T, pool *pgxpool.Pool, namespace, sourceFile string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		"SELECT COALESCE(heading, '') || ': ' || chunk_text FROM memory_chunks WHERE namespace = $1 AND source_file = $2 ORDER BY id",
		namespace, sourceFile)
	if err != nil {
		t.Fatal(err)
	}
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return texts
}

func TestScopedReindexOfImpressionsDB(t *testing.T) {
	pool := testutil.ScratchDB(t, reindexSchema(t)...)
	ctx := context.Background()
	for _, sql := range []string{
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (10, 'zbbs-hannah'), (11, 'wendy')`,
		`INSERT INTO agent_configuration (actor_id, dream_mode) VALUES (10, 'sim'), (11, 'companion')`,
		`INSERT INTO documents (namespace, slug, content, kind) VALUES
		    ('zbbs-hannah', 'context/people/abigail-hobbs', E'# Abigail Hobbs\n\nAbigail sells eggs.', 'context'),
		    ('zbbs-hannah', 'context/people/josiah-thorne', E'# Josiah Thorne\n\nThe blacksmith.\n\n## Lately\n\nHe paid for the bread in full.', 'context'),
		    ('zbbs-hannah', 'context/soul', E'# Soul\n\nI keep the bakery.', 'context'),
		    ('zbbs-hannah', 'notes/garden', E'# Garden\n\nbeans', 'note'),
		    ('wendy', 'context/people/jeff', E'# Jeff\n\nprefers short answers', 'context')`,
		// Chunks from before the run: a non-sim agent's person context
		// that should not have any, and an ordinary note.
		`INSERT INTO memory_chunks (namespace, source_file, heading, chunk_text, embedding) VALUES
		    ('wendy', 'context/people/jeff', 'Jeff', 'stale', '[0.1,0.2,0.3]'),
		    ('zbbs-hannah', 'notes/garden', 'Garden', 'beans', '[0.1,0.2,0.3]')`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	cfg := config.NewStore()
	cfg.Set("note_enrichment_enabled", "true")
	agents := &modelAgents{}
	enricher := &recordingEnricher{next: &enrichment.Enricher{DB: pool, Config: cfg, Agents: agents}}
	// The hook deletes Abigail's impression while the run embeds it, as a
	// note deleted during a long reindex.
	embedder := embedHook{hook: func(texts []string) {
		if strings.Contains(strings.Join(texts, " "), "Abigail") {
			if _, err := pool.Exec(context.Background(),
				"UPDATE documents SET deleted_at = now() WHERE slug = 'context/people/abigail-hobbs'"); err != nil {
				t.Error(err)
			}
		}
	}}
	mem := &memory.Service{DB: pool, Config: searchStore(), Embedder: embedder}
	rt := &ContentRoutes{Common: dbRoutes(pool).Common, Config: cfg, Memory: mem, Notes: &notes.Service{Enricher: enricher}}

	rec := httptest.NewRecorder()
	if err := rt.notesReindex(rec, request(`{"slug_prefix": "context/people/"}`)); err != nil || rec.Code != 200 {
		t.Fatalf("start: %d %s %v", rec.Code, rec.Body.String(), err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		rt.reindex.mu.Lock()
		running := rt.reindex.state.running
		result := rt.reindex.state.result
		rt.reindex.mu.Unlock()
		if !running {
			res, ok := result.(reindexResult)
			if !ok || len(res.Errors) != 0 || res.ChunksDeleted != 1 {
				t.Fatalf("result %+v", result)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reindex did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The sim impression is chunked by heading.
	want := []string{"# Josiah Thorne: # Josiah Thorne\n\nThe blacksmith.", "## Lately: ## Lately\n\nHe paid for the bread in full."}
	got := chunkRows(t, pool, "zbbs-hannah", "context/people/josiah-thorne")
	if len(got) != len(want) {
		t.Fatalf("josiah chunks %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("josiah chunk %d = %q, want %q", i, got[i], want[i])
		}
	}
	checks := []struct {
		namespace, slug string
		want            int
	}{
		{"zbbs-hannah", "context/people/abigail-hobbs", 0}, // deleted mid-run
		{"zbbs-hannah", "context/soul", 0},                 // not under the prefix, never indexed
		{"zbbs-hannah", "notes/garden", 1},                 // not under the prefix, untouched
		{"wendy", "context/people/jeff", 0},                // stale chunk removed, not indexed again
	}
	for _, c := range checks {
		if n := len(chunkRows(t, pool, c.namespace, c.slug)); n != c.want {
			t.Errorf("%s:%s has %d chunks, want %d", c.namespace, c.slug, n, c.want)
		}
	}
	if got := chunkRows(t, pool, "zbbs-hannah", "notes/garden"); len(got) == 1 && got[0] != "Garden: beans" {
		t.Errorf("notes/garden chunk changed: %q", got)
	}

	// The reindex writes chunks only: the impression keeps kind context.
	var kind string
	if err := pool.QueryRow(ctx, "SELECT kind FROM documents WHERE slug = 'context/people/josiah-thorne'").Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "context" {
		t.Errorf("kind = %q, want context", kind)
	}

	// With enrichment on, the run asks to enrich the impression (in the
	// background), and the enricher skips it as kind context before any
	// model lookup.
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(strings.Join(enricher.seen(), " "), "zbbs-hannah:context/people/josiah-thorne") {
		if time.Now().After(deadline) {
			t.Fatalf("the reindex did not ask to enrich the impression: %q", enricher.seen())
		}
		time.Sleep(10 * time.Millisecond)
	}
	agents.mu.Lock()
	lookups := agents.lookups
	agents.mu.Unlock()
	if lookups != 0 {
		t.Errorf("%d enrichment model lookups, want 0", lookups)
	}

	// Recall in the NPC's namespace finds the impression.
	res, err := mem.Search(ctx, memory.SearchInput{Query: "blacksmith bread", Namespace: "zbbs-hannah", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range res.Results {
		if r.SourceFile == "context/people/josiah-thorne" {
			found = true
		}
		if strings.HasPrefix(r.SourceFile, "context/people/abigail") || r.SourceFile == "context/soul" {
			t.Errorf("search returned %s", r.SourceFile)
		}
	}
	if !found {
		t.Errorf("search did not find the impression: %+v", res.Results)
	}
}
