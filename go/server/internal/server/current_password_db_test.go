package server

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
)

const rootPassword = "roots own password"

// newProofFixture has two superadmins, root (1) and boss (4), and two ordinary
// accounts: norma (2), who may create agents, and bob (3). Agent 5 is norma's,
// 6 is root's, and 7 is norma's but a superadmin.
func newProofFixture(t *testing.T) *accountFixture {
	fx := newAccountFixture(t)
	fx.s.Config.Set("mcp_oauth_bearer_secret", "test-secret")
	fx.s.Config.Set("minimum_password_length", "10")
	for id, password := range map[int]string{1: rootPassword, 2: oldPassword} {
		salt := auth.GenerateSalt()
		hash, err := auth.HashPassword(password, salt)
		if err != nil {
			t.Fatal(err)
		}
		fx.exec("UPDATE actors SET password_hash = $1, password_salt = $2 WHERE id = $3", hash, salt, id)
	}
	fx.exec(`INSERT INTO actors (id, name, created_by, password_hash, password_salt) VALUES
	    (4, 'boss', NULL, 'old', 'old'), (5, 'normas-agent', 2, 'old', 'old'), (6, 'roots-agent', 1, 'old', 'old'), (7, 'normas-boss', 2, 'old', 'old')`)
	fx.exec(`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (4, '*', '*'), (7, '*', '*'), (2, 'agents', 'write')`)
	// root may share everyone's notes, and bob reads norma's.
	fx.exec(`INSERT INTO namespace_permissions (actor_id, namespace, can_read, can_write, can_delete) VALUES
	    (1, '/', true, true, true), (3, 'norma', true, false, false)`)
	fx.exec(`INSERT INTO config (key, value) VALUES ('mcp_oauth_bearer_secret', 'test-secret'), ('open_registration', 'false'),
	    ('virtual_agent_encryption_key', 'test-key')
	    ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`)
	fx.addSession(4, auth.SessionKindAPI, "boss-agent")
	return fx
}

// stored is everything these routes could change, as one text.
func (fx *accountFixture) stored() string {
	fx.t.Helper()
	var text string
	if err := fx.pool.QueryRow(context.Background(), `SELECT concat_ws(' ',
	    (SELECT string_agg(concat_ws(':', id, password_hash, token_hash, oauth_salt), ',' ORDER BY id) FROM actors),
	    (SELECT string_agg(concat_ws(':', actor_id, resource, action), ',' ORDER BY actor_id, resource, action) FROM admin_permissions),
	    (SELECT string_agg(concat_ws(':', actor_id, namespace, can_read, can_write, can_delete), ',' ORDER BY actor_id, namespace) FROM namespace_permissions),
	    (SELECT string_agg(concat_ws(':', owner_namespace, slug_pattern, grantee_actor_id), ',' ORDER BY id) FROM note_permissions),
	    (SELECT string_agg(id::text, ',' ORDER BY id) FROM sessions),
	    (SELECT string_agg(value, ',' ORDER BY key) FROM config WHERE key IN ('mcp_oauth_bearer_secret', 'virtual_agent_encryption_key')))`).Scan(&text); err != nil {
		fx.t.Fatal(err)
	}
	return text
}

