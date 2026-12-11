package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

// A fifth call waits until one of the four running calls gives its slot
// back; another agent is not held up meanwhile.
func TestAgentSlotsWaitForAFreeSlot(t *testing.T) {
	var a agentSlots
	ctx := context.Background()
	var releases []func()
	for i := 0; i < maxAgentToolCalls; i++ {
		release, err := a.acquire(ctx, "agent-a")
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}

	got := make(chan func(), 1)
	go func() {
		release, err := a.acquire(ctx, "agent-a")
		if err != nil {
			t.Error(err)
		}
		got <- release
	}()
	select {
	case <-got:
		t.Fatal("a fifth call ran while four were running")
	case <-time.After(50 * time.Millisecond):
	}

	other, err := a.acquire(ctx, "agent-b")
	if err != nil {
		t.Fatalf("another agent waited: %v", err)
	}
	other()

	releases[0]()
	select {
	case release := <-got:
		release()
	case <-time.After(time.Second):
		t.Fatal("the waiting call did not get the freed slot")
	}
	for _, release := range releases[1:] {
		release()
	}
	if len(a.agents) != 0 {
		t.Errorf("entries left after every call ended: %v", a.agents)
	}
}

// A wait ends with the call's context.
func TestAgentSlotsWaitEndsWithTheContext(t *testing.T) {
	var a agentSlots
	for i := 0; i < maxAgentToolCalls; i++ {
		if _, err := a.acquire(context.Background(), "agent-a"); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := a.acquire(ctx, "agent-a"); err != context.DeadlineExceeded {
		t.Fatalf("err %v", err)
	}
	if users := a.agents["agent-a"].users; users != maxAgentToolCalls {
		t.Errorf("the timed-out waiter still counted: %d", users)
	}
}

// Past the queue bound a call is refused at once instead of waiting.
func TestAgentSlotsRefuseAFullQueue(t *testing.T) {
	var a agentSlots
	a.agents = map[string]*agentSlot{"agent-a": {
		sem:   make(chan struct{}, maxAgentToolCalls),
		users: maxAgentToolCalls + maxAgentQueuedToolCalls,
	}}
	if _, err := a.acquire(context.Background(), "agent-a"); err != errToolCallQueueFull {
		t.Fatalf("err %v", err)
	}
}

// A full batch of tool calls is answered in full, but never more than
// maxAgentToolCalls of them run at once.
func TestLegacyBatchToolCallsAreBounded(t *testing.T) {
	s, _, _ := testServer(t)
	var mu sync.Mutex
	running, peak := 0, 0
	saved := toolHandlers["read_instructions"]
	toolHandlers["read_instructions"] = func(_ *Server, _ context.Context, _ *jsutil.Object, _ caller) (string, error) {
		mu.Lock()
		running++
		if running > peak {
			peak = running
		}
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return "done", nil
	}
	t.Cleanup(func() { toolHandlers["read_instructions"] = saved })

	const calls = 20
	var parts []string
	for i := 1; i <= calls; i++ {
		parts = append(parts, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"read_instructions"}}`, i))
	}
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader("["+strings.Join(parts, ",")+"]"))
	for k, v := range legacy {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := httpapi.StateOf(r)
		st.MCPAgent, st.MCPPermissions = "agent-a", []string{"mcp_read_note"}
		s.ServeHTTP(w, r)
	})
	httpapi.WithState(httpapi.ParseJSONBody(inner)).ServeHTTP(w, r)

	if n := strings.Count(w.Body.String(), `"text":"done"`); n != calls {
		t.Fatalf("%d of %d calls answered: %s", n, calls, w.Body)
	}
	if peak > maxAgentToolCalls {
		t.Fatalf("%d calls ran at once", peak)
	}
}

// blockingWriter is a client that stops reading: every Write waits for gate.
type blockingWriter struct {
	*httptest.ResponseRecorder
	gate chan struct{}
	mu   sync.Mutex
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	<-b.gate
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ResponseRecorder.Write(p)
}

// WriteString is the path io.WriteString takes (the recorder has its own).
func (b *blockingWriter) WriteString(s string) (int, error) { return b.Write([]byte(s)) }

func (b *blockingWriter) Flush() {}

// While the client does not read, a batch holds at most maxAgentToolCalls
// finished answers waiting (and one in the write): the waiting workers keep
// their slots, so no further call runs (LLM-1284). Once the client reads
// again, every call is answered.
func TestLegacyBatchStallsWithASlowClient(t *testing.T) {
	s, _, _ := testServer(t)
	var mu sync.Mutex
	finished := 0
	saved := toolHandlers["read_instructions"]
	toolHandlers["read_instructions"] = func(_ *Server, _ context.Context, _ *jsutil.Object, _ caller) (string, error) {
		mu.Lock()
		finished++
		mu.Unlock()
		return "done", nil
	}
	t.Cleanup(func() { toolHandlers["read_instructions"] = saved })
	workersDone := make(chan struct{})
	s.callsDone = func() { close(workersDone) }

	const calls = 20
	var parts []string
	for i := 1; i <= calls; i++ {
		parts = append(parts, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"read_instructions"}}`, i))
	}
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader("["+strings.Join(parts, ",")+"]"))
	for k, v := range legacy {
		r.Header.Set(k, v)
	}
	w := &blockingWriter{ResponseRecorder: httptest.NewRecorder(), gate: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			st := httpapi.StateOf(r)
			st.MCPAgent, st.MCPPermissions = "agent-a", []string{"mcp_read_note"}
			s.ServeHTTP(w, r)
		})
		httpapi.WithState(httpapi.ParseJSONBody(inner)).ServeHTTP(w, r)
	}()

	// Let the batch run as far as it can while the first write is blocked.
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	stalled := finished
	mu.Unlock()
	if stalled > maxAgentToolCalls+1 {
		t.Errorf("%d calls finished while the client was not reading", stalled)
	}

	close(w.gate)
	<-done
	<-workersDone
	if n := strings.Count(w.Body.String(), `"text":"done"`); n != calls {
		t.Fatalf("%d of %d calls answered", n, calls)
	}
}
