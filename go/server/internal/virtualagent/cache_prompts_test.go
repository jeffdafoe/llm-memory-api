package virtualagent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
)

// LLM-1339: an agent's stored settings decide whether OpenAI may cache its
// prompts. The configuration JSON wins; the cache_prompts column fills in
// only when the JSON does not name the setting.
func TestStoredCachePromptsReachesOpenAI(t *testing.T) {
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		io.WriteString(w, `{"status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer server.Close()
	t.Setenv("OPENAI_API_BASE", server.URL)

	provider, model := "openai", "gpt-6.2-sol"
	for _, c := range []struct {
		name, conf string
		column     bool
		writesOff  bool
	}{
		{"not in JSON, column off", `{"_configVersion":3}`, false, true},
		{"not in JSON, column on", `{"_configVersion":3}`, true, false},
		{"JSON off wins over column on", `{"_configVersion":3,"cache_prompts":false}`, true, true},
		{"JSON on wins over column off", `{"_configVersion":3,"cache_prompts":true}`, false, false},
	} {
		conf, err := BuildProviderConf(&Agent{Name: "va", Provider: &provider, Model: &model, Configuration: &c.conf, CachePrompts: c.column})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		call, err := (&providers.Providers{Config: mapConfig{"virtual_agent_request_timeout": "30"}}).CreateProvider(provider, model, "k", conf)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if _, err := call(context.Background(), providers.TextPrompt("sys"), "hi", &providers.RawOpts{}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := strings.Contains(body, `"prompt_cache_options":{"mode":"explicit"}`); got != c.writesOff {
			t.Errorf("%s: cache writes off = %v, want %v\n%s", c.name, got, c.writesOff, body)
		}
	}
}
