package discuss

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// fakeAPI answers the proxy's calls to the memory API. route returns the
// status and JSON body for a path; calls records every path requested.
type fakeAPI struct {
	route func(path string) (int, string)
	calls []string
}

// newTestProxy builds a proxy whose API client talks to a fake memory API.
func newTestProxy(t *testing.T, route func(path string) (int, string)) (*ProxyServer, *fakeAPI) {
	t.Helper()
	fake := &fakeAPI{route: route}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.calls = append(fake.calls, r.URL.Path)
		status, body := fake.route(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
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
	return proxy, fake
}

// always returns a route that gives every path the same answer.
func always(status int) func(string) (int, string) {
	return func(string) (int, string) { return status, `{"open_votes":[]}` }
}

// serve sends one request straight to the proxy's handler (no network).
// It adds the token header unless header overrides it.
func serve(p *ProxyServer, path, body string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(proxyTokenHeader, p.token)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	p.server.Handler.ServeHTTP(rec, req)
	return rec
}

func TestProxyTokenOnlyInHeaderFile(t *testing.T) {
	p, _ := newTestProxy(t, always(200))
	if len(p.token) != 32 || strings.Contains(p.URL(), p.token) {
		t.Fatalf("URL %q must not carry the token", p.URL())
	}
	data, err := os.ReadFile(p.paths.ProxyHeaderFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != proxyTokenHeader+": "+p.token+"\n" {
		t.Fatalf("header file = %q", data)
	}
}

func TestProxyRejectsMissingOrWrongToken(t *testing.T) {
	p, fake := newTestProxy(t, always(200))
	for _, token := range []string{"", strings.Repeat("0", len(p.token)), p.token[:10]} {
		rec := serve(p, "/vote/cast", `{"vote_id":1,"choice":1}`, map[string]string{proxyTokenHeader: token})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("token %q: got %d, want 401", token, rec.Code)
		}
	}
	if len(fake.calls) != 0 {
		t.Errorf("API was called for unauthenticated requests: %v", fake.calls)
	}
}

func TestProxyAcceptsToken(t *testing.T) {
	p, _ := newTestProxy(t, always(200))
	rec := serve(p, "/status", `{}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

func TestProxyRejectsOriginHeader(t *testing.T) {
	p, fake := newTestProxy(t, always(200))
	rec := serve(p, "/vote/cast", `{"vote_id":1,"choice":1}`,
		map[string]string{"Origin": "http://evil.example"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("got %d, want 403", rec.Code)
	}
	if len(fake.calls) != 0 {
		t.Errorf("API was called for a request with an Origin header")
	}
}

func TestProxyRejectsLargeBody(t *testing.T) {
	p, fake := newTestProxy(t, always(200))
	body := `{"vote_id":1,"choice":1,"reason":"` + strings.Repeat("x", maxProxyBodyBytes) + `"}`
	rec := serve(p, "/vote/cast", body, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d, want 413", rec.Code)
	}
	if len(fake.calls) != 0 {
		t.Errorf("API was called for an oversized body")
	}
}

// ReadTimeout must cut off a client that sends headers and then stalls
// on the body. Needs a real connection: the handler tests above don't
// go through the server's read deadlines.
func TestProxyBodyReadDeadline(t *testing.T) {
	p, _ := newTestProxy(t, always(200))
	if p.server.ReadTimeout <= 0 || p.server.IdleTimeout <= 0 {
		t.Fatal("proxy server has no read or idle timeout")
	}
	p.server.ReadTimeout = 300 * time.Millisecond // shorten for the test
	p.Start()

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.Port()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST /vote/cast HTTP/1.1\r\nHost: x\r\n%s: %s\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{",
		proxyTokenHeader, p.token)

	// Without a body deadline the server would wait for the other 99
	// bytes forever and this read would hit the 5 s client deadline.
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = bufio.NewReader(conn).ReadString('\n')
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("server kept waiting for the body past its read timeout")
	}
}

// The prompt tells the subagent to send the token with `curl -H @file`.
// Check that real curl does that against the proxy (skipped without curl).
func TestProxyAcceptsCurlHeaderFile(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("curl not installed")
	}
	p, _ := newTestProxy(t, always(200))
	p.Start()
	out, err := exec.Command(curl, "-s", "-o", "/dev/null", "-w", "%{http_code}", "-X", "POST",
		p.URL()+"/status", "-H", "@"+p.paths.ProxyHeaderFile,
		"-H", "Content-Type: application/json", "-d", "{}").Output()
	if err != nil {
		t.Fatalf("curl: %v", err)
	}
	if string(out) != "200" {
		t.Fatalf("curl got HTTP %s, want 200", out)
	}
}

// Vote activity resets the convergence silence counter. It must reset only
// when the API accepted the vote, not when the call failed.
func TestVoteActivityTrackedOnlyOnSuccess(t *testing.T) {
	// An open conclude vote makes /vote/propose with type "conclude" cast
	// a yes on it instead of proposing a new one: the third call site.
	pendingConclude := `{"open_votes":[{"id":4,"type":"conclude","threshold":"unanimous","question":"q"}]}`

	cases := []struct {
		name     string
		path     string
		body     string
		pending  string
		wantCall string // the API call whose result decides tracking
	}{
		{"cast", "/vote/cast", `{"vote_id":1,"choice":1}`, `{"open_votes":[]}`, "/discussion/vote/cast"},
		{"propose", "/vote/propose", `{"question":"Ship it? 1=yes 2=no"}`, `{"open_votes":[]}`, "/discussion/vote/propose"},
		{"propose conclude, existing vote", "/vote/propose", `{"question":"done?","type":"conclude"}`, pendingConclude, "/discussion/vote/cast"},
	}
	for _, c := range cases {
		for _, apiStatus := range []int{http.StatusBadRequest, http.StatusOK} {
			// /discussion/pending always succeeds; the vote call gets
			// apiStatus (400 is not retried by APIClient).
			route := func(path string) (int, string) {
				if path == "/discussion/pending" {
					return 200, c.pending
				}
				return apiStatus, `{}`
			}
			p, fake := newTestProxy(t, route)
			p.convergence.ExchangesSinceLastVote = 5
			rec := serve(p, c.path, c.body, nil)

			if fake.calls[len(fake.calls)-1] != c.wantCall {
				t.Fatalf("%s: last API call %v, want %s", c.name, fake.calls, c.wantCall)
			}
			want := 5
			if apiStatus == http.StatusOK {
				want = 0
			}
			if got := p.convergence.ExchangesSinceLastVote; got != want {
				t.Errorf("%s, API %d (proxy %d): counter %d, want %d", c.name, apiStatus, rec.Code, got, want)
			}
		}
	}
}
