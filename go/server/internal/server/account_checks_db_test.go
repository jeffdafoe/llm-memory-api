package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The account checks run through the assembled handler and the real schema,
// so they cover the session middleware's part too. The accounts are root (1,
// a superadmin), norma (2, the grants an ordinary account has) and bob (3).
// root and norma use web sessions, bob an agent session.
type accountFixture struct {
	t    *testing.T
	s    *Services
	srv  *httptest.Server
	pool *pgxpool.Pool
}

func newAccountFixture(t *testing.T) *accountFixture {
	t.Helper()
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	fx := &accountFixture{t: t, pool: pool}
	fx.exec(`INSERT INTO actors (id, name) VALUES (1, 'root'), (2, 'norma'), (3, 'bob')`)
	fx.exec(`INSERT INTO admin_permissions (actor_id, resource, action) VALUES
	    (1, '*', '*'), (2, 'notes', 'delete'), (2, 'comms', 'delete'), (2, 'config', 'write')`)
	for _, s := range []struct {
		actorID     int
		kind, token string
	}{{1, auth.SessionKindWeb, "root-token"}, {2, auth.SessionKindWeb, "norma-token"}, {3, auth.SessionKindAPI, "bob-token"}} {
		fx.addSession(s.actorID, s.kind, s.token)
	}
	fx.exec(`INSERT INTO mail (to_actor_id, from_actor_id, subject, body) VALUES
	    (2, 3, 'for norma', 'b'), (3, 1, 'for bob', 'b')`)
	fx.exec(`INSERT INTO discussions (id, topic, status, created_by_actor_id) VALUES
	    (1, 'bobs topic', 'active', 3), (2, 'normas topic', 'active', 2)`)
	fx.exec(`INSERT INTO discussion_participants (discussion_id, actor_id, status) VALUES (1, 3, 'joined'), (2, 2, 'joined')`)
	fx.exec(`INSERT INTO discussion_votes (id, discussion_id, question, status, proposed_by_actor_id) VALUES
	    (1, 1, 'bobs vote', 'closed', 3), (2, 2, 'normas vote', 'closed', 2)`)
	fx.exec(`INSERT INTO note_synchronization (id, actor_id, namespace, slug, local_path) VALUES
	    (101, 2, 'norma', '', '/norma'), (102, 3, 'bob', '', '/bob')`)

	fx.s = NewServices(pool, config.NewStore(), "", Build{})
	fx.srv = httptest.NewServer(Handler(fx.s))
	t.Cleanup(func() {
		fx.s.Hub.Close()
		fx.srv.Close()
	})
	return fx
}

func (fx *accountFixture) addSession(actorID int, kind, token string) {
	fx.t.Helper()
	salt := auth.GenerateSalt()
	hash, err := auth.Hash(token, salt)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.exec(`INSERT INTO sessions (actor_id, kind, token_hash, token_salt, token_lookup_hash, expires_at)
	    VALUES ($1, $2, $3, $4, $5, NOW() + INTERVAL '1 day')`, actorID, kind, hash, salt, auth.TokenLookupHash(token))
}

func (fx *accountFixture) exec(sql string, args ...any) {
	fx.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := fx.pool.Exec(ctx, sql, args...); err != nil {
		fx.t.Fatalf("%s: %v", sql, err)
	}
}

// postFrom posts without a session, as nginx forwards a request from address.
func (fx *accountFixture) postFrom(address, path, body string) (int, string) {
	fx.t.Helper()
	return fx.send(address, "", path, body)
}

func (fx *accountFixture) post(token, path, body string) (int, string) {
	fx.t.Helper()
	return fx.send("", token, path, body)
}

func (fx *accountFixture) send(address, token, path, body string) (int, string) {
	fx.t.Helper()
	req, err := http.NewRequest("POST", fx.srv.URL+"/v1"+path, strings.NewReader(body))
	if err != nil {
		fx.t.Fatal(err)
	}
	if address != "" {
		req.Header.Set("X-Forwarded-For", address)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		fx.t.Fatal(err)
	}
	return res.StatusCode, string(raw)
}

