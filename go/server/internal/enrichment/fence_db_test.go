package enrichment

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

// These run a real save, its background enrichment and the enrichment's
// metadata write against a real Postgres (testutil.ScratchDB says when they
// run). The first model call is held until the test has changed the note,
// as a slow provider call would be; the question is which row the write
// then lands on, which a mock that matches SQL text cannot show.

// pausedModel is the enrichment virtual agent. The first call waits for
// answer and then answers "episodic". Every later call (the enrichment a
// later save starts) fails, which the enricher logs and writes nothing for,
// so the only metadata write is the first call's.
type pausedModel struct {
	reached chan struct{} // closed when the first call is in the model
	release chan struct{} // closed by answer to let it answer
	once    sync.Once
	mu      sync.Mutex
	calls   int
}

func newPausedModel() *pausedModel {
	return &pausedModel{reached: make(chan struct{}), release: make(chan struct{})}
}

// answer lets the held call answer; a second call does nothing.
func (m *pausedModel) answer() {
	m.once.Do(func() { close(m.release) })
}

func (m *pausedModel) LoadAgent(ctx context.Context, name string) (*virtualagent.Agent, error) {
	v := "x"
	return &virtualagent.Agent{Name: name, Virtual: true, Provider: &v, Model: &v, APIKey: &v}, nil
}

func (m *pausedModel) Invoke(ctx context.Context, agentName string, opts virtualagent.InvokeOptions) (*virtualagent.InvokeResult, error) {
	m.mu.Lock()
	m.calls++
	first := m.calls == 1
	m.mu.Unlock()
	if !first {
		return nil, errors.New("only the first call answers")
	}
	close(m.reached)
	<-m.release
	return &virtualagent.InvokeResult{Text: `{"cognitive_type": "episodic"}`, FinishReason: "stop"}, nil
}

// countingEnricher passes each call to the real enricher and counts the
// calls started and returned, so the test knows when every background
// enrichment the saves started is done.
type countingEnricher struct {
	next    *Enricher
	mu      sync.Mutex
	started int
	done    int
}

func (c *countingEnricher) Enrich(ctx context.Context, documentID int, namespace, slug, title, content string, metadata []byte) error {
	c.mu.Lock()
	c.started++
	c.mu.Unlock()
	err := c.next.Enrich(ctx, documentID, namespace, slug, title, content, metadata)
	c.mu.Lock()
	c.done++
	c.mu.Unlock()
	return err
}

func (c *countingEnricher) counts() (started, done int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.started, c.done
}

// doneAt is closed once n calls have returned, or after 10 s, so a test
// that waits on it cannot hang.
func (c *countingEnricher) doneAt(n int) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, done := c.counts(); done >= n {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	return ch
}

func (c *countingEnricher) await(t *testing.T, n int) {
	t.Helper()
	<-c.doneAt(n)
	if _, done := c.counts(); done < n {
		t.Fatalf("%d of %d enrichments returned", done, n)
	}
}

type zeroEmbedder struct{}

func (zeroEmbedder) Embed(_ context.Context, texts []string) ([][]float64, error) {
	out := make([][]float64, len(texts))
	for i := range texts {
		out[i] = []float64{0}
	}
	return out, nil
}

// rowState is a documents row as the test checks it: "live", "deleted" or
// "gone", and its metadata as text ("" for NULL).
type rowState struct {
	state, metadata string
}

func readRow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id int) rowState {
	t.Helper()
	var deleted bool
	var meta string
	err := pool.QueryRow(ctx, "SELECT deleted_at IS NOT NULL, COALESCE(metadata::text, '') FROM documents WHERE id = $1", id).Scan(&deleted, &meta)
	if errors.Is(err, pgx.ErrNoRows) {
		return rowState{state: "gone"}
	}
	if err != nil {
		t.Fatal(err)
	}
	if deleted {
		return rowState{state: "deleted", metadata: meta}
	}
	return rowState{state: "live", metadata: meta}
}

// The tag written for the first save, as jsonb prints it (shorter keys
// first).
const episodic = `{"_enriched_at": "2026-12-02T12:00:00.000Z", "cognitive_type": "episodic"}`

