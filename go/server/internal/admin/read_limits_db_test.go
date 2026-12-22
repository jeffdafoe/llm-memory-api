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
	rt := &ContentRoutes{
		Common:     &Common{DB: pool, Visibility: &visibility.Visibility{DB: pool, Admin: &permissions.Admin{DB: pool}}},
		Namespaces: &permissions.Namespaces{DB: pool},
	}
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

// A mail list stops at its byte budget, newest first, and the lists after it
// still work.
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

// The discussion list holds the newest 500 discussions, and fewer when their
// topics are long. The caller is no superadmin, so the statement runs with
// its visibility filter, alone and with the status filter.
func TestDiscussionListLimitsInPostgres(t *testing.T) {
	pool, list := listFixture(t)
	add := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	want := func(body string, rows int, cut bool) {
		t.Helper()
		if n, truncated, err := list((*ContentRoutes).discussionsList, "discussions", body); err != nil || n != rows || truncated != cut {
			t.Errorf("%s: %d discussions, truncated %v, err %v; want %d, %v", body, n, truncated, err, rows, cut)
		}
	}
	// Newer than all others, but its participant is an actor that the caller
	// cannot see. It would be one too many in every count below.
	add(`INSERT INTO actors (name) VALUES ('stranger');
        INSERT INTO discussions (id, topic, status, created_by_actor_id, created_at)
        SELECT 900, 'hidden', 'concluded', id, NOW() + INTERVAL '1 day' FROM actors WHERE name = 'stranger';
        INSERT INTO discussion_participants (discussion_id, actor_id) SELECT 900, id FROM actors WHERE name = 'stranger'`)
	// With the fixture's own discussion, exactly 500.
	add(`INSERT INTO discussions (id, topic, status, created_by_actor_id, created_at)
        SELECT 1000 + i, 't' || i, 'concluded', a.id, NOW() - i * INTERVAL '1 minute' FROM actors a, generate_series(1, 499) i WHERE a.name = 'owner'`)
	want(`{}`, 500, false)
	want(`{"status":"concluded"}`, 499, false)
	add(`INSERT INTO discussions (id, topic, status, created_by_actor_id, created_at)
        SELECT 2000 + i, 't' || i, 'concluded', a.id, NOW() - INTERVAL '1 day' FROM actors a, generate_series(1, 2) i WHERE a.name = 'owner'`)
	want(`{}`, 500, true)
	want(`{"status":"concluded"}`, 500, true)
	want(`{"status":"active"}`, 1, false)
	// The newest five have topics of 512 KiB: three fit in 2 MiB, because
	// the fourth is over it with the other columns.
	add(`INSERT INTO discussions (id, topic, status, created_by_actor_id, created_at)
        SELECT 3000 + i, repeat('x', 512 * 1024), 'concluded', a.id, NOW() + i * INTERVAL '1 minute' FROM actors a, generate_series(1, 5) i WHERE a.name = 'owner'`)
	want(`{}`, 3, true)
}

// The dashboard's mail and discussions stop at their byte budgets, each with
// its own key, and the queries after the two cut ones still work: all of it
// in one answer. A cut list does not change the counts of the tiles.
func TestDashboardByteBudgetsInPostgres(t *testing.T) {
	pool, list := listFixture(t)
	want := func(mail, discussions int, truncated, allMail, allDiscussions string) {
		t.Helper()
		var got map[string]json.RawMessage
		if _, _, err := list(func(rt *ContentRoutes, w http.ResponseWriter, r *http.Request) error {
			rec := httptest.NewRecorder()
			if err := rt.dashboardSummary(rec, r); err != nil {
				return err
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				return err
			}
			_, err := w.Write(rec.Body.Bytes())
			return err
		}, "mail", `{}`); err != nil {
			t.Fatal(err)
		}
		if m, d := rowCount(t, got["mail"]), rowCount(t, got["discussions"]); m != mail || d != discussions {
			t.Errorf("%d mails, %d discussions; want %d, %d", m, d, mail, discussions)
		}
		// An absent key is the empty string.
		if m, d := string(got["mail_truncated"]), string(got["discussions_truncated"]); m != truncated || d != truncated {
			t.Errorf("mail_truncated %q, discussions_truncated %q; want %q", m, d, truncated)
		}
		// Every mail here is unread and every discussion is active.
		if u, m, d := string(got["unread_mail_count"]), string(got["total_mail_count"]), string(got["active_discussion_count"]); u != allMail || m != allMail || d != allDiscussions {
			t.Errorf("%s unread of %s mails, %s active discussions; want %s, %s, %s", u, m, d, allMail, allMail, allDiscussions)
		}
		if string(got["error_count_24h"]) != "600" {
			t.Errorf("error_count_24h %s, want 600", got["error_count_24h"])
		}
	}
	want(15, 1, "", "600", "1")
	if _, err := pool.Exec(context.Background(), `INSERT INTO mail (from_actor_id, to_actor_id, subject, body, sent_at)
        SELECT id, id, 'big', repeat('x', 1024 * 1024), NOW() + i * INTERVAL '1 minute' FROM actors, generate_series(1, 20) i WHERE name = 'owner';
        INSERT INTO discussions (id, topic, created_by_actor_id, created_at)
        SELECT 1000 + i, repeat('x', 512 * 1024), id, NOW() + i * INTERVAL '1 minute' FROM actors, generate_series(1, 5) i WHERE name = 'owner'`); err != nil {
		t.Fatal(err)
	}
	want(7, 3, "true", "620", "6")
}

