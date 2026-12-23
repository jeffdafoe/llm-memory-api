package providers

import (
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

// Prompt caching of Claude models through OpenRouter (LLM-1508).

const claudeOnOpenRouter = "anthropic/claude-opus-5.6"

// openrouterRaw makes one call and returns the request body as it was sent.
func openrouterRaw(t *testing.T, model, conf string, system SystemPrompt, user string, opts *RawOpts) string {
	t.Helper()
	c := run(t, newProviders(), "openrouter", model, conf, system, user, opts, reply(openrouterOK), reply(emptyCatalog))
	if c.err != nil {
		t.Fatal(c.err)
	}
	return *c.requests[0].Body
}

func TestOpenRouterCacheMarks(t *testing.T) {
	const on = `{"cache_prompts":true}`
	const mark = `"cache_control":{"type":"ephemeral"}`
	const system = `{"role":"system","content":[{"type":"text","text":"rules",` + mark + `}]}`
	const user = `{"role":"user","content":"Open."}`
	const call = `{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]}`

	for _, c := range []struct {
		name            string
		system          SystemPrompt
		history         string // "" sends the single user message "hi"
		turnContext     string
		wantAfterSystem string
		wantSystem      string
	}{
		{name: "user message last", history: `[` + user + `]`,
			wantAfterSystem: `{"role":"user","content":[{"type":"text","text":"Open.",` + mark + `}]}`},
		{name: "user message last, turn context", history: `[` + user + `]`, turnContext: "now",
			wantAfterSystem: `{"role":"user","content":[{"type":"text","text":"Open.",` + mark + `},{"type":"text","text":"now"}]}`},
		{name: "tool message last", history: `[` + user + `,` + call + `,{"role":"tool","tool_call_id":"c1","content":"record"}]`,
			wantAfterSystem: user + `,` + call + `,{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"record",` + mark + `}]}`},
		{name: "tool message last, turn context", history: `[` + user + `,` + call + `,{"role":"tool","tool_call_id":"c1","content":"record"}]`, turnContext: "now",
			wantAfterSystem: user + `,` + call + `,{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"record",` + mark + `}]},{"role":"user","content":[{"type":"text","text":"now"}]}`},
		{name: "empty tool answer last: the mark moves back", history: `[` + user + `,` + call + `,{"role":"tool","tool_call_id":"c1","content":""}]`,
			wantAfterSystem: `{"role":"user","content":[{"type":"text","text":"Open.",` + mark + `}]},` + call + `,{"role":"tool","tool_call_id":"c1","content":""}`},
		{name: "whitespace at the end of user texts goes, elsewhere it stays", history: `[{"role":"user","content":" One.\n"},{"role":"assistant","content":"Two.\n"},{"role":"user","content":"Three. \n"}]`,
			wantAfterSystem: `{"role":"user","content":" One."},{"role":"assistant","content":"Two.\n"},{"role":"user","content":[{"type":"text","text":"Three.",` + mark + `}]}`},
		{name: "a text of whitespace only is not marked", history: `[` + user + `,` + call + `,{"role":"tool","tool_call_id":"c1","content":"\n"}]`,
			wantAfterSystem: `{"role":"user","content":[{"type":"text","text":"Open.",` + mark + `}]},` + call + `,{"role":"tool","tool_call_id":"c1","content":"\n"}`},
		{name: "empty user message last, turn context", history: `[{"role":"user","content":""}]`, turnContext: "now",
			wantAfterSystem: `{"role":"user","content":[{"type":"text","text":"now"}]}`},
		{name: "an image after the text", history: `[{"role":"user","content":[{"type":"text","text":"Look."},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}]`,
			wantAfterSystem: `{"role":"user","content":[{"type":"text","text":"Look.",` + mark + `},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}`},
		{name: "no text anywhere in the history", history: `[{"role":"user","content":""}]`,
			wantAfterSystem: `{"role":"user","content":""}`},
		{name: "blank fixed part in the system prompt", system: StructuredPrompt("\n", "today"), history: `[` + user + `]`,
			wantSystem:      `{"role":"system","content":"\n\n\ntoday"}`,
			wantAfterSystem: `{"role":"user","content":[{"type":"text","text":"Open.",` + mark + `}]}`},
		{name: "no history: the system text only", wantAfterSystem: `{"role":"user","content":"hi"}`},
		{name: "the changing part of the system prompt is not marked", system: StructuredPrompt("rules", "today"),
			wantSystem:      `{"role":"system","content":[{"type":"text","text":"rules",` + mark + `},{"type":"text","text":"today"}]}`,
			wantAfterSystem: `{"role":"user","content":"hi"}`},
		{name: "no fixed part in the system prompt", system: StructuredPrompt("", "today"), history: `[` + user + `]`,
			wantSystem:      `{"role":"system","content":"today"}`,
			wantAfterSystem: `{"role":"user","content":[{"type":"text","text":"Open.",` + mark + `}]}`},
	} {
		if c.system == (SystemPrompt{}) {
			c.system = StructuredPrompt("rules", "")
		}
		if c.wantSystem == "" {
			c.wantSystem = system
		}
		opts := &RawOpts{Cache: true}
		before := ""
		if c.history != "" {
			opts.Messages = value(t, c.history)
			before = jsutil.Marshal(opts.Messages)
		}
		if c.turnContext != "" {
			opts.TurnContext = c.turnContext
		}
		want := `{"model":"` + claudeOnOpenRouter + `","messages":[` + c.wantSystem + `,` + c.wantAfterSystem + `]}`
		if got := openrouterRaw(t, claudeOnOpenRouter, on, c.system, "hi", opts); got != want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, want)
		}
		// The caller keeps its messages for a retry and for the call log.
		if c.history != "" && jsutil.Marshal(opts.Messages) != before {
			t.Errorf("%s: the caller's messages changed: %s", c.name, jsutil.Marshal(opts.Messages))
		}
	}
}

