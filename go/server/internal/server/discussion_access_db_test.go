package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/discussion"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/system"
)

// newDiscussionFixture is the account fixture (bob has joined discussion 1,
// norma discussion 2) with an open vote, 3, in discussion 1.
func newDiscussionFixture(t *testing.T) *accountFixture {
	t.Helper()
	fx := newAccountFixture(t)
	for key, value := range map[string]string{
		"discussion_wait_timeout_realtime": "5", "discussion_wait_timeout_async": "60",
		"discussion_defer_timeout": "60", "max_defer_count": "3", "signup_funnel_since": "2026-10-01T00:00:00.000000Z",
	} {
		fx.s.Config.Set(key, value)
	}
	fx.exec(`INSERT INTO actors (id, name) VALUES (4, 'system')`)
	fx.exec(`INSERT INTO discussion_votes (id, discussion_id, question, status, proposed_by_actor_id) VALUES (3, 1, 'open vote', 'open', 3)`)
	return fx
}

// tool calls an MCP tool as the account, past the bearer check, and returns
// the response.
func (fx *accountFixture) tool(agent, name, args string) string {
	fx.t.Helper()
	ids := map[string]int{"root": 1, "norma": 2, "bob": 3, "helper": 5}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": json.RawMessage(args)},
	})
	if err != nil {
		fx.t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	httpapi.WithState(httpapi.ParseJSONBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := httpapi.StateOf(r)
		st.MCPAgent, st.MCPActorID = agent, ids[agent]
		st.MCPPermissions = []string{
			"mcp_chat_send", "mcp_discussion_create", "mcp_discussion_list", "mcp_discussion_status", "mcp_discussion_join",
			"mcp_discussion_vote_propose", "mcp_discussion_vote_cast", "mcp_discussion_vote_status", "mcp_discussion_pending",
			"mcp_discussion_conclude", "mcp_discussion_leave",
		}
		fx.s.MCP.ServeHTTP(w, r)
	}))).ServeHTTP(w, r)
	return w.Body.String()
}

// wantTool calls the tool and checks its texts, as want does for a route.
func (fx *accountFixture) wantTool(agent, name, args string, texts ...string) {
	fx.t.Helper()
	got := fx.tool(agent, name, args)
	for _, text := range texts {
		unwanted, not := strings.CutPrefix(text, "!")
		if strings.Contains(got, unwanted) == not {
			fx.t.Errorf("%s %s %s: %s, want %q", agent, name, args, got, text)
		}
	}
}

func (fx *accountFixture) setParticipant(discussionID, actorID int, status string) {
	fx.t.Helper()
	fx.exec(`INSERT INTO discussion_participants (discussion_id, actor_id, status) VALUES ($1, $2, $3)
	    ON CONFLICT (discussion_id, actor_id) DO UPDATE SET status = $3`, discussionID, actorID, status)
}

func (fx *accountFixture) count(sql string, args ...any) int {
	fx.t.Helper()
	var n int
	if err := fx.pool.QueryRow(fx.t.Context(), sql, args...).Scan(&n); err != nil {
		fx.t.Fatal(err)
	}
	return n
}

// An account that was never invited cannot read a discussion, join it, post
// in it or vote in it, whoever it is.
func TestDiscussionIsClosedToOthersDB(t *testing.T) {
	fx := newDiscussionFixture(t)

	fx.want("norma-token", "/discussion/join", `{"discussion_id":1}`, 403, "NOT_PARTICIPANT")
	fx.want("norma-token", "/chat/send", `{"discussion_id":1,"message":"m"}`, 403, "NOT_JOINED")
	fx.want("norma-token", "/chat/send", `{"channel":"discussion-1","message":"m"}`, 403, "NOT_JOINED")
	fx.want("norma-token", "/chat/send", `{"discussion_id":1,"to_agents":["bob"],"message":"m"}`, 403, "NOT_JOINED")
	fx.want("norma-token", "/discussion/vote/propose", `{"discussion_id":1,"question":"q"}`, 403, "NOT_PARTICIPANT")
	fx.want("norma-token", "/discussion/vote/cast", `{"vote_id":3,"choice":1}`, 403, "NOT_PARTICIPANT")

	for _, agent := range []string{"norma", "root"} {
		fx.wantTool(agent, "discussion_list", `{}`, "!bobs topic")
		fx.wantTool(agent, "discussion_list", `{"agent":"bob"}`, "Identity mismatch", "!bobs topic")
		fx.wantTool(agent, "discussion_status", `{"discussion_id":1}`, "Not a participant", "!bobs topic")
		fx.wantTool(agent, "discussion_vote_status", `{"vote_id":1}`, "Not a participant", "!bobs vote")
		fx.wantTool(agent, "discussion_join", `{"discussion_id":1}`, "not a participant")
		fx.wantTool(agent, "chat_send", `{"discussion_id":1,"message":"m"}`, "has not joined")
		fx.wantTool(agent, "discussion_vote_propose", `{"discussion_id":1,"question":"q"}`, "not a participant")
		fx.wantTool(agent, "discussion_vote_cast", `{"vote_id":3,"choice":1}`, "not a participant")
	}
	if n := fx.count("SELECT count(*) FROM discussion_participants WHERE discussion_id = 1"); n != 1 {
		t.Errorf("%d participants, want 1", n)
	}
	if n := fx.count("SELECT count(*) FROM chat_message_texts WHERE discussion_id = 1 AND from_actor_id <> 4"); n != 0 {
		t.Errorf("%d messages posted", n)
	}
	if n := fx.count("SELECT count(*) FROM discussion_ballots"); n != 0 {
		t.Errorf("%d ballots cast", n)
	}
}

