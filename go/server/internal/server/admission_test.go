package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// Over a real HTTP/1.1 connection, a refused request whose body is only
// partly sent gets its 503 at once, and the server closes the connection.
// With more than 256 KiB unsent, net/http closes without reading on; with
// less, it reads and discards the rest first (keeping none of it), so the
// close comes once the client has sent it.
func TestAdmissionRefusalOverConnection(t *testing.T) {
	admission := newAdmission(nil)
	admission.Budget, admission.LargeCeiling = 0, 0 // every body is refused
	handled := atomic.Bool{}
	srv := httptest.NewServer(admission.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handled.Store(true)
	})))
	defer srv.Close()

	for _, tc := range []struct {
		name          string
		contentLength int
		sendRest      bool
	}{
		{"large remainder", httpapi.MaxBodyBytes, false},
		{"small remainder", 1000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			head := fmt.Sprintf("POST /v1/mail/send HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n{\"x\":", tc.contentLength)
			if _, err := io.WriteString(conn, head); err != nil {
				t.Fatal(err)
			}

			reader := bufio.NewReader(conn)
			resp, err := http.ReadResponse(reader, nil)
			if err != nil {
				t.Fatalf("no answer to the partly sent body: %v", err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusServiceUnavailable || !resp.Close {
				t.Fatalf("status %d, close %v; want 503 and close", resp.StatusCode, resp.Close)
			}

			if tc.sendRest {
				rest := strings.Repeat(" ", tc.contentLength-len(`{"x":`))
				if _, err := io.WriteString(conn, rest); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Fatalf("connection not closed by the server: %v", err)
			}
		})
	}
	if handled.Load() {
		t.Fatal("the handler ran for a refused request")
	}
}
