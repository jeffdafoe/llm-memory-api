package cleanup

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run a request between the decay cleanup's candidate query and the
// retire, on the notes and memory services, and check that the retire
// re-checks the decay condition on the note as the request left it: a
// request that made the note young again keeps it live, with its chunks and
// its usage. testutil.ScratchDB says when they run.

// rescueSchema is retireSchema plus what the notes service's read, edit and
// restore and the memory service's keyword search also use: actors (a
// note's created_by), agent_configuration (the storage quota), and the tsv
// column the keyword search matches, filled by a trigger as in production.
// The <=> operator is a stand-in for pgvector's; the search here never gets
// a query vector, so it does not run.
const rescueSchema = retireSchema + `
CREATE TABLE actors (id serial PRIMARY KEY, name text NOT NULL);
CREATE TABLE agent_configuration (actor_id integer PRIMARY KEY, storage_quota bigint);
ALTER TABLE memory_chunks ADD COLUMN tsv tsvector;
CREATE FUNCTION memory_chunks_tsv_trigger() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	NEW.tsv := to_tsvector('english', NEW.chunk_text);
	RETURN NEW;
END $$;
CREATE TRIGGER trg_memory_chunks_tsv BEFORE INSERT OR UPDATE OF chunk_text ON memory_chunks
	FOR EACH ROW EXECUTE FUNCTION memory_chunks_tsv_trigger();
CREATE FUNCTION fake_cosine_distance(text, text) RETURNS double precision
	LANGUAGE sql IMMUTABLE STRICT AS 'SELECT 0.5::double precision';
CREATE OPERATOR <=> (LEFTARG = text, RIGHTARG = text, FUNCTION = fake_cosine_distance);`

// noEmbeddings fails every embeddings request, as a provider outage does:
// search falls back to its keyword search, and a re-index writes its chunks
// without embeddings. Neither needs a vector column then.
type noEmbeddings struct{}

func (noEmbeddings) Embed(context.Context, []string) ([][]float64, error) {
	return nil, errors.New("embeddings are off in this test")
}

// memoryStore is the config the memory service's search and ingest read.
// The search decay is off, so it ranks without it; the cleanup's own decay
// config is decayNotesOnly.
func memoryStore() *config.Store {
	store := config.NewStore()
	for k, v := range map[string]string{
		"search_pool_multiplier": "3", "search_filename_boost": "0.15", "search_bm25_boost": "0.1",
		"search_min_similarity": "0", "search_access_boost_max": "0", "search_access_boost_window_days": "0",
		"search_conversation_weight": "0.7", "search_dream_weight": "1", "embedding_timeout_seconds": "1",
		"note_maximum_size": "512000",
	} {
		store.Set(k, v)
	}
	for _, k := range []string{"task", "learning", "note", "reference", "instruction", "conversation", "dream",
		"semantic", "episodic", "procedural", "reflective"} {
		store.Set("search_decay_halflife_"+k, "0")
	}
	return store
}

// waitFor polls cond until it holds, or fails the test after 5 seconds. The
// services do part of a request's work after it returns, on another
// goroutine (the last_accessed stamp, the re-index, the chunk delete, the
// usage counters); the retire must not start before that work lands, or the
// test would check a race and not the retire.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stamped reports whether the seeded note's last_accessed is set.
func stamped(t *testing.T, pool *pgxpool.Pool) bool {
	t.Helper()
	var set bool
	if err := pool.QueryRow(context.Background(), "SELECT last_accessed IS NOT NULL FROM documents WHERE slug = 'notes/old'").Scan(&set); err != nil {
		t.Fatal(err)
	}
	return set
}

// noteState is everything the retire could change: the live notes, every
// chunk and every namespace's usage counters.
type noteState struct {
	live   []string
	chunks map[string][]string
	usage  map[string][2]int64
}

func stateOf(t *testing.T, pool *pgxpool.Pool) noteState {
	t.Helper()
	s := noteState{live: liveNotes(t, pool), chunks: chunksByFile(t, pool), usage: map[string][2]int64{}}
	for _, namespace := range []string{"ns", "other"} {
		s.usage[namespace] = usageOf(context.Background(), t, pool, namespace)
	}
	return s
}