// An invited account reads the discussion at once and may post and vote when
// it has joined. Having deferred, timed out or left does not take that away.
func TestInvitedAccountJoinsDB(t *testing.T) {
	for _, status := range []string{"invited", "deferred", "timed_out", "left"} {
		t.Run(status, func(t *testing.T) {
			fx := newDiscussionFixture(t)
			fx.exec("UPDATE discussion_participants SET status = 'left' WHERE discussion_id = 2")
			fx.setParticipant(1, 2, status)
			fx.setParticipant(1, 1, status)

			fx.want("norma-token", "/discussion/status", `{"discussion_id":1}`, 200, "bobs topic")
			fx.want("norma-token", "/discussion/vote/status", `{"vote_id":3}`, 200, "open vote")
			fx.want("norma-token", "/chat/send", `{"discussion_id":1,"message":"m"}`, 403, "NOT_JOINED")
			fx.want("norma-token", "/discussion/vote/cast", `{"vote_id":3,"choice":1}`, 403, "NOT_JOINED")
			fx.want("norma-token", "/discussion/join", `{"discussion_id":1}`, 200, `"status":"joined"`)
			fx.want("norma-token", "/chat/send", `{"discussion_id":1,"message":"m"}`, 200, "bob", "!norma\",\"sent_at")
			fx.want("norma-token", "/discussion/vote/cast", `{"vote_id":3,"choice":1}`, 200)

			fx.wantTool("root", "discussion_list", `{}`, "bobs topic", "!normas topic")
			fx.wantTool("root", "discussion_list", `{"agent":"root","status":"active"}`, "bobs topic")
			fx.wantTool("root", "discussion_status", `{"discussion_id":1}`, "bobs topic")
			fx.wantTool("root", "discussion_vote_status", `{"vote_id":3}`, "open vote", "norma: choice 1")
			fx.wantTool("root", "chat_send", `{"discussion_id":1,"message":"m"}`, "has not joined")
			fx.wantTool("root", "discussion_join", `{"discussion_id":1}`, "root joined discussion #1")
			fx.wantTool("root", "chat_send", `{"discussion_id":1,"message":"m"}`, "Message sent to")
			fx.wantTool("root", "discussion_vote_cast", `{"vote_id":3,"choice":1}`, "Vote cast")
		})
	}
}

// A finished discussion stays readable for its participants and takes no
// joins and no posts.
func TestFinishedDiscussionDB(t *testing.T) {
	for _, status := range []string{"concluded", "cancelled", "timed_out"} {
		t.Run(status, func(t *testing.T) {
			fx := newDiscussionFixture(t)
			fx.exec("UPDATE discussions SET status = $1 WHERE id = 1", status)
			fx.setParticipant(1, 3, "left")
			fx.want("bob-token", "/discussion/status", `{"discussion_id":1}`, 200, "bobs topic")
			fx.wantTool("bob", "discussion_status", `{"discussion_id":1}`, "bobs topic")
			fx.want("bob-token", "/discussion/join", `{"discussion_id":1}`, 400, "not accepting joins")
			fx.want("norma-token", "/discussion/join", `{"discussion_id":1}`, 403, "NOT_PARTICIPANT")
			fx.wantTool("norma", "discussion_join", `{"discussion_id":1}`, "not a participant")
			fx.wantTool("bob", "discussion_join", `{"discussion_id":1}`, "not accepting joins")
			fx.want("bob-token", "/chat/send", `{"discussion_id":1,"message":"m"}`, 403, "NOT_JOINED")
		})
	}
}

