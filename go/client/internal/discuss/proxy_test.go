package discuss

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newTestProxy builds a proxy whose API client talks to a fake memory API.
// apiStatus is the status the fake API returns for every call; apiCalls
// counts the calls that reached it.
func newTestProxy(t *testing.T, apiStatus int) (*ProxyServer, *int) {
	t.Helper()
	apiCalls := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(apiStatus)
		w.Write([]byte(`{"open_votes":[]}`))
	}))
	t.Cleanup(api.Close)

	logger := NewLogger("")
	client := NewAPIClient(api.URL, "home", "unused", logger)
	client.token = "session" // skip Login: Post only needs a token set

	paths := InitPaths(t.TempDir())
	convergence := NewConvergence([]string{"home", "work"}, 20, logger, paths)
	proxy, err := NewProxyServer(client, 7, "home", convergence, paths, logger, time.Now())
	if err != nil {
		t.Fatalf("NewProxyServer: %v", err)
	}
	t.Cleanup(proxy.Close)
	return proxy, &apiCalls
}

// serve sends one request straight to the proxy's handler (no network).
func serve(p *ProxyServer, path, body string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	p.server.Handler.ServeHTTP(rec, req)
	return rec
}

func TestProxyURLCarriesToken(t *testing.T) {
	p, _ := newTestProxy(t, 200)
	if !strings.HasSuffix(p.URL(), "/"+p.token) || len(p.token) != 32 {
		t.Fatalf("URL %q should end with the 32-char token", p.URL())
	}
}

func TestProxyRejectsMissingOrWrongToken(t *testing.T) {
	p, apiCalls := newTestProxy(t, 200)
	wrong := strings.Repeat("0", len(p.token))
	for _, path := range []string{"/vote/cast", "/" + wrong + "/vote/cast", "/" + p.token[:10] + "/vote/cast"} {
		rec := serve(p, path, `{"vote_id":1,"choice":1}`, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", path, rec.Code)
		}
	}
	if *apiCalls != 0 {
		t.Errorf("API was called %d times for unauthenticated requests", *apiCalls)
	}
}

func TestProxyAcceptsToken(t *testing.T) {
	p, _ := newTestProxy(t, 200)
	rec := serve(p, "/"+p.token+"/status", `{}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

func TestProxyRejectsOriginHeader(t *testing.T) {
	p, apiCalls := newTestProxy(t, 200)
	rec := serve(p, "/"+p.token+"/vote/cast", `{"vote_id":1,"choice":1}`,
		map[string]string{"Origin": "http://evil.example"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("got %d, want 403", rec.Code)
	}
	if *apiCalls != 0 {
		t.Errorf("API was called for a request with an Origin header")
	}
}

func TestProxyRejectsLargeBody(t *testing.T) {
	p, apiCalls := newTestProxy(t, 200)
	body := `{"vote_id":1,"choice":1,"reason":"` + strings.Repeat("x", maxProxyBodyBytes) + `"}`
	rec := serve(p, "/"+p.token+"/vote/cast", body, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d, want 413", rec.Code)
	}
	if *apiCalls != 0 {
		t.Errorf("API was called for an oversized body")
	}
}

// Vote activity resets the convergence silence counter. It must reset only
// when the API accepted the vote, not when the call failed.
func TestVoteActivityTrackedOnlyOnSuccess(t *testing.T) {
	cases := []struct {
		path string
		body string
	}{
		{"/vote/cast", `{"vote_id":1,"choice":1}`},
		{"/vote/propose", `{"question":"Ship it? 1=yes 2=no"}`},
	}
	for _, c := range cases {
		// 400 is not retried by APIClient, so the call fails at once
		failing, _ := newTestProxy(t, http.StatusBadRequest)
		failing.convergence.ExchangesSinceLastVote = 5
		rec := serve(failing, "/"+failing.token+c.path, c.body, nil)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("%s failing: got %d, want 502", c.path, rec.Code)
		}
		if got := failing.convergence.ExchangesSinceLastVote; got != 5 {
			t.Errorf("%s failing: counter reset to %d, want 5", c.path, got)
		}

		ok, _ := newTestProxy(t, http.StatusOK)
		ok.convergence.ExchangesSinceLastVote = 5
		rec = serve(ok, "/"+ok.token+c.path, c.body, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s ok: got %d, want 200", c.path, rec.Code)
		}
		if got := ok.convergence.ExchangesSinceLastVote; got != 0 {
			t.Errorf("%s ok: counter is %d, want 0", c.path, got)
		}
	}
}
