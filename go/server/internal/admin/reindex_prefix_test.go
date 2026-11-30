package admin

import (
	"strings"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// A reindex with slug_prefix touches only the notes under the prefix: it
// deletes only their chunks, reads only them, and indexes each by the
// usual rule (LLM-1033). The prefix's LIKE wildcards are escaped.
func TestReindexWithASlugPrefix(t *testing.T) {
	h, mock := newContentWith(t, func(rt *ContentRoutes) {
		rt.Memory = &memory.Service{DB: rt.DB}
	})
	grants(mock, 1, "notes", "write", "notes", "read")
	mock.ExpectExec(`DELETE FROM memory_chunks WHERE source_file LIKE \$1`).
		WithArgs(`context/people/%`).
		WillReturnResult(pgxmock.NewResult("DELETE", 2))
	mock.ExpectQuery(`FROM documents\s+WHERE deleted_at IS NULL AND slug LIKE \$1`).
		WithArgs(`context/people/%`).
		WillReturnRows(pgxmock.NewRows([]string{"id", "namespace", "slug", "content", "title", "metadata"}).
			AddRow(1, "wendy", "context/people/jeff", "about jeff", (*string)(nil), []byte(nil)))
	// wendy is not a sim NPC, so its person context is checked and not
	// indexed: no chunk is written.
	mock.ExpectQuery("SELECT agc.dream_mode FROM agent_configuration").WithArgs("wendy").
		WillReturnRows(pgxmock.NewRows([]string{"dream_mode"}).AddRow("companion"))
	check(t, "start", serve(h, asUser(1, "/v1/admin/notes/reindex", `{"slug_prefix": "context/people/"}`)), 200, `{"started":true}`)
	testutil.WaitMet(t, mock)
	status := awaitReindex(t, h)
	if !strings.Contains(status, `"result":{"chunks_deleted":2,"docs_indexed":1,"chunks_created":0,"errors":[]}`) {
		t.Fatalf("status %s", status)
	}
}

func TestReindexEscapesTheSlugPrefix(t *testing.T) {
	h, mock := newContent(t)
	grants(mock, 1, "notes", "write", "notes", "read")
	mock.ExpectExec(`DELETE FROM memory_chunks WHERE source_file LIKE \$1`).
		WithArgs(`a\_b\%/%`).
		WillReturnResult(pgxmock.NewResult("DELETE", 0))
	mock.ExpectQuery(`slug LIKE \$1`).WithArgs(`a\_b\%/%`).
		WillReturnRows(pgxmock.NewRows([]string{"id", "namespace", "slug", "content", "title", "metadata"}))
	check(t, "start", serve(h, asUser(1, "/v1/admin/notes/reindex", `{"slug_prefix": "a_b%/"}`)), 200, `{"started":true}`)
	testutil.WaitMet(t, mock)
	awaitReindex(t, h)
}

// A slug_prefix that is present but not a non-empty string is refused
// before anything runs: an empty one must not turn into a full reindex.
func TestReindexRefusesABadSlugPrefix(t *testing.T) {
	for _, body := range []string{`{"slug_prefix": ""}`, `{"slug_prefix": 5}`, `{"slug_prefix": null}`} {
		h, mock := newContent(t)
		grants(mock, 1, "notes", "write")
		rec := serve(h, asUser(1, "/v1/admin/notes/reindex", body))
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), "slug_prefix must be a non-empty string") {
			t.Errorf("%s: got %d %s, want 400", body, rec.Code, rec.Body.String())
		}
		testutil.WaitMet(t, mock)
	}
}
