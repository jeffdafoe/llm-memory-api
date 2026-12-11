package memory

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The LLM-1285 migration names the counterpart on the learnings that the
// listed virtual agents saved before the server did, when the one recipient
// of their replies in the window is home or work, so recall can keep each
// correspondent's learnings to that correspondent. The scratch database
// has every migration applied (to no rows); the test seeds a virtual agent's
// notes and the replies they came from, runs the up again, and checks each
// note's counterpart; then the down.
func TestCounterpartBackfillMigration(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	exec(t, pool, `
        INSERT INTO actors (name) VALUES ('code_review'), ('claude-general'), ('home'), ('work'), ('sirius42');
        INSERT INTO agent_configuration (actor_id, virtual) SELECT id, true FROM actors WHERE name IN ('code_review', 'claude-general');
        INSERT INTO discussions (id, topic, created_by_actor_id) SELECT 7, 'Fair', id FROM actors WHERE name = 'home';`)
	actor := func(name string) int {
		var id int
		if err := pool.QueryRow(ctx, "SELECT id FROM actors WHERE name = $1", name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	va, other, home, work, outsider := actor("code_review"), actor("claude-general"), actor("home"), actor("work"), actor("sirius42")
	t0 := "2026-12-01 12:00:00+00"
	at := func(minutes string) string { return "timestamptz '" + t0 + "' + interval '" + minutes + " minutes'" }
	mailReply := func(to int, minutes string) {
		exec(t, pool, "INSERT INTO mail (subject, body, from_actor_id, to_actor_id, sent_at) VALUES ('Re: x', 'reply', $1, $2, "+at(minutes)+")", va, to)
	}
	note := func(namespace, slug, title, content, minutes, metadata string) {
		exec(t, pool, "INSERT INTO documents (namespace, slug, title, content, created_at, metadata) VALUES ($1, $2, $3, $4, "+at(minutes)+", $5::jsonb)",
			namespace, slug, title, content, metadata)
	}

	// A transcript is never recalled and is left as it is.
	note("code_review", "conversations/a", "mail", "## Metadata\n- **Trigger:** mail\n- **From:** home\n", "0", "{}")

	// One mail reply to home, a minute before the learning.
	mailReply(home, "0")
	note("code_review", "learnings/mail-home", "Learning 20261201-120100 (mail)", "x", "1", "{}")
	// Replies to home and to work in the window: ambiguous.
	mailReply(home, "30")
	mailReply(work, "32")
	note("code_review", "learnings/mail-both", "Learning 20261201-123300 (mail)", "x", "33", "{}")
	// The only reply is twenty minutes old: outside the window.
	mailReply(work, "60")
	note("code_review", "learnings/mail-old", "Learning 20261201-132000 (mail)", "x", "80", "{}")
	// A chat reply to work; a mail reply to home in the same window is
	// another kind of exchange and does not count.
	mailReply(home, "100")
	exec(t, pool, "INSERT INTO chat_message_texts (id, message, from_actor_id, sent_at) VALUES (1, 'hi', $1, "+at("100")+")", va)
	exec(t, pool, "INSERT INTO chat_messages (id, to_actor_id, message_text_id) VALUES (1, $1, 1)", work)
	note("code_review", "learnings/chat-work", "Learning 20261201-134100 (chat)", "x", "101", "{}")
	// Replies only to an outsider: the one counterpart is not eligible.
	mailReply(outsider, "500")
	note("code_review", "learnings/outsider-only", "Learning 20261201-202100 (mail)", "x", "501", "{}")
	// Replies to home and to an outsider: ambiguous, not narrowed to home.
	mailReply(home, "600")
	mailReply(outsider, "601")
	note("code_review", "learnings/mixed", "Learning 20261201-220200 (mail)", "x", "602", "{}")
	// A post in discussion 7: discussions are not eligible.
	exec(t, pool, "INSERT INTO chat_message_texts (id, message, from_actor_id, discussion_id, sent_at) VALUES (2, 'hi', $1, 7, "+at("200")+")", va)
	note("code_review", "learnings/discussion", "Learning 20261201-152100 (discussion)", "x", "201", "{}")
	// A learning that already has a counterpart keeps it.
	mailReply(work, "300")
	note("code_review", "learnings/tagged", "Learning 20261201-170100 (mail)", "x", "301", `{"counterpart": "actor:999"}`)
	// Not a virtual agent's namespace: untouched.
	note("home", "learnings/mine", "Learning 20261201-170100 (mail)", "x", "301", "{}")
	// A virtual agent outside the list (it had outside correspondents):
	// untouched, even with a clean match.
	exec(t, pool, "INSERT INTO mail (subject, body, from_actor_id, to_actor_id, sent_at) VALUES ('Re: x', 'reply', $1, $2, "+at("400")+")", other, home)
	note("claude-general", "learnings/outside", "Learning 20261201-184100 (mail)", "x", "401", "{}")

	run := func(name string) {
		t.Helper()
		sql, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		exec(t, pool, string(sql))
	}
	counterparts := func() map[string]string {
		t.Helper()
		rows, err := pool.Query(ctx, "SELECT namespace || '/' || slug, COALESCE(metadata->>'counterpart', '') FROM documents ORDER BY 1")
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, r := range must(pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Key, Value string }]))(t) {
			out[r.Key] = r.Value
		}
		return out
	}

	run("LLM-1285-va-note-counterpart_up.sql")
	want := map[string]string{
		"code_review/conversations/a":         "",
		"code_review/learnings/mail-home":     "actor:" + strconv.Itoa(home),
		"code_review/learnings/mail-both":     "",
		"code_review/learnings/mail-old":      "",
		"code_review/learnings/chat-work":     "actor:" + strconv.Itoa(work),
		"code_review/learnings/discussion":    "",
		"code_review/learnings/outsider-only": "",
		"code_review/learnings/mixed":         "",
		"code_review/learnings/tagged":        "actor:999",
		"home/learnings/mine":                 "",
		"claude-general/learnings/outside":    "",
	}
	if got := counterparts(); !reflect.DeepEqual(got, want) {
		t.Errorf("after up:\n got %v\nwant %v", got, want)
	}

	// The down leaves every counterpart in place.
	run("LLM-1285-va-note-counterpart_down.sql")
	if got := counterparts(); !reflect.DeepEqual(got, want) {
		t.Errorf("after down:\n got %v\nwant %v", got, want)
	}
}

// must is the value of a two-result call, failing the test on its error.
func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}