// newAgentFixture is the discussion fixture with two virtual agents: helper
// (5), bob's private one, and everyones (6), which any account may use. norma
// is in no discussion.
func newAgentFixture(t *testing.T) *accountFixture {
	t.Helper()
	fx := newDiscussionFixture(t)
	fx.s.Config.Set("virtual_agent_response_delay_seconds", "0")
	fx.s.Config.Set("virtual_agent_response_stagger_seconds", "0")
	fx.exec(`UPDATE discussions SET status = 'concluded' WHERE id = 2`)
	fx.exec(`UPDATE discussion_participants SET status = 'left' WHERE discussion_id = 2`)
	fx.exec(`SELECT setval('discussions_id_seq', 100)`)
	fx.exec(`SELECT setval('discussion_votes_id_seq', 100)`)
	fx.exec(`INSERT INTO actors (id, name, created_by) VALUES (5, 'helper', 3), (6, 'everyones', 3)`)
	fx.exec(`INSERT INTO agent_configuration (actor_id, virtual) VALUES (5, TRUE), (6, TRUE)`)
	fx.exec(`INSERT INTO virtual_agent_access (virtual_agent_id, grantee_actor_id) VALUES (6, NULL)`)
	return fx
}

func (fx *accountFixture) participant(discussionID, actorID int) string {
	fx.t.Helper()
	var status string
	if err := fx.pool.QueryRow(fx.t.Context(), "SELECT COALESCE((SELECT status FROM discussion_participants WHERE discussion_id = $1 AND actor_id = $2), '')",
		discussionID, actorID).Scan(&status); err != nil {
		fx.t.Fatal(err)
	}
	return status
}

// A discussion takes a virtual agent only when its creator may use it, on
// every way to create one.
func TestDiscussionAgentNeedsAccessDB(t *testing.T) {
	fx := newAgentFixture(t)
	const refused = "does not have access to agent"
	fx.wantTool("norma", "discussion_create", `{"topic":"t","participants":["norma","helper"]}`, refused)
	fx.want("norma-token", "/discussion/create", `{"topic":"t","participants":["norma","helper"]}`, 403, refused)
	fx.want("norma-token", "/discussion/create", `{"topic":"t","participants":["norma","bob"],"optional_participants":["helper"]}`, 403, refused)
	fx.want("norma-token", "/admin/discussions/create", `{"topic":"t","participants":["helper"]}`, 403, refused)
	if n := fx.count("SELECT count(*) FROM discussions"); n != 2 {
		t.Errorf("%d discussions, want 2", n)
	}

	// An agent the creator may use still joins in the same step.
	// Its opening answer stays outside the test.
	fx.s.Config.Set("virtual_agent_response_delay_seconds", "600")
	fx.wantTool("norma", "discussion_create", `{"topic":"t","participants":["norma","everyones"]}`, "everyones (joined)")
	if got := fx.participant(101, 6); got != "joined" {
		t.Errorf("everyones is %q", got)
	}
}

// An invited agent joins only while the discussion's creator may use it. Only
// a superadmin can join one by hand.
func TestDiscussionAgentJoinNeedsAccessDB(t *testing.T) {
	fx := newAgentFixture(t)
	fx.exec(`INSERT INTO discussions (id, topic, status, created_by_actor_id) VALUES (50, 't', 'active', 2)`)
	fx.setParticipant(50, 2, "joined")
	fx.want("root-token", "/discussion/join", `{"discussion_id":50,"agent":"helper"}`, 403, "NOT_PARTICIPANT")
	fx.setParticipant(50, 5, "invited")
	fx.want("root-token", "/discussion/join", `{"discussion_id":50,"agent":"helper"}`, 403, "does not have access to agent")
	fx.wantTool("helper", "discussion_join", `{"discussion_id":50}`, "does not have access to agent")
	fx.exec(`INSERT INTO virtual_agent_access (virtual_agent_id, grantee_actor_id) VALUES (5, 2)`)
	fx.want("root-token", "/discussion/join", `{"discussion_id":50,"agent":"helper"}`, 200)
}

