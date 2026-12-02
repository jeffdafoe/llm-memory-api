package memory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These tests cover LLM-1030: search falls back to a keyword search when the
// query cannot be embedded (an error or a timeout), an ingest writes its
// chunks without embeddings during a provider outage, and the re-embed pass
// fills them later.

// fallbackSchema is simSearchSchema's tables without the agent tables (but
// with actors, which Ingest reads for the namespace's actor), with
// a fake <=> that, like pgvector's, gives NULL when either side is NULL
// (STRICT). A chunk with an embedding scores similarity 0.5; one without
// scores NULL, which ORDER BY ... DESC would put first.
const fallbackSchema = `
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
	LANGUAGE sql IMMUTABLE STRICT AS 'SELECT 0.5::double precision';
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
CREATE TABLE actors (id integer PRIMARY KEY, name text UNIQUE NOT NULL)`

// failingEmbedder fails every request with err.
type failingEmbedder struct{ err error }

func (e failingEmbedder) Embed(context.Context, []string) ([][]float64, error) {
	return nil, e.err
}

// outage is the answer OpenAI gave on 2026-11-25 when the account ran out
// of credit.
var outage = &APIError{Status: http.StatusTooManyRequests, Body: `{"error":{"code":"insufficient_quota"}}`}

// hangingEmbedder answers only when its context ends, like a provider that
// accepted the connection and never replied.
type hangingEmbedder struct{}

func (hangingEmbedder) Embed(ctx context.Context, _ []string) ([][]float64, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// switchEmbedder delegates to whichever embedder is set, so one Service can
// see an outage and then the recovery.
type switchEmbedder struct {
	mu sync.Mutex
	e  Embedder
}

func (s *switchEmbedder) set(e Embedder) {
	s.mu.Lock()
	s.e = e
	s.mu.Unlock()
}

func (s *switchEmbedder) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	s.mu.Lock()
	e := s.e
	s.mu.Unlock()
	return e.Embed(ctx, texts)
}

// actionLog records the action and the fields of every log line.
type actionLog struct {
	mu      sync.Mutex
	actions []string
	details []string
}

func (l *actionLog) Log(_, action string, details logger.Fields) {
	text, _ := details.MarshalJSON()
	l.mu.Lock()
	l.actions = append(l.actions, action)
	l.details = append(l.details, string(text))
	l.mu.Unlock()
}

// lines returns the fields of every line with the action, as JSON.
func (l *actionLog) lines(action string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for i, a := range l.actions {
		if a == action {
			out = append(out, l.details[i])
		}
	}
	return out
}

func (l *actionLog) count(action string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, a := range l.actions {
		if a == action {
			n++
		}
	}
	return n
}

func fallbackService(t *testing.T, e Embedder) (*Service, *pgxpool.Pool, *actionLog) {
	t.Helper()
	pool := testutil.ScratchDB(t, fallbackSchema)
	store := searchConfigStore()
	// Short, so the timeout tests do not wait the default 10 seconds.
	store.Set("embedding_timeout_seconds", "0.05")
	log := &actionLog{}
	return &Service{DB: pool, Config: store, Embedder: e, Log: log}, pool, log
}

// seedChunk writes a note and one chunk of it, with an embedding or (nil)
// without one.
func seedChunk(t *testing.T, pool *pgxpool.Pool, namespace, slug, text string, embedding any) {
	t.Helper()
	exec(t, pool, "INSERT INTO documents (namespace, slug, content) VALUES ($1, $2, $3)", namespace, slug, text)
	exec(t, pool, "INSERT INTO memory_chunks (namespace, source_file, chunk_text, embedding) VALUES ($1, $2, $3, $4)",
		namespace, slug, text, embedding)
}

const someVector = "[0.1,0.2,0.3]"

// seedHerons writes notes in two namespaces. notes/heron-pond matches the
// query twice, notes/marsh once, notes/barn not at all; agent-b's note
// matches most but is outside agent-a's readable set.
func seedHerons(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	seedChunk(t, pool, "agent-a", "notes/marsh", "A grey heron came to the marsh once.", someVector)
	seedChunk(t, pool, "agent-a", "notes/barn", "The roof needs new shingles.", someVector)
	seedChunk(t, pool, "agent-a", "notes/pond", "The heron fished the pond at dawn. Later the heron flew off with a frog.", someVector)
	seedChunk(t, pool, "agent-b", "notes/private", "heron heron heron heron", someVector)
}

