package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The limits of LLM-1437 on the admin lists. The mock database returns the
// rows it is given whatever the statement's LIMIT says, so these tests show
// what the server itself keeps and which LIMIT it sends;
// read_limits_db_test.go runs the statements on a real Postgres.

// commsRoute is a message list, with what its statement starts from.
type commsRoute struct {
	name, body, from string
	args             []any
	serve            func(*ContentRoutes, http.ResponseWriter, *http.Request) error
	// budget is the route's byte budget.
	budget int
}

var commsRoutes = []commsRoute{
	{"mail", ``, "FROM mail m", nil, (*ContentRoutes).mailList, 8 << 20},
	{"chat", ``, "FROM chat_messages cm", nil, (*ContentRoutes).chatList, 2 << 20},
	{"discussion", `"discussion_id":7,`, "FROM chat_message_texts cmt", []any{int64(7)}, (*ContentRoutes).chatList, 2 << 20},
}

// messageAnswer is a message list's answer. Truncated is nil when the
// answer has no such key.
type messageAnswer struct {
	Messages []struct {
		ID string `json:"id"`
	} `json:"messages"`
	Truncated *bool `json:"truncated"`
}

// askComms runs one list for a caller who sees everyone, over a database
// that answers with one row per text.
func askComms(t *testing.T, c commsRoute, limit string, boundLimit any, texts []string) (messageAnswer, string) {
	t.Helper()
	routes, mock, _ := newRoutes(t, nil)
	rt := &ContentRoutes{Common: routes.Common}
	grants(mock, 2, "*", "*")
	rows := pgxmock.NewRows([]string{"id", "text"})
	for i, text := range texts {
		rows.AddRow(fmt.Sprint(i+1), text)
	}
	mock.ExpectQuery(`(?s)` + c.from + `.* LIMIT `).
		WithArgs(append(append([]any{}, c.args...), boundLimit)...).WillReturnRows(rows)
	rec := httptest.NewRecorder()
	if err := c.serve(rt, rec, request(`{`+c.body+`"limit":`+limit+`}`)); err != nil {
		t.Fatalf("%s limit %s: %v", c.name, limit, err)
	}
	var got messageAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got, rec.Body.String()
}

// A huge limit, and null (which SQL reads as no limit), give at most 500
// messages, and the answer says that it is cut.
func TestMessageListsCapTheRows(t *testing.T) {
	for _, c := range commsRoutes {
		for _, limit := range []struct {
			json  string
			bound any
		}{{"100000", jsutil.Num(100000)}, {"null", nil}, {`"100000"`, "100000"}} {
			t.Run(c.name+" "+limit.json, func(t *testing.T) {
				got, _ := askComms(t, c, limit.json, limit.bound, make([]string, 501))
				if len(got.Messages) != 500 || got.Messages[0].ID != "1" || got.Truncated == nil || !*got.Truncated {
					t.Errorf("%d messages, truncated %v", len(got.Messages), got.Truncated)
				}
			})
		}
	}
}

// The statement itself is limited, so Postgres does not send every row for
// the server to drop. It has the newest first, so the oldest are left out. One
// row past the maximum tells a cut list from one of exactly 500.
func TestMessageListsLimitTheStatement(t *testing.T) {
	for _, c := range commsRoutes {
		routes, mock, _ := newRoutes(t, nil)
		grants(mock, 2, "*", "*")
		mock.ExpectQuery(`(?s)` + c.from + `.* ORDER BY (m|cmt)\.sent_at DESC LIMIT LEAST\(\$\d::bigint, 501\)$`).
			WithArgs(append(append([]any{}, c.args...), nil)...).WillReturnRows(pgxmock.NewRows([]string{"id"}))
		rec := httptest.NewRecorder()
		if err := c.serve(&ContentRoutes{Common: routes.Common}, rec, request(`{`+c.body+`"limit":null}`)); err != nil {
			t.Errorf("%s: %.120s", c.name, err)
			continue
		}
		check(t, c.name, rec, 200, `{"messages":[]}`)
	}
}

