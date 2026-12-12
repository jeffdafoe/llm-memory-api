package discuss

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A redirect from the API is not followed, so neither the passphrase (the
// login body, which a 307 or 308 would resend) nor the session token (the
// Authorization header) reaches another server. Validate checks only the
// configured URL; this covers where the client may go after it.
func TestAPIClientDoesNotFollowRedirects(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		w.Write([]byte(`{"session_token":"t"}`))
	}))
	defer other.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer api.Close()

	c := NewAPIClient(api.URL, "a", "secret-passphrase", NewLogger(""))
	if err := c.Login(); err == nil {
		t.Error("login through a redirect succeeded")
	}
	c.token = "secret-token"
	if err := c.Post("/agent/config", map[string]any{}, nil); err == nil {
		t.Error("request through a redirect succeeded")
	}
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("the redirect target got %d request(s)", n)
	}
}
