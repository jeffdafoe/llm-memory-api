package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

const admissionBatch = `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_instructions"}}]`

// admissionRun is one legacy batch of admissionBatch served behind an
// Admission, with its tool call blocked until release.
type admissionRun struct {
	admission   *httpapi.Admission
	started     chan struct{}
	release     func()
	hangUp      context.CancelFunc
	handlerDone chan struct{}
	workersDone chan struct{}
}

// startAdmissionRun serves the batch in the background with w. Cleanup, set
// up before anything can block, hangs up the client, unblocks the call and
// waits for both the handler and the workers before toolHandlers is put
// back, so a failing check strands nothing.
func startAdmissionRun(t *testing.T, w http.ResponseWriter, unblockWriter func()) *admissionRun {
	t.Helper()
	s, _, _ := testServer(t)
	run := &admissionRun{
		admission:   httpapi.NewAdmission(),
		started:     make(chan struct{}),
		handlerDone: make(chan struct{}),
		workersDone: make(chan struct{}),
	}
	gate := make(chan struct{})
	var releaseOnce, startOnce sync.Once
	run.release = func() { releaseOnce.Do(func() { close(gate) }) }

	saved := toolHandlers["read_instructions"]
	clientCtx, hangUp := context.WithCancel(context.Background())
	run.hangUp = hangUp
	t.Cleanup(func() {
		hangUp()
		run.release()
		if unblockWriter != nil {
			unblockWriter()
		}
		for _, ch := range []chan struct{}{run.handlerDone, run.workersDone} {
			select {
			case <-ch:
			case <-time.After(10 * time.Second):
				t.Error("timed out waiting for the batch to end")
			}
		}
		toolHandlers["read_instructions"] = saved
	})
	toolHandlers["read_instructions"] = func(_ *Server, _ context.Context, _ *jsutil.Object, _ caller) (string, error) {
		startOnce.Do(func() { close(run.started) })
		<-gate
		return "done", nil
	}
	s.callsDone = func() { close(run.workersDone) }

	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(admissionBatch)).WithContext(clientCtx)
	for k, v := range legacy {
		r.Header.Set(k, v)
	}
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := httpapi.StateOf(r)
		st.MCPAgent, st.MCPPermissions = "agent-a", []string{"mcp_read_note"}
		s.ServeHTTP(w, r)
	})
	go func() {
		defer close(run.handlerDone)
		httpapi.WithState(run.admission.Middleware(httpapi.ParseJSONBody(inner))).ServeHTTP(w, r)
	}()
	return run
}

func checkInFlight(t *testing.T, a *httpapi.Admission, want int64, when string) {
	t.Helper()
	if got := a.InFlight(); got != want {
		t.Fatalf("in flight %d %s, want %d", got, when, want)
	}
}

// A 2025-era batch whose client hangs up keeps running its calls, and they
// keep the parsed requests: the request's body charge stays taken after the
// handler returns, and goes back when the last call finishes (LLM-1296).
func TestLegacyBatchHoldsAdmissionUntilCallsFinish(t *testing.T) {
	run := startAdmissionRun(t, httptest.NewRecorder(), nil)
	waitFor(t, run.started, "the call to start")
	run.hangUp()
	waitFor(t, run.handlerDone, "the handler to return")
	checkInFlight(t, run.admission, int64(len(admissionBatch)), "after the handler returned with a call running")

	run.release()
	waitFor(t, run.workersDone, "the workers")
	checkInFlight(t, run.admission, 0, "after the calls finished")
}

// The other order: the calls finish while the handler is still writing the
// last answer. The charge stays taken until the handler returns too.
func TestLegacyBatchHoldsAdmissionUntilHandlerReturns(t *testing.T) {
	w := &blockingWriter{ResponseRecorder: httptest.NewRecorder(), gate: make(chan struct{}), entered: make(chan struct{})}
	var openWriter sync.Once
	unblock := func() { openWriter.Do(func() { close(w.gate) }) }
	run := startAdmissionRun(t, w, unblock)

	run.release()
	waitFor(t, run.workersDone, "the workers")
	waitFor(t, w.entered, "the answer's write")
	checkInFlight(t, run.admission, int64(len(admissionBatch)), "with the calls done and the handler still writing")

	unblock()
	waitFor(t, run.handlerDone, "the handler to return")
	checkInFlight(t, run.admission, 0, "after the handler returned")
}
