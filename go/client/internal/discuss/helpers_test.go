package discuss

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeAPI answers the transport's calls to the memory API. route returns
// the status and JSON body for a path; calls records every path requested
// and bodies the request bodies.
type fakeAPI struct {
	route  func(path string) (int, string)
	mu     sync.Mutex // the fake server's handler runs on its own goroutines
	calls  []string
	bodies []string
}

// Calls returns a copy of the paths requested so far.
func (f *fakeAPI) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// Called reports whether path was requested.
func (f *fakeAPI) Called(path string) bool {
	for _, c := range f.Calls() {
		if c == path {
			return true
		}
	}
	return false
}

// newFakeAPI starts a fake memory API and returns a client logged in to it.
func newFakeAPI(t *testing.T, agent string, route func(path string) (int, string)) (*APIClient, *fakeAPI) {
	t.Helper()
	fake := &fakeAPI{route: route}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fake.mu.Lock()
		fake.calls = append(fake.calls, r.URL.Path)
		fake.bodies = append(fake.bodies, string(body))
		fake.mu.Unlock()
		status, resp := fake.route(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(resp))
	}))
	t.Cleanup(api.Close)

	client := NewAPIClient(api.URL, agent, "unused", NewLogger(""))
	client.token = "session" // skip Login: Post only needs a token set
	return client, fake
}

// newTestTransport builds a transport for discussion 7 as "home" in a
// fresh discuss-7 work dir, talking to a fake API.
func newTestTransport(t *testing.T, route func(path string) (int, string)) (*Transport, *fakeAPI) {
	t.Helper()
	client, fake := newFakeAPI(t, "home", route)
	workDir := filepath.Join(t.TempDir(), "discuss-7")
	cfg := DefaultConfig()
	cfg.Agent = "home"
	cfg.Others = []string{"work"}
	cfg.WorkDir = workDir
	cfg.DataTag = "f00dfeed"
	cfg.ResultTimeout = 0 // finish() must not wait for result.md in tests
	// Take outbox files at once; TestOutboxSettles covers the delay
	saved := outboxSettle
	outboxSettle = 0
	t.Cleanup(func() { outboxSettle = saved })
	paths := InitPaths(workDir)
	if err := paths.EnsureDirectories(); err != nil {
		t.Fatal(err)
	}
	logger := NewLogger("")
	convergence := NewConvergence([]string{"home", "work"}, 20, logger, paths)
	convergence.DataTag = cfg.DataTag
	return NewTransport(client, cfg, paths, logger, convergence, 7), fake
}

// inboxText returns the inbox file's content, or "" if it is missing.
func inboxText(t *testing.T, tr *Transport, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(tr.paths.Inbox, name))
	if err != nil {
		return ""
	}
	return string(data)
}

// writeOutbox puts a file in the transport's outbox, as the worker would.
func writeOutbox(t *testing.T, tr *Transport, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(tr.paths.Outbox, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// routes answers by path from a map, and 404 for anything else.
func routes(m map[string]string) func(string) (int, string) {
	return func(path string) (int, string) {
		if body, ok := m[path]; ok {
			if strings.HasPrefix(body, "ERR ") {
				return 400, strings.TrimPrefix(body, "ERR ")
			}
			return 200, body
		}
		return 404, `{"error":"not found"}`
	}
}
