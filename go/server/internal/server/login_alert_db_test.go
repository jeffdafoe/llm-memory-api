package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
)

// attack makes failed logins for thirteen names from thirteen addresses, as an
// attacker would spread them. It is one burst of 52, with an alert at the 50th.
func (fx *accountFixture) attack() {
	fx.t.Helper()
	for i := 0; i < 13; i++ {
		for j := 0; j < 4; j++ {
			fx.postFrom(fmt.Sprintf("198.51.100.%d", i), "/admin/login", fmt.Sprintf(`{"username":"target%d","password":"wrong %d"}`, i, j))
		}
	}
}

// Failed logins through the real server: each logs the address, and a burst
// reaches the error log page and every superadmin's mail, once.
func TestFailedLoginAlertDB(t *testing.T) {
	fx := newAccountFixture(t)
	fx.exec(`INSERT INTO actors (id, name) VALUES (9, 'system')`)
	fx.exec(`INSERT INTO actors (id, name) VALUES (4, 'second-root')`)
	fx.exec(`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (4, '*', '*')`)
	fx.addSession(1, auth.SessionKindWeb, "root-again")

	fx.attack()
	mails := func() (n int) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := fx.pool.QueryRow(ctx, `SELECT count(*) FROM mail WHERE from_actor_id = 9`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	deadline := time.Now().Add(10 * time.Second)
	for mails() < 2 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if n := mails(); n != 2 {
		t.Fatalf("%d mails, want one to each of the two superadmins", n)
	}
	var body, to string
	if err := fx.pool.QueryRow(context.Background(),
		`SELECT m.body, string_agg(a.name, ' ' ORDER BY a.id) FROM mail m JOIN actors a ON a.id = m.to_actor_id WHERE m.from_actor_id = 9 GROUP BY m.body`).Scan(&body, &to); err != nil {
		t.Fatal(err)
	}
	if to != "root second-root" || !strings.Contains(body, `"target`) || !strings.Contains(body, "50 failed logins") {
		t.Errorf("to %q: %s", to, body)
	}
	// Normal accounts can open the error log page: numbers only, no names.
	deadline = time.Now().Add(10 * time.Second)
	var message string
	for time.Now().Before(deadline) {
		if fx.pool.QueryRow(context.Background(), `SELECT error_message FROM error_log WHERE subsystem = 'auth' AND action = 'failed-logins'`).Scan(&message) == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(message, "50 failed logins") || strings.Contains(message, "target") {
		t.Errorf("error log: %q", message)
	}
}

// When the mail to one admin fails, the other still gets theirs, and the login
// that set the alert off is answered as always.
func TestFailedAlertMailDB(t *testing.T) {
	fx := newAccountFixture(t)
	fx.exec(`INSERT INTO actors (id, name) VALUES (9, 'system'), (4, 'second-root')`)
	fx.exec(`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (4, '*', '*')`)
	fx.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE 'refused'; END $$`)
	fx.exec(`CREATE TRIGGER refuse BEFORE INSERT ON mail FOR EACH ROW WHEN (NEW.from_actor_id = 9 AND NEW.to_actor_id = 1) EXECUTE FUNCTION refuse()`)
	fx.attack()
	if code, body := fx.postFrom("198.51.100.0", "/admin/login", `{"username":"target0","password":"wrong"}`); code != 401 {
		t.Errorf("login: %d %s", code, body)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := fx.pool.QueryRow(context.Background(), `SELECT count(*) FROM mail WHERE from_actor_id = 9 AND to_actor_id = 4`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the other admin got no mail")
}

// Each failed login records the account name and the client address, on all
// three logins.
func TestFailedLoginsLogTheAddressDB(t *testing.T) {
	fx := newAccountFixture(t)
	dir := t.TempDir()
	h := Handler(NewServices(fx.pool, config.NewStore(), dir, Build{}))
	authorize, _ := json.Marshal(map[string]string{
		"response_type": "code", "client_id": "https://claude.ai/oauth/mcp-oauth-client-metadata",
		"redirect_uri": "https://claude.ai/api/mcp/auth_callback", "code_challenge": strings.Repeat("a", 43),
		"code_challenge_method": "S256", "agent": "nobody", "password": "p",
	})
	for _, c := range []struct{ path, body, line string }{
		{"/v1/admin/login", `{"username":"nobody","password":"p"}`, `login_failed: {"username":"nobody","address":"192.0.2.10"}`},
		{"/v1/agent/login", `{"agent":"nobody","passphrase":"p"}`, `login-failed: {"agent":"nobody","address":"192.0.2.10"}`},
		{"/authorize", string(authorize), `connector_login_failed: {"agent":"nobody","address":"192.0.2.10"}`},
	} {
		r := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Forwarded-For", "192.0.2.10")
		h.ServeHTTP(httptest.NewRecorder(), r)
		log, err := os.ReadFile(filepath.Join(dir, "activity.log"))
		if err != nil || !strings.Contains(string(log), c.line) {
			t.Errorf("%s: no %s in the log (%v)", c.path, c.line, err)
		}
	}
}