// The dashboard's tiles count every unread mail, every mail and every active
// discussion that the caller can see, also past the 15 mails and 10
// discussions in its lists, and nothing that the lists would not show
// (LLM-1461).
func TestDashboardCountsPastItsListsInPostgres(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	// The numbers of rows differ from each other, so that a wrong count shows
	// which rows are wrong. "owner" sees itself and "helper", which it created.
	if _, err := pool.Exec(ctx, `INSERT INTO actors (name) VALUES ('owner'), ('stranger'), ('admin');
        INSERT INTO actors (name, created_by) SELECT 'helper', id FROM actors WHERE name = 'owner';
        INSERT INTO admin_permissions (actor_id, resource, action) SELECT id, '*', '*' FROM actors WHERE name = 'admin';
        CREATE FUNCTION pg_temp.a(text) RETURNS integer LANGUAGE sql AS 'SELECT id FROM actors WHERE name = $1';
        INSERT INTO mail (from_actor_id, to_actor_id, subject, body, acked_at, deleted_at)
        SELECT pg_temp.a(f), pg_temp.a(t), 's', 'b', acked, deleted FROM (VALUES
            ('stranger', 'owner', 20, NULL::timestamptz, NULL::timestamptz),
            ('owner', 'stranger', 3, NULL, NULL),
            ('stranger', 'helper', 2, NULL, NULL),
            ('stranger', 'owner', 30, NOW(), NULL),
            ('stranger', 'owner', 100, NULL, NOW()),
            ('stranger', 'admin', 200, NULL, NULL),
            (NULL, 'owner', 400, NULL, NULL)) v(f, t, n, acked, deleted), generate_series(1, n);
        INSERT INTO discussions (id, topic, status, created_by_actor_id)
        SELECT i, 't', CASE WHEN i <= 12 THEN 'active' WHEN i <= 17 THEN 'concluded' WHEN i <= 20 THEN 'waiting' ELSE 'active' END, pg_temp.a('owner')
        FROM generate_series(1, 27) i;
        INSERT INTO discussion_participants (discussion_id, actor_id) SELECT id, pg_temp.a('owner') FROM discussions;
        INSERT INTO discussion_participants (discussion_id, actor_id) SELECT id, pg_temp.a('stranger') FROM discussions WHERE id > 20`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		caller                               string
		mail, discussions                    int
		activeCount, unreadCount, totalCount string
	}{
		// Discussions 21 to 27 have a participant that owner cannot see.
		{"owner", 15, 10, "12", "25", "55"},
		{"admin", 15, 10, "19", "225", "255"},
		// Its only discussions have owner in them, whom it cannot see.
		{"stranger", 15, 0, "0", "225", "255"},
	} {
		var id int
		if err := pool.QueryRow(ctx, "SELECT id FROM actors WHERE name = $1", c.caller).Scan(&id); err != nil {
			t.Fatal(err)
		}
		admin := &permissions.Admin{DB: pool}
		rt := &ContentRoutes{
			Common:     &Common{DB: pool, Visibility: &visibility.Visibility{DB: pool, Admin: admin}},
			Namespaces: &permissions.Namespaces{DB: pool},
		}
		r := httpapi.WithStateValue(httptest.NewRequest("POST", "/v1/admin/dashboard", nil), &httpapi.State{
			ActorID: id, AuthenticatedUser: &httpapi.User{ID: id, Username: c.caller}, Body: json.RawMessage(`{}`)})
		rec := httptest.NewRecorder()
		if err := rt.dashboardSummary(rec, r); err != nil {
			t.Fatal(err)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if m, d := rowCount(t, got["mail"]), rowCount(t, got["discussions"]); m != c.mail || d != c.discussions {
			t.Errorf("%s: %d mails, %d discussions in the lists; want %d, %d", c.caller, m, d, c.mail, c.discussions)
		}
		for key, want := range map[string]string{
			"active_discussion_count": c.activeCount, "unread_mail_count": c.unreadCount, "total_mail_count": c.totalCount,
		} {
			if string(got[key]) != want {
				t.Errorf("%s: %s %q, want %s", c.caller, key, got[key], want)
			}
		}
	}
}

// rowCount is the number of rows in one list of an answer.
func rowCount(t *testing.T, list json.RawMessage) int {
	t.Helper()
	var rows []json.RawMessage
	if err := json.Unmarshal(list, &rows); err != nil {
		t.Fatal(err)
	}
	return len(rows)
}
