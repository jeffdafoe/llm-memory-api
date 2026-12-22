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

// The pending read on the real schema (LLM-1466): the newest are kept, but an
// invitation from the agent's own account is never pushed out by other
// accounts', nor a vote of the discussion the caller names by other
// discussions' votes. norma is actor 2 and bob, of another account, 3.
func TestDiscussionPendingLimitsDB(t *testing.T) {
	fx := newAgentFixture(t)
	fx.exec(`DELETE FROM discussion_participants WHERE actor_id = 2`)
	fx.exec(`INSERT INTO actors (id, name, created_by) VALUES (10, 'normas-agent', 2)`)
	const day = `TIMESTAMPTZ '2026-01-01'`
	// invite adds n discussions by the creator, a minute apart, with norma
	// in the participant status.
	invite := func(from, n, creator, contextLength int, status string) {
		t.Helper()
		fx.exec(`INSERT INTO discussions (id, topic, status, created_by_actor_id, context, created_at)
		    SELECT i, 'topic ' || i || '.', 'waiting', $3::int, repeat('c', $4), `+day+` + i * INTERVAL '1 minute'
		    FROM generate_series($1::int, $1::int + $2::int - 1) i`, from, n, creator, contextLength)
		fx.exec(`INSERT INTO discussion_participants (discussion_id, actor_id, status)
		    SELECT i, 2, $3::text FROM generate_series($1::int, $1::int + $2::int - 1) i`, from, n, status)
	}
	// Both ways of asking, with the same expectation.
	both := func(truncated bool, texts ...string) {
		t.Helper()
		rest, tool := "!truncated", "!INCOMPLETE"
		if truncated {
			rest, tool = `"truncated":true`, "INCOMPLETE:"
		}
		fx.want("norma-token", "/discussion/pending", `{}`, 200, append([]string{rest}, texts...)...)
		fx.wantTool("norma", "discussion_pending", `{}`, append([]string{tool}, texts...)...)
	}

	invite(1000, 500, 3, 1, "invited")
	both(false, "topic 1000.", "topic 1499.")
	invite(1500, 1, 3, 1, "invited")
	both(true, "!topic 1000.", "topic 1001.", "topic 1500.")
	// The oldest of all, but from norma's own agent.
	invite(900, 1, 10, 1, "invited")
	both(true, "topic 900.", "!topic 1001.", "topic 1002.", "topic 1500.")
	// It is first, and marked with the key by which the discuss client accepts it.
	fx.want("norma-token", "/discussion/pending", `{}`, 200,
		`{"invited_discussions":[{"id":900,`, `"created_by":"normas-agent","created_by_same_account":true`)
	// The same for the deferred ones, which have their own limit.
	invite(2000, 501, 3, 1, "deferred")
	invite(901, 1, 10, 1, "deferred")
	both(true, "topic 901.", "!topic 2001.", "topic 2002.", "topic 2500.", "topic 900.", "topic 1500.")

	// Among discussions of the same moment the highest id counts as newest.
	fx.exec(`UPDATE discussions SET created_at = ` + day + ` WHERE id >= 1000`)
	both(true, "topic 900.", "!topic 1001.", "topic 1002.", "topic 1500.")

	// 300 contexts of 10,000 characters are over 2 MiB, whatever else waits.
	fx.exec(`DELETE FROM discussion_participants WHERE actor_id = 2`)
	invite(3000, 300, 3, 10000, "invited")
	both(true, "topic 3299.", "!topic 3000.")
	fx.exec(`DELETE FROM discussion_participants WHERE actor_id = 2`)

	// norma has joined 4000, async, with 501 open votes, and 4001, realtime,
	// with one that is older than all of them.
	fx.exec(`INSERT INTO discussions (id, topic, status, mode, created_by_actor_id) VALUES
	    (4000, 'async one', 'active', 'async', 3), (4001, 'realtime one', 'active', 'realtime', 3)`)
	fx.setParticipant(4000, 2, "joined")
	fx.setParticipant(4001, 2, "joined")
	fx.exec(`INSERT INTO discussion_votes (id, discussion_id, question, proposed_by_actor_id, created_at)
	    SELECT i, 4000, 'question ' || i || '.', 3, ` + day + ` + i * INTERVAL '1 minute' FROM generate_series(1000, 1500) i`)
	fx.exec(`INSERT INTO discussion_votes (id, discussion_id, question, proposed_by_actor_id, created_at)
	    VALUES (999, 4001, 'question 999.', 3, ` + day + `)`)
	both(true, "!question 1000.", "question 1001.", "question 1500.", "!question 999.")
	fx.want("norma-token", "/discussion/pending", `{"discussion_id":4001}`, 200,
		`"truncated":true`, "question 999.", "!question 1001.", "question 1002.", "question 1500.")
	// A ballot takes its vote off the list and makes room for the oldest.
	fx.want("norma-token", "/discussion/vote/cast", `{"vote_id":1500,"choice":1}`, 200)
	both(false, "question 1000.", "question 1499.", "!question 1500.", "!question 999.")
}