// A full answer has the shape it always had: no truncated key.
func TestMessageListsLeaveAFullAnswerAsItWas(t *testing.T) {
	for _, c := range commsRoutes {
		got, body := askComms(t, c, "500", jsutil.Num(500), make([]string, 500))
		if len(got.Messages) != 500 || strings.Contains(body, "truncated") {
			t.Errorf("%s: %d messages, truncated %v", c.name, len(got.Messages), got.Truncated)
		}
		if _, body = askComms(t, c, "500", jsutil.Num(500), []string{"hi"}); body != `{"messages":[{"id":"1","text":"hi"}]}` {
			t.Errorf("%s: %s", c.name, body)
		}
	}
}

// The dashboard asks for 501 messages of a discussion, to learn if there are
// more than the 500 it gets. A discussion of exactly 500 is not cut; one of
// 501 gives the first 500 rows of the statement and says so. That the statement
// has the newest first is in TestMessageListsLimitTheStatement.
func TestMessageListsTellMoreThanTheMaximumFromExactlyIt(t *testing.T) {
	for _, c := range commsRoutes {
		got, body := askComms(t, c, "501", jsutil.Num(501), make([]string, 500))
		if len(got.Messages) != 500 || strings.Contains(body, "truncated") {
			t.Errorf("%s of 500: %d messages, truncated %v", c.name, len(got.Messages), got.Truncated)
		}
		got, _ = askComms(t, c, "501", jsutil.Num(501), make([]string, 501))
		if len(got.Messages) != 500 || got.Messages[0].ID != "1" || got.Messages[499].ID != "500" || got.Truncated == nil || !*got.Truncated {
			t.Errorf("%s of 501: %d messages, truncated %v", c.name, len(got.Messages), got.Truncated)
		}
	}
}

// The text of a list stops at its byte budget, inside the row limit.
func TestMessageListsStopAtTheByteBudget(t *testing.T) {
	for _, c := range commsRoutes {
		quarter := strings.Repeat("x", c.budget/4)
		got, body := askComms(t, c, "100", jsutil.Num(100), []string{quarter, quarter, quarter, quarter, "small"})
		// Four quarters plus the ids are just over the budget.
		if len(got.Messages) != 3 || got.Truncated == nil || !*got.Truncated || len(body) > c.budget {
			t.Errorf("%s: %d messages in %d bytes, truncated %v", c.name, len(got.Messages), len(body), got.Truncated)
		}
	}
}

// The budget counts the answer's JSON, not the stored text: a control
// character is one byte in the database and six in JSON.
func TestMessageListsCountTheEscapedText(t *testing.T) {
	for _, c := range commsRoutes {
		half := strings.Repeat("\x01", c.budget/8)
		got, body := askComms(t, c, "100", jsutil.Num(100), []string{half, half, half})
		if len(got.Messages) != 1 || len(body) > c.budget {
			t.Errorf("%s: %d messages in %d bytes", c.name, len(got.Messages), len(body))
		}
	}
}

// A message larger than the whole budget is still listed, alone, so it
// cannot hide itself and the list behind it.
func TestMessageListsAlwaysHoldOneMessage(t *testing.T) {
	for _, c := range commsRoutes {
		got, _ := askComms(t, c, "100", jsutil.Num(100), []string{strings.Repeat("x", c.budget+1), "small"})
		if len(got.Messages) != 1 || got.Messages[0].ID != "1" || got.Truncated == nil || !*got.Truncated {
			t.Errorf("%s: %d messages, truncated %v", c.name, len(got.Messages), got.Truncated)
		}
	}
}

