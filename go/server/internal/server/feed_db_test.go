package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
)

// The live feed through the assembled handler and the real schema. To the
// accounts of newAccountFixture it adds carol (4), who cannot see norma nor
// norma her, and dave (5), an agent norma created and so can see. norma and
// carol may read the agents list and the messages.
func newFeedFixture(t *testing.T) *accountFixture {
	t.Helper()
	fx := newAccountFixture(t)
	fx.exec(`INSERT INTO actors (id, name, created_by) VALUES (4, 'carol', NULL), (5, 'dave', 2)`)
	fx.addSession(4, auth.SessionKindWeb, "carol-token")
	fx.exec(`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, 'agents', 'read'), (4, 'agents', 'read'), (4, 'comms', 'read')`)
	// carol may read bob's namespace, and one folder of norma's.
	fx.exec(`INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (4, 'bob', true)`)
	fx.exec(`INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, granted_by) VALUES ('norma', 'public/', 4, true, 2)`)
	return fx
}

// connect opens the live feed and reads the welcome message.
func (fx *accountFixture) connect(token, user string) *websocket.Conn {
	fx.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(fx.srv.URL, "http")+"/admin/ws",
		&websocket.DialOptions{Subprotocols: []string{"bearer", token}})
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.t.Cleanup(func() { conn.CloseNow() })
	if _, msg, err := conn.Read(ctx); err != nil || string(msg) != `{"event":"connected","data":{"user":"`+user+`"}}` {
		fx.t.Fatalf("%s: %s %v", user, msg, err)
	}
	return conn
}

// next is the next event's data, or "closed".
func (fx *accountFixture) next(conn *websocket.Conn) string {
	fx.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, msg, err := conn.Read(ctx)
	if ctx.Err() != nil {
		fx.t.Fatal("no event came, and the connection stayed open")
	}
	if err != nil {
		return "closed"
	}
	var e struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(msg, &e); err != nil {
		fx.t.Fatal(err)
	}
	return string(e.Data)
}

func TestLiveFeedShowsWhatTheAccountSeesDB(t *testing.T) {
	fx := newFeedFixture(t)
	conns := map[string]*websocket.Conn{}
	for _, user := range []string{"root", "norma", "carol"} {
		conns[user] = fx.connect(user+"-token", user)
	}
	got := map[string][]string{}
	events := []struct{ name, event, data, to string }{
		{"activity of an account only root sees", "agent_activity", `{"agent":"bob","active":true}`, "root"},
		{"activity of an agent norma created", "agent_activity", `{"agent":"dave","active":true}`, "root norma"},
		{"activity of an unknown account", "agent_activity", `{"agent":"nobody","active":true}`, "root"},
		{"activity with no account", "agent_activity", `{"active":true}`, "root"},
		{"a message to carol", "chat_message", `{"from_agent":"bob","to_agents":["carol"],"discussion_id":null}`, "root carol"},
		{"a message from norma", "chat_message", `{"from_agent":"norma","to_agents":["carol","bob"],"discussion_id":null}`, "root norma"},
		{"a message to carol and one she cannot see", "chat_message", `{"from_agent":"bob","to_agents":["carol","norma"],"discussion_id":null}`, "root"},
		{"a message with no recipient", "chat_message", `{"from_agent":"bob","to_agents":[],"discussion_id":null}`, "root"},
		{"a discussion message to carol", "chat_message", `{"from_agent":"bob","to_agents":["carol"],"discussion_id":1}`, "root"},
		{"a discussion message from dave", "chat_message", `{"from_agent":"dave","to_agents":["bob"],"discussion_id":1}`, "root norma"},
		{"a note of norma's", "note_updated", `{"namespace":"norma","slug":"notes/a"}`, "norma"},
		{"a note norma shares", "note_updated", `{"namespace":"norma","slug":"public/a"}`, "norma carol"},
		{"a note in a namespace carol reads", "note_updated", `{"namespace":"bob","slug":"notes/a"}`, "carol"},
		{"an event with no rule", "something_new", `{"agent":"norma","new":true}`, ""},
	}
	for _, e := range events {
		fx.s.Events.Broadcast(e.event, json.RawMessage(e.data))
	}
	// The events come in order, so each client's own activity ends its list.
	// Root also gets the others' end events, in the map's random order: no
	// event above may have the same data as one of them.
	for user, conn := range conns {
		end := `{"agent":"` + user + `"}`
		fx.s.Events.Broadcast("agent_activity", json.RawMessage(end))
		for {
			data := fx.next(conn)
			if data == end || data == "closed" {
				break
			}
			got[user] = append(got[user], data)
		}
	}
	for _, e := range events {
		var to []string
		for _, user := range []string{"root", "norma", "carol"} {
			for _, data := range got[user] {
				if data == e.data {
					to = append(to, user)
				}
			}
		}
		if strings.Join(to, " ") != e.to {
			t.Errorf("%s: went to %q, want %q", e.name, strings.Join(to, " "), e.to)
		}
	}
}

