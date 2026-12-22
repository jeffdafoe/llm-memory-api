package providers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// A model call is a POST that carries the provider's key and the agent's own
// headers, and no provider redirects one. Every adapter's call stops at the
// redirect, whatever its status, so nothing reaches the second host. The
// custom headers are in Anthropic's configuration only.
func TestModelCallsDoNotFollowRedirects(t *testing.T) {
	// The servers' handlers run on their own goroutines.
	var mu sync.Mutex
	var landed []string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		landed = append(landed, fmt.Sprintf("%s %s %v", r.Method, r.URL.Path, r.Header))
		w.Write([]byte("{}"))
	}))
	defer target.Close()
	status, first := 0, 0
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		first++
		http.Redirect(w, r, target.URL+"/landed", status)
	}))
	defer source.Close()

	for _, c := range []struct{ base, provider, model string }{
		{"ANTHROPIC_API_BASE", "anthropic", "claude-haiku-4-5"},
		{"GOOGLE_API_BASE", "google", "gemini-2.5-pro"},
		{"OPENAI_API_BASE", "openai", "gpt-5.5"},
		{"OPENAI_API_BASE", "openai", "gpt-4.1"},
		{"OPENROUTER_API_BASE", "openrouter", "deepseek/deepseek-v4-flash"},
		{"PERPLEXITY_API_BASE", "perplexity", "sonar"},
		{"XAI_API_BASE", "xai", "grok-4.20-reasoning"},
	} {
		t.Setenv(c.base, source.URL)
		for _, code := range []int{301, 302, 303, 307, 308} {
			mu.Lock()
			status, landed, first = code, nil, 0
			mu.Unlock()
			p := &Providers{Config: mapConfig{"virtual_agent_request_timeout": "30"}}
			call, err := p.CreateProvider(c.provider, c.model, "secret", value(t, `{"headers":{"x-custom":"secret"}}`))
			if err != nil {
				t.Fatal(err)
			}
			_, err = call(context.Background(), TextPrompt("s"), "hi", &RawOpts{})
			var api *APIError
			if !errors.As(err, &api) || api.Status != code {
				t.Errorf("%s %d: error %v, want an APIError with the redirect's status", c.model, code, err)
			}
			mu.Lock()
			if first != 1 || len(landed) != 0 {
				t.Errorf("%s %d: %d first requests, second host got %q", c.model, code, first, landed)
			}
			mu.Unlock()
		}
	}
}

// The GETs (OpenRouter's public model and endpoint lists) follow redirects.
// Once a chain has left its first origin (here another port on the same host,
// which Go's default policy treats as the same site) only Accept is sent, also
// when the chain comes back (A → B → A). A same-origin redirect keeps every
// header.
func TestRedirectAcrossOriginsKeepsOnlyAccept(t *testing.T) {
	sent := []header{{"Accept", "application/json"}, {"Authorization", "k1"}, {"x-api-key", "k2"}, {"x-goog-api-key", "k3"}, {"x-custom", "k4"}}
	var mu sync.Mutex
	var got []string
	record := func(host string, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		line := host + r.URL.Path
		for _, name := range []string{"Accept", "Authorization", "X-Api-Key", "X-Goog-Api-Key", "X-Custom"} {
			line += " " + r.Header.Get(name)
		}
		got = append(got, strings.TrimSpace(line))
	}
	var a *httptest.Server
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("B", r)
		http.Redirect(w, r, a.URL+"/back", http.StatusTemporaryRedirect)
	}))
	defer b.Close()
	a = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("A", r)
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/same", http.StatusTemporaryRedirect)
		case "/same":
			http.Redirect(w, r, b.URL+"/hop", http.StatusTemporaryRedirect)
		default:
			w.Write([]byte("{}"))
		}
	}))
	defer a.Close()

	if _, err := (&Providers{}).send(context.Background(), http.MethodGet, a.URL+"/start", sent, nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{
		"A/start application/json k1 k2 k3 k4",
		"A/same application/json k1 k2 k3 k4",
		"B/hop application/json",
		"A/back application/json",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests\n got %q\nwant %q", got, want)
	}
	// The shared client keeps its own policy.
	if http.DefaultClient.CheckRedirect != nil {
		t.Error("send changed the default client")
	}
}

// fetch follows 20 redirects and fails on the 21st.
func TestRedirectLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n int
		fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/"), "%d", &n)
		if n > 0 {
			http.Redirect(w, r, "/"+strconv.Itoa(n-1), http.StatusFound)
			return
		}
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	p := &Providers{}
	if resp, err := p.send(context.Background(), http.MethodGet, srv.URL+"/20", nil, nil); err != nil || resp.status != 200 {
		t.Errorf("20 redirects: %v", err)
	}
	if _, err := p.send(context.Background(), http.MethodGet, srv.URL+"/21", nil, nil); err == nil || !strings.Contains(err.Error(), "redirect count exceeded") {
		t.Errorf("21 redirects: %v", err)
	}
}

// Header values go out as fetch's ByteString bytes: é is one byte, 0xE9.
func TestHeaderValuesAreByteStrings(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	raw := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		var lines []string
		for {
			line, err := r.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
			lines = append(lines, line)
		}
		raw <- strings.Join(lines, "")
		conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}"))
	}()
	p := &Providers{}
	if _, err := p.send(context.Background(), http.MethodGet, "http://"+ln.Addr().String()+"/", []header{{"x-latin", " café "}}, nil); err != nil {
		t.Fatal(err)
	}
	if head := <-raw; !strings.Contains(head, "X-Latin: caf\xe9\r\n") {
		t.Errorf("raw request head %q", head)
	}
}

func TestRegistryCopies(t *testing.T) {
	caps := OpenRouterCapabilities()
	caps[0].Label = "changed"
	caps[2].Options[0] = "changed"
	if again := OpenRouterCapabilities(); again[0].Label != "Temperature" || again[2].Options[0] != "off" {
		t.Error("OpenRouterCapabilities shares its slice")
	}
	got, _ := GetModelCapabilities("openai", "gpt-5.5")
	got[0].DisabledWhen.Value = "changed"
	*got[0].Max = 99
	if again, _ := GetModelCapabilities("openai", "gpt-5.5"); again[0].DisabledWhen.Value != "none" || *again[0].Max != 2 {
		t.Error("GetModelCapabilities shares the registry")
	}
	pricing, _ := GetModelPricing("anthropic", "claude-opus-4-6")
	*pricing.Input = 0
	if again, _ := GetModelPricing("anthropic", "claude-opus-4-6"); *again.Input != 5 {
		t.Error("GetModelPricing shares the registry")
	}
}

func TestAnswerSize(t *testing.T) {
	for size, ok := range map[int]bool{maxAnswerBytes: true, maxAnswerBytes + 1: false} {
		fake := &fakeUpstream{queue: []fakeReply{{status: 200, body: strings.Repeat(" ", size)}}}
		p := &Providers{Client: &http.Client{Transport: fake}}
		_, err := p.send(context.Background(), http.MethodGet, "http://provider.test/", nil, nil)
		if (err == nil) != ok {
			t.Errorf("an answer of %d bytes: %v", size, err)
		}
	}
}
