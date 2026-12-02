package memory

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These check the key-ownership rule (LLM-1080) on a real Postgres: a live
// note owns its key, so a raw ingest (no documents row) at a key that holds
// a live note is refused with 409 NOTE_OWNS_KEY and writes nothing. A free
// key, or the key of a note that is no longer live, takes a raw ingest as
// before. testutil.ScratchDB says when they run.

// isNoteOwnsKey reports the 409 NOTE_OWNS_KEY answer, as the route's
// Router.Route maps an error to a status and a code.
func isNoteOwnsKey(err error) bool {
	if err == nil {
		return false
	}
	status, code := apierr.StatusAndCode(err)
	return status == http.StatusConflict && code == "NOTE_OWNS_KEY"
}

// keyChunks is every chunk text at the key ns/LOWER(sourceFile), in any
// letter case, in id order: a write under another spelling of the key
// shows here too.
func keyChunks(t *testing.T, s *Service, sourceFile string) []string {
	t.Helper()
	rows, err := s.DB.Query(context.Background(),
		"SELECT source_file || ': ' || chunk_text FROM memory_chunks WHERE namespace = 'ns' AND LOWER(source_file) = LOWER($1) ORDER BY id",
		sourceFile)
	if err != nil {
		t.Fatal(err)
	}
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return texts
}

func TestRawIngestRefusesALiveNotesKey(t *testing.T) {
	pool := testutil.ScratchDB(t, documentsAndChunksSchema)
	seedDocument(t, pool, "notes/doc", "# Note\n\nthe note")
	exec(t, pool, "INSERT INTO memory_chunks (namespace, source_file, heading, chunk_text) VALUES ('ns', 'notes/doc', 'Note', 'the note')")
	s := &Service{DB: pool, Embedder: fixedEmbedder{}}
	want := []string{"notes/doc: the note"}

	// Another letter case of the slug: the key is case-insensitive, as the
	// chunk DELETE and the one-live-note-per-slug index are.
	res, err := s.Ingest(context.Background(), "ns", "Notes/DOC", "# Raw\n\nraw text")
	if !isNoteOwnsKey(err) {
		t.Fatalf("got %+v, %v; want 409 NOTE_OWNS_KEY", res, err)
	}
	if got := keyChunks(t, s, "notes/doc"); !reflect.DeepEqual(got, want) {
		t.Errorf("chunks %q after the refused ingest, want %q unchanged", got, want)
	}
}

// A path that is not indexed (context/, except a sim NPC's impressions)
// writes nothing for any ingest, but a raw ingest at a live note's key
// there gets the same 409 as on an indexed path; at a free key it is the
// usual no-op.
func TestRawIngestAtAnUnindexedPath(t *testing.T) {
	pool := testutil.ScratchDB(t, documentsAndChunksSchema)
	seedDocument(t, pool, "context/soul", "# Soul\n\nthe soul")
	s := &Service{DB: pool, Embedder: fixedEmbedder{}}

	if res, err := s.Ingest(context.Background(), "ns", "context/soul", "# Raw\n\nraw text"); !isNoteOwnsKey(err) {
		t.Errorf("at the note's key: %+v, %v; want 409 NOTE_OWNS_KEY", res, err)
	}
	if res, err := s.Ingest(context.Background(), "ns", "context/other", "# Raw\n\nraw text"); err != nil || res.ChunksCreated != 0 {
		t.Errorf("at a free key: %+v, %v; want nothing written and no error", res, err)
	}
	for _, key := range []string{"context/soul", "context/other"} {
		if got := keyChunks(t, s, key); len(got) != 0 {
			t.Errorf("%s chunks %q, want none", key, got)
		}
	}
}

// On a path that is not indexed the lookup still runs behind the write
// path's fence: when the actor the route read no longer holds the
// namespace (erased, or the name registered again), the answer is the
// fence's 409 NAMESPACE_DELETED, and says nothing about the namespace's
// notes.
func TestRawIngestAtAnUnindexedPathIsFenced(t *testing.T) {
	pool := testutil.ScratchDB(t, documentsAndChunksSchema)
	// The name is held by actor 8 now; the route read actor 7.
	exec(t, pool, "INSERT INTO actors (id, name) VALUES (8, 'ns')")
	seedDocument(t, pool, "context/soul", "# Soul\n\nthe soul")
	s := &Service{DB: pool, Embedder: fixedEmbedder{}}

	_, err := s.IngestFor(context.Background(), "ns", "context/soul", "# Raw\n\nraw text", IngestFence{NamespaceActorID: 7})
	if status, code := apierr.StatusAndCode(err); err == nil || status != http.StatusConflict || code != "NAMESPACE_DELETED" {
		t.Fatalf("err = %v, want 409 NAMESPACE_DELETED", err)
	}
}

func TestRawIngestWritesAFreeKey(t *testing.T) {
	pool := testutil.ScratchDB(t, documentsAndChunksSchema)
	// A note in another namespace and one at another slug do not own the
	// key.
	exec(t, pool, "INSERT INTO documents (namespace, slug, content) VALUES ('other', 'notes/doc', 'x'), ('ns', 'notes/doc2', 'y')")
	s := &Service{DB: pool, Embedder: fixedEmbedder{}}

	res, err := s.Ingest(context.Background(), "ns", "notes/doc", "# Raw\n\nraw text")
	if err != nil || res.ChunksCreated != 1 {
		t.Fatalf("got %+v, %v; want 1 chunk written", res, err)
	}
}

