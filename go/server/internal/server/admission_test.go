package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
)

// The server's admission refuses /mcp with a JSON-RPC error and other paths
// with the JSON error body, both 503 with Retry-After (LLM-1296).
func TestAdmissionRefusalBodies(t *testing.T) {
	admission := newAdmission(nil)
	admission.LargeCeiling = 0 // every large body is refused
	h := admission.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("handler ran for %s", r.URL.Path)
	}))

	for _, path := range []string{"/mcp", "/v1/mail/send"} {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(strings.Repeat(" ", 300<<10)))
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("%s: status %d, Retry-After %q", path, rec.Code, rec.Header().Get("Retry-After"))
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if path == "/mcp" {
			rpcError, _ := body["error"].(map[string]any)
			if body["jsonrpc"] != "2.0" || rpcError["message"] != httpapi.AdmissionRefusedMessage {
				t.Fatalf("/mcp body %s", rec.Body.String())
			}
			continue
		}
		apiError, _ := body["error"].(map[string]any)
		if apiError["code"] != "SERVER_BUSY" || apiError["message"] != httpapi.AdmissionRefusedMessage {
			t.Fatalf("%s body %s", path, rec.Body.String())
		}
	}
}

// Through the assembled handler: large bodies still arriving hold the
// budget, and the next large request is refused before its body is read.
// This is the wiring check; the budget itself is tested in httpapi.
func TestHandlerAdmitsBeforeParsing(t *testing.T) {
	h, _ := newHandler(t)
	size := int64(httpapi.MaxBodyBytes)
	held := int(httpapi.AdmissionLargeCeiling / size)

	var writers []*io.PipeWriter
	var finished sync.WaitGroup
	for i := 0; i < held; i++ {
		reader, writer := io.Pipe()
		writers = append(writers, writer)
		r := httptest.NewRequest(http.MethodPost, "/v1/mail/send", reader)
		r.ContentLength = size
		r.Header.Set("Content-Type", "application/json")
		finished.Add(1)
		go func() {
			defer finished.Done()
			h.ServeHTTP(httptest.NewRecorder(), r)
		}()
		// The first byte is read only once the request is admitted and in
		// the parser, so the write returning means it holds its charge.
		if _, err := writer.Write([]byte("{")); err != nil {
			t.Fatal(err)
		}
	}

	var reads atomic.Int32
	r := httptest.NewRequest(http.MethodPost, "/v1/mail/send", nil)
	r.Body = countingBody{reads: &reads}
	r.ContentLength = size
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", rec.Code)
	}
	if reads.Load() != 0 {
		t.Fatalf("refused body read %d times", reads.Load())
	}

	for _, writer := range writers {
		writer.CloseWithError(errors.New("client went away"))
	}
	finished.Wait()
}

// countingBody counts reads and has nothing to read.
type countingBody struct{ reads *atomic.Int32 }

func (b countingBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	return 0, io.EOF
}

func (b countingBody) Close() error { return nil }
