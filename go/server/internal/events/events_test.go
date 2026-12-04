package events

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// newTestHub serves IsUpgrade requests with a hub that accepts the token
// "good" as user "admin", who may see every event, and "quiet" as one who
// may see only the event "e2". The session id is the token.
func newTestHub(t *testing.T, every time.Duration) (*Hub, *httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var logged []string
	h := NewHub(func(_ context.Context, token string) (Viewer, bool) {
		return Viewer{Username: "admin", SessionID: token}, token == "good" || token == "quiet"
	}, func(format string, args ...any) {
		mu.Lock()
		logged = append(logged, format)
		mu.Unlock()
	})
	h.Allow = func(_ context.Context, viewer Viewer, event string, _ []byte) bool {
		return viewer.SessionID == "good" || event == "e2"
	}
	h.Every = every
	ctx, cancel := context.WithCancel(context.Background())
	go h.Run(ctx)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if IsUpgrade(r) {
			h.ServeUpgrade(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(func() {
		cancel()
		h.Close()
		srv.Close()
	})
	return h, srv, &logged
}

func wsURL(srv *httptest.Server) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + Path
}

func dial(t *testing.T, srv *httptest.Server, protocols ...string) *websocket.Conn {
	t.Helper()
	return dialWith(t, srv, &websocket.DialOptions{Subprotocols: protocols})
}

func dialWith(t *testing.T, srv *httptest.Server, opts *websocket.DialOptions) *websocket.Conn {
	t.Helper()
	// The context bounds the handshake only, not the connection.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, wsURL(srv), opts)
	if err != nil {
		t.Fatalf("dial: %v (%v)", err, resp)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

// read reads one message within 5 seconds. A read that runs out of time
// closes the connection, so a test uses it only where the message must come
// or the connection must end.
func read(conn *websocket.Conn) (websocket.MessageType, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return conn.Read(ctx)
}

func readText(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	kind, msg, err := read(conn)
	if err != nil {
		t.Fatal(err)
	}
	if kind != websocket.MessageText {
		t.Fatalf("message type %v", kind)
	}
	return string(msg)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWelcomeThenEventsInOrder(t *testing.T) {
	h, srv, _ := newTestHub(t, time.Hour)
	conn := dial(t, srv, "bearer", "good")
	if got := conn.Subprotocol(); got != "bearer" {
		t.Errorf("subprotocol %q, want the first offered", got)
	}
	if got := readText(t, conn); got != `{"event":"connected","data":{"user":"admin"}}` {
		t.Errorf("welcome %s", got)
	}
	type payload struct {
		Agent  string `json:"agent"`
		Active bool   `json:"active"`
	}
	waitFor(t, "registration", func() bool { return h.Clients() == 1 })
	h.Broadcast("agent_activity", payload{Agent: "a", Active: true})
	h.Broadcast("note_updated", map[string]any(nil))
	h.Broadcast("x", "<&>")
	for _, want := range []string{
		`{"event":"agent_activity","data":{"agent":"a","active":true}}`,
		`{"event":"note_updated","data":null}`,
		`{"event":"x","data":"<&>"}`,
	} {
		if got := readText(t, conn); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}

func TestEveryClientGetsEachEvent(t *testing.T) {
	h, srv, _ := newTestHub(t, time.Hour)
	a := dial(t, srv, "bearer", "good")
	b := dial(t, srv, "bearer", "good")
	readText(t, a)
	readText(t, b)
	waitFor(t, "two clients", func() bool { return h.Clients() == 2 })
	h.Broadcast("e", 1)
	if readText(t, a) != `{"event":"e","data":1}` || readText(t, b) != `{"event":"e","data":1}` {
		t.Error("a client missed the event")
	}
	// Close sends the close frame and waits for the server's echo.
	if err := a.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Errorf("close handshake: %v", err)
	}
	waitFor(t, "close to unregister", func() bool { return h.Clients() == 1 })
}

// An event goes only to the viewers Allow lets see it. A hub with no Allow
// sends none.
func TestOnlyAllowedEvents(t *testing.T) {
	h, srv, _ := newTestHub(t, time.Hour)
	quiet := dial(t, srv, "bearer", "quiet")
	good := dial(t, srv, "bearer", "good")
	readText(t, quiet)
	readText(t, good)
	h.Broadcast("e", 1)
	h.Broadcast("e2", 2)
	if got := readText(t, good); got != `{"event":"e","data":1}` {
		t.Errorf("got %s", got)
	}
	// The events come in order, so the first one is the one it may see.
	if got := readText(t, quiet); got != `{"event":"e2","data":2}` {
		t.Errorf("got %s", got)
	}
	if (&Hub{}).allowed(&client{}, outgoing{event: "e"}) {
		t.Error("a hub with no Allow let an event through")
	}
}

// The ping timer drops the clients whose session has ended. When the
// sessions cannot be read, every client is dropped.
func TestEndedSessionsAreDropped(t *testing.T) {
	h, srv, _ := newTestHub(t, time.Hour)
	live := []string{"good"}
	var failure error
	var asked []string
	h.LiveSessions = func(_ context.Context, ids []string) ([]string, error) {
		asked = ids
		return live, failure
	}
	h.DropEnded()
	if asked != nil {
		t.Error("the sessions were read with no client connected")
	}
	quiet := dial(t, srv, "bearer", "quiet")
	good := dial(t, srv, "bearer", "good")
	readText(t, quiet)
	readText(t, good)
	h.DropEnded()
	if _, _, err := read(quiet); err == nil {
		t.Error("the client with an ended session stayed")
	}
	h.Broadcast("e", 1)
	if got := readText(t, good); got != `{"event":"e","data":1}` {
		t.Errorf("got %s", got)
	}
	failure = errors.New("down")
	h.DropEnded()
	if n := h.Clients(); n != 0 {
		t.Errorf("%d clients stayed when the sessions could not be read", n)
	}
}

func TestBroadcastWithNoClientEncodesNothing(t *testing.T) {
	h, _, logged := newTestHub(t, time.Hour)
	h.Broadcast("e", make(chan int))
	if len(*logged) != 0 {
		t.Errorf("logged %v", *logged)
	}
}

func TestUnencodableEventIsLogged(t *testing.T) {
	h, srv, logged := newTestHub(t, time.Hour)
	conn := dial(t, srv, "bearer", "good")
	readText(t, conn)
	waitFor(t, "registration", func() bool { return h.Clients() == 1 })
	h.Broadcast("e", make(chan int))
	h.Broadcast("after", true)
	if got := readText(t, conn); got != `{"event":"after","data":true}` {
		t.Errorf("got %s", got)
	}
	if len(*logged) != 1 {
		t.Errorf("logged %v", *logged)
	}
}

// A client that never reads never answers a ping, so the next tick drops it.
func TestSilentClientIsDropped(t *testing.T) {
	h, srv, _ := newTestHub(t, 30*time.Millisecond)
	dial(t, srv, "bearer", "good")
	waitFor(t, "registration", func() bool { return h.Clients() == 1 })
	waitFor(t, "the silent client to be dropped", func() bool { return h.Clients() == 0 })
}

// A client that reads answers pings (the reader's automatic pong) and stays.
func TestAnsweringClientStays(t *testing.T) {
	h, srv, _ := newTestHub(t, 20*time.Millisecond)
	var pings atomic.Int32
	conn := dialWith(t, srv, &websocket.DialOptions{
		Subprotocols: []string{"bearer", "good"},
		OnPingReceived: func(context.Context, []byte) bool {
			pings.Add(1)
			return true
		},
	})
	go func() {
		for {
			if _, _, err := conn.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	waitFor(t, "five pings", func() bool { return pings.Load() >= 5 })
	if h.Clients() != 1 {
		t.Errorf("clients = %d after answering every ping", h.Clients())
	}
}

func TestCloseDropsClientsAndRefusesNew(t *testing.T) {
	h, srv, _ := newTestHub(t, time.Hour)
	conn := dial(t, srv, "bearer", "good")
	readText(t, conn)
	waitFor(t, "registration", func() bool { return h.Clients() == 1 })
	h.Close()
	if _, _, err := read(conn); err == nil {
		t.Error("connection still open after Close")
	}
	late := dial(t, srv, "bearer", "good")
	if _, _, err := read(late); err == nil {
		t.Error("a connection after Close got a message")
	}
	if h.Clients() != 0 {
		t.Errorf("clients = %d", h.Clients())
	}
}

func TestRefusedTokenIs401(t *testing.T) {
	_, srv, _ := newTestHub(t, time.Hour)
	_, resp, err := websocket.Dial(context.Background(), wsURL(srv), &websocket.DialOptions{Subprotocols: []string{"bearer", "bad"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("err %v, resp %v", err, resp)
	}
}

// rawUpgrade sends a handshake with the given Sec-WebSocket-Version, then
// after (in the same write), and returns the 101 response, the reader that
// holds the frames after it, and the connection for later writes.
func rawUpgrade(t *testing.T, srv *httptest.Server, version string, after []byte) (*http.Response, *bufio.Reader, net.Conn) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	req := "GET " + Path + " HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: " + version + "\r\n" +
		"Sec-WebSocket-Protocol: bearer, good\r\n\r\n"
	if _, err := conn.Write(append([]byte(req), after...)); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status %d", resp.StatusCode)
	}
	return resp, br, conn
}

// readServerFrame reads one unmasked, unfragmented server frame shorter than
// 126 bytes and returns its opcode and payload.
func readServerFrame(t *testing.T, br *bufio.Reader) (byte, string) {
	t.Helper()
	var head [2]byte
	if _, err := io.ReadFull(br, head[:]); err != nil {
		t.Fatal(err)
	}
	if head[0]&0x80 == 0 || head[1] >= 126 {
		t.Fatalf("frame header % x", head)
	}
	payload := make([]byte, head[1])
	if _, err := io.ReadFull(br, payload); err != nil {
		t.Fatal(err)
	}
	return head[0] & 0x0f, string(payload)
}

func readServerText(t *testing.T, br *bufio.Reader) string {
	t.Helper()
	op, payload := readServerFrame(t, br)
	if op != 0x1 {
		t.Fatalf("opcode %#x", op)
	}
	return payload
}

// maskedFrame is a client frame (FIN set) with the mask key 1 2 3 4.
func maskedFrame(opcode byte, payload string) []byte {
	key := [4]byte{1, 2, 3, 4}
	b := []byte{0x80 | opcode, 0x80 | byte(len(payload)), key[0], key[1], key[2], key[3]}
	for i := 0; i < len(payload); i++ {
		b = append(b, payload[i]^key[i%4])
	}
	return b
}

// ws takes version 8 (the hybi-10 draft); the handshake rewrites it to 13.
func TestVersion8Handshake(t *testing.T) {
	_, srv, _ := newTestHub(t, time.Hour)
	resp, br, _ := rawUpgrade(t, srv, "8", nil)
	if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != "bearer" {
		t.Errorf("subprotocol %q", got)
	}
	if got := readServerText(t, br); got != `{"event":"connected","data":{"user":"admin"}}` {
		t.Errorf("welcome %s", got)
	}
}

// Frames sent with the handshake, before the 101, are kept and read, as ws
// does: the text frame is dropped, the ping after it gets its pong, and the
// client stays.
func TestFramesBeforeHandshakeResponse(t *testing.T) {
	h, srv, _ := newTestHub(t, time.Hour)
	early := append(maskedFrame(0x1, "hi"), maskedFrame(0x9, "p1")...)
	_, br, _ := rawUpgrade(t, srv, "13", early)
	// The welcome (writer goroutine) and the pong (reader) may come in
	// either order.
	gotWelcome, gotPong := false, false
	for !gotWelcome || !gotPong {
		op, payload := readServerFrame(t, br)
		switch {
		case op == 0x1 && payload == `{"event":"connected","data":{"user":"admin"}}`:
			gotWelcome = true
		case op == 0xa && payload == "p1":
			gotPong = true
		default:
			t.Fatalf("frame %#x %q", op, payload)
		}
	}
	if h.Clients() != 1 {
		t.Errorf("clients = %d", h.Clients())
	}
}

// The reader handles a pong inside coder/websocket's read lock, and CloseNow
// waits for that lock; if the pong waited for h.mu, a drop made under h.mu
// would deadlock. With h.mu held, the reader must still take a pong and
// answer the ping after it, and the hub must then close.
func TestPongDoesNotWaitForHubLock(t *testing.T) {
	h, srv, _ := newTestHub(t, time.Hour)
	_, br, conn := rawUpgrade(t, srv, "13", nil)
	if got := readServerText(t, br); got != `{"event":"connected","data":{"user":"admin"}}` {
		t.Fatalf("welcome %s", got)
	}
	func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, err := conn.Write(append(maskedFrame(0xa, "p1"), maskedFrame(0x9, "p2")...)); err != nil {
			t.Fatal(err)
		}
		if op, payload := readServerFrame(t, br); op != 0xa || payload != "p2" {
			t.Fatalf("frame %#x %q, want the pong for p2", op, payload)
		}
	}()
	done := make(chan struct{})
	go func() {
		h.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Hub.Close did not return")
	}
}

// Any pong marks the client alive, as in ws: a raw client that never answers
// the hub's pings but sends unsolicited pongs stays, and is dropped once the
// pongs stop.
func TestUnsolicitedPongKeepsClient(t *testing.T) {
	h, srv, _ := newTestHub(t, 100*time.Millisecond)
	_, _, conn := rawUpgrade(t, srv, "13", nil)
	waitFor(t, "registration", func() bool { return h.Clients() == 1 })
	conn.SetDeadline(time.Time{})
	stop := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(stop) {
		if _, err := conn.Write(maskedFrame(0xa, "u")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if h.Clients() != 1 {
		t.Fatalf("clients = %d while sending pongs", h.Clients())
	}
	waitFor(t, "the client to be dropped after the pongs stop", func() bool { return h.Clients() == 0 })
}

func header(pairs ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(pairs); i += 2 {
		h.Add(pairs[i], pairs[i+1])
	}
	return h
}

// The verdicts are Node 24.15's, from a probe server with an 'upgrade'
// listener.
func TestIsUpgrade(t *testing.T) {
	cases := []struct {
		name string
		h    http.Header
		want bool
	}{
		{"connection upgrade", header("Connection", "Upgrade", "Upgrade", "websocket"), true},
		{"token among others", header("Connection", "keep-alive, Upgrade", "Upgrade", "websocket"), true},
		{"keep-alive only", header("Connection", "keep-alive", "Upgrade", "websocket"), false},
		{"no connection", header("Upgrade", "websocket"), false},
		{"no upgrade header", header("Connection", "upgrade"), false},
		{"empty upgrade header", header("Connection", "upgrade", "Upgrade", ""), false},
		{"upgradex", header("Connection", "upgradex", "Upgrade", "websocket"), false},
		{"any protocol", header("Connection", "UPGRADE", "Upgrade", "h2c"), true},
		{"second connection line", header("Connection", "keep-alive", "Connection", "upgrade", "Upgrade", "websocket"), true},
		{"spaces", header("Connection", "close,  upgrade ", "Upgrade", "websocket"), true},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/a", nil)
		r.Header = c.h
		if got := IsUpgrade(r); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestBearerToken(t *testing.T) {
	cases := map[string]string{
		"":                 "",
		"bearer":           "",
		"bearer, tok":      "tok",
		"bearer,tok":       "tok",
		" bearer ,  tok  ": "tok",
		"x, bearer, tok":   "tok",
		"tok, bearer":      "",
		"Bearer, tok":      "",
		"bearer, , tok":    "",
	}
	for in, want := range cases {
		r := httptest.NewRequest(http.MethodGet, Path, nil)
		if in != "" {
			r.Header.Set("Sec-WebSocket-Protocol", in)
		}
		if got := bearerToken(r); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// The expectations follow ws 8.22.1's subprotocol.parse.
func TestParseSubprotocols(t *testing.T) {
	ok := map[string][]string{
		"a":            {"a"},
		"a,b":          {"a", "b"},
		"a, b":         {"a", "b"},
		"a ,\tb":       {"a", "b"},
		"bearer, abc_": {"bearer", "abc_"},
	}
	for in, want := range ok {
		got, err := parseSubprotocols(in)
		if err != nil || strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	bad := map[string]string{
		"":      "Unexpected end of input",
		" a":    "Unexpected character at index 0",
		"a ":    "Unexpected end of input",
		"a,":    "Unexpected end of input",
		",a":    "Unexpected character at index 0",
		"a b":   "Unexpected character at index 2",
		"a,a":   `The "a" subprotocol is duplicated`,
		"a/b":   "Unexpected character at index 1",
		"a,,b":  "Unexpected character at index 2",
		"é":     "Unexpected character at index 0",
		"a, b,": "Unexpected end of input",
	}
	for in, want := range bad {
		if _, err := parseSubprotocols(in); err == nil || err.Error() != want {
			t.Errorf("%q: %v, want %s", in, err, want)
		}
	}
}

func TestAbortResponse(t *testing.T) {
	a := &handshakeAbort{code: 400, message: "Missing or invalid Sec-WebSocket-Version header", extra: [][2]string{{"Sec-WebSocket-Version", "13, 8"}}}
	want := "HTTP/1.1 400 Bad Request\r\nConnection: close\r\nContent-Type: text/html\r\nContent-Length: 47\r\nSec-WebSocket-Version: 13, 8\r\n\r\nMissing or invalid Sec-WebSocket-Version header"
	if got := a.response(); got != want {
		t.Errorf("%q", got)
	}
}

// The dashboard sends no messages; a large one ends the connection.
func TestClientMessageSize(t *testing.T) {
	h, srv, _ := newTestHub(t, time.Hour)
	conn := dial(t, srv, "bearer", "good")
	readText(t, conn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, make([]byte, maxPayload)); err != nil {
		t.Fatal(err)
	}
	h.Broadcast("e1", nil)
	if msg := readText(t, conn); !strings.Contains(msg, "e1") {
		t.Errorf("after a message of the largest size: %s", msg)
	}
	// The write itself may fail, when the server closes before it ends.
	_ = conn.Write(ctx, websocket.MessageText, make([]byte, maxPayload+1))
	if _, _, err := read(conn); websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
		t.Errorf("after a larger message: %v, want close status 1009", err)
	}
}
