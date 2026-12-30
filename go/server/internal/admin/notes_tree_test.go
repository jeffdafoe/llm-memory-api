package admin

import (
	"testing"
	"time"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// expectTree is one Tree query for namespace: the limit it sends is one
// more than room, and it answers with a row for each slug.
func expectTree(mock pgxmock.PgxPoolIface, namespace, folder string, room int, slugs ...string) {
	rows := pgxmock.NewRows([]string{"slug", "updated_at"})
	for _, slug := range slugs {
		at := time.Date(2026, 6, 1, 14, 11, 13, 0, time.UTC)
		rows.AddRow(slug, &at)
	}
	mock.ExpectQuery("SELECT slug, updated_at").WithArgs(namespace, folder, room+1).WillReturnRows(rows)
}

func TestTreeAnswer(t *testing.T) {
	h, mock := newContent(t)
	batchGrants(mock, 1)
	expectReadStart(mock, "beta", "alpha")
	expectTree(mock, "beta", "", maxTreeNotes, "a/b", "c")
	// The limit is for the whole answer: beta took two of it.
	expectTree(mock, "alpha", "", maxTreeNotes-2)
	expectReadCheck(mock, 0, "", 2)
	rec := serve(h, asUser(1, "/v1/admin/notes/tree", `{"namespaces":["beta","alpha","beta"]}`))
	check(t, "tree", rec, 200, `{"results":[{"namespace":"beta","notes":[{"slug":"a/b","updated_at":"2026-06-01T14:11:13.000Z"},{"slug":"c","updated_at":"2026-06-01T14:11:13.000Z"}],"truncated":false},{"namespace":"alpha","notes":[],"truncated":false}]}`)
	testutil.WaitMet(t, mock)
}

// Past the limit, the answer says for each namespace whether notes are left
// out, also for one that got no room at all.
func TestTreeTruncated(t *testing.T) {
	h, mock := newContentWith(t, func(rt *ContentRoutes) { rt.treeLimit = 2 })
	batchGrants(mock, 1)
	expectReadStart(mock, "alpha", "beta", "gamma")
	expectTree(mock, "alpha", "x/", 2, "x/1", "x/2", "x/3")
	expectTree(mock, "beta", "x/", 0, "x/4")
	expectTree(mock, "gamma", "x/", 0)
	expectReadCheck(mock, 0, "", 3)
	rec := serve(h, asUser(1, "/v1/admin/notes/tree", `{"namespaces":["alpha","beta","gamma"],"folder":"x/"}`))
	check(t, "truncated", rec, 200, `{"results":[{"namespace":"alpha","notes":[{"slug":"x/1","updated_at":"2026-06-01T14:11:13.000Z"},{"slug":"x/2","updated_at":"2026-06-01T14:11:13.000Z"}],"truncated":true},{"namespace":"beta","notes":[],"truncated":true},{"namespace":"gamma","notes":[],"truncated":false}]}`)
	testutil.WaitMet(t, mock)
}

// One unreadable namespace refuses the request before any note is read.
func TestTreeRefused(t *testing.T) {
	h, mock := newContent(t)
	batchGrants(mock, 2)
	expectErrorLog(mock)
	rec := serve(h, asUser(2, "/v1/admin/notes/tree", `{"namespaces":["alpha","beta"]}`))
	if rec.Code != 403 {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	testutil.WaitMet(t, mock)
}

func TestTreeMalformed(t *testing.T) {
	for _, body := range []string{`{}`, `{"namespace":"alpha"}`, `{"namespaces":"alpha"}`, `{"namespaces":["alpha",7]}`} {
		h, mock := newContent(t)
		grants(mock, 1, "notes", "read")
		rec := serve(h, asUser(1, "/v1/admin/notes/tree", body))
		if rec.Code != 400 {
			t.Errorf("%s: status %d", body, rec.Code)
		}
		testutil.WaitMet(t, mock)
	}
}