// The logs cap the caller's limit in SQL. Absent and falsy (null) stay 100.
func TestLogsCapTheRows(t *testing.T) {
	routes := map[string]func(*ContentRoutes, http.ResponseWriter, *http.Request) error{
		"FROM request_log r": (*ContentRoutes).apiLog,
		"FROM error_log e":   (*ContentRoutes).errorLog,
	}
	for from, serve := range routes {
		for limit, bound := range map[string]any{"100000": jsutil.Num(100000), "null": 100, `"100000"`: "100000", "200": jsutil.Num(200)} {
			common, mock, _ := newRoutes(t, nil)
			grants(mock, 2, "*", "*")
			mock.ExpectQuery(`(?s)` + from + `.* LIMIT LEAST\(\$1::bigint, 500\)$`).WithArgs(bound).
				WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow("2").AddRow("1"))
			rec := httptest.NewRecorder()
			if err := serve(&ContentRoutes{Common: common.Common}, rec, request(`{"limit":`+limit+`}`)); err != nil {
				t.Errorf("%s limit %s: %v", from, limit, err)
				continue
			}
			check(t, from, rec, 200, `{"entries":[{"id":"1"},{"id":"2"}]}`)
		}
	}
}

// The notes list caps the caller's limit at 500 for one namespace and for a
// batch; absent and falsy (null) stay 200.
func TestNotesListCapsTheRows(t *testing.T) {
	for limit, bound := range map[string]string{"100000": "500", `"100000"`: "500", "500": "500", "null": "200"} {
		for _, target := range []string{`"namespace":"alpha"`, `"namespaces":["alpha"]`} {
			h, mock := newContent(t)
			batchGrants(mock, 1)
			expectReadStart(mock, "alpha")
			expectList(mock, "alpha", bound)
			expectReadCheck(mock, 0, "", 1)
			rec := serve(h, asUser(1, "/v1/admin/notes/list", `{`+target+`,"limit":`+limit+`}`))
			if rec.Code != 200 {
				t.Errorf("%s limit %s: %d %s", target, limit, rec.Code, rec.Body)
			}
			testutil.WaitMet(t, mock)
		}
	}
}

// A namespace named many times in one batch is listed once. Without that,
// 500 copies of one name gave 500 times its notes in one answer.
func TestNotesListReadsARepeatedNamespaceOnce(t *testing.T) {
	h, mock := newContent(t)
	batchGrants(mock, 1)
	expectReadStart(mock, "alpha", "beta")
	expectList(mock, "alpha", "500")
	expectList(mock, "beta", "500")
	expectReadCheck(mock, 0, "", 2)
	rec := serve(h, asUser(1, "/v1/admin/notes/list", `{"namespaces":["alpha","beta","alpha","alpha"],"limit":500}`))
	check(t, "repeated", rec, 200, `{"results":[{"namespace":"alpha","notes":[]},{"namespace":"beta","notes":[]}]}`)
	testutil.WaitMet(t, mock)
}

// discussionAnswer is the discussion list's answer. Truncated is nil when
// the answer has no such key.
type discussionAnswer struct {
	Discussions []struct {
		ID string `json:"id"`
	} `json:"discussions"`
	Truncated *bool `json:"truncated"`
}

// askDiscussions runs the discussion list for a caller who sees everyone,
// over a database that answers with one discussion per topic. The statement
// must end in its own LIMIT, one row past the maximum.
func askDiscussions(t *testing.T, body string, args []any, topics []string) (discussionAnswer, string) {
	t.Helper()
	routes, mock, _ := newRoutes(t, nil)
	grants(mock, 2, "*", "*")
	rows := pgxmock.NewRows([]string{"id", "topic"})
	for i, topic := range topics {
		rows.AddRow(fmt.Sprint(i+1), topic)
	}
	mock.ExpectQuery(`(?s)FROM discussions d.* ORDER BY d\.created_at DESC LIMIT 501$`).WithArgs(args...).WillReturnRows(rows)
	rec := httptest.NewRecorder()
	if err := (&ContentRoutes{Common: routes.Common}).discussionsList(rec, request(body)); err != nil {
		t.Fatalf("%s: %.200s", body, err)
	}
	var got discussionAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got, rec.Body.String()
}

