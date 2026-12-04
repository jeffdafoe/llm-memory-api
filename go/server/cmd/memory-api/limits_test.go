package main

import (
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

// startServer runs the real server settings around handler.
func startServer(t *testing.T, handler http.HandlerFunc) (srv *http.Server, url string) {
	t.Helper()
	srv = newHTTPServer("", handler)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(listener)
	t.Cleanup(func() { srv.Close() })
	return srv, "http://" + listener.Addr().String()
}

func TestHTTPServerLimits(t *testing.T) {
	srv, url := startServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(w, r.Body)
	})
	// Either of these would cut the live streams and the model calls.
	if srv.ReadTimeout != 0 || srv.WriteTimeout != 0 {
		t.Errorf("ReadTimeout = %s, WriteTimeout = %s, want none", srv.ReadTimeout, srv.WriteTimeout)
	}
	if srv.IdleTimeout <= http.DefaultTransport.(*http.Transport).IdleConnTimeout {
		t.Errorf("IdleTimeout = %s: the server closes an idle connection before a Go client does", srv.IdleTimeout)
	}

	for size, want := range map[int]int{32 * 1024: http.StatusOK, 128 * 1024: http.StatusRequestHeaderFieldsTooLarge} {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Test", strings.Repeat("a", size))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%d bytes of headers: status %d, want %d", size, resp.StatusCode, want)
		}
	}
}
