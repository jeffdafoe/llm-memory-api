package discuss

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI answers the proxy's calls to the memory API. route returns the
// status and JSON body for a path; calls records every path requested.
type fakeAPI struct {
	route func(path string) (int, string)
	mu    sync.Mutex // the fake server's handler runs on its own goroutines
	calls []string
}

// Calls returns a copy of the paths requested so far.
func (f *fakeAPI) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// newTestProxy builds a proxy whose API client talks to a fake memory API.
func newTestProxy(t *testing.T, route func(path string) (int, string)) (*ProxyServer, *fakeAPI) {
	return newTestProxyIn(t, t.TempDir(), route)
}

// newTestProxyIn is newTestProxy with the work dir chosen by the caller.
func newTestProxyIn(t *testing.T, workDir string, route func(path string) (int, string)) (*ProxyServer, *fakeAPI) {
	t.Helper()
	fake := &fakeAPI{route: route}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.calls = append(fake.calls, r.URL.Path)
		fake.mu.Unlock()
		status, body := fake.route(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(api.Close)

	logger := NewLogger("")
	client := NewAPIClient(api.URL, "home", "unused", logger)
	client.token = "session" // skip Login: Post only needs a token set

	paths := InitPaths(workDir)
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
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("API was called for unauthenticated requests: %v", calls)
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
	if len(fake.Calls()) != 0 {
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
	if len(fake.Calls()) != 0 {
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

// runBash runs a rendered prompt snippet with bash, with a deadline and
// with proxy variables set to a dead port and NO_PROXY cleared, so only
// curl's own --noproxy can make a request go direct.
func runBash(t *testing.T, bash, script string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, "-c", script)
	for _, kv := range os.Environ() {
		name := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
		if name == "NO_PROXY" || name == "HTTP_PROXY" || name == "HTTPS_PROXY" || name == "ALL_PROXY" {
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	cmd.Env = append(cmd.Env, "HTTP_PROXY=http://127.0.0.1:9", "http_proxy=http://127.0.0.1:9", "ALL_PROXY=http://127.0.0.1:9")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s\n%v: %s", script, err, out)
	}
	return string(out)
}

// Render the real prompt template into a work dir whose path has a space
// and an apostrophe, and run its shell snippets with bash: the /pending
// curl command (with real curl, proxy variables pointing at a dead port:
// it must go direct via --noproxy and authenticate with the header file),
// the inbox read-and-delete block, and poll.sh. Skipped without bash/curl.
func TestPromptCurlCommandReachesProxy(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil || strings.Contains(strings.ToLower(bash), `\system32\`) {
		t.Skip("no Unix-style bash (the System32 one is WSL's)")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not installed")
	}
	tpl, err := os.ReadFile(filepath.Join("..", "..", "cmd", "discuss", "discussion-prompt.tpl"))
	if err != nil {
		t.Fatal(err)
	}

	workDir := filepath.Join(t.TempDir(), "work dir's")
	os.Mkdir(workDir, 0700)
	p, fake := newTestProxyIn(t, workDir, always(200))
	p.Start()

	cfg := DefaultConfig()
	cfg.Agent = "home"
	cfg.WorkDir = workDir
	prompt, err := GeneratePrompt(cfg, p.paths, 1, p.URL(), NewLogger(""), string(tpl))
	if err != nil {
		t.Fatal(err)
	}
	cmdLine := regexp.MustCompile("`(curl [^`]*/pending [^`]*)`").FindStringSubmatch(prompt)
	if cmdLine == nil {
		t.Fatal("no /pending curl command in the rendered prompt")
	}

	if out := runBash(t, bash, cmdLine[1]); !strings.Contains(out, "open_votes") {
		t.Fatalf("%s\nunexpected output: %s", cmdLine[1], out)
	}
	if calls := fake.Calls(); len(calls) != 1 || calls[0] != "/discussion/pending" {
		t.Fatalf("API calls %v, want one /discussion/pending", calls)
	}

	// Inbox read-and-delete block
	inboxBlock := regexp.MustCompile("(?s)```bash\n(for f in [^\n]*/inbox/[^\n]*\nrm [^\n]*)\n```").FindStringSubmatch(prompt)
	if inboxBlock == nil {
		t.Fatal("no inbox block in the rendered prompt")
	}
	os.MkdirAll(p.paths.Inbox, 0700)
	os.WriteFile(filepath.Join(p.paths.Inbox, "5.txt"), []byte("From: work\nhello"), 0600)
	if out := runBash(t, bash, inboxBlock[1]); !strings.Contains(out, "hello") {
		t.Fatalf("%s\ninbox not read: %s", inboxBlock[1], out)
	}
	if files := p.paths.ReadInboxFiles(); len(files) != 0 {
		t.Fatalf("inbox not cleared: %v", files)
	}

	// poll.sh, run the way the prompt says, sees the done file
	pollCmd := regexp.MustCompile("bash ('[^`\\n]*/poll\\.sh)").FindStringSubmatch(prompt)
	if pollCmd == nil {
		t.Fatal("no poll command in the rendered prompt")
	}
	if err := p.paths.WritePollScript(workDir); err != nil {
		t.Fatal(err)
	}
	p.paths.WriteDone("concluded")
	if out := runBash(t, bash, "bash "+pollCmd[1]); !strings.Contains(out, "DONE") {
		t.Fatalf("poll.sh output %q, want DONE", out)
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

			calls := fake.Calls()
			if len(calls) == 0 || calls[len(calls)-1] != c.wantCall {
				t.Fatalf("%s: API calls %v, want last %s", c.name, calls, c.wantCall)
			}
			want, wantCode := 5, http.StatusBadGateway
			if apiStatus == http.StatusOK {
				want, wantCode = 0, http.StatusOK
			}
			if rec.Code != wantCode {
				t.Errorf("%s, API %d: proxy answered %d, want %d", c.name, apiStatus, rec.Code, wantCode)
			}
			if got := p.convergence.ExchangesSinceLastVote; got != want {
				t.Errorf("%s, API %d (proxy %d): counter %d, want %d", c.name, apiStatus, rec.Code, got, want)
			}
		}
	}
}
