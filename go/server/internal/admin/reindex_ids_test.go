package admin

import (
	"strings"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// A reindex with ids reads only the named live notes and deletes no chunks
// first (LLM-1080). The run on a real database is in
// reindex_ids_db_test.go.
func TestReindexWithIDsDeletesNothingFirst(t *testing.T) {
	h, mock := newContent(t)
	grants(mock, 1, "notes", "write", "notes", "read")
	// No DELETE is expected: pgxmock fails the test on an unexpected call.
	mock.ExpectQuery(`FROM documents\s+WHERE deleted_at IS NULL AND id = ANY\(\$1::int\[\]\)`).
		WithArgs([]int{7, 3}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "namespace", "slug", "content", "title", "metadata"}))
	check(t, "start", serve(h, asUser(1, "/v1/admin/notes/reindex", `{"ids": [7, 3]}`)), 200, `{"started":true}`)
	testutil.WaitMet(t, mock)
	status := awaitReindex(t, h)
	if !strings.Contains(status, `"result":{"chunks_deleted":0,"docs_indexed":0,"chunks_created":0,"errors":[],"skipped_ids":[7,3]}`) {
		t.Fatalf("status %s", status)
	}
}

// An ids field that is present but not a non-empty array of positive whole
// numbers is refused before anything runs: an empty one must not turn into
// a full reindex. ids with slug_prefix is refused too.
func TestReindexRefusesBadIDs(t *testing.T) {
	for _, c := range []struct{ body, message string }{
		{`{"ids": []}`, "ids must be"},
		{`{"ids": null}`, "ids must be"},
		{`{"ids": 5}`, "ids must be"},
		{`{"ids": ["5"]}`, "ids must be"},
		{`{"ids": [1.5]}`, "ids must be"},
		{`{"ids": [1e3]}`, "ids must be"},
		{`{"ids": [0]}`, "ids must be"},
		{`{"ids": [-2]}`, "ids must be"},
		{`{"ids": [2147483648]}`, "ids must be"},
		{`{"ids": [1], "slug_prefix": "notes/"}`, "ids and slug_prefix cannot be combined"},
	} {
		h, mock := newContent(t)
		grants(mock, 1, "notes", "write")
		rec := serve(h, asUser(1, "/v1/admin/notes/reindex", c.body))
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), c.message) {
			t.Errorf("%s: got %d %s, want 400 %q", c.body, rec.Code, rec.Body.String(), c.message)
		}
		testutil.WaitMet(t, mock)
	}
}