// want posts and checks the status, the texts the answer must have, and
// (after a "!") the texts it must not have.
func (fx *accountFixture) want(token, path, body string, status int, texts ...string) {
	fx.t.Helper()
	code, got := fx.post(token, path, body)
	if code != status {
		fx.t.Errorf("%s %s %s: %d %s, want %d", token, path, body, code, got, status)
		return
	}
	for _, text := range texts {
		unwanted, not := strings.CutPrefix(text, "!")
		if strings.Contains(got, unwanted) == not {
			fx.t.Errorf("%s %s %s: %s, want %q", token, path, body, got, text)
		}
	}
}

// Every mail, chat and discussion route that takes an account name refuses
// another account's name from a normal web session and from an agent.
func TestMessageRoutesRefuseAnotherAccountDB(t *testing.T) {
	fx := newAccountFixture(t)
	const id = `"id":"0a1b2c3d-0000-4000-8000-000000000001"`
	for _, c := range []struct{ path, field, more string }{
		{"/mail/send", "from_agent", `"to_agent":"root","subject":"s","body":"b"`},
		{"/mail/check", "agent", ""},
		{"/mail/receive", "agent", ""},
		{"/mail/edit", "from_agent", id + `,"subject":"s"`},
		{"/mail/unsend", "from_agent", id},
		{"/mail/ack", "agent", `"ids":[]`},
		{"/mail/sent", "agent", ""},
		{"/mail/history", "agent", ""},
		{"/mail/attachment", "agent", id},
		{"/chat/send", "from_agent", `"to_agents":["root"],"message":"m"`},
		{"/chat/receive", "agent", ""},
		{"/chat/ack", "agent", `"ids":[]`},
		{"/chat/status", "agent", ""},
		{"/discussion/create", "created_by", `"topic":"t","participants":["root"]`},
		{"/discussion/pending", "agent", ""},
		{"/discussion/conclude", "agent", `"discussion_id":1`},
		{"/discussion/cancel", "agent", `"discussion_id":1`},
		{"/discussion/join", "agent", `"discussion_id":1`},
		{"/discussion/defer", "agent", `"discussion_id":1`},
		{"/discussion/leave", "agent", `"discussion_id":1`},
		{"/discussion/vote/propose", "proposed_by", `"discussion_id":1,"question":"q"`},
		{"/discussion/vote/cast", "agent", `"vote_id":1,"choice":1`},
	} {
		for token, other := range map[string]string{"norma-token": "bob", "bob-token": "norma"} {
			body := fmt.Sprintf(`{%q:%q`, c.field, other)
			if c.more != "" {
				body += "," + c.more
			}
			fx.want(token, c.path, body+"}", 403, "IDENTITY_MISMATCH")
		}
	}
}

// With no name given, a caller reads its own mail and discussions. A
// superadmin's web session may name another account and read any discussion.
func TestMessageRoutesReadOwnAccountDB(t *testing.T) {
	fx := newAccountFixture(t)
	fx.want("norma-token", "/mail/check", `{}`, 200, "for norma", "!for bob")
	fx.want("norma-token", "/mail/check", `{"agent":"norma"}`, 200, "for norma", "!for bob")
	fx.want("norma-token", "/chat/status", `{}`, 200)
	fx.want("norma-token", "/discussion/list", `{}`, 200, "normas topic", "!bobs topic")
	fx.want("norma-token", "/discussion/list", `{"agent":"bob"}`, 200, "!bobs topic")
	fx.want("norma-token", "/discussion/status", `{"discussion_id":2}`, 200, "normas topic")
	fx.want("norma-token", "/discussion/status", `{"discussion_id":1}`, 403, "Not a participant")
	fx.want("norma-token", "/discussion/vote/status", `{"vote_id":2}`, 200, "normas vote")
	fx.want("norma-token", "/discussion/vote/status", `{"vote_id":1}`, 403, "Not a participant")

	fx.want("bob-token", "/mail/check", `{}`, 200, "for bob", "!for norma")
	fx.want("bob-token", "/discussion/list", `{}`, 200, "bobs topic", "!normas topic")
	fx.want("bob-token", "/discussion/status", `{"discussion_id":2}`, 403, "Not a participant")

	fx.want("root-token", "/mail/check", `{"agent":"bob"}`, 200, "for bob", "!for norma")
	fx.want("root-token", "/chat/status", `{"agent":"bob"}`, 200)
	fx.want("root-token", "/discussion/list", `{}`, 200, "bobs topic", "normas topic")
	fx.want("root-token", "/discussion/list", `{"agent":"bob"}`, 200, "bobs topic", "!normas topic")
	fx.want("root-token", "/discussion/status", `{"discussion_id":1}`, 200, "bobs topic")
	fx.want("root-token", "/discussion/vote/status", `{"vote_id":1}`, 200, "bobs vote")
}