// Without comms:read an account gets no messages, and without agents:read or
// dashboard:read no activity, also of accounts it sees (LLM-1288).
func TestLiveFeedNeedsTheReadPermissionDB(t *testing.T) {
	for _, c := range []struct {
		name, permissions string
		want              []string
	}{
		{"none", "", nil},
		{"dashboard:read", "('dashboard', 'read')", []string{`{"agent":"carol","active":true}`}},
		{"comms:read", "('comms', 'read')", []string{`{"from_agent":"bob","to_agents":["carol"],"discussion_id":null}`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFeedFixture(t)
			fx.exec(`DELETE FROM admin_permissions WHERE actor_id = 4`)
			if c.permissions != "" {
				fx.exec(`INSERT INTO admin_permissions (actor_id, resource, action) SELECT 4, r, a FROM (VALUES ` + c.permissions + `) AS p(r, a)`)
			}
			carol := fx.connect("carol-token", "carol")
			fx.s.Events.Broadcast("chat_message", json.RawMessage(`{"from_agent":"bob","to_agents":["carol"],"discussion_id":null}`))
			fx.s.Events.Broadcast("agent_activity", json.RawMessage(`{"agent":"carol","active":true}`))
			// carol reads bob's namespace, which needs none of the three.
			end := `{"namespace":"bob","slug":"end"}`
			fx.s.Events.Broadcast("note_updated", json.RawMessage(end))
			var got []string
			for {
				data := fx.next(carol)
				if data == end {
					break
				}
				if data == "closed" {
					t.Fatalf("closed before the end marker, after %v", got)
				}
				got = append(got, data)
			}
			if strings.Join(got, " ") != strings.Join(c.want, " ") {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// A connection closes when its session ends: by a logout, by the account's
// delete or by expiry. Another account's stays open.
func TestLiveFeedClosesWithTheSessionDB(t *testing.T) {
	fx := newFeedFixture(t)
	root := fx.connect("root-token", "root")
	norma := fx.connect("norma-token", "norma")
	carol := fx.connect("carol-token", "carol")
	fx.want("norma-token", "/admin/logout", `{}`, 200)
	if got := fx.next(norma); got != "closed" {
		t.Errorf("after the logout: %s", got)
	}
	fx.want("root-token", "/admin/actors/delete", `{"actor_id":4}`, 200)
	if got := fx.next(carol); got != "closed" {
		t.Errorf("after the delete: %s", got)
	}
	fx.s.Events.Broadcast("agent_activity", json.RawMessage(`{"agent":"root"}`))
	if got := fx.next(root); got != `{"agent":"root"}` {
		t.Errorf("root: %s", got)
	}
	// The ping timer runs this check.
	fx.exec(`UPDATE sessions SET expires_at = NOW() - INTERVAL '1 second' WHERE actor_id = 1`)
	fx.s.Hub.DropEnded()
	if got := fx.next(root); got != "closed" {
		t.Errorf("after the expiry: %s", got)
	}
}

// An account that loses the superadmin grant gets no more events about
// accounts it cannot see, on the connection it has.
func TestLiveFeedFollowsALostGrantDB(t *testing.T) {
	fx := newFeedFixture(t)
	fx.exec(`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (4, '*', '*')`)
	carol := fx.connect("carol-token", "carol")
	fx.s.Events.Broadcast("agent_activity", json.RawMessage(`{"agent":"bob","active":true}`))
	if got := fx.next(carol); got != `{"agent":"bob","active":true}` {
		t.Errorf("as superadmin: %s", got)
	}
	fx.want("root-token", "/admin/actors/admin-permissions/save",
		`{"actor_id":4,"permissions":[{"resource":"agents","action":"read"}]}`, 200)
	fx.s.Events.Broadcast("agent_activity", json.RawMessage(`{"agent":"bob","active":false}`))
	fx.s.Events.Broadcast("agent_activity", json.RawMessage(`{"agent":"carol"}`))
	if got := fx.next(carol); got != `{"agent":"carol"}` {
		t.Errorf("after the grant is gone: %s", got)
	}
}
