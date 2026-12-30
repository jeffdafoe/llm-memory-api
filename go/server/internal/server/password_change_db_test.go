package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
)

const oldPassword = "normas old password"

// newPasswordFixture gives norma a password, a second web session and a live
// agent session, with all three already in the server's token cache.
func newPasswordFixture(t *testing.T) *accountFixture {
	fx := newAccountFixture(t)
	fx.s.Config.Set("mcp_oauth_bearer_secret", "test-secret")
	fx.s.Config.Set("signup_funnel_since", "2026-10-01T00:00:00Z")
	fx.s.Config.Set("minimum_password_length", "10")
	salt := auth.GenerateSalt()
	hash, err := auth.HashPassword(oldPassword, salt)
	if err != nil {
		t.Fatal(err)
	}
	fx.exec("UPDATE actors SET password_hash = $1, password_salt = $2 WHERE id = 2", hash, salt)
	fx.addSession(2, auth.SessionKindWeb, "norma-second")
	fx.addSession(2, auth.SessionKindAPI, "norma-agent")
	fx.sessions("norma-token", 200, "norma-second", 200, "norma-agent", 200, "root-token", 200)
	return fx
}

// sessions checks which tokens still work, as pairs of token and status.
func (fx *accountFixture) sessions(pairs ...any) {
	fx.t.Helper()
	for i := 0; i < len(pairs); i += 2 {
		if code, body := fx.post(pairs[i].(string), "/mail/check", "{}"); code != pairs[i+1] {
			fx.t.Errorf("%s: %d %s, want %d", pairs[i], code, body, pairs[i+1])
		}
	}
}

