package server

import (
	"fmt"
	"strings"
	"testing"
)

// The limits of LLM-1454 through the assembled handler, on the real schema:
// a text at its maximum is stored whole, over REST, MCP and the admin route,
// and one character more is refused and stores nothing.
func TestDiscussionTextMaximumsDB(t *testing.T) {
	fx := newAgentFixture(t)
	// "é" is one character and two bytes, so a byte count would refuse it.
	text := func(n int) string { return strings.Repeat("é", n) }
	stored := func(what, table, column string, max, want int) {
		t.Helper()
		if n := fx.count(fmt.Sprintf("SELECT count(*) FROM %s WHERE length(%s) = $1", table, column), max); n != want {
			t.Errorf("%s: %d stored at the maximum, want %d", what, n, want)
		}
		if n := fx.count(fmt.Sprintf("SELECT count(*) FROM %s WHERE length(%s) > $1", table, column), max); n != 0 {
			t.Errorf("%s: %d stored over the maximum", what, n)
		}
	}

	// norma may be in one open discussion at a time.
	finish := func() {
		fx.exec(`UPDATE discussions SET status = 'concluded' WHERE created_by_actor_id = 2`)
	}
	create := func(n int) string { return `{"topic":"` + text(n) + `","participants":["norma","bob"]}` }
	fx.want("norma-token", "/discussion/create", create(1001), 400, "topic exceeds 1000 chars")
	fx.want("norma-token", "/discussion/create", create(1000), 200)
	finish()
	fx.wantTool("norma", "discussion_create", create(1001), "topic exceeds 1000 chars")
	fx.wantTool("norma", "discussion_create", create(1000), "created [realtime]")
	finish()
	fx.want("norma-token", "/admin/discussions/create", create(1001), 400, "topic exceeds 1000 chars")
	// The admin route sanitizes first too: this one is over the maximum only
	// with the zero-width characters that are stripped.
	fx.want("norma-token", "/admin/discussions/create", `{"topic":"`+strings.Repeat("é\u200b", 1000)+`","participants":["norma","bob"]}`, 200)
	stored("topic", "discussions", "topic", 1000, 3)

	// Discussion 1 is the fixture's, active and with bob joined.
	propose := func(n int) string { return `{"discussion_id":1,"question":"` + text(n) + `"}` }
	fx.want("bob-token", "/discussion/vote/propose", propose(4001), 400, "question exceeds 4000 chars")
	fx.want("bob-token", "/discussion/vote/propose", propose(4000), 200)
	fx.wantTool("bob", "discussion_vote_propose", propose(4001), "question exceeds 4000 chars")
	fx.wantTool("bob", "discussion_vote_propose", propose(4000), "proposed in discussion #1")
	stored("question", "discussion_votes", "question", 4000, 2)

	first := fx.count("SELECT min(id) FROM discussion_votes WHERE length(question) = 4000")
	second := fx.count("SELECT max(id) FROM discussion_votes WHERE length(question) = 4000")
	// A refused ballot leaves the vote open, so
	// the voter can cast it again with a shorter reason.
	cast := func(vote, n int) string {
		return fmt.Sprintf(`{"vote_id":%d,"choice":1,"reason":"%s"}`, vote, text(n))
	}
	fx.want("bob-token", "/discussion/vote/cast", cast(first, 2001), 400, "reason exceeds 2000 chars")
	fx.want("bob-token", "/discussion/vote/cast", cast(first, 2000), 200)
	fx.wantTool("bob", "discussion_vote_cast", cast(second, 2001), "reason exceeds 2000 chars")
	fx.wantTool("bob", "discussion_vote_cast", cast(second, 2000), fmt.Sprintf("Vote cast on #%d", second))
	stored("reason", "discussion_ballots", "reason", 2000, 2)
}

// An agent in more discussions than one list returns gets the newest and is
// told so. The status filter still finds an older one that is open, and a row
// stored before the maximums is listed as it is.
func TestDiscussionListLimitsDB(t *testing.T) {
	fx := newAgentFixture(t)
	add := func(from, n, contextLength int) {
		t.Helper()
		fx.exec(`INSERT INTO discussions (id, topic, status, created_by_actor_id, context, created_at)
		    SELECT i, 'topic ' || i || '.', 'concluded', 2, repeat('c', $3), TIMESTAMPTZ '2026-01-01' + i * INTERVAL '1 minute'
		    FROM generate_series($1::int, $1::int + $2::int - 1) i`, from, n, contextLength)
		fx.exec(`INSERT INTO discussion_participants (discussion_id, actor_id, status)
		    SELECT i, 2, 'left' FROM generate_series($1::int, $1::int + $2::int - 1) i`, from, n)
	}
	fx.exec(`DELETE FROM discussion_participants WHERE actor_id = 2`)

	add(1000, 500, 1)
	fx.want("norma-token", "/discussion/list", `{}`, 200, "topic 1000.", "topic 1499.", "!truncated")
	fx.wantTool("norma", "discussion_list", `{}`, "topic 1000.", "topic 1499.", "!INCOMPLETE")

	add(1500, 1, 1)
	fx.exec(`UPDATE discussions SET status = 'active', topic = 'old and open ' || repeat('x', 3000) WHERE id = 1000`)
	fx.want("norma-token", "/discussion/list", `{}`, 200, `"truncated":true`, "topic 1001.", "topic 1500.", "!old and open")
	fx.wantTool("norma", "discussion_list", `{}`, "INCOMPLETE:", "topic 1001.", "topic 1500.", "!old and open")
	fx.want("norma-token", "/discussion/list", `{"status":"active"}`, 200, "old and open", "!truncated")
	fx.wantTool("norma", "discussion_list", `{"status":"active"}`, "old and open", "!INCOMPLETE")

	// Among discussions of the same moment the highest id counts as newest.
	fx.exec(`UPDATE discussions SET created_at = '2026-01-01' WHERE created_by_actor_id = 2`)
	fx.want("norma-token", "/discussion/list", `{}`, 200, `"truncated":true`, "topic 1001.", "!old and open")
	fx.wantTool("norma", "discussion_list", `{}`, "INCOMPLETE:", "topic 1001.", "!old and open")

	// 300 contexts of 10,000 characters are over 2 MiB.
	add(2000, 300, 10000)
	fx.want("norma-token", "/discussion/list", `{}`, 200, `"truncated":true`, "topic 2299.", "!topic 2000.")
	fx.wantTool("norma", "discussion_list", `{}`, "INCOMPLETE:", "topic 2299.", "!topic 2000.")
}