// Every call that is not cached sends the bytes it sent before LLM-1508. The
// wanted text here passed on the code from before that change.
func TestOpenRouterUncachedRequestIsUnchanged(t *testing.T) {
	structured := StructuredPrompt("rules", "today")
	for _, c := range []struct {
		name, model, conf string
		system            SystemPrompt
		cache             any
	}{
		{"setting off", claudeOnOpenRouter, `{"cache_prompts":false}`, structured, true},
		{"setting missing", claudeOnOpenRouter, `{}`, structured, true},
		{"setting is a text", claudeOnOpenRouter, `{"cache_prompts":"false"}`, structured, true},
		{"the caller did not ask", claudeOnOpenRouter, `{"cache_prompts":true}`, structured, nil},
		{"plain system prompt", claudeOnOpenRouter, `{"cache_prompts":true}`, TextPrompt("rules\n\ntoday"), true},
		{"another model", "deepseek/deepseek-v4-flash", `{"cache_prompts":true}`, structured, true},
		{"another maker's model with claude in its name", "someone/claude-like", `{"cache_prompts":true}`, structured, true},
	} {
		head := `{"model":"` + c.model + `","messages":[{"role":"system","content":"rules\n\ntoday"},`
		history := `{"role":"user","content":"Open."},{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"record"}`

		got := openrouterRaw(t, c.model, c.conf, c.system, "", &RawOpts{Cache: c.cache, Messages: value(t, `[`+history+`]`), TurnContext: "now"})
		if want := head + history + `,{"role":"user","content":"now"}]}`; got != want {
			t.Errorf("%s, tool message last:\n got %s\nwant %s", c.name, got, want)
		}
		got = openrouterRaw(t, c.model, c.conf, c.system, "", &RawOpts{Cache: c.cache, Messages: value(t, `[{"role":"user","content":"Open. \n"}]`), TurnContext: "now"})
		if want := head + `{"role":"user","content":"Open. \n\n\nnow"}]}`; got != want {
			t.Errorf("%s, user message last:\n got %s\nwant %s", c.name, got, want)
		}
		got = openrouterRaw(t, c.model, c.conf, c.system, "hi", &RawOpts{Cache: c.cache})
		if want := head + `{"role":"user","content":"hi"}]}`; got != want {
			t.Errorf("%s, no history:\n got %s\nwant %s", c.name, got, want)
		}
	}
}

// With nothing to mark, the request is the uncached one, and the log says so.
func TestOpenRouterNothingToMark(t *testing.T) {
	log := &lineLogger{}
	c := run(t, &Providers{Log: log}, "openrouter", claudeOnOpenRouter, `{"cache_prompts":true}`, StructuredPrompt("", "today"), "",
		&RawOpts{Cache: true, Messages: value(t, `[{"role":"user","content":" \n"}]`), TurnContext: "now"}, reply(openrouterOK), reply(emptyCatalog))
	if c.err != nil {
		t.Fatal(c.err)
	}
	want := `{"model":"` + claudeOnOpenRouter + `","messages":[{"role":"system","content":"today"},{"role":"user","content":" \n\n\nnow"}]}`
	if got := *c.requests[0].Body; got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
	if !strings.Contains(log.lines[0], `"cached":false`) {
		t.Errorf("log: %s", log.lines[0])
	}
}