// mcpStatus is /mcp's answer to norma's connected app.
func (fx *accountFixture) mcpStatus(token string) int {
	fx.t.Helper()
	req, _ := http.NewRequest("POST", fx.srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		fx.t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func (fx *accountFixture) appToken() string {
	fx.t.Helper()
	var salt string
	if err := fx.pool.QueryRow(context.Background(), "SELECT oauth_salt FROM actors WHERE id = 2").Scan(&salt); err != nil {
		fx.t.Fatal(err)
	}
	return auth.HMACToken("test-secret", "norma", salt)
}

// waitForLock waits until a query in this database that is LIKE query waits for
// a lock: the request under test is at its guarded write. The query is named
// because others can wait too. auth.Heartbeat stamps actors.last_seen in the
// background, so a stamp from an earlier request can wait for a locked actor
// before the request under test has read anything (LLM-1660).
func (fx *accountFixture) waitForLock(query string) {
	fx.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := fx.pool.QueryRow(context.Background(),
			"SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1",
			query).Scan(&n); err != nil {
			fx.t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	fx.t.Fatalf("no query like %q waited for a lock", query)
}

// Changing your own password ends your other web sessions and disconnects your
// apps. The session that did it, the agent session (the passphrase is another
// secret) and other accounts keep working.
func TestChangePasswordEndsOtherSessionsDB(t *testing.T) {
	fx := newPasswordFixture(t)
	app := fx.appToken()
	if code := fx.mcpStatus(app); code != 200 {
		t.Fatalf("app before: %d", code)
	}
	fx.want("norma-token", "/admin/change-password",
		`{"current_password":"`+oldPassword+`","new_password":"a brand new password"}`, 200)
	fx.sessions("norma-token", 200, "norma-second", 403, "norma-agent", 200, "root-token", 200)
	if code := fx.mcpStatus(app); code != 401 {
		t.Errorf("app after: %d", code)
	}
	if code := fx.mcpStatus(fx.appToken()); code != 200 {
		t.Errorf("app that connected again: %d", code)
	}
}

// An admin passphrase reset disconnects the agent's OAuth apps as well as
// ending its agent sessions (LLM-1289): the MCP token never expires, so the
// new oauth_salt is what revokes a leaked one. Its web sessions and other
// accounts keep working, and an app that connects again works.
func TestPassphraseResetDisconnectsAppsDB(t *testing.T) {
	fx := newPasswordFixture(t)
	app := fx.appToken()
	if code := fx.mcpStatus(app); code != 200 {
		t.Fatalf("app before: %d", code)
	}
	fx.want("root-token", "/admin/agents/reset-passphrase", `{"agent":"norma"}`, 200, "Passphrase reset")
	fx.sessions("norma-token", 200, "norma-second", 200, "norma-agent", 403, "root-token", 200)
	if code := fx.mcpStatus(app); code != 401 {
		t.Errorf("app after: %d", code)
	}
	if code := fx.mcpStatus(fx.appToken()); code != 200 {
		t.Errorf("app that connected again: %d", code)
	}
}

// A refused change leaves everything as it was.
func TestRefusedChangeEndsNothingDB(t *testing.T) {
	fx := newPasswordFixture(t)
	app := fx.appToken()
	fx.want("norma-token", "/admin/change-password",
		`{"current_password":"wrong","new_password":"a brand new password"}`, 400)
	fx.sessions("norma-second", 200)
	if code := fx.mcpStatus(app); code != 200 {
		t.Errorf("app: %d", code)
	}
}

// An admin who sets an account's password ends all of that account's web
// sessions, and none of their own.
func TestAdminPasswordSetEndsSessionsDB(t *testing.T) {
	fx := newPasswordFixture(t)
	app := fx.appToken()
	fx.addSession(1, auth.SessionKindWeb, "root-second")
	fx.want("root-token", "/admin/actors/password", `{"actor_id":2,"password":"set by the admin"}`, 200)
	fx.sessions("norma-token", 403, "norma-second", 403, "norma-agent", 200, "root-token", 200, "root-second", 200)
	if code := fx.mcpStatus(app); code != 401 {
		t.Errorf("app after: %d", code)
	}
}

// No session sets or removes the password of its own account without the
// current one, however the body writes the account's ID. That includes a
// superadmin's.
func TestOwnPasswordNeedsCurrentDB(t *testing.T) {
	fx := newPasswordFixture(t)
	app := fx.appToken()
	fx.exec("INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, 'agents', 'write')")
	fx.s.Admin.ClearCache(2)
	fx.exec("UPDATE actors SET password_hash = 'roots', password_salt = 'roots' WHERE id = 1")
	for _, c := range []struct{ token, id string }{
		{"norma-token", `2`}, {"norma-token", `"2"`}, {"norma-token", `" 0x2 "`}, {"norma-token", `2.0`}, {"norma-token", `3,"actor_id":2`},
		{"root-token", `1`}, {"root-token", `"1"`},
	} {
		for _, password := range []string{`,"password":"a brand new password"`, `,"password":null`, ``} {
			fx.want(c.token, "/admin/actors/password", `{"actor_id":`+c.id+password+`}`, 400, "with your current password")
		}
	}
	fx.sessions("norma-token", 200, "norma-second", 200, "root-token", 200)
	if code := fx.mcpStatus(app); code != 200 {
		t.Errorf("app: %d", code)
	}
	fx.want("", "/admin/login", `{"username":"norma","password":"`+oldPassword+`"}`, 200)
	var hash *string
	if err := fx.pool.QueryRow(context.Background(), "SELECT password_hash FROM actors WHERE id = 1").Scan(&hash); err != nil || hash == nil || *hash != "roots" {
		t.Errorf("root's password changed: %v", err)
	}

	// An account without a password cannot give itself a first one either.
	fx.exec("UPDATE actors SET password_hash = NULL, password_salt = NULL WHERE id = 2")
	fx.want("norma-token", "/admin/actors/password", `{"actor_id":2,"password":"a brand new password"}`, 400, "with your current password")
	fx.want("norma-token", "/admin/change-password", `{"current_password":"anything","new_password":"a brand new password"}`, 400, "INVALID_CREDENTIALS")
}

// The creator of an agent sets and removes its password without the old one.
// Both end the agent's web sessions and disconnect its apps, and none of the
// creator's. Another account's password stays out of reach.
func TestCreatedAgentPasswordDB(t *testing.T) {
	fx := newPasswordFixture(t)
	fx.exec("UPDATE actors SET created_by = 3 WHERE id = 2")
	fx.exec("INSERT INTO admin_permissions (actor_id, resource, action) VALUES (3, 'agents', 'write')")
	fx.addSession(3, auth.SessionKindWeb, "bob-web")

	app := fx.appToken()
	fx.want("bob-web", "/admin/actors/password", `{"actor_id":2,"password":"set by its creator"}`, 200, `"is_user":true`)
	fx.sessions("norma-token", 403, "norma-second", 403, "norma-agent", 200, "bob-web", 200)
	if code := fx.mcpStatus(app); code != 401 {
		t.Errorf("app after the new password: %d", code)
	}
	fx.want("", "/admin/login", `{"username":"norma","password":"set by its creator"}`, 200)

	app = fx.appToken()
	fx.addSession(2, auth.SessionKindWeb, "norma-third")
	fx.sessions("norma-third", 200)
	fx.want("bob-web", "/admin/actors/password", `{"actor_id":2,"password":null}`, 200, `"is_user":false`)
	fx.sessions("norma-third", 403, "norma-agent", 200, "bob-web", 200)
	if code := fx.mcpStatus(app); code != 401 {
		t.Errorf("app after the removal: %d", code)
	}
	fx.want("", "/admin/login", `{"username":"norma","password":"set by its creator"}`, 401)

	// A removed password can be set again.
	fx.want("bob-web", "/admin/actors/password", `{"actor_id":2,"password":"set by its creator"}`, 200)
	fx.want("", "/admin/login", `{"username":"norma","password":"set by its creator"}`, 200)

	// bob cannot see root, so root reads as missing (LLM-1288).
	fx.want("bob-web", "/admin/actors/password", `{"actor_id":1,"password":"not his to choose"}`, 404)
	fx.want("bob-web", "/admin/actors/password", `{"actor_id":1,"password":null}`, 404)
}

// An admin who removes an account's password logs it out too. A body without a
// password removes it, as null does.
func TestAdminPasswordRemoveEndsSessionsDB(t *testing.T) {
	fx := newPasswordFixture(t)
	app := fx.appToken()
	fx.want("root-token", "/admin/actors/password", `{"actor_id":2}`, 200, `"is_user":false`)
	fx.sessions("norma-token", 403, "norma-second", 403, "norma-agent", 200, "root-token", 200)
	if code := fx.mcpStatus(app); code != 401 {
		t.Errorf("app after: %d", code)
	}
}

// A login whose password was right when it was checked opens no session when
// the password changes before the session is stored.
func TestLoginDuringPasswordChangeDB(t *testing.T) {
	fx := newPasswordFixture(t)
	ctx := context.Background()
	tx, err := fx.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "UPDATE actors SET oauth_salt = 'changed' WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	answer := make(chan int, 1)
	go func() {
		code, _ := fx.post("", "/admin/login", `{"username":"norma","password":"`+oldPassword+`"}`)
		answer <- code
	}()
	fx.waitForLock("INSERT INTO sessions%")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-answer; code != 401 {
		t.Errorf("login: %d, want 401", code)
	}
	var n int
	if err := fx.pool.QueryRow(ctx, "SELECT count(*) FROM sessions WHERE actor_id = 2 AND kind = 'web'").Scan(&n); err != nil || n != 2 {
		t.Errorf("%d web sessions %v", n, err)
	}
}

// Logging in with an old hash upgrades it, and that is not a password change.
func TestUpgradeAtLoginEndsNothingDB(t *testing.T) {
	fx := newPasswordFixture(t)
	app := fx.appToken()
	salt := auth.GenerateSalt()
	hash, err := auth.Hash(oldPassword, salt)
	if err != nil {
		t.Fatal(err)
	}
	fx.exec("UPDATE actors SET password_hash = $1, password_salt = $2 WHERE id = 2", hash, salt)
	code, body := fx.post("", "/admin/login", `{"username":"norma","password":"`+oldPassword+`"}`)
	var got struct {
		Token string `json:"session_token"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &got) != nil {
		t.Fatalf("%d %s", code, body)
	}
	var now string
	if err := fx.pool.QueryRow(context.Background(), "SELECT password_hash FROM actors WHERE id = 2").Scan(&now); err != nil || now == hash {
		t.Fatalf("not upgraded: %v", err)
	}
	fx.sessions(got.Token, 200, "norma-token", 200, "norma-second", 200, "norma-agent", 200)
	if code := fx.mcpStatus(app); code != 200 {
		t.Errorf("app: %d", code)
	}
}

// A change that was checked before an admin reset must not undo the reset.
func TestChangePasswordLosesToResetDB(t *testing.T) {
	fx := newPasswordFixture(t)
	ctx := context.Background()
	tx, err := fx.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "UPDATE actors SET password_hash = 'reset', oauth_salt = 'reset' WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	answer := make(chan int, 1)
	go func() {
		code, _ := fx.post("norma-token", "/admin/change-password",
			`{"current_password":"`+oldPassword+`","new_password":"a brand new password"}`)
		answer <- code
	}()
	fx.waitForLock("UPDATE actors SET password_hash%")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-answer; code != 400 {
		t.Errorf("change: %d, want 400", code)
	}
	var hash string
	if err := fx.pool.QueryRow(ctx, "SELECT password_hash FROM actors WHERE id = 2").Scan(&hash); err != nil || hash != "reset" {
		t.Errorf("hash %.12s %v", hash, err)
	}
}

// When the sessions cannot be deleted the password does not change either.
func TestFailedChangeChangesNothingDB(t *testing.T) {
	fx := newPasswordFixture(t)
	app := fx.appToken()
	fx.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE 'refused'; END $$`)
	fx.exec(`CREATE TRIGGER refuse BEFORE DELETE ON sessions FOR EACH ROW EXECUTE FUNCTION refuse()`)
	fx.want("norma-token", "/admin/change-password",
		`{"current_password":"`+oldPassword+`","new_password":"a brand new password"}`, 500)
	fx.sessions("norma-token", 200, "norma-second", 200)
	if code := fx.mcpStatus(app); code != 200 {
		t.Errorf("app: %d", code)
	}
	fx.want("", "/admin/login", `{"username":"norma","password":"`+oldPassword+`"}`, 200)
}
