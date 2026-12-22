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
// the server to drop. One row past the maximum tells a cut list from one of
// exactly 500.
func TestMessageListsLimitTheStatement(t *testing.T) {
	for _, c := range commsRoutes {
		routes, mock, _ := newRoutes(t, nil)
		grants(mock, 2, "*", "*")
		mock.ExpectQuery(`(?s)` + c.from + `.* LIMIT LEAST\(\$\d::bigint, 501\)$`).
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