// A candidate that a request made ineligible between the candidate query
// and the retire is not retired: the retire's UPDATE re-checks the decay
// condition on the row as the request left it. The note stays live where
// the request left it, with its chunks and its usage, and the run neither
// counts it nor logs it as deleted. A touch rescues a note only when it
// makes the condition false; with a one-day half-life each touch here
// does. Before the re-check, each of these notes was retired.
func TestDecayRescuesANoteTouchedSinceTheCandidateQuery(t *testing.T) {
	for _, c := range []struct {
		name string
		// config is the cleanup's config; nil is decayNotesOnly.
		config map[string]string
		// touch runs the request on the services and waits for its
		// background work.
		touch   func(t *testing.T, pool *pgxpool.Pool, s *notes.Service, m *memory.Service)
		wantLog string // the decay-rescued line's key
		// wantChunks is where the note's chunks are after the touch; the
		// retire must leave them there.
		wantChunks string
		wantUsage  map[string][2]int64
	}{
		{
			// An edit sets updated_at. The notes service's edit also reads
			// the note (which stamps last_accessed) and re-indexes it; the
			// test waits for both.
			name: "edit",
			touch: func(t *testing.T, pool *pgxpool.Pool, s *notes.Service, _ *memory.Service) {
				newText := "new text"
				if _, err := s.Edit(context.Background(), notes.EditInput{Namespace: "ns", Slug: "notes/old", OldString: "old text", NewString: &newText}); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "the re-index", func() bool {
					chunks := chunksByFile(t, pool)["ns/notes/old"]
					return len(chunks) > 0 && !reflect.DeepEqual(chunks, []string{"note one", "note two"})
				})
				waitFor(t, "the last_accessed stamp", func() bool { return stamped(t, pool) })
			},
			wantLog:    `{"namespace":"ns","slug":"notes/old"}`,
			wantChunks: "ns/notes/old",
			wantUsage:  map[string][2]int64{"ns": {1, 8}},
		},
		{
			// A search that returns the note stamps its last_accessed.
			name: "read through search",
			touch: func(t *testing.T, pool *pgxpool.Pool, _ *notes.Service, m *memory.Service) {
				found, err := m.Search(context.Background(), memory.SearchInput{Query: "note", Namespace: "ns", Limit: 10})
				if err != nil {
					t.Fatal(err)
				}
				if len(found.Results) == 0 || found.Results[0].SourceFile != "notes/old" {
					t.Fatalf("the search did not return the note: %+v", found.Results)
				}
				waitFor(t, "the last_accessed stamp", func() bool { return stamped(t, pool) })
			},
			wantLog:    `{"namespace":"ns","slug":"notes/old"}`,
			wantChunks: "ns/notes/old",
			wantUsage:  map[string][2]int64{"ns": {1, 8}},
		},
		{
			// A move sets updated_at. The rescued note is logged at its new
			// key.
			name: "move_note",
			touch: func(t *testing.T, pool *pgxpool.Pool, s *notes.Service, _ *memory.Service) {
				if _, err := s.Move(context.Background(), notes.MoveInput{Namespace: "ns", Slug: "notes/old", NewSlug: "notes/new"}); err != nil {
					t.Fatal(err)
				}
				movedChunks(t, pool, "ns/notes/new")
			},
			wantLog:    `{"namespace":"ns","slug":"notes/new"}`,
			wantChunks: "ns/notes/new",
			wantUsage:  map[string][2]int64{"ns": {1, 8}},
		},
		{
			name: "move_note to another namespace",
			touch: func(t *testing.T, pool *pgxpool.Pool, s *notes.Service, _ *memory.Service) {
				if _, err := s.Move(context.Background(), notes.MoveInput{Namespace: "ns", Slug: "notes/old", NewSlug: "notes/new", NewNamespace: "other"}); err != nil {
					t.Fatal(err)
				}
				movedChunks(t, pool, "other/notes/new")
				waitUsage(t, pool, "other", [2]int64{1, 8})
				waitUsage(t, pool, "ns", [2]int64{0, 0})
			},
			wantLog:    `{"namespace":"other","slug":"notes/new"}`,
			wantChunks: "other/notes/new",
			wantUsage:  map[string][2]int64{"ns": {0, 0}, "other": {1, 8}},
		},
		{
			// Enrichment sets metadata.cognitive_type and no age field. As
			// episodic the note leaves the note rule (whose condition
			// excludes episodic and reflective), and the episodic rule is off
			// in decayNotesOnly. This is the enrichment service's own
			// statement; the service needs a model to classify the note.
			name: "enrichment to a type that does not decay",
			touch: func(t *testing.T, pool *pgxpool.Pool, _ *notes.Service, _ *memory.Service) {
				exec(t, pool, enrichSQL("episodic"))
			},
			wantLog:    `{"namespace":"ns","slug":"notes/old"}`,
			wantChunks: "ns/notes/old",
			wantUsage:  map[string][2]int64{"ns": {1, 8}},
		},
		{
			// The episodic rule is on here, with a 100-year half-life. The
			// ten-year-old note meets the one-day note rule, but not the
			// episodic rule it falls under once enriched.
			name:   "enrichment to a type with a longer half-life",
			config: withHalfLife("search_decay_halflife_episodic", "36500"),
			touch: func(t *testing.T, pool *pgxpool.Pool, _ *notes.Service, _ *memory.Service) {
				exec(t, pool, enrichSQL("episodic"))
			},
			wantLog:    `{"namespace":"ns","slug":"notes/old"}`,
			wantChunks: "ns/notes/old",
			wantUsage:  map[string][2]int64{"ns": {1, 8}},
		},
		{
			name: "move_folder",
			touch: func(t *testing.T, pool *pgxpool.Pool, s *notes.Service, _ *memory.Service) {
				if _, err := s.MovePrefix(context.Background(), notes.MovePrefixInput{Namespace: "ns", OldPrefix: "notes/", NewPrefix: "archive/"}); err != nil {
					t.Fatal(err)
				}
				movedChunks(t, pool, "ns/archive/old")
			},
			wantLog:    `{"namespace":"ns","slug":"archive/old"}`,
			wantChunks: "ns/archive/old",
			wantUsage:  map[string][2]int64{"ns": {1, 8}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, rescueSchema)
			exec(t, pool, retireSeed+`
                INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 1, 8);`)
			var id int
			if err := pool.QueryRow(context.Background(), "SELECT id FROM documents").Scan(&id); err != nil {
				t.Fatal(err)
			}
			m := &memory.Service{DB: pool, Config: memoryStore(), Embedder: noEmbeddings{}}
			s := &notes.Service{DB: pool, Config: memoryStore(), Memory: m}
			rec := &recorder{}
			var before noteState
			cfg := decayNotesOnly
			if c.config != nil {
				cfg = c.config
			}
			j := &Job{DB: &hookDB{DB: pool, between: func() {
				c.touch(t, pool, s, m)
				before = stateOf(t, pool)
			}}, Config: storeOf(cfg), Log: rec}

			result, err := j.RunDecayCleanup(context.Background())
			if err != nil {
				t.Fatal(err)
			}

			if got := result[0]; got.Key != "deleted" || got.Value != 0 {
				t.Errorf("result %v, want deleted 0", result)
			}
			if got := decayDeleted(t, rec); got != nil {
				t.Errorf("decay-deleted %v, want none", got)
			}
			if got := decayRescued(t, rec); !reflect.DeepEqual(got, []string{c.wantLog}) {
				t.Errorf("decay-rescued %v, want %v", got, c.wantLog)
			}
			var live bool
			if err := pool.QueryRow(context.Background(), "SELECT deleted_at IS NULL FROM documents WHERE id = $1", id).Scan(&live); err != nil {
				t.Fatal(err)
			}
			if !live {
				t.Error("the note was retired")
			}
			after := stateOf(t, pool)
			if !reflect.DeepEqual(after, before) {
				t.Errorf("the retire changed the state\n got %+v\nwant %+v", after, before)
			}
			if len(after.chunks[c.wantChunks]) == 0 {
				t.Errorf("no chunks at %s: %v", c.wantChunks, after.chunks)
			}
			for namespace, want := range c.wantUsage {
				if got := after.usage[namespace]; got != want {
					t.Errorf("usage of %s %v, want %v", namespace, got, want)
				}
			}
		})
	}
}

