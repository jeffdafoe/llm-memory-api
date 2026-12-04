package memory

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
)

// A 2xx answer whose vector has the wrong size is a provider failure, not a
// success that fails later in the database.
func TestOpenAIRefusesAVectorOfTheWrongSize(t *testing.T) {
	for _, body := range []string{
		`{"data":[{"embedding":[]}]}`,
		`{"data":[{"embedding":[0.1,0.2]}]}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(body))
		}))
		t.Setenv("OPENAI_API_BASE", server.URL)
		_, err := (&OpenAI{}).Embed(context.Background(), []string{"heron"})
		server.Close()
		if err == nil || !strings.Contains(err.Error(), "dimensions") {
			t.Errorf("%s: got %v, want a dimensions error", body, err)
		}
	}
}

func TestEmbedTimeoutBounds(t *testing.T) {
	cases := map[string]time.Duration{
		"":          defaultEmbedTimeout,
		"0":         defaultEmbedTimeout,
		"-3":        defaultEmbedTimeout,
		"soon":      defaultEmbedTimeout,
		"2.5":       2500 * time.Millisecond,
		"1e300":     maxEmbedTimeout,
		"0.0000001": minEmbedTimeout,
	}
	for value, want := range cases {
		store := config.NewStore()
		store.Set("embedding_timeout_seconds", value)
		if got := (&Service{Config: store}).embedTimeout(); got != want {
			t.Errorf("%q: %s, want %s", value, got, want)
		}
	}
	if got := (&Service{Config: config.NewStore()}).embedTimeout(); got != defaultEmbedTimeout {
		t.Errorf("missing key: %s, want %s", got, defaultEmbedTimeout)
	}
}

// A logged provider error keeps the status, code and type, never the body
// text, which can quote note content.
func TestEmbedErrorDetailKeepsNoBodyText(t *testing.T) {
	cases := map[*APIError]string{
		{Status: 400, Body: `{"error":{"message":"bad input: SECRET note text","type":"invalid_request_error","code":null}}`}: "OpenAI API error 400 type invalid_request_error",
		{Status: 429, Body: `{"error":{"message":"SECRET","type":"insufficient_quota","code":"insufficient_quota"}}`}:         "OpenAI API error 429 code insufficient_quota type insufficient_quota",
		{Status: 502, Body: "<html>SECRET</html>"}: "OpenAI API error 502",
	}
	for in, want := range cases {
		if got := embedErrorDetail(in); got != want {
			t.Errorf("%d: got %q, want %q", in.Status, got, want)
		}
	}
}

func TestEmbedAnswerSize(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write(make([]byte, maxEmbedAnswer+1))
	}))
	defer server.Close()
	t.Setenv("OPENAI_API_BASE", server.URL)
	_, err := (&OpenAI{}).Embed(context.Background(), []string{"heron"})
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("got %v, want a size error", err)
	}
}