func hits(res SearchResults) []string {
	out := []string{}
	for _, r := range res.Results {
		out = append(out, r.Namespace+":"+r.SourceFile)
	}
	return out
}

func sameList(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A failed query embedding gives keyword-ranked results, marked keyword,
// within the caller's readable namespaces, and one log line.
func TestSearchKeywordModeOnEmbedError(t *testing.T) {
	s, pool, log := fallbackService(t, failingEmbedder{outage})
	seedHerons(t, pool)
	ctx := context.Background()

	res, err := s.Search(ctx, SearchInput{Query: "heron", Namespace: "*", Limit: 10,
		Readable: []string{"agent-a"}, FilterReadable: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != SearchModeKeyword {
		t.Errorf("mode %q, want %q", res.Mode, SearchModeKeyword)
	}
	// Two matches outrank one; the barn and agent-b's note are left out.
	want := []string{"agent-a:notes/pond", "agent-a:notes/marsh"}
	if got := hits(res); !sameList(got, want) {
		t.Errorf("readable search: %v, want %v", got, want)
	}
	if n := log.count("search-embed-failed"); n != 1 {
		t.Errorf("%d search-embed-failed lines, want 1", n)
	}

	res, err = s.Search(ctx, SearchInput{Query: "heron", Namespace: "agent-b", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := hits(res), []string{"agent-b:notes/private"}; !sameList(got, want) {
		t.Errorf("namespace search: %v, want %v", got, want)
	}

	// Any query word matches, and a chunk with more of them ranks higher:
	// the marsh note has only "heron", and a plain AND query would drop it.
	res, err = s.Search(ctx, SearchInput{Query: "heron frog", Namespace: "agent-a", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := hits(res), []string{"agent-a:notes/pond", "agent-a:notes/marsh"}; !sameList(got, want) {
		t.Errorf("two-word search: %v, want %v", got, want)
	}

	// The filename boost works in keyword mode: a query word in the file
	// name finds the note although its text does not hold it.
	res, err = s.Search(ctx, SearchInput{Query: "barn", Namespace: "agent-a", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := hits(res), []string{"agent-a:notes/barn"}; !sameList(got, want) {
		t.Errorf("filename search: %v, want %v", got, want)
	}
	res, err = s.Search(ctx, SearchInput{Query: "pond", Namespace: "agent-a", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := hits(res), []string{"agent-a:notes/pond", "agent-a:notes/marsh"}; len(got) == 0 || got[0] != want[0] {
		t.Errorf("text plus filename: %v, want %s first", got, want[0])
	}
}

// No keyword match is an empty result, not an error.
func TestSearchKeywordModeNoMatchIsEmpty(t *testing.T) {
	s, pool, _ := fallbackService(t, failingEmbedder{outage})
	seedHerons(t, pool)
	res, err := s.Search(context.Background(), SearchInput{Query: "zebra", Namespace: "agent-a", Limit: 10})
	if err != nil {
		t.Fatalf("got error %v, want an empty result", err)
	}
	if res.Results == nil || len(res.Results) != 0 || res.Mode != SearchModeKeyword {
		t.Errorf("got %+v, want no results in keyword mode", res)
	}
}

// A provider that does not answer within embedding_timeout_seconds takes
// the same path as one that fails.
func TestSearchKeywordModeOnEmbedTimeout(t *testing.T) {
	s, pool, log := fallbackService(t, hangingEmbedder{})
	seedHerons(t, pool)
	start := time.Now()
	res, err := s.Search(context.Background(), SearchInput{Query: "heron", Namespace: "agent-a", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("search took %s; the 0.05 s timeout did not apply", elapsed)
	}
	if res.Mode != SearchModeKeyword || !sameList(hits(res), []string{"agent-a:notes/pond", "agent-a:notes/marsh"}) {
		t.Errorf("got %v in mode %q, want the keyword results", hits(res), res.Mode)
	}
	if n := log.count("search-embed-failed"); n != 1 {
		t.Errorf("%d search-embed-failed lines, want 1", n)
	}
}

// The caller's own cancellation is still an error: there is no one to
// answer.
func TestSearchCallerCancelIsAnError(t *testing.T) {
	s, pool, log := fallbackService(t, hangingEmbedder{})
	seedHerons(t, pool)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Search(ctx, SearchInput{Query: "heron", Namespace: "agent-a", Limit: 10}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want context.Canceled", err)
	}
	if n := log.count("search-embed-failed"); n != 0 {
		t.Errorf("%d search-embed-failed lines, want 0", n)
	}
}

// The vector search leaves out a chunk with no embedding. Without the
// filter its NULL similarity sorts first under ORDER BY ... DESC.
func TestVectorSearchSkipsChunksWithoutEmbedding(t *testing.T) {
	s, pool, _ := fallbackService(t, fixedEmbedder{})
	seedChunk(t, pool, "agent-a", "notes/pending", "The heron is not embedded yet.", nil)
	seedChunk(t, pool, "agent-a", "notes/ready", "The heron is embedded.", someVector)
	for _, in := range []SearchInput{
		{Query: "heron", Namespace: "agent-a", Limit: 10},
		{Query: "heron", Namespace: "*", Limit: 10, Readable: []string{"agent-a"}, FilterReadable: true},
	} {
		res, err := s.Search(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if res.Mode != SearchModeVector {
			t.Errorf("mode %q, want %q", res.Mode, SearchModeVector)
		}
		if got, want := hits(res), []string{"agent-a:notes/ready"}; !sameList(got, want) {
			t.Errorf("namespace %q: %v, want %v", in.Namespace, got, want)
		}
	}
}

func nullChunks(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM memory_chunks WHERE embedding IS NULL").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An ingest during an outage writes its chunks without embeddings; the
// keyword search finds them, the vector search skips them, and once the
// provider is back the re-embed pass fills them and the vector search finds
// the note.
func TestIngestDuringOutageIsFoundAndReembedded(t *testing.T) {
	embedder := &switchEmbedder{e: failingEmbedder{outage}}
	s, pool, log := fallbackService(t, embedder)
	ctx := context.Background()
	// The note's own re-index (IngestDocument): a live note owns its key, so
	// a raw Ingest there is refused (LLM-1080).
	content := "# Herons\n\nThe heron fished the pond.\n\n# Frogs\n\nThe frogs hid from the heron."
	var id int
	if err := pool.QueryRow(ctx, "INSERT INTO documents (namespace, slug, content) VALUES ('agent-a', 'notes/heron', $1) RETURNING id", content).Scan(&id); err != nil {
		t.Fatal(err)
	}

	res, err := s.IngestDocument(ctx, id, "agent-a", "notes/heron", content)
	if err != nil {
		t.Fatal(err)
	}
	if res.ChunksCreated != 2 || !res.EmbeddingDeferred {
		t.Fatalf("ingest result %+v, want 2 chunks with the embedding deferred", res)
	}
	if n := nullChunks(t, pool); n != 2 {
		t.Fatalf("%d chunks without an embedding, want 2", n)
	}
	if n := log.count("ingest-embed-failed"); n != 1 {
		t.Errorf("%d ingest-embed-failed lines, want 1", n)
	}

	found, err := s.Search(ctx, SearchInput{Query: "heron", Namespace: "agent-a", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := hits(found); found.Mode != SearchModeKeyword || !sameList(got, []string{"agent-a:notes/heron"}) {
		t.Errorf("keyword search during the outage: %v (%s), want the note", got, found.Mode)
	}

	embedder.set(fixedEmbedder{})
	found, err = s.Search(ctx, SearchInput{Query: "heron", Namespace: "agent-a", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Results) != 0 {
		t.Errorf("vector search before the re-embed: %v, want none", hits(found))
	}

	if s.embedsSettled.Load() {
		t.Error("the ingest did not mark the embeddings unsettled")
	}
	filled, err := s.ReembedPass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if filled != 2 || nullChunks(t, pool) != 0 {
		t.Errorf("filled %d, %d left without an embedding; want 2 and 0", filled, nullChunks(t, pool))
	}
	if !s.embedsSettled.Load() {
		t.Error("a pass that left nothing did not settle")
	}
	found, err = s.Search(ctx, SearchInput{Query: "heron", Namespace: "agent-a", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := hits(found); found.Mode != SearchModeVector || !sameList(got, []string{"agent-a:notes/heron"}) {
		t.Errorf("vector search after the re-embed: %v (%s), want the note", got, found.Mode)
	}
}

// An embedding timeout during an ingest takes the same path as an error.
func TestIngestEmbedTimeoutWritesWithoutEmbeddings(t *testing.T) {
	s, pool, _ := fallbackService(t, hangingEmbedder{})
	res, err := s.Ingest(context.Background(), "agent-a", "notes/heron", "# Herons\n\nThe heron fished.")
	if err != nil {
		t.Fatal(err)
	}
	if !res.EmbeddingDeferred || nullChunks(t, pool) != 1 {
		t.Errorf("result %+v with %d NULL chunks, want 1 deferred chunk", res, nullChunks(t, pool))
	}
}

// A request the provider refuses for its content is not an outage: the
// ingest fails as before and writes nothing, so the re-embed pass never
// holds a chunk it can never embed.
func TestIngestRefusedRequestFails(t *testing.T) {
	refused := &APIError{Status: http.StatusBadRequest, Body: `{"error":{"code":"invalid_request"}}`}
	s, pool, _ := fallbackService(t, failingEmbedder{refused})
	if _, err := s.Ingest(context.Background(), "agent-a", "notes/heron", "# Herons\n\nThe heron fished."); !errors.Is(err, refused) {
		t.Errorf("got %v, want the provider's refusal", err)
	}
	if n := chunkCount(t, pool, "agent-a", "notes/heron"); n != 0 {
		t.Errorf("%d chunks written, want 0", n)
	}
}

// A pass during the outage changes nothing and stays unsettled, so the next
// tick tries again.
func TestReembedPassStopsWhileTheProviderIsDown(t *testing.T) {
	s, pool, _ := fallbackService(t, failingEmbedder{outage})
	seedChunk(t, pool, "agent-a", "notes/pending", "The heron is not embedded yet.", nil)
	filled, err := s.ReembedPass(context.Background())
	if !errors.Is(err, outage) || filled != 0 {
		t.Errorf("filled %d, err %v; want 0 and the outage", filled, err)
	}
	if s.embedsSettled.Load() || nullChunks(t, pool) != 1 {
		t.Errorf("settled %v with %d NULL chunks, want unsettled with 1", s.embedsSettled.Load(), nullChunks(t, pool))
	}
}

// Run runs a pass on a tick while the embeddings are unsettled, skips the
// tick once a pass settled them, and returns when its context ends.
func TestReembedderRunsWhileUnsettled(t *testing.T) {
	s, pool, log := fallbackService(t, fixedEmbedder{})
	seedChunk(t, pool, "agent-a", "notes/pending", "The heron is not embedded yet.", nil)
	ticks := make(chan time.Time)
	r := &Reembedder{Service: s, ticks: ticks}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool)
	go func() { done <- r.Run(ctx, time.Second) }()

	// An unbuffered send returns once Run has taken the tick; the next send
	// returns only after that tick's pass, since Run waits for a pass
	// before it reads again.
	ticks <- time.Now()
	ticks <- time.Now()
	if n := nullChunks(t, pool); n != 0 {
		t.Errorf("%d chunks left without an embedding after a tick, want 0", n)
	}
	if n := log.count("reembed"); n != 1 {
		t.Errorf("%d reembed lines, want 1", n)
	}

	// Settled: a new NULL chunk written behind the service's back is not
	// looked for, because nothing marked the embeddings unsettled.
	seedChunk(t, pool, "agent-a", "notes/later", "Another heron.", nil)
	ticks <- time.Now()
	ticks <- time.Now()
	if n := nullChunks(t, pool); n != 1 {
		t.Errorf("%d NULL chunks after a settled tick, want 1 (no pass)", n)
	}

	cancel()
	if clean := <-done; !clean {
		t.Error("Run reported a pass still running at the end")
	}
}

// Keyword mode keeps the slug-prefix and soft-delete filters, handles
// punctuation, and a query of stop words only can still match a file name.
func TestSearchKeywordModeFiltersAndOddQueries(t *testing.T) {
	s, pool, _ := fallbackService(t, failingEmbedder{outage})
	seedHerons(t, pool)
	seedChunk(t, pool, "agent-a", "notes/deleted", "A heron, now deleted.", someVector)
	exec(t, pool, "UPDATE documents SET deleted_at = now() WHERE slug = 'notes/deleted'")
	seedChunk(t, pool, "agent-a", "lists/somewhere", "Nothing to see.", someVector)
	ctx := context.Background()
	cases := []struct {
		name string
		in   SearchInput
		want []string
	}{
		{"soft delete", SearchInput{Query: "heron", Namespace: "agent-a", Limit: 10},
			[]string{"agent-a:notes/pond", "agent-a:notes/marsh"}},
		{"slug prefix", SearchInput{Query: "heron", Namespace: "agent-a", Limit: 10, SlugPrefix: "notes/m"},
			[]string{"agent-a:notes/marsh"}},
		{"punctuation", SearchInput{Query: "heron's & pond!? (frog)", Namespace: "agent-a", Limit: 10},
			[]string{"agent-a:notes/pond", "agent-a:notes/marsh"}},
		{"stop word in a file name", SearchInput{Query: "where", Namespace: "agent-a", Limit: 10},
			[]string{"agent-a:lists/somewhere"}},
		{"stop words only", SearchInput{Query: "the and of", Namespace: "agent-a", Limit: 10},
			[]string{}},
	}
	for _, c := range cases {
		res, err := s.Search(ctx, c.in)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got := hits(res); !sameList(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// poisonEmbedder refuses (400) any request holding a text with "POISON",
// and embeds the rest. calls counts the texts it was sent.
type poisonEmbedder struct {
	mu    sync.Mutex
	calls int
}

func (e *poisonEmbedder) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	e.mu.Lock()
	e.calls += len(texts)
	e.mu.Unlock()
	for _, text := range texts {
		if strings.Contains(text, "POISON") {
			return nil, &APIError{Status: http.StatusBadRequest, Body: `{"error":{"code":"invalid_request"}}`}
		}
	}
	return fixedEmbedder{}.Embed(ctx, texts)
}

// A chunk the provider refuses does not hold back the chunks after it, and
// a later pass does not send it again.
func TestReembedPassSkipsARejectedChunk(t *testing.T) {
	embedder := &poisonEmbedder{}
	s, pool, log := fallbackService(t, embedder)
	seedChunk(t, pool, "agent-a", "notes/bad", "POISON chunk.", nil)
	seedChunk(t, pool, "agent-a", "notes/good", "A heron.", nil)
	filled, err := s.ReembedPass(context.Background())
	if err != nil || filled != 1 {
		t.Fatalf("filled %d, err %v; want 1 and no error", filled, err)
	}
	if !s.embedsSettled.Load() || nullChunks(t, pool) != 1 || log.count("reembed-rejected") != 1 {
		t.Errorf("settled %v, %d NULL, %d rejected lines; want settled, 1, 1",
			s.embedsSettled.Load(), nullChunks(t, pool), log.count("reembed-rejected"))
	}
	before := embedder.calls
	s.embedsSettled.Store(false)
	if filled, err := s.ReembedPass(context.Background()); err != nil || filled != 0 {
		t.Errorf("second pass: filled %d, err %v", filled, err)
	}
	if embedder.calls != before {
		t.Errorf("second pass sent %d texts, want 0", embedder.calls-before)
	}
}

// slowSecondEmbedder answers its first request and hangs on the next.
type slowSecondEmbedder struct {
	mu    sync.Mutex
	calls int
}

func (e *slowSecondEmbedder) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	e.mu.Lock()
	e.calls++
	call := e.calls
	e.mu.Unlock()
	if call == 1 {
		return fixedEmbedder{}.Embed(ctx, texts)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// A large note whose first batch is embedded and whose second hangs still
// gets its chunks written, inside the caller's deadline: the embedding
// phase ends ingestWriteReserve before it.
func TestIngestKeepsTimeToWriteAfterSlowBatches(t *testing.T) {
	s, pool, _ := fallbackService(t, &slowSecondEmbedder{})
	// Only the phase deadline can end the hanging request.
	s.Config.Set("embedding_timeout_seconds", "30")
	var b strings.Builder
	for i := range embedBatchInputs + 1 {
		fmt.Fprintf(&b, "# Part %d\n\nA heron, part %d.\n\n", i, i)
	}
	ctx, cancel := context.WithTimeout(context.Background(), ingestWriteReserve+500*time.Millisecond)
	defer cancel()
	res, err := s.Ingest(ctx, "agent-a", "notes/long", b.String())
	if err != nil {
		t.Fatal(err)
	}
	if !res.EmbeddingDeferred || res.ChunksCreated != embedBatchInputs+1 || nullChunks(t, pool) != embedBatchInputs+1 {
		t.Errorf("result %+v with %d NULL chunks, want %d deferred chunks", res, nullChunks(t, pool), embedBatchInputs+1)
	}
}

// A 404 for every request is a wrong endpoint or model, not a bad chunk:
// the pass stops without setting anything aside, and once the provider
// answers again the chunks are filled without a restart.
func TestReembedPassWaitsOutAProviderWide404(t *testing.T) {
	embedder := &switchEmbedder{e: failingEmbedder{&APIError{Status: http.StatusNotFound, Body: `{"error":{"code":"model_not_found"}}`}}}
	s, pool, _ := fallbackService(t, embedder)
	seedChunk(t, pool, "agent-a", "notes/one", "A heron.", nil)
	seedChunk(t, pool, "agent-a", "notes/two", "A frog.", nil)
	if filled, err := s.ReembedPass(context.Background()); err == nil || filled != 0 {
		t.Fatalf("filled %d, err %v; want 0 and the 404", filled, err)
	}
	if s.embedsSettled.Load() || len(s.rejectedIDs()) != 0 {
		t.Fatalf("settled %v with %d rejected, want unsettled with none", s.embedsSettled.Load(), len(s.rejectedIDs()))
	}
	embedder.set(fixedEmbedder{})
	if filled, err := s.ReembedPass(context.Background()); err != nil || filled != 2 {
		t.Errorf("after recovery: filled %d, err %v; want 2", filled, err)
	}
}

// refuseBatchesEmbedder refuses (400) every request of more than one text,
// fails a single text holding "DOWN" with an outage, and embeds any other
// single text.
type refuseBatchesEmbedder struct{}

func (refuseBatchesEmbedder) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	if len(texts) > 1 {
		return nil, &APIError{Status: http.StatusBadRequest, Body: "{}"}
	}
	if strings.Contains(texts[0], "DOWN") {
		return nil, outage
	}
	return fixedEmbedder{}.Embed(ctx, texts)
}

// In the one-by-one loop each chunk is committed on its own: an outage
// after the first keeps it written and counted, sets nothing aside, and
// leaves the pass unsettled.
func TestReembedOneByOneKeepsCommittedChunksOnAnOutage(t *testing.T) {
	s, pool, _ := fallbackService(t, refuseBatchesEmbedder{})
	seedChunk(t, pool, "agent-a", "notes/one", "A heron.", nil)
	seedChunk(t, pool, "agent-a", "notes/two", "DOWN again.", nil)
	filled, err := s.ReembedPass(context.Background())
	if !errors.Is(err, outage) || filled != 1 {
		t.Fatalf("filled %d, err %v; want 1 and the outage", filled, err)
	}
	if s.embedsSettled.Load() || len(s.rejectedIDs()) != 0 || nullChunks(t, pool) != 1 {
		t.Errorf("settled %v, %d rejected, %d NULL; want unsettled, 0, 1",
			s.embedsSettled.Load(), len(s.rejectedIDs()), nullChunks(t, pool))
	}
}

// The worker's failure line carries the status and code, not the provider's
// message, which can quote note content.
func TestReembedderFailureLineHasNoBodyText(t *testing.T) {
	leaky := &APIError{Status: http.StatusTooManyRequests,
		Body: `{"error":{"message":"SECRET note text","type":"insufficient_quota","code":"insufficient_quota"}}`}
	s, pool, log := fallbackService(t, failingEmbedder{leaky})
	seedChunk(t, pool, "agent-a", "notes/one", "A heron.", nil)
	ticks := make(chan time.Time)
	r := &Reembedder{Service: s, ticks: ticks}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool)
	go func() { done <- r.Run(ctx, time.Second) }()
	ticks <- time.Now()
	ticks <- time.Now()
	cancel()
	<-done
	lines := log.lines("reembed-failed")
	if len(lines) == 0 {
		t.Fatal("no reembed-failed line")
	}
	for _, line := range lines {
		if strings.Contains(line, "SECRET") || !strings.Contains(line, "429 code insufficient_quota") {
			t.Errorf("reembed-failed fields %s: want the status and code, no body text", line)
		}
	}
}
