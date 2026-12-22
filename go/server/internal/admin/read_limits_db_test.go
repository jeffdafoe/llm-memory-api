package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/visibility"
)

// The admin list limits (LLM-1437) as Postgres applies them.
// testutil.ScratchDB says when these run.

// listFixture is a database where actor "owner" has 600 mails, chat
// messages, messages in discussion 1, api-log rows and error-log rows.
func listFixture(t *testing.T) (*pgxpool.Pool, func(serve func(*ContentRoutes, http.ResponseWriter, *http.Request) error, key, body string) (int, bool, error)) {
	t.Helper()
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO actors (name) VALUES ('owner');
        INSERT INTO discussions (id, topic, created_by_actor_id) SELECT 1, 'herons', id FROM actors WHERE name = 'owner';
        INSERT INTO mail (from_actor_id, to_actor_id, subject, body, sent_at)
        SELECT a.id, a.id, 'm' || i, 'body', NOW() - i * INTERVAL '1 minute' FROM actors a, generate_series(1, 600) i WHERE a.name = 'owner';
        WITH texts AS (
            INSERT INTO chat_message_texts (message, from_actor_id)
            SELECT 'c' || i, a.id FROM actors a, generate_series(1, 600) i WHERE a.name = 'owner' RETURNING id, from_actor_id
        ) INSERT INTO chat_messages (message_text_id, to_actor_id) SELECT id, from_actor_id FROM texts;
        INSERT INTO chat_message_texts (message, from_actor_id, discussion_id)
        SELECT 'd' || i, a.id, 1 FROM actors a, generate_series(1, 600) i WHERE a.name = 'owner';
        INSERT INTO request_log (method, path, actor_id) SELECT 'POST', '/x', a.id FROM actors a, generate_series(1, 600) i WHERE a.name = 'owner';
        INSERT INTO error_log (subsystem, action, error_message, actor_id) SELECT 's', 'a', 'e', a.id FROM actors a, generate_series(1, 600) i WHERE a.name = 'owner'`); err != nil {
		t.Fatal(err)
	}
	var id int
	if err := pool.QueryRow(ctx, "SELECT id FROM actors WHERE name = 'owner'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	rt := &ContentRoutes{Common: &Common{DB: pool, Visibility: &visibility.Visibility{DB: pool, Admin: &permissions.Admin{DB: pool}}}}
	return pool, func(serve func(*ContentRoutes, http.ResponseWriter, *http.Request) error, key, body string) (int, bool, error) {
		t.Helper()
		r := httpapi.WithStateValue(httptest.NewRequest("POST", "/v1/admin/x", nil), &httpapi.State{
			ActorID: id, AuthenticatedUser: &httpapi.User{ID: id, Username: "owner"}, Body: json.RawMessage(body)})
		rec := httptest.NewRecorder()
		if err := serve(rt, rec, r); err != nil {
			return 0, false, err
		}
		var res map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		var rows []json.RawMessage
		if err := json.Unmarshal(res[key], &rows); err != nil {
			t.Fatal(err)
		}
		return len(rows), string(res["truncated"]) == "true", nil
	}
}

func TestAdminListLimitsInPostgres(t *testing.T) {
	_, list := listFixture(t)
	type route struct {
		name, key, fields string
		serve             func(*ContentRoutes, http.ResponseWriter, *http.Request) error
		// absent and null are the rows of an absent and of a null limit.
		absent, null int
		// marks is set for a route whose answer says that it is cut.
		marks bool
	}
	routes := []route{
		{"mail", "messages", ``, (*ContentRoutes).mailList, 50, 500, true},
		{"chat", "messages", ``, (*ContentRoutes).chatList, 50, 500, true},
		{"discussion", "messages", `"discussion_id":1`, (*ContentRoutes).chatList, 50, 500, true},
		{"api-log", "entries", ``, (*ContentRoutes).apiLog, 100, 100, false},
		{"error-log", "entries", ``, (*ContentRoutes).errorLog, 100, 100, false},
	}
	for _, c := range routes {
		body := func(limit string) string {
			parts := []string{}
			if c.fields != "" {
				parts = append(parts, c.fields)
			}
			if limit != "" {
				parts = append(parts, `"limit":`+limit)
			}
			return "{" + strings.Join(parts, ",") + "}"
		}
		for _, l := range []struct {
			limit string
			want  int
			cut   bool
		}{
			{"", c.absent, false},
			{"null", c.null, c.null == 500},
			{"10", 10, false},
			{"500", 500, false},
			{"501", 500, true},
			{"100000", 500, true},
			{`"100000"`, 500, true},
			// Postgres reads this as a number, JavaScript does not.
			{`"1_000_000"`, 500, true},
		} {
			n, cut, err := list(c.serve, c.key, body(l.limit))
			if err != nil || n != l.want || cut != (l.cut && c.marks) {
				t.Errorf("%s limit %s: %d rows, truncated %v, err %v; want %d, %v", c.name, l.limit, n, cut, err, l.want, l.cut && c.marks)
			}
		}
		// What Postgres refused before, it still refuses.
		for _, limit := range []string{"-1", `"abc"`, "2.5"} {
			if n, _, err := list(c.serve, c.key, body(limit)); err == nil {
				t.Errorf("%s limit %s: %d rows, want an error", c.name, limit, n)
			}
		}
	}
}

// A mail list stops at its byte budget, newest first, and leaves the
// connection usable for the next statement.
func TestMailListByteBudgetInPostgres(t *testing.T) {
	pool, list := listFixture(t)
	if _, err := pool.Exec(context.Background(), `INSERT INTO mail (from_actor_id, to_actor_id, subject, body, sent_at)
        SELECT id, id, 'big', repeat('x', 1024 * 1024), NOW() + i * INTERVAL '1 minute' FROM actors, generate_series(1, 20) i WHERE name = 'owner'`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		n, cut, err := list((*ContentRoutes).mailList, "messages", `{"limit":100}`)
		if err != nil || n != 7 || !cut {
			t.Fatalf("%d mails, truncated %v, err %v; want 7, true", n, cut, err)
		}
	}
	if n, cut, err := list((*ContentRoutes).chatList, "messages", `{"limit":10}`); err != nil || n != 10 || cut {
		t.Errorf("chat after a cut mail list: %d, %v, %v", n, cut, err)
	}
}