// saveAt saves ns/notes/topic and returns the row id.
func saveAt(t *testing.T, ctx context.Context, s *notes.Service, title, content string, upsert bool) int {
	t.Helper()
	doc, err := s.Save(ctx, notes.SaveInput{Namespace: "ns", Slug: "notes/topic", Title: title, Content: content, Upsert: upsert})
	if err != nil {
		t.Fatal(err)
	}
	return doc.ID
}

// outcome is what a case's change did: saves is how many saves it made
// (each starts one more enrichment), and replacement is the row now live at
// the slug when it is not the first save's (0 for none).
type outcome struct {
	saves, replacement int
}

// Each case saves ns/notes/topic ("Topic", "the first text"), holds the
// enrichment in its model call, changes the note, and lets the model
// answer. The first save's row gets the tag only while it is live and holds
// the text the model read; no other row ever gets it.
func TestEnrichWritesOnlyToTheNoteItRead(t *testing.T) {
	for _, c := range []struct {
		name string
		// change runs while the model call is held, before it answers.
		change func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, s *notes.Service, firstID int) outcome
		// held, when set, is a write left uncommitted while the model
		// answers; it commits once the enrichment's UPDATE waits on it.
		held func(t *testing.T, ctx context.Context, tx pgx.Tx, firstID int)
		// first is the first save's row at the end.
		first rowState
	}{
		{
			name:  "nothing changed",
			first: rowState{"live", episodic},
		},
		{
			// The same row, another text: the type was worked out from
			// text the note no longer holds.
			name: "saved again with other content",
			change: func(t *testing.T, ctx context.Context, _ *pgxpool.Pool, s *notes.Service, _ int) outcome {
				saveAt(t, ctx, s, "Topic", "a new text", true)
				return outcome{saves: 1}
			},
			first: rowState{"live", ""},
		},
		{
			// The same text with another title. The fence holds the text;
			// the title (like the namespace and slug) is context in the
			// prompt, so the type stands.
			name: "saved again with the same content",
			change: func(t *testing.T, ctx context.Context, _ *pgxpool.Pool, s *notes.Service, _ int) outcome {
				saveAt(t, ctx, s, "Renamed", "the first text", true)
				return outcome{saves: 1}
			},
			first: rowState{"live", episodic},
		},
		{
			// Away and back: the row holds the text the model read again,
			// so the type lands. The fence is the row and its text, not
			// the latest save.
			name: "saved with other content and then the first again",
			change: func(t *testing.T, ctx context.Context, _ *pgxpool.Pool, s *notes.Service, _ int) outcome {
				saveAt(t, ctx, s, "Topic", "a new text", true)
				saveAt(t, ctx, s, "Topic", "the first text", true)
				return outcome{saves: 2}
			},
			first: rowState{"live", episodic},
		},
		{
			// The first row is soft-deleted and a new one takes the slug.
			name: "deleted and saved anew",
			change: func(t *testing.T, ctx context.Context, _ *pgxpool.Pool, s *notes.Service, _ int) outcome {
				if _, err := s.Delete(ctx, "ns", "notes/topic", nil); err != nil {
					t.Fatal(err)
				}
				return outcome{saves: 1, replacement: saveAt(t, ctx, s, "Topic", "a new text", false)}
			},
			first: rowState{"deleted", ""},
		},
		{
			// The admin actor delete removes the namespace's notes
			// (actors_admin.go), and a new account of the same name saves
			// the same text at the slug: another row, so not the note the
			// model read.
			name: "namespace erased and its name registered again",
			change: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, s *notes.Service, _ int) outcome {
				if _, err := pool.Exec(ctx, "DELETE FROM documents WHERE namespace = $1", "ns"); err != nil {
					t.Fatal(err)
				}
				return outcome{saves: 1, replacement: saveAt(t, ctx, s, "Topic", "the first text", false)}
			},
			first: rowState{"gone", ""},
		},
		{
			// A move changes the row's namespace and slug, not its text:
			// the type follows the note.
			name: "moved",
			change: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, _ *notes.Service, firstID int) outcome {
				if _, err := pool.Exec(ctx, "UPDATE documents SET namespace = 'ns2', slug = 'notes/moved' WHERE id = $1", firstID); err != nil {
					t.Fatal(err)
				}
				return outcome{}
			},
			first: rowState{"live", episodic},
		},
		{
			// An edit's write holds the row when the enrichment's UPDATE
			// runs: the UPDATE waits, then checks the guard against the
			// text the edit committed. An edit starts no enrichment, so the
			// note keeps the metadata it had (none here).
			name: "edited while the write waits",
			held: func(t *testing.T, ctx context.Context, tx pgx.Tx, firstID int) {
				if _, err := tx.Exec(ctx, "UPDATE documents SET content = 'an edited text', updated_at = NOW() WHERE id = $1", firstID); err != nil {
					t.Fatal(err)
				}
			},
			first: rowState{"live", ""},
		},
		{
			// A write that leaves the text holds the row: the UPDATE waits,
			// finds the text unchanged, and merges into the metadata that
			// write left.
			name: "metadata written while the write waits",
			held: func(t *testing.T, ctx context.Context, tx pgx.Tx, firstID int) {
				if _, err := tx.Exec(ctx, `UPDATE documents SET metadata = '{"k": 1}' WHERE id = $1`, firstID); err != nil {
					t.Fatal(err)
				}
			},
			first: rowState{"live", `{"k": 1, "_enriched_at": "2026-12-02T12:00:00.000Z", "cognitive_type": "episodic"}`},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
			// Bounds every foreground statement, so a write that never gets
			// its lock fails the test instead of hanging it.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			enrichCfg := config.NewStore()
			enrichCfg.Set("note_enrichment_enabled", "true")
			model := newPausedModel()
			now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
			enricher := &countingEnricher{next: &Enricher{DB: pool, Config: enrichCfg, Agents: model, Now: func() time.Time { return now }}}
			// Registered after ScratchDB, so it runs before the database is
			// dropped (cleanups run last-in, first-out): a test that fails
			// before the model answers still lets the held call go and
			// waits for every enrichment it started. A call not yet inside
			// the wrapper is a later save's, which fails in the model before
			// it reaches the database.
			t.Cleanup(func() {
				model.answer()
				started, _ := enricher.counts()
				<-enricher.doneAt(started)
				if _, done := enricher.counts(); done < started {
					t.Errorf("%d of %d enrichments still running at cleanup", started-done, started)
				}
			})
			cfg := config.NewStore()
			cfg.Set("note_maximum_size", "512000")
			s := &notes.Service{DB: pool, Config: cfg, Memory: &memory.Service{DB: pool, Config: cfg, Embedder: zeroEmbedder{}}, Enricher: enricher}

			firstID := saveAt(t, ctx, s, "Topic", "the first text", false)
			select {
			case <-model.reached:
			case <-time.After(10 * time.Second):
				t.Fatal("the enrichment never reached the model")
			}

			var out outcome
			if c.change != nil {
				out = c.change(t, ctx, pool, s, firstID)
			}
			// The later saves' enrichments fail in the model and write
			// nothing; wait for them before the first one answers.
			enricher.await(t, out.saves)
			if c.held != nil {
				tx, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				// Ends the write if the test fails before the commit, so the
				// enrichment's UPDATE is not left waiting on it. After the
				// commit it does nothing.
				defer tx.Rollback(context.WithoutCancel(ctx))
				c.held(t, ctx, tx, firstID)
				model.answer()
				testutil.WaitBlocked(t, pool, enricher.doneAt(out.saves+1), "the enrichment's write")
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				model.answer()
			}
			enricher.await(t, out.saves+1)

			if got := readRow(t, ctx, pool, firstID); got != c.first {
				t.Errorf("first save's row %d: %+v, want %+v", firstID, got, c.first)
			}
			if out.replacement != 0 {
				if got, want := readRow(t, ctx, pool, out.replacement), (rowState{"live", ""}); got != want {
					t.Errorf("replacement row %d: %+v, want %+v", out.replacement, got, want)
				}
			}
			// No row other than the first save's carries metadata.
			var others int
			if err := pool.QueryRow(ctx, "SELECT count(*) FROM documents WHERE id <> $1 AND metadata IS NOT NULL", firstID).Scan(&others); err != nil {
				t.Fatal(err)
			}
			if others != 0 {
				t.Errorf("%d other rows carry metadata", others)
			}
		})
	}
}