// The discussion list holds at most 500 discussions, with and without the
// status filter, and says when it left some out (LLM-1442).
func TestDiscussionListCapsTheRows(t *testing.T) {
	for _, c := range []struct {
		body string
		args []any
	}{{`{}`, nil}, {`{"status":"active"}`, []any{"active"}}} {
		got, _ := askDiscussions(t, c.body, c.args, make([]string, 501))
		if len(got.Discussions) != 500 || got.Discussions[0].ID != "1" || got.Truncated == nil || !*got.Truncated {
			t.Errorf("%s: %d discussions, truncated %v", c.body, len(got.Discussions), got.Truncated)
		}
	}
}

// A full answer has the shape it always had: no truncated key.
func TestDiscussionListLeavesAFullAnswerAsItWas(t *testing.T) {
	got, body := askDiscussions(t, `{}`, nil, make([]string, 500))
	if len(got.Discussions) != 500 || strings.Contains(body, "truncated") {
		t.Errorf("%d discussions, truncated %v", len(got.Discussions), got.Truncated)
	}
	if _, body = askDiscussions(t, `{}`, nil, []string{"herons"}); body != `{"discussions":[{"id":"1","topic":"herons"}]}` {
		t.Error(body)
	}
	if _, body = askDiscussions(t, `{}`, nil, nil); body != `{"discussions":[]}` {
		t.Error(body)
	}
}

// A topic has no maximum length, so the rows alone do not bound the list.
func TestDiscussionListStopsAtTheByteBudget(t *testing.T) {
	const budget = 2 << 20
	quarter := strings.Repeat("x", budget/4)
	got, body := askDiscussions(t, `{}`, nil, []string{quarter, quarter, quarter, quarter, "small"})
	if len(got.Discussions) != 3 || got.Truncated == nil || !*got.Truncated || len(body) > budget {
		t.Errorf("%d discussions in %d bytes, truncated %v", len(got.Discussions), len(body), got.Truncated)
	}
	// The first discussion is returned whatever its size. The answer is cut
	// only when there is another one behind it.
	over := strings.Repeat("x", budget+1)
	if got, _ = askDiscussions(t, `{}`, nil, []string{over, "small"}); len(got.Discussions) != 1 || got.Truncated == nil || !*got.Truncated {
		t.Errorf("a topic over the budget and one more: %d discussions, truncated %v", len(got.Discussions), got.Truncated)
	}
	if got, body = askDiscussions(t, `{}`, nil, []string{over}); len(got.Discussions) != 1 || strings.Contains(body, "truncated") {
		t.Errorf("a topic over the budget alone: %d discussions, truncated %v", len(got.Discussions), got.Truncated)
	}
	// HTML characters stay one byte each, as JSON.stringify writes them.
	if _, body = askDiscussions(t, `{}`, nil, []string{"<&>"}); body != `{"discussions":[{"id":"1","topic":"<&>"}]}` {
		t.Error(body)
	}
}

