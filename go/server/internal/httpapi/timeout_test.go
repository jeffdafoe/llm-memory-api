package httpapi

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strings"
	"testing"
	"time"
)

// A body that does not arrive in time ends its read, and it does not hold up
// an answer that never needed it.
func TestBodyTimeoutEndsALateBody(t *testing.T) {
	readErr := make(chan error, 1)
	srv := httptest.NewServer(BodyTimeout(50*time.Millisecond, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/unread" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, err := io.ReadAll(r.Body)
		readErr <- err
	})))
	defer srv.Close()
	for path, want := range map[string]int{"/read": http.StatusOK, "/unread": http.StatusUnauthorized} {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: test\r\nContent-Length: 10\r\n\r\nhalf", path)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("%s: no answer: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: status %d, want %d", path, resp.StatusCode, want)
		}
	}
	if err := <-readErr; !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("read error = %v, want a timeout", err)
	}
}

// The work after the body is not cut: an answer sent in parts for longer than
// the limit, and the next request on the same connection.
func TestBodyTimeoutEndsWithTheBody(t *testing.T) {
	const limit = time.Second
	const parts = 3
	srv := httptest.NewServer(BodyTimeout(limit, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Errorf("read the body: %v", err)
		}
		for i := range parts {
			select {
			case <-r.Context().Done():
				t.Errorf("the request was cancelled after part %d", i)
				return
			case <-time.After(limit / 2):
			}
			fmt.Fprintf(w, "part %d\n", i)
			http.NewResponseController(w).Flush()
		}
	})))
	defer srv.Close()
	for i, body := range []string{strings.Repeat("a", MaxBodyBytes), "{}"} {
		req, err := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		reused := false
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
		}))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		answer, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || strings.Count(string(answer), "\n") != parts {
			t.Errorf("a body of %d bytes: answer %q, %v", len(body), answer, err)
		}
		if i == 1 && !reused {
			t.Error("the second request got a new connection")
		}
	}
}

// A client that waits for "100 Continue" before it sends its body gets an
// early refusal at once, not after the limit.
func TestBodyTimeoutKeepsAnEarlyRefusalFast(t *testing.T) {
	srv := httptest.NewServer(BodyTimeout(time.Minute, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(conn, "POST / HTTP/1.1\r\nHost: test\r\nContent-Length: 10\r\nExpect: 100-continue\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", resp.StatusCode)
	}
}