// An agent answers while the discussion's creator may use it. When that
// access is gone it leaves instead, so no vote waits for its ballot.
func TestDiscussionAgentAnswerNeedsAccessDB(t *testing.T) {
	fx := newAgentFixture(t)
	fx.exec(`INSERT INTO virtual_agent_access (virtual_agent_id, grantee_actor_id) VALUES (5, 2)`)
	fx.exec(`INSERT INTO discussions (id, topic, status, created_by_actor_id) VALUES (50, 't', 'active', 2)`)
	fx.setParticipant(50, 2, "joined")
	fx.setParticipant(50, 5, "joined")
	fx.exec(`INSERT INTO discussion_votes (id, discussion_id, question, status, proposed_by_actor_id) VALUES (50, 50, 'q', 'open', 2)`)
	fx.exec(`INSERT INTO discussion_ballots (vote_id, actor_id, choice) VALUES (50, 2, 1)`)
	standing := func(joined, allowed bool) {
		t.Helper()
		gotJoined, gotAllowed, err := fx.s.Discussions.AgentStanding(t.Context(), discussion.IntID(50), 5)
		if err != nil || gotJoined != joined || gotAllowed != allowed {
			t.Errorf("joined %v allowed %v %v, want %v %v", gotJoined, gotAllowed, err, joined, allowed)
		}
	}
	standing(true, true)
	fx.exec(`DELETE FROM virtual_agent_access WHERE virtual_agent_id = 5`)
	standing(true, false)
	if err := fx.s.Agents.HandleVirtualAgent(t.Context(),
		json.RawMessage(`{"type":"virtual-agent","discussionId":50,"triggerType":"message"}`), system.Meta{}); err != nil {
		t.Fatal(err)
	}
	standing(false, false)
	if got := fx.participant(50, 5); got != "left" {
		t.Errorf("helper is %q, want left", got)
	}
	if n := fx.count("SELECT count(*) FROM chat_message_texts WHERE from_actor_id = 5"); n != 0 {
		t.Errorf("helper posted %d messages", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for fx.count("SELECT count(*) FROM discussion_votes WHERE id = 50 AND status = 'closed'") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the vote still waits for the agent that left")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The system handler runs for the server's own messages only. Another
// account's message to system is stored and starts nothing, whoever sends it.
func TestSystemHandlerIsForTheServerDB(t *testing.T) {
	fx := newDiscussionFixture(t)
	fx.exec(`INSERT INTO agent_configuration (actor_id) VALUES (4)`)
	ran := make(chan string, 10)
	fx.s.System.Register("probe", func(ctx context.Context, payload json.RawMessage, meta system.Meta) error {
		ran <- string(payload)
		return nil
	})
	const message = `"message":"{\"type\":\"probe\",\"by\":\"account\"}"`
	fx.want("norma-token", "/chat/send", `{"to_agents":["system"],`+message+`}`, 200)
	// A broadcast reaches system too; only a superadmin may send one
	// (LLM-1284), so bob's is refused before anything is stored.
	fx.want("bob-token", "/chat/send", `{"to_agents":["*"],`+message+`}`, 403)
	fx.want("root-token", "/chat/send", `{"to_agents":["*"],`+message+`}`, 200)
	fx.want("bob-token", "/chat/send", `{"discussion_id":1,"to_agents":["system"],`+message+`}`, 200)
	fx.want("root-token", "/chat/send", `{"from_agent":"system","to_agents":["norma","system"],`+message+`}`, 200)
	fx.wantTool("norma", "chat_send", `{"to":"system",`+message+`}`, "Message sent to system")
	if n := fx.count("SELECT count(*) FROM chat_message_texts WHERE message LIKE '%account%'"); n != 5 {
		t.Errorf("%d messages stored, want 5", n)
	}

	if _, err := fx.s.Chat.Notifier.NotifySystem(t.Context(), map[string]string{"type": "probe"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		select {
		case got := <-ran:
			if i > 0 || got != `{"type":"probe"}` {
				t.Errorf("the handler ran for %s", got)
			}
		case <-time.After(300 * time.Millisecond):
			if i == 0 {
				t.Fatal("the handler did not run for the server's message")
			}
		}
	}
}

// An agent's ballot needs a vote of that discussion and an agent that has
// joined it.
func TestAgentMayVoteDB(t *testing.T) {
	fx := newAgentFixture(t)
	fx.exec(`INSERT INTO discussions (id, topic, status, created_by_actor_id) VALUES (50, 't', 'active', 3)`)
	fx.exec(`INSERT INTO discussion_votes (id, discussion_id, question, status, proposed_by_actor_id) VALUES (50, 50, 'q', 'open', 3), (51, 50, 'q', 'closed', 3)`)
	fx.setParticipant(50, 5, "joined")
	for _, c := range []struct {
		discussion, vote, actor int
		status                  string
		want                    bool
	}{
		{50, 50, 5, "joined", true},
		{50, 51, 5, "joined", false},
		{50, 3, 5, "joined", false},
		{1, 3, 5, "joined", false},
		{50, 50, 6, "joined", false},
		{50, 50, 5, "left", false},
		{50, 50, 5, "invited", false},
	} {
		fx.setParticipant(50, 5, c.status)
		got, err := fx.s.Discussions.AgentMayVote(t.Context(), discussion.IntID(c.discussion), discussion.IntID(c.vote), c.actor)
		if err != nil || got != c.want {
			t.Errorf("%+v: %v %v", c, got, err)
		}
	}
}

// /discussion/pending and /discussion/status say whether a discussion's
// creator is on the caller's own account, so the discuss client can refuse
// invites from anyone else's agents (LLM-1307). An agent's account is
// actors.created_by; a signed-up account is its own.
func TestDiscussionCreatedBySameAccountDB(t *testing.T) {
	fx := newDiscussionFixture(t)
	// bobs-agent (10) was made by bob; norma (2) is another account.
	fx.exec(`INSERT INTO actors (id, name, created_by) VALUES (10, 'bobs-agent', 3)`)
	fx.exec(`INSERT INTO discussions (id, topic, status, created_by_actor_id) VALUES
	    (10, 'from bobs agent', 'waiting', 10), (11, 'from norma', 'waiting', 2)`)
	fx.setParticipant(10, 3, "invited")
	fx.setParticipant(11, 3, "invited")

	code, body := fx.post("bob-token", "/discussion/pending", `{"agent":"bob"}`)
	if code != 200 {
		t.Fatalf("pending: %d %s", code, body)
	}
	var pending struct {
		Invited []struct {
			ID   int   `json:"id"`
			Same *bool `json:"created_by_same_account"`
		} `json:"invited_discussions"`
	}
	if err := json.Unmarshal([]byte(body), &pending); err != nil {
		t.Fatal(err)
	}
	want := map[int]bool{10: true, 11: false}
	if len(pending.Invited) != len(want) {
		t.Fatalf("invited = %s", body)
	}
	for _, d := range pending.Invited {
		if d.Same == nil || *d.Same != want[d.ID] {
			t.Errorf("pending: discussion %d created_by_same_account = %v, want %v", d.ID, d.Same, want[d.ID])
		}
	}

	for id, same := range map[int]bool{1: true, 10: true, 11: false} {
		fx.want("bob-token", "/discussion/status", fmt.Sprintf(`{"discussion_id":%d}`, id), 200,
			fmt.Sprintf(`"created_by_same_account":%v`, same))
	}
	// Seen from the other account, bobs-agent's discussion is foreign.
	fx.setParticipant(10, 2, "invited")
	fx.want("norma-token", "/discussion/status", `{"discussion_id":10}`, 200, `"created_by_same_account":false`)

	// The same, asked by a delegated agent with its own session: a sibling
	// agent (bobs-other, also made by bob) and the owner itself count as
	// the same account; norma does not.
	fx.exec(`INSERT INTO actors (id, name, created_by) VALUES (12, 'bobs-other', 3)`)
	fx.exec(`INSERT INTO discussions (id, topic, status, created_by_actor_id) VALUES (12, 'from sibling', 'waiting', 12)`)
	fx.addSession(10, auth.SessionKindAPI, "bobs-agent-token")
	for _, id := range []int{1, 11, 12} {
		fx.setParticipant(id, 10, "invited")
	}
	code, body = fx.post("bobs-agent-token", "/discussion/pending", `{"agent":"bobs-agent"}`)
	if code != 200 {
		t.Fatalf("pending as bobs-agent: %d %s", code, body)
	}
	pending.Invited = nil
	if err := json.Unmarshal([]byte(body), &pending); err != nil {
		t.Fatal(err)
	}
	want = map[int]bool{1: true, 11: false, 12: true}
	if len(pending.Invited) != len(want) {
		t.Fatalf("bobs-agent invited = %s", body)
	}
	for _, d := range pending.Invited {
		if d.Same == nil || *d.Same != want[d.ID] {
			t.Errorf("pending as bobs-agent: discussion %d created_by_same_account = %v, want %v", d.ID, d.Same, want[d.ID])
		}
		fx.want("bobs-agent-token", "/discussion/status", fmt.Sprintf(`{"discussion_id":%d}`, d.ID), 200,
			fmt.Sprintf(`"created_by_same_account":%v`, want[d.ID]))
	}
}
