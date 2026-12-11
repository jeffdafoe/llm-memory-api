package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

// A 2025-era batch whose client hangs up keeps running its calls, and they
// keep the parsed requests: the request's body charge stays taken after the
// handler returns, and goes back when the last call finishes (LLM-1296).
func TestLegacyBatchHoldsAdmissionUntilCallsFinish(t *testing.T) {
	s, _, _ := testServer(t)
	started := make(chan struct{})
	release := make(chan struct{})
	saved := toolHandlers["read_instructions"]
	toolHandlers["read_instructions"] = func(_ *Server, _ context.Context, _ *jsutil.Object, _ caller) (string, error) {
		close(started)
		<-release
		return "done", nil
	}
	t.Cleanup(func() { toolHandlers["read_instructions"] = saved })
	workersDone := make(chan struct{})
	s.callsDone = func() { close(workersDone) }

	body := `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_instructions"}}]`
	clientCtx, hangUp := context.WithCancel(context.Background())
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(body)).WithContext(clientCtx)
	for k, v := range legacy {
		r.Header.Set(k, v)
	}
	admission := httpapi.NewAdmission()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := httpapi.StateOf(r)
		st.MCPAgent, st.MCPPermissions = "agent-a", []string{"mcp_read_note"}
		s.ServeHTTP(w, r)
	})
	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		httpapi.WithState(admission.Middleware(httpapi.ParseJSONBody(inner))).ServeHTTP(httptest.NewRecorder(), r)
	}()

	waitFor(t, started, "the call to start")
	hangUp()
	waitFor(t, handlerDone, "the handler to return")
	if got := admission.InFlight(); got != int64(len(body)) {
		t.Fatalf("in flight %d after the handler returned with a call running, want %d", got, len(body))
	}

	close(release)
	waitFor(t, workersDone, "the workers")
	if got := admission.InFlight(); got != 0 {
		t.Fatalf("in flight %d after the calls finished, want 0", got)
	}
}