// Each action that would outlive a stolen session needs the caller's password.
// Without it, or with a wrong one, nothing changes.
func TestCurrentPasswordNeededDB(t *testing.T) {
	const grant = `"permissions":[{"resource":"*","action":"*"}]`
	for _, c := range []struct{ name, token, password, path, body string }{
		{"superadmin makes a normal account superadmin", "root-token", rootPassword, "/admin/actors/admin-permissions/save", `"actor_id":3,` + grant},
		{"superadmin makes its own agent superadmin", "root-token", rootPassword, "/admin/actors/admin-permissions/save", `"actor_id":6,` + grant},
		{"superadmin saves a superadmin as it is", "root-token", rootPassword, "/admin/actors/admin-permissions/save", `"actor_id":4,` + grant},
		{"superadmin grants with spaces and other grants", "root-token", rootPassword, "/admin/actors/admin-permissions/save",
			`"actor_id":3,"permissions":[{"resource":"notes","action":"read"},{"resource":" * ","action":" * "}]`},
		{"superadmin sets another superadmin's password", "root-token", rootPassword, "/admin/actors/password", `"actor_id":4,"password":"a brand new password"`},
		{"superadmin removes another superadmin's password", "root-token", rootPassword, "/admin/actors/password", `"actor_id":4,"password":null`},
		{"creator sets its superadmin agent's password", "norma-token", oldPassword, "/admin/actors/password", `"actor_id":7,"password":"a brand new password"`},
		{"superadmin resets its own passphrase", "root-token", rootPassword, "/admin/agents/reset-passphrase", `"agent":"root"`},
		{"superadmin resets another superadmin's passphrase", "root-token", rootPassword, "/admin/agents/reset-passphrase", `"agent":"boss"`},
		{"normal account resets its own passphrase", "norma-token", oldPassword, "/admin/agents/reset-passphrase", `"agent":"norma"`},
		{"normal account resets its own passphrase, other spelling", "norma-token", oldPassword, "/admin/agents/reset-passphrase", `"agent":" Norma "`},
		{"creator resets its superadmin agent's passphrase", "norma-token", oldPassword, "/admin/agents/reset-passphrase", `"agent":"normas-boss"`},
		{"superadmin gives access to all notes", "root-token", rootPassword, "/admin/actors/permissions/save",
			`"actor_id":3,"permissions":[{"namespace":"/","can_read":true}]`},
		{"superadmin gives access to more notes", "root-token", rootPassword, "/admin/actors/permissions/save",
			`"actor_id":3,"permissions":[{"namespace":"norma","can_read":true},{"namespace":"root","can_read":true}]`},
		{"superadmin lets a reader write", "root-token", rootPassword, "/admin/actors/permissions/save",
			`"actor_id":3,"permissions":[{"namespace":"norma","can_read":true,"can_write":true}]`},
		{"superadmin shares another account's notes", "root-token", rootPassword, "/admin/shares/create",
			`"owner_namespace":"norma","slug_pattern":"notes/","grantee_actor_id":3`},
		{"superadmin changes the signing secret", "root-token", rootPassword, "/admin/config/update", `"key":"mcp_oauth_bearer_secret","value":"known"`},
		// LLM-1288: an overwrite of the encryption key loses every stored
		// provider key, and any new admin permission outlives the session.
		{"superadmin changes the encryption key", "root-token", rootPassword, "/admin/config/update", `"key":"virtual_agent_encryption_key","value":"known"`},
		{"superadmin gives a normal account a permission", "root-token", rootPassword, "/admin/actors/admin-permissions/save",
			`"actor_id":3,"permissions":[{"resource":"notes","action":"read"}]`},
		{"superadmin adds one permission to those an account has", "root-token", rootPassword, "/admin/actors/admin-permissions/save",
			`"actor_id":2,"permissions":[{"resource":"notes","action":"delete"},{"resource":"comms","action":"delete"},{"resource":"config","action":"write"},{"resource":"agents","action":"write"},{"resource":"actors","action":"write"}]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newProofFixture(t)
			before := fx.stored()
			for _, proof := range []string{``, `,"current_password":""`, `,"current_password":null`} {
				fx.want(c.token, c.path, `{`+c.body+proof+`}`, 400, "PASSWORD_REQUIRED")
			}
			fx.want(c.token, c.path, `{`+c.body+`,"current_password":"wrong"}`, 400, "INVALID_CREDENTIALS")
			if got := fx.stored(); got != before {
				t.Fatalf("changed without the password:\n%s\n%s", before, got)
			}
			fx.want(c.token, c.path, fmt.Sprintf(`{%s,"current_password":%q}`, c.body, c.password), 200)
			if got := fx.stored(); got == before && !strings.Contains(c.name, "as it is") {
				t.Error("nothing changed with the password")
			}
		})
	}
}

// What an account does with normal accounts and agents needs no password.
func TestCurrentPasswordNotNeededDB(t *testing.T) {
	fx := newProofFixture(t)
	for _, c := range []struct{ token, path, body string }{
		{"norma-token", "/admin/agents/reset-passphrase", `{"agent":"normas-agent"}`},
		{"norma-token", "/admin/actors/password", `{"actor_id":5,"password":"a brand new password"}`},
		{"norma-token", "/admin/actors/password", `{"actor_id":5,"password":null}`},
		{"root-token", "/admin/agents/reset-passphrase", `{"agent":"roots-agent"}`},
		{"root-token", "/admin/agents/reset-passphrase", `{"agent":"bob"}`},
		{"root-token", "/admin/actors/password", `{"actor_id":3,"password":"a brand new password"}`},
		// The same permissions again, or fewer, add nothing.
		{"root-token", "/admin/actors/admin-permissions/save",
			`{"actor_id":2,"permissions":[{"resource":"config","action":"write"},{"resource":"notes","action":"delete"},{"resource":"comms","action":"delete"},{"resource":"agents","action":"write"}]}`},
		{"root-token", "/admin/actors/admin-permissions/save",
			`{"actor_id":2,"permissions":[{"resource":"notes","action":"delete"},{"resource":"config","action":"write"},{"resource":"agents","action":"write"}]}`},
		{"root-token", "/admin/actors/permissions/save", `{"actor_id":3,"permissions":[{"namespace":"norma","can_read":true}]}`},
		{"root-token", "/admin/actors/permissions/save", `{"actor_id":3,"permissions":[]}`},
		{"root-token", "/admin/shares/create", `{"owner_namespace":"root","slug_pattern":"notes/","grantee_actor_id":3}`},
		{"norma-token", "/admin/shares/create", `{"owner_namespace":"norma","slug_pattern":"notes/","grantee_actor_id":null}`},
		// Taking the permission away gives nobody access.
		{"root-token", "/admin/actors/admin-permissions/save", `{"actor_id":4,"permissions":[]}`},
		{"root-token", "/admin/config/update", `{"key":"open_registration","value":"true"}`},
		{"norma-token", "/admin/config/update", `{"key":"open_registration","value":"false"}`},
	} {
		fx.want(c.token, c.path, c.body, 200)
	}
}

// The password gives nobody a permission they lack, and an agent session of a
// superadmin reaches none of these routes.
func TestCurrentPasswordGivesNoPermissionDB(t *testing.T) {
	fx := newProofFixture(t)
	before := fx.stored()
	for _, c := range []struct {
		path, body string
		status     int
	}{
		{"/admin/actors/admin-permissions/save", `"actor_id":2,"permissions":[{"resource":"*","action":"*"}]`, 403},
		// boss is hidden from norma, so it reads as missing (LLM-1288).
		{"/admin/actors/password", `"actor_id":4,"password":"a brand new password"`, 404},
		{"/admin/config/update", `"key":"mcp_oauth_bearer_secret","value":"known"`, 403},
		// norma holds config:write, which is not enough for a secret (LLM-1288).
		{"/admin/config/update", `"key":"virtual_agent_encryption_key","value":"known"`, 403},
	} {
		fx.want("norma-token", c.path, `{`+c.body+`,"current_password":"`+oldPassword+`"}`, c.status)
		fx.want("boss-agent", c.path, `{`+c.body+`,"current_password":"anything"}`, 401)
	}
	fx.want("norma-token", "/admin/agents/reset-passphrase", `{"agent":"boss","current_password":"`+oldPassword+`"}`, 404)
	fx.want("boss-agent", "/admin/agents/reset-passphrase", `{"agent":"boss","current_password":"anything"}`, 401)
	if got := fx.stored(); got != before {
		t.Errorf("changed:\n%s\n%s", before, got)
	}
}

// Wrong passwords here and at the login share one limit.
func TestCurrentPasswordGuessLimitDB(t *testing.T) {
	fx := newProofFixture(t)
	for range 5 {
		fx.want("norma-token", "/admin/agents/reset-passphrase", `{"agent":"norma","current_password":"wrong"}`, 400, "INVALID_CREDENTIALS")
	}
	fx.want("norma-token", "/admin/agents/reset-passphrase", `{"agent":"norma","current_password":"`+oldPassword+`"}`, 429)
	fx.want("", "/admin/login", `{"username":"norma","password":"`+oldPassword+`"}`, 429)
}

// An account that has a session but no password can confirm nothing.
func TestCurrentPasswordMissingDB(t *testing.T) {
	fx := newProofFixture(t)
	fx.exec("UPDATE actors SET password_hash = NULL, password_salt = NULL WHERE id = 2")
	before := fx.stored()
	fx.want("norma-token", "/admin/agents/reset-passphrase", `{"agent":"norma","current_password":"anything"}`, 400, "INVALID_CREDENTIALS")
	if got := fx.stored(); got != before {
		t.Error("changed without a password")
	}
}

// The dashboard asks for the password when it sees the server's exact text.
func TestDashboardKnowsThePasswordMessagesDB(t *testing.T) {
	fx := newProofFixture(t)
	script, err := os.ReadFile("../../../../node/api/public/admin/password-prompt.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, proof := range []string{``, `,"current_password":"wrong"`} {
		_, body := fx.post("norma-token", "/admin/agents/reset-passphrase", `{"agent":"norma"`+proof+`}`)
		_, message, _ := strings.Cut(body, `"message":"`)
		message, _, _ = strings.Cut(message, `"`)
		if message == "" || !strings.Contains(string(script), "'"+message+"'") {
			t.Errorf("password-prompt.js does not have %q", message)
		}
	}
}