// The sync mapping routes are limited to the caller's own mappings, except
// for a superadmin. The mapping's account needs access to the namespace.
func TestSyncMappingsAreOwnDB(t *testing.T) {
	fx := newAccountFixture(t)
	mapping := func(id int) bool {
		var n int
		if err := fx.pool.QueryRow(context.Background(), "SELECT count(*) FROM note_synchronization WHERE id = $1", id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	fx.want("norma-token", "/admin/notes/sync/list", `{}`, 200, "/norma", "!/bob")
	fx.want("norma-token", "/admin/notes/sync/list", `{"actor_id":2}`, 200, "/norma")
	fx.want("norma-token", "/admin/notes/sync/list", `{"actor_id":3}`, 200, "!/bob")
	fx.want("norma-token", "/admin/notes/sync/save", `{"actor_id":3,"namespace":"bob","local_path":"/x"}`, 403)
	fx.want("norma-token", "/admin/notes/sync/save", `{"actor_id":99,"namespace":"bob","local_path":"/x"}`, 403)
	fx.want("norma-token", "/admin/notes/sync/save", `{"actor_id":2,"namespace":"bob","local_path":"/x"}`, 403)
	fx.want("norma-token", "/admin/notes/sync/save", `{"actor_id":2,"namespace":"norma","slug":"notes","local_path":"/n2"}`, 200, "/n2")
	fx.want("norma-token", "/admin/notes/sync/delete", `{"id":102}`, 200)
	if !mapping(102) {
		t.Error("norma deleted bob's mapping")
	}
	fx.want("norma-token", "/admin/notes/sync/delete", `{"id":101}`, 200)
	if mapping(101) {
		t.Error("norma's own mapping was not deleted")
	}

	fx.want("root-token", "/admin/notes/sync/list", `{}`, 200, "/n2", "/bob")
	fx.want("root-token", "/admin/notes/sync/list", `{"actor_id":3}`, 200, "/bob", "!/n2")
	fx.want("root-token", "/admin/notes/sync/save", `{"actor_id":3,"namespace":"bob","slug":"notes","local_path":"/b2"}`, 200, "/b2")
	fx.want("root-token", "/admin/notes/sync/save", `{"actor_id":2,"namespace":"bob","local_path":"/x"}`, 403)
	fx.want("root-token", "/admin/notes/sync/save", `{"actor_id":99,"namespace":"bob","local_path":"/x"}`, 404)
	fx.want("root-token", "/admin/notes/sync/delete", `{"id":102}`, 200)
	if mapping(102) {
		t.Error("the superadmin did not delete bob's mapping")
	}
}

func TestReindexNeedsSuperadminDB(t *testing.T) {
	fx := newAccountFixture(t)
	for _, path := range []string{"/admin/notes/reindex", "/admin/notes/reindex-status", "/admin/notes/reindex-clear"} {
		fx.want("norma-token", path, `{}`, 403, "Insufficient permissions")
	}
	fx.want("root-token", "/admin/notes/reindex", `{}`, 200, "started")
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, got := fx.post("root-token", "/admin/notes/reindex-status", `{}`)
		if !strings.Contains(got, `"running":true`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the reindex did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	fx.want("root-token", "/admin/notes/reindex-clear", `{}`, 200)
}