// A candidate nobody touched between the candidate query and the retire is
// still retired: the re-check runs at the retire's NOW(), later than the
// candidate query's, so the note is only older. Its chunks are deleted and
// its size credited back.
func TestDecayRetiresAnUntouchedCandidate(t *testing.T) {
	pool := testutil.ScratchDB(t, rescueSchema)
	exec(t, pool, retireSeed+`
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 1, 8);`)
	rec := &recorder{}
	j := &Job{DB: pool, Config: storeOf(decayNotesOnly), Log: rec}

	result, err := j.RunDecayCleanup(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if got := result[0]; got.Key != "deleted" || got.Value != 1 {
		t.Errorf("result %v, want deleted 1", result)
	}
	if got := decayDeleted(t, rec); !reflect.DeepEqual(got, []string{`{"namespace":"ns","slug":"notes/old"}`}) {
		t.Errorf("decay-deleted %v", got)
	}
	if got := decayRescued(t, rec); got != nil {
		t.Errorf("decay-rescued %v, want none", got)
	}
	want := noteState{chunks: map[string][]string{}, usage: map[string][2]int64{"ns": {0, 0}, "other": {0, 0}}}
	if got := stateOf(t, pool); !reflect.DeepEqual(got, want) {
		t.Errorf("state %+v, want %+v", got, want)
	}
}

// A note deleted and restored between the candidate query and the retire is
// retired. The restore clears deleted_at on the same row and leaves
// created_at, updated_at and last_accessed as they were, so the note still
// meets the decay condition, as it would at the next run. Its chunks went
// at the delete and a restore does not re-index, so the retire deletes none;
// the restore's usage is credited back.
func TestDecayRetiresANoteRestoredSinceTheCandidateQuery(t *testing.T) {
	pool := testutil.ScratchDB(t, rescueSchema)
	exec(t, pool, retireSeed+`
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 1, 8);`)
	m := &memory.Service{DB: pool, Config: memoryStore(), Embedder: noEmbeddings{}}
	s := &notes.Service{DB: pool, Config: memoryStore(), Memory: m}
	rec := &recorder{}
	j := &Job{DB: &hookDB{DB: pool, between: func() {
		if _, err := s.Delete(context.Background(), "ns", "notes/old", nil); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the delete's chunk delete", func() bool { return len(chunksByFile(t, pool)) == 0 })
		waitUsage(t, pool, "ns", [2]int64{0, 0})
		if _, err := s.Restore(context.Background(), "ns", "notes/old"); err != nil {
			t.Fatal(err)
		}
		waitUsage(t, pool, "ns", [2]int64{1, 8})
	}}, Config: storeOf(decayNotesOnly), Log: rec}

	result, err := j.RunDecayCleanup(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if got := result[0]; got.Key != "deleted" || got.Value != 1 {
		t.Errorf("result %v, want deleted 1", result)
	}
	if got := decayDeleted(t, rec); !reflect.DeepEqual(got, []string{`{"namespace":"ns","slug":"notes/old"}`}) {
		t.Errorf("decay-deleted %v", got)
	}
	want := noteState{chunks: map[string][]string{}, usage: map[string][2]int64{"ns": {0, 0}, "other": {0, 0}}}
	if got := stateOf(t, pool); !reflect.DeepEqual(got, want) {
		t.Errorf("state %+v, want %+v", got, want)
	}
}

// withHalfLife is decayNotesOnly with one key changed.
func withHalfLife(key, value string) map[string]string {
	out := map[string]string{}
	for k, v := range decayNotesOnly {
		out[k] = v
	}
	out[key] = value
	return out
}

// enrichSQL is the enrichment service's write of a note's cognitive type
// (enrichment.go), for the seeded note.
func enrichSQL(cognitiveType string) string {
	return `UPDATE documents
             SET metadata = COALESCE(metadata, '{}'::jsonb)
                 || jsonb_build_object('cognitive_type', '` + cognitiveType + `'::text, '_enriched_at', '2026-12-01T00:00:00.000Z'::text)
             WHERE namespace = 'ns' AND LOWER(slug) = LOWER('notes/old') AND deleted_at IS NULL`
}

// An enrichment to a type that still decays under the run's condition does
// not rescue the note: semantic is not excluded from the note rule, so the
// note still meets it and is retired.
func TestDecayRetiresANoteEnrichedToATypeThatStillDecays(t *testing.T) {
	pool := testutil.ScratchDB(t, rescueSchema)
	exec(t, pool, retireSeed+`
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 1, 8);`)
	rec := &recorder{}
	j := &Job{DB: &hookDB{DB: pool, between: func() { exec(t, pool, enrichSQL("semantic")) }}, Config: storeOf(decayNotesOnly), Log: rec}

	result, err := j.RunDecayCleanup(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if got := result[0]; got.Key != "deleted" || got.Value != 1 {
		t.Errorf("result %v, want deleted 1", result)
	}
	if got := decayRescued(t, rec); got != nil {
		t.Errorf("decay-rescued %v, want none", got)
	}
	want := noteState{chunks: map[string][]string{}, usage: map[string][2]int64{"ns": {0, 0}, "other": {0, 0}}}
	if got := stateOf(t, pool); !reflect.DeepEqual(got, want) {
		t.Errorf("state %+v, want %+v", got, want)
	}
}

// A request that holds the note's row when the retire reaches it decides
// the outcome by what it commits: the retire's lock waits for it and then
// reads the row as it left it. The hook tests above commit their request
// before the retire begins; these commit it while the retire waits.
func TestDecayRetireWaitsForARequestHoldingTheRow(t *testing.T) {
	for _, c := range []struct {
		name string
		// write is the request's write, left uncommitted until the retire
		// waits on it.
		write       string
		wantDeleted int
		wantLog     string // "decay-deleted" or "decay-rescued"
		wantLive    []string
	}{
		{
			// The edit's own write: the note is young again.
			name:        "an edit",
			write:       `UPDATE documents SET content = 'new text', updated_at = NOW() WHERE slug = 'notes/old'`,
			wantDeleted: 0,
			wantLog:     "decay-rescued",
			wantLive:    []string{"ns/notes/old"},
		},
		{
			// The delete's own write (its chunk delete and usage come after,
			// in the background, and are left out): the note is gone, so the
			// retire writes nothing, and counts and logs it as in Node.
			name:        "a delete",
			write:       `UPDATE documents SET deleted_at = NOW() WHERE slug = 'notes/old'`,
			wantDeleted: 1,
			wantLog:     "decay-deleted",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, rescueSchema)
			exec(t, pool, retireSeed+`
                INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 1, 8);`)
			// Bounds every statement, so a retire that never gets the lock
			// fails the test instead of hanging it.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			writer, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// Ends the writer if the test fails before the commit, so the
			// retire cannot be left waiting on it. After the commit it does
			// nothing.
			defer writer.Rollback(context.WithoutCancel(ctx))
			var writerPID int
			if err := writer.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&writerPID); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Exec(ctx, c.write); err != nil {
				t.Fatal(err)
			}

			// The goroutine commits the writer once a backend waits on it,
			// which can only be the retire. committed is closed when it is
			// done; started says the hook ran, so there is a goroutine to
			// wait for.
			committed := make(chan struct{})
			started := false
			waited := false
			rec := &recorder{}
			var before noteState
			j := &Job{DB: &hookDB{DB: pool, between: func() {
				before = stateOf(t, pool)
				started = true
				go func() {
					defer close(committed)
					deadline := time.Now().Add(5 * time.Second)
					for time.Now().Before(deadline) {
						var n int
						if err := pool.QueryRow(ctx,
							"SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))", writerPID).Scan(&n); err != nil {
							t.Error(err)
							break
						}
						if n > 0 {
							waited = true
							break
						}
						time.Sleep(10 * time.Millisecond)
					}
					if err := writer.Commit(ctx); err != nil {
						t.Error(err)
					}
				}()
			}}, Config: storeOf(decayNotesOnly), Log: rec}

			result, err := j.RunDecayCleanup(ctx)
			if started {
				<-committed
			}
			if err != nil {
				t.Fatal(err)
			}

			if !waited {
				t.Error("the retire never waited on the writer's row lock")
			}
			if got := result[0]; got.Key != "deleted" || got.Value != c.wantDeleted {
				t.Errorf("result %v, want deleted %d", result, c.wantDeleted)
			}
			var logged []string
			for _, l := range rec.logs {
				if l[1] == "decay-deleted" || l[1] == "decay-rescued" {
					logged = append(logged, l[1])
				}
			}
			if !reflect.DeepEqual(logged, []string{c.wantLog}) {
				t.Errorf("logged %v, want %s", logged, c.wantLog)
			}
			if got := liveNotes(t, pool); !reflect.DeepEqual(got, c.wantLive) {
				t.Errorf("live notes %v, want %v", got, c.wantLive)
			}
			// The writer changed only the row, and the retire wrote
			// nothing, so the chunks and the usage are as they were.
			after := stateOf(t, pool)
			if !reflect.DeepEqual(after.chunks, before.chunks) || !reflect.DeepEqual(after.usage, before.usage) {
				t.Errorf("the retire changed the chunks or usage\n got %+v\nwant %+v", after, before)
			}
		})
	}
}

// decayRescued is the namespace and slug of each decay-rescued log line.
func decayRescued(t *testing.T, rec *recorder) []string {
	t.Helper()
	var out []string
	for _, l := range rec.logs {
		if l[1] == "decay-rescued" {
			out = append(out, l[2])
		}
	}
	return out
}