// askDashboard runs the dashboard for a caller who sees everyone, over a
// database with one mail per body and one discussion per topic.
func askDashboard(t *testing.T, bodies, topics []string) (map[string]json.RawMessage, string) {
	t.Helper()
	h, mock := newContentWith(t, nil)
	grants(mock, 1, "*", "*")
	mock.ExpectQuery(`FROM agent_status`).WillReturnRows(pgxmock.NewRows([]string{"agent"}).AddRow("alpha"))
	discussions := pgxmock.NewRows([]string{"id", "topic"})
	for i, topic := range topics {
		discussions.AddRow(fmt.Sprint(i+1), topic)
	}
	mock.ExpectQuery(`(?s)FROM discussions d.* LIMIT 10$`).WillReturnRows(discussions)
	mock.ExpectQuery(`(?s)COUNT.*FROM discussions d`).WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(12)))
	mail := pgxmock.NewRows([]string{"id", "body"})
	for i, body := range bodies {
		mail.AddRow(fmt.Sprint(i+1), body)
	}
	mock.ExpectQuery(`(?s)m\.body.*FROM mail m.* LIMIT 15$`).WillReturnRows(mail)
	mock.ExpectQuery(`(?s)COUNT.*FROM mail m`).WillReturnRows(pgxmock.NewRows([]string{"unread", "total"}).AddRow(int64(40), int64(300)))
	mock.ExpectQuery(`FROM documents`).WillReturnRows(pgxmock.NewRows([]string{"namespace", "count"}).AddRow("alpha", int64(3)))
	mock.ExpectQuery(`FROM namespace_permissions`).WithArgs(1).
		WillReturnRows(pgxmock.NewRows([]string{"namespace", "can_read", "can_write", "can_delete"}).AddRow("/", true, true, true))
	mock.ExpectQuery(`FROM error_log`).WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(2)))
	rec := serve(h, asUser(1, "/v1/admin/dashboard", `{}`))
	if rec.Code != 200 {
		t.Fatalf("%d %.200s", rec.Code, rec.Body)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got, rec.Body.String()
}

// rowIDs is the ids of the rows in one list of an answer.
func rowIDs(t *testing.T, list json.RawMessage) string {
	t.Helper()
	var rows []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(list, &rows); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return strings.Join(ids, " ")
}

// A dashboard whose rows all fit has no truncated keys, and has the mail
// bodies whole: its mail dialog shows the body from this answer. The counts
// come from the database, not from the rows in the lists (LLM-1461).
func TestDashboardLeavesAFullAnswerAsItWas(t *testing.T) {
	long := strings.Repeat("x", 1<<20)
	_, body := askDashboard(t, []string{long, "hi"}, []string{"herons"})
	want := `{"agents":[{"agent":"alpha"}],"discussions":[{"id":"1","topic":"herons"}],"active_discussion_count":12,"mail":[{"id":"1","body":"` + long +
		`"},{"id":"2","body":"hi"}],"unread_mail_count":40,"total_mail_count":300,"notes":{"total":3,"namespaces":1},"error_count_24h":2}`
	if body != want {
		t.Errorf("%d bytes, want %d: %.300s", len(body), len(want), body)
	}
}

// Fifteen mails of the largest size are 15 MiB. The dashboard keeps the
// first ones within the mail list's budget, says so, and still answers with
// everything else (LLM-1442).
func TestDashboardMailStopsAtTheByteBudget(t *testing.T) {
	bodies := make([]string, 15)
	for i := range bodies {
		bodies[i] = strings.Repeat("x", 1<<20)
	}
	got, body := askDashboard(t, bodies, []string{"herons"})
	// Eight bodies plus the ids are just over the budget.
	if ids := rowIDs(t, got["mail"]); ids != "1 2 3 4 5 6 7" || string(got["mail_truncated"]) != "true" || len(body) > 8<<20 {
		t.Errorf("mail %s in %d bytes, truncated %s", ids, len(body), got["mail_truncated"])
	}
	if _, cut := got["discussions_truncated"]; cut || rowIDs(t, got["discussions"]) != "1" || string(got["error_count_24h"]) != "2" {
		t.Errorf("the rest of the answer: %s, %s", got["discussions"], got["error_count_24h"])
	}
}

// The dashboard's ten discussions have the discussion list's budget.
func TestDashboardDiscussionsStopAtTheByteBudget(t *testing.T) {
	half := strings.Repeat("x", 1<<20)
	got, _ := askDashboard(t, []string{"hi"}, []string{half, half, "small"})
	if ids := rowIDs(t, got["discussions"]); ids != "1" || string(got["discussions_truncated"]) != "true" {
		t.Errorf("discussions %s, truncated %s", ids, got["discussions_truncated"])
	}
	if _, cut := got["mail_truncated"]; cut || rowIDs(t, got["mail"]) != "1" {
		t.Errorf("mail %s", got["mail"])
	}
}
