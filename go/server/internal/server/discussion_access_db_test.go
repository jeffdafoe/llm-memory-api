package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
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
	ids := map[string]int{"root": 1, "norma": 2, "bob": 3}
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
			"mcp_discussion_vote_propose", "mcp_discussion_vote_cast", "mcp_discussion_vote_status",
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
