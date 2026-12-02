package notes

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// enrichProbe records the context, row, content and metadata the save hands
// the enricher.
type enrichProbe struct {
	// release holds the probe until the test has cancelled the request.
	release     chan struct{}
	done        chan struct{}
	hasDeadline bool
	cancelled   bool
	metadata    string
	documentID  int
	content     string
}

func (p *enrichProbe) Enrich(ctx context.Context, documentID int, namespace, slug, title, content string, metadata []byte) error {
	<-p.release
	_, p.hasDeadline = ctx.Deadline()
	p.cancelled = ctx.Err() != nil
	p.metadata = string(metadata)
	p.documentID = documentID
	p.content = content
	close(p.done)
	return nil
}

func newProbe() *enrichProbe {
	return &enrichProbe{release: make(chan struct{}), done: make(chan struct{})}
}

// namespaceLockSQL is the shared folder-move lock a save takes
// (memory.LockNamespacesShared).
const namespaceLockSQL = `SELECT pg_advisory_xact_lock_shared($1, hashtext($2))`

// upsertSaving answers an upsert of agent-a/context/x over a live note of
// the same length (no quota check) whose stored metadata is meta.
func upsertSaving(t *testing.T, meta string, enricher Enricher) (*Service, pgxmock.PgxPoolIface) {
	t.Helper()
	mock := testutil.NewMock(t)
	// The namespace's actor, read before the transaction and checked again
	// under the folder-move lock (LLM-1083).
	mock.ExpectQuery(regexp.QuoteMeta("SELECT name, id FROM actors WHERE name = ANY($1::text[])")).WithArgs([]string{"agent-a"}).
		WillReturnRows(pgxmock.NewRows([]string{"name", "id"}).AddRow("agent-a", 3))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM documents WHERE namespace = $1")).WithArgs("agent-a", "context/x").
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(7))
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(namespaceLockSQL)).WithArgs(moveFolderLockClass, "agent-a").
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id, name FROM actors WHERE id = ANY($1::int[])")).WithArgs([]int{3}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "name"}).AddRow(3, "agent-a"))
	// The old size, read under the row lock (LLM-1084).
	mock.ExpectQuery("SELECT octet_length\\(content\\) FROM documents").WithArgs(7, "agent-a", "context/x").
		WillReturnRows(pgxmock.NewRows([]string{"octet_length"}).AddRow(4))
	mock.ExpectQuery("UPDATE documents").WithArgs("T", "body", 7, "context", "agent-a", "context/x").
		WillReturnRows(pgxmock.NewRows([]string{"id", "namespace", "slug", "title", "created_by_actor_id", "created_at", "updated_at", "metadata", "extension", "octet_length"}).
			AddRow(7, "agent-a", "context/x", "T", (*int)(nil), &now, &now, []byte(meta), (*string)(nil), 4))
	mock.ExpectExec("INSERT INTO namespace_usage").WithArgs("agent-a", 0, 0).WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectCommit()
	store := config.NewStore()
	store.Set("note_maximum_size", "512000")
	// context/ notes are not chunked, so the ingest touches nothing.
	return &Service{DB: mock, Config: store, Memory: &memory.Service{}, Enricher: enricher}, mock
}

// The enrichment outlives the request and has no time bound of its own:
// the provider call it makes has its own timeout, past the 30 s that
// db.Background allows.
func TestSaveEnrichesUnbounded(t *testing.T) {
	probe := newProbe()
	s, mock := upsertSaving(t, `{"a": 1}`, probe)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := s.Save(ctx, SaveInput{Namespace: "agent-a", Slug: "context/x", Title: "T", Content: "body", Upsert: true}); err != nil {
		t.Fatal(err)
	}
	cancel()
	close(probe.release)
	select {
	case <-probe.done:
	case <-time.After(5 * time.Second):
		t.Fatal("enrichment never ran")
	}
	if probe.hasDeadline || probe.cancelled {
		t.Errorf("enrichment context: deadline %v, cancelled %v", probe.hasDeadline, probe.cancelled)
	}
	if probe.metadata != `{"a": 1}` {
		t.Errorf("metadata %s", probe.metadata)
	}
	// The row the save wrote and the text it wrote there: the enrichment
	// writes its result only while that row still holds that text.
	if probe.documentID != 7 || probe.content != "body" {
		t.Errorf("enriched row %d with content %q, want 7 with %q", probe.documentID, probe.content, "body")
	}
	testutil.WaitMet(t, mock)
}

// An upsert keeps the stored metadata; Node parsed it in saveNote, so a
// JSON string holding no JSON, or a number past the float64 range, fails
// the save after the row is written.
func TestSaveFailsOnStoredMetadataNodeCannotParse(t *testing.T) {
	for _, meta := range []string{`"not json"`, `1e400`} {
		probe := newProbe()
		close(probe.release)
		s, mock := upsertSaving(t, meta, probe)
		if _, err := s.Save(context.Background(), SaveInput{Namespace: "agent-a", Slug: "context/x", Title: "T", Content: "body", Upsert: true}); err == nil {
			t.Errorf("%s: saved", meta)
		}
		testutil.WaitMet(t, mock)
		select {
		case <-probe.done:
			t.Errorf("%s: enriched", meta)
		case <-time.After(100 * time.Millisecond):
		}
	}
}
