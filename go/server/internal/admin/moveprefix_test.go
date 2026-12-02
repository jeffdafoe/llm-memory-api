package admin

import (
	"errors"
	"reflect"
	"regexp"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// overwriteSlugs is new Set(overwrite_slugs || []) of documents.js; the
// TypeError texts are what Node 24 prints for each value.
func TestOverwriteSlugs(t *testing.T) {
	cases := []struct {
		body string
		want []string
		err  string
	}{
		{`{}`, nil, ""},
		{`{"overwrite_slugs":null}`, nil, ""},
		{`{"overwrite_slugs":false}`, nil, ""},
		{`{"overwrite_slugs":0}`, nil, ""},
		{`{"overwrite_slugs":""}`, nil, ""},
		{`{"overwrite_slugs":[]}`, nil, ""},
		{`{"overwrite_slugs":["a/x",5,null,{"s":"b"},"b/y"]}`, []string{"a/x", "b/y"}, ""},
		{`{"overwrite_slugs":"ab😀"}`, []string{"a", "b", "😀"}, ""},
		{`{"overwrite_slugs":{"a":1}}`, nil, "object is not iterable (cannot read property Symbol(Symbol.iterator))"},
		{`{"overwrite_slugs":true}`, nil, "boolean true is not iterable (cannot read property Symbol(Symbol.iterator))"},
		{`{"overwrite_slugs":5}`, nil, "number 5 is not iterable (cannot read property Symbol(Symbol.iterator))"},
		{`{"overwrite_slugs":1e21}`, nil, "number 1e+21 is not iterable (cannot read property Symbol(Symbol.iterator))"},
		{`{"overwrite_slugs":-1.5}`, nil, "number -1.5 is not iterable (cannot read property Symbol(Symbol.iterator))"},
	}
	for _, c := range cases {
		r := asUser(1, "/v1/admin/notes/move-prefix", c.body)
		f, _ := httpapi.BodyFields(r)
		got, err := overwriteSlugs(f)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if !reflect.DeepEqual(got, c.want) || msg != c.err {
			t.Errorf("%s: got %q %q, want %q %q", c.body, got, msg, c.want, c.err)
		}
	}
}

// expectErrorMessage is an error_log row with this error_message.
func expectErrorMessage(mock pgxmock.PgxPoolIface, message string) {
	args := make([]any, 8)
	for i := range args {
		args[i] = pgxmock.AnyArg()
	}
	args[5] = message
	mock.ExpectExec("INSERT INTO error_log").WithArgs(args...).WillReturnResult(pgxmock.NewResult("INSERT", 1))
}

func writeAllGrant(mock pgxmock.PgxPoolIface) {
	grants(mock, 1, "notes", "write")
	// The namespace's actor, read before the access check for the move's
	// owner fence: no actor holds "alpha".
	mock.ExpectQuery(regexp.QuoteMeta("SELECT name, id FROM actors WHERE name = ANY($1::text[])")).WithArgs([]string{"alpha"}).
		WillReturnRows(pgxmock.NewRows([]string{"name", "id"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT namespace, can_read, can_write, can_delete FROM namespace_permissions WHERE actor_id = $1")).
		WithArgs(1).WillReturnRows(pgxmock.NewRows([]string{"namespace", "can_read", "can_write", "can_delete"}).AddRow("/", true, true, true))
}

const setErrorBody = `{"namespace":"alpha","old_prefix":"a/","new_prefix":"b/","overwrite_slugs":7}`

// expectPreviewTx is the dry run's read-only transaction.
func expectPreviewTx(mock pgxmock.PgxPoolIface) {
	mock.ExpectBegin()
	mock.ExpectExec("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY").WillReturnResult(pgxmock.NewResult("SET", 0))
}

// expectPrefixSourceX answers the dry run's read of the notes under "a/" in
// "alpha" with one note, "a/x", and its destination under "b/", and its
// read of the raw chunks there with none.
func expectPrefixSourceX(mock pgxmock.PgxPoolIface) {
	mock.ExpectQuery("SELECT id, slug FROM documents").WithArgs("alpha", "a/").
		WillReturnRows(pgxmock.NewRows([]string{"id", "slug"}).AddRow(1, "a/x"))
	mock.ExpectQuery("WITH ORDINALITY").WithArgs([]int{1}, []string{"a/x"}, "b/", "a/").
		WillReturnRows(pgxmock.NewRows([]string{"id", "slug", "dest"}).AddRow(1, "a/x", "b/x"))
	mock.ExpectQuery("SELECT DISTINCT c.source_file").WithArgs("alpha", "a/", "b/", "a/").
		WillReturnRows(pgxmock.NewRows([]string{"source_file", "dest"}))
}

// A value the Set cannot take fails after the prefix checks and the scan
// queries, as in Node: error_log holds V8's TypeError, and nothing is
// written.
func TestMovePrefixSetErrorAfterScan(t *testing.T) {
	h, mock := newContent(t)
	writeAllGrant(mock)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT LOWER($1) = LOWER($2)")).WithArgs("a/", "b/").
		WillReturnRows(pgxmock.NewRows([]string{"same", "nested"}).AddRow(false, false))
	expectPreviewTx(mock)
	expectPrefixSourceX(mock)
	mock.ExpectQuery("SELECT d.id, d.slug, d.title, m.source_id").WithArgs("alpha", []int{1}, []string{"b/x"}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "slug", "title", "source_id"}))
	// The note's landing at "b/x" is checked against the raw files that do
	// not move, with no collision.
	mock.ExpectQuery("SELECT m.kind").WithArgs("alpha", []string{"a/x"}, []string{"b/x"}, []string{}, []string{}).
		WillReturnRows(pgxmock.NewRows([]string{"kind", "old_name", "new_name", "source_file"}))
	mock.ExpectRollback()
	expectErrorMessage(mock, "number 7 is not iterable (cannot read property Symbol(Symbol.iterator))")
	rec := serve(h, asUser(1, "/v1/admin/notes/move-prefix", setErrorBody))
	check(t, "set error", rec, 500, errorBody("INTERNAL", "Failed: notes-move-prefix"))
	testutil.WaitMet(t, mock)
}

// A failed scan query is the error, not the Set's TypeError behind it.
func TestMovePrefixScanErrorBeforeSetError(t *testing.T) {
	t.Run("sources", func(t *testing.T) {
		h, mock := newContent(t)
		writeAllGrant(mock)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT LOWER($1) = LOWER($2)")).WithArgs("a/", "b/").
			WillReturnRows(pgxmock.NewRows([]string{"same", "nested"}).AddRow(false, false))
		expectPreviewTx(mock)
		mock.ExpectQuery("SELECT id, slug FROM documents").WithArgs("alpha", "a/").
			WillReturnError(errors.New("sources failed"))
		mock.ExpectRollback()
		expectErrorMessage(mock, "sources failed")
		rec := serve(h, asUser(1, "/v1/admin/notes/move-prefix", setErrorBody))
		check(t, "sources", rec, 500, errorBody("INTERNAL", "Failed: notes-move-prefix"))
		testutil.WaitMet(t, mock)
	})
	t.Run("conflicts", func(t *testing.T) {
		h, mock := newContent(t)
		writeAllGrant(mock)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT LOWER($1) = LOWER($2)")).WithArgs("a/", "b/").
			WillReturnRows(pgxmock.NewRows([]string{"same", "nested"}).AddRow(false, false))
		expectPreviewTx(mock)
		expectPrefixSourceX(mock)
		mock.ExpectQuery("SELECT d.id, d.slug, d.title, m.source_id").WithArgs("alpha", []int{1}, []string{"b/x"}).
			WillReturnError(errors.New("conflicts failed"))
		mock.ExpectRollback()
		expectErrorMessage(mock, "conflicts failed")
		rec := serve(h, asUser(1, "/v1/admin/notes/move-prefix", setErrorBody))
		check(t, "conflicts", rec, 500, errorBody("INTERNAL", "Failed: notes-move-prefix"))
		testutil.WaitMet(t, mock)
	})
}

// The prefix checks run in movePrefix's order: the old prefix, then the
// new one, a prefix of another JSON type being "Slug is required".
func TestMovePrefixPrefixTypes(t *testing.T) {
	cases := []struct {
		name, body, message string
	}{
		{"old not string", `{"namespace":"alpha","old_prefix":5,"new_prefix":"b/"}`, "Slug is required"},
		{"new not string", `{"namespace":"alpha","old_prefix":"a/","new_prefix":false}`, "Slug is required"},
		{"old checked first", `{"namespace":"alpha","old_prefix":"/a","new_prefix":0}`, "Slug must not start with /"},
	}
	for _, c := range cases {
		h, mock := newContent(t)
		writeAllGrant(mock)
		expectErrorMessage(mock, c.message)
		rec := serve(h, asUser(1, "/v1/admin/notes/move-prefix", c.body))
		check(t, c.name, rec, 400, errorBody("BAD_REQUEST", c.message))
		testutil.WaitMet(t, mock)
	}
}