// The next round must send the marked text again in the same place, or it
// reads nothing from the cache.
func TestOpenRouterRoundIsPrefixOfNextRound(t *testing.T) {
	body := func(rounds int, turnContext string) string {
		return openrouterRaw(t, claudeOnOpenRouter, `{"cache_prompts":true}`, cachedSystem, "",
			&RawOpts{Cache: true, Messages: value(t, historyAfterRounds(rounds)), TurnContext: turnContext})
	}
	// plain writes a marked text back as the string it was.
	plain := func(s string) string {
		s = strings.ReplaceAll(s, `[{"type":"text","text":`, ``)
		return strings.ReplaceAll(s, `,"cache_control":{"type":"ephemeral"}}]`, ``)
	}
	now, next := body(2, "ctx 2"), body(3, "ctx 3")
	prefix, _, found := strings.Cut(plain(now), `},{"role":"user","content":"ctx 2"`)
	if !found || !strings.HasPrefix(plain(next), prefix) {
		t.Errorf("round 2 is not a prefix of round 3\n%s\n%s", plain(now), plain(next))
	}
}

// A user text that ends in whitespace and has the turn context after it must
// be the same text in the next round, where the turn context is gone.
func TestOpenRouterUserTextIsTheSameNextRound(t *testing.T) {
	const first = `{"role":"user","content":"Smith speaks. \n"}`
	body := func(history, turnContext string) string {
		return openrouterRaw(t, claudeOnOpenRouter, `{"cache_prompts":true}`, cachedSystem, "",
			&RawOpts{Cache: true, Messages: value(t, `[`+history+`]`), TurnContext: turnContext})
	}
	now := body(first, "ctx 1")
	if !strings.HasSuffix(now, `{"role":"user","content":[{"type":"text","text":"Smith speaks.","cache_control":{"type":"ephemeral"}},{"type":"text","text":"ctx 1"}]}]}`) {
		t.Errorf("first round: %s", now)
	}
	next := body(first+`,{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"record"}`, "ctx 2")
	if !strings.Contains(next, `{"role":"user","content":"Smith speaks."},{"role":"assistant"`) {
		t.Errorf("next round: %s", next)
	}
}

func TestOpenRouterCacheUsage(t *testing.T) {
	for _, c := range []struct {
		name, details string
		want          string
	}{
		{"read and written", `{"cached_tokens":600,"cache_write_tokens":300}`, `{"input_tokens":100,"output_tokens":2,"cache_creation_input_tokens":300,"cache_read_input_tokens":600,"cost":0.5}`},
		{"nothing written", `{"cached_tokens":600,"cache_write_tokens":0}`, `{"input_tokens":400,"output_tokens":2,"cache_read_input_tokens":600,"cost":0.5}`},
		{"no write count", `{"cached_tokens":600}`, `{"input_tokens":400,"output_tokens":2,"cache_read_input_tokens":600,"cost":0.5}`},
		{"write count is null", `{"cached_tokens":600,"cache_write_tokens":null}`, `{"input_tokens":400,"output_tokens":2,"cache_read_input_tokens":600,"cost":0.5}`},
		{"write count is no number", `{"cached_tokens":600,"cache_write_tokens":"many"}`, `{"input_tokens":400,"output_tokens":2,"cache_read_input_tokens":600,"cost":0.5}`},
		{"more than the prompt", `{"cached_tokens":600,"cache_write_tokens":900}`, `{"input_tokens":0,"output_tokens":2,"cache_creation_input_tokens":400,"cache_read_input_tokens":600,"cost":0.5}`},
	} {
		r := openrouterCompletion(t, `,"usage":{"prompt_tokens":1000,"completion_tokens":2,"cost":0.5,"prompt_tokens_details":`+c.details+`}`)
		if got := jsonText(r.result.Usage); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// OpenRouter's names for the latest Claude of a family begin with a tilde.
func TestOpenRouterCacheMarksOnLatestAlias(t *testing.T) {
	got := openrouterRaw(t, "~anthropic/claude-opus-latest", `{"cache_prompts":true}`, cachedSystem, "hi", &RawOpts{Cache: true})
	if !strings.Contains(got, `"cache_control"`) {
		t.Errorf("no mark: %s", got)
	}
}

// Tokens written to the cache are input for the host ranker: without them a
// host that writes would look dearer for each token than it is.
func TestRankCountsCacheWritesAsInput(t *testing.T) {
	f := newRankFixture(t, nil)
	c := run(t, f.p, "openrouter", rankModelID, `{"provider":{"order":["sail-research","deepinfra"],"auto_rank":true}}`, TextPrompt("sys"), "hi", &RawOpts{},
		reply(`{"provider":"DeepInfra","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1000,"completion_tokens":2,"cost":0.5,"prompt_tokens_details":{"cached_tokens":600,"cache_write_tokens":300}}}`))
	if c.err != nil {
		t.Fatal(c.err)
	}
	samples := f.p.ranker().model(rankModelID).stats["deepinfra"].samples
	if len(samples) != 1 || samples[0].Input != 400 || samples[0].CacheRead != 600 {
		t.Errorf("samples: %+v", samples)
	}
}

func TestOpenRouterOffersPromptCaching(t *testing.T) {
	c := capability(OpenRouterCapabilities(), "cache_prompts")
	if c == nil || c.Default != false {
		t.Errorf("cache_prompts setting: %+v", c)
	}
}
