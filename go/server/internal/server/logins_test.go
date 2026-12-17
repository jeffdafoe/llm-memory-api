package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/attempts"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The three logins share one guard, through the real handler chain: guesses
// counted once are refused on every login that checks the same secret. The
// address is the hop nginx added, not one the client sent.
func TestLoginsShareOneGuard(t *testing.T) {
	services := NewServices(testutil.NewMock(t), config.NewStore(), "", Build{})
	h := Handler(services)
	for _, secret := range []attempts.Secret{attempts.Password, attempts.Passphrase} {
		for i := 0; i < 5; i++ {
			try, _ := services.Logins.Begin(context.Background(), secret, "alice", "192.0.2.1")
			if try == nil {
				t.Fatal("refused too early")
			}
			try.Failed()
		}
	}

	authorize, _ := json.Marshal(map[string]string{
		"response_type": "code", "client_id": "https://claude.ai/oauth/mcp-oauth-client-metadata",
		"redirect_uri": "https://claude.ai/api/mcp/auth_callback", "code_challenge": strings.Repeat("a", 43),
		"code_challenge_method": "S256", "agent": "alice", "password": "p",
	})
	for path, body := range map[string]string{
		"/v1/admin/login": `{"username":"alice","password":"p"}`,
		"/v1/agent/login": `{"agent":"alice","passphrase":"p"}`,
		"/authorize":      string(authorize),
	} {
		for _, c := range []struct {
			forwarded string
			limited   bool
		}{
			{"192.0.2.1", true},
			{"198.51.100.7, 192.0.2.1", true},
			{"192.0.2.1, 198.51.100.7", false},
		} {
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Forwarded-For", c.forwarded)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			limited := rec.Code == http.StatusTooManyRequests && rec.Header().Get("Retry-After") != ""
			if limited != c.limited {
				t.Errorf("%s from %q: %d %s", path, c.forwarded, rec.Code, rec.Body)
			}
		}
	}
}