func TestRawIngestWritesARetiredNotesKey(t *testing.T) {
	pool := testutil.ScratchDB(t, documentsAndChunksSchema)
	id := seedDocument(t, pool, "notes/doc", "# Note\n\nretired")
	exec(t, pool, "UPDATE documents SET deleted_at = now() WHERE id = $1", id)
	s := &Service{DB: pool, Embedder: fixedEmbedder{}}

	res, err := s.Ingest(context.Background(), "ns", "notes/doc", "# Raw\n\nraw text")
	if err != nil || res.ChunksCreated != 1 {
		t.Fatalf("got %+v, %v; want 1 chunk written", res, err)
	}
}

// The lookup must run after the per-key lock, in its own statement, so it
// sees a note whose save committed while the raw ingest waited for the lock.
// A holder takes the key's lock, a note is saved at the key, and only then
// is the lock released: the waiting raw ingest must refuse.
func TestRawIngestChecksForTheNoteAfterTheKeyLock(t *testing.T) {
	pool := testutil.ScratchDB(t, documentsAndChunksSchema)
	s := &Service{DB: pool, Embedder: fixedEmbedder{}}

	holder, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(context.Background())
	if _, err := holder.Exec(context.Background(), "SELECT pg_advisory_xact_lock($1, hashtext('ns' || '/' || LOWER('notes/doc')))", ingestLockClass); err != nil {
		t.Fatal(err)
	}

	// The ingest's context ends when the test does, so a failure below
	// (t.Fatal) cancels the waiting ingest, and Cleanup waits for it.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-done
	})
	var ingestErr error
	go func() {
		defer close(done)
		_, ingestErr = s.Ingest(ctx, "ns", "notes/doc", "# Raw\n\nraw text")
	}()
	testutil.WaitBlocked(t, pool, done, "the raw ingest")

	seedDocument(t, pool, "notes/doc", "# Note\n\nsaved while the ingest waited")
	if err := holder.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the raw ingest did not finish after the lock was released")
	}
	if !isNoteOwnsKey(ingestErr) {
		t.Fatalf("err = %v, want 409 NOTE_OWNS_KEY", ingestErr)
	}
	if got := keyChunks(t, s, "notes/doc"); len(got) != 0 {
		t.Errorf("chunks %q, want none", got)
	}
}

// A note's re-index (IngestDocument) is not a raw ingest: the key it writes
// is its own note's.
func TestIngestDocumentStillWritesItsNotesKey(t *testing.T) {
	pool := testutil.ScratchDB(t, documentsAndChunksSchema)
	content := "# Note\n\nlive text"
	id := seedDocument(t, pool, "notes/doc", content)
	s := &Service{DB: pool, Embedder: fixedEmbedder{}}

	res, err := s.IngestDocument(context.Background(), id, "ns", "notes/doc", content)
	if err != nil || res.Skipped || res.ChunksCreated != 1 {
		t.Fatalf("got %+v, %v; want 1 chunk written", res, err)
	}
}

// discardExec is the pool with Exec dropped: the router's error_log write
// (a background job) goes nowhere, so it cannot touch the scratch database
// while the test tears it down.
type discardExec struct {
	db.DB
}

func (discardExec) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

// POST /memory/ingest answers 409 with the error code NOTE_OWNS_KEY on the
// wire at a live note's key, on an indexed path and on one that is not,
// and writes nothing. The request goes through Router.Route, which turns
// the error into the response. The caller writes in its own namespace
// (actor 7, "ns"), so no grant is read.
func TestIngestRouteRefusesALiveNotesKey(t *testing.T) {
	pool := testutil.ScratchDB(t, documentsAndChunksSchema)
	exec(t, pool, "INSERT INTO actors (id, name) VALUES (7, 'ns')")
	seedDocument(t, pool, "notes/doc", "# Note\n\nthe note")
	seedDocument(t, pool, "context/soul", "# Soul\n\nthe soul")
	log := logger.New(discardExec{DB: pool}, nil, "")
	rt := &Routes{
		Service:    &Service{DB: pool, Embedder: fixedEmbedder{}},
		Namespaces: &permissions.Namespaces{DB: pool},
		Router:     &httpapi.Router{Log: log},
	}
	h := rt.Router.Route("memory", "ingest", rt.ingest)

	for _, file := range []string{"notes/doc", "context/soul"} {
		body, _ := json.Marshal(map[string]string{"namespace": "ns", "source_file": file, "content": "# Raw\n\nraw text"})
		r := httptest.NewRequest("POST", "/v1/memory/ingest", nil)
		r = httpapi.WithStateValue(r, &httpapi.State{AuthenticatedAgent: "ns", ActorID: 7, Body: json.RawMessage(body)})
		rec := httptest.NewRecorder()
		h(rec, r)
		var answer struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || rec.Code != http.StatusConflict || answer.Error.Code != "NOTE_OWNS_KEY" {
			t.Errorf("%s: got %d %s, want 409 with code NOTE_OWNS_KEY", file, rec.Code, rec.Body.String())
			continue
		}
		if got := keyChunks(t, rt.Service, file); len(got) != 0 {
			t.Errorf("%s chunks %q, want none", file, got)
		}
	}
}
