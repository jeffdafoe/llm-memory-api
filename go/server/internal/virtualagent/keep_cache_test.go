package virtualagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/chat"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
)

// keepProvider is one provider through which the Magistrate can run.
type keepProvider struct {
	provider, model, version, baseVar string
	// limit is the max_tokens of a keep-cache request.
	limit float64
	// answer is the provider's answer to a turn, and to a keep-cache request
	// that read and wrote so many tokens.
	turn string
	kept func(read, written int) string
}

var keepProviders = []keepProvider{
	{"anthropic", "claude-opus-5-6", "1", "ANTHROPIC_API_BASE", 0,
		`{"content":[{"type":"tool_use","id":"c3","name":"summon","input":{"names":[]}}],"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":9}}`,
		func(read, written int) string {
			return fmt.Sprintf(`{"content":[],"stop_reason":"max_tokens","usage":{"input_tokens":2,"output_tokens":0,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d}}`, written, read)
		}},
	{"openrouter", "anthropic/claude-opus-5.6", "0", "OPENROUTER_API_BASE", 1,
		`{"choices":[{"message":{"content":"","tool_calls":[{"id":"c3","type":"function","function":{"name":"summon","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":9,"cost":0.01}}`,
		func(read, written int) string {
			return fmt.Sprintf(`{"choices":[{"message":{"content":""},"finish_reason":"length"}],"usage":{"prompt_tokens":%d,"completion_tokens":1,"cost":0.07,"prompt_tokens_details":{"cached_tokens":%d,"cache_write_tokens":%d}}}`, read+written+2, read, written)
		}},
}

// The scene's rows as the reading of a case leaves them, newest first: two
// parallel calls answered in one round, and the last one still open.
const keepRows = `[
 {"from_agent":"salem-magistrate","to_agent":"salem-engine","message":"","sent_at":"2026-11-06T18:33:29.000Z","tool_calls":[{"id":"c3","name":"summon","input":{"names":[]}}],"tool_call_id":null},
 {"from_agent":"salem-engine","to_agent":"salem-magistrate","message":"She holds 4 coins.","sent_at":"2026-11-06T18:33:25.001Z","tool_calls":null,"tool_call_id":"c2"},
 {"from_agent":"salem-engine","to_agent":"salem-magistrate","message":"A long record.","sent_at":"2026-11-06T18:33:25.000Z","tool_calls":null,"tool_call_id":"c1"},
 {"from_agent":"salem-magistrate","to_agent":"salem-engine","message":"I will look.","sent_at":"2026-11-06T18:33:22.000Z","tool_calls":[{"id":"c1","name":"read_record","input":{"person":"Hannah"}},{"id":"c2","name":"look_in_purse","input":{"person":"Hannah"}}],"tool_call_id":null},
 {"from_agent":"salem-engine","to_agent":"salem-magistrate","message":"Read the record.","sent_at":"2026-11-06T18:33:19.000Z","tool_calls":null,"tool_call_id":null}
]`

const (
	keepScene = "11111111-2222-3333-4444-555555555555"
	keepTools = `[{"name":"read_record","description":"Read.","parameters":{"type":"object"}},{"name":"summon","description":"Name them.","parameters":{"type":"object"}}]`
)

// keepUpstream is the provider: it keeps each request's body and gives the
// answers in turn, the last one again and again.
type keepUpstream struct {
	mu      sync.Mutex
	bodies  []map[string]any
	answers []string
	status  int
}

func (u *keepUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	defer u.mu.Unlock()
	var body map[string]any
	json.Unmarshal(raw, &body)
	u.bodies = append(u.bodies, body)
	if u.status != 0 {
		w.WriteHeader(u.status)
	}
	io.WriteString(w, u.answers[min(len(u.bodies), len(u.answers))-1])
}

// newKeepService is a service with the Magistrate on a real provider adapter
// and upstream in its place. histories answers the history queries in turn.
func newKeepService(t *testing.T, p keepProvider, conf string, u *keepUpstream, spent string, histories ...string) (*Service, *recorder) {
	t.Helper()
	srv := httptest.NewServer(u)
	t.Cleanup(srv.Close)
	t.Setenv(p.baseVar, srv.URL)
	sc := &chatScenario{scenario: scenario{
		Config: map[string]string{"virtual_agent_request_timeout": "30"},
		Rows: map[string]json.RawMessage{
			"load-agent": json.RawMessage(fmt.Sprintf(`[{"actor_id":11,"agent":"salem-magistrate","virtual":true,"provider":%q,"model":%q,"api_key":"enc",
				"configuration":%q,"startup_instructions":"You are the Magistrate.","personality":null,"expertise":[],"cost_budget_daily":"10","cost_budget_monthly":"60",
				"cache_prompts":false,"learning_enabled":true,"max_tokens":null,"temperature":null,"dream_mode":"none"}]`, p.provider, p.model, conf)),
			"cost-sums":    json.RawMessage(`[{"cost_today":"` + spent + `","cost_monthly":"` + spent + `"}]`),
			"usage-insert": json.RawMessage(`[{"id":41}]`),
			"chat-history": json.RawMessage("[" + strings.Join(histories, ",") + "]"),
		},
	}}
	s, r := newChatService(t, sc)
	s.Providers = realProviders{&providers.Providers{Config: s.Config, Log: r}, r}
	return s, r
}

func (p keepProvider) conf() string {
	return `{"_configVersion":` + p.version + `,"max_tokens":8192,"thinking_effort":"medium","cache_prompts":true}`
}

func keepInput() chat.DirectChat {
	scene, scope, matter, name := keepScene, "scene", "A stolen ewe.", "the magistrates"
	return chat.DirectChat{VirtualAgent: "salem-magistrate", FromAgent: "salem-engine", SceneID: &scene, HistoryScope: &scope,
		StableContext: &matter, SimActorName: &name, ToolsOffered: json.RawMessage(keepTools)}
}

func always() bool { return true }

// waitForCall waits for the call row, which is written in the background.
func waitForCall(t *testing.T, r *recorder) queryRec {
	t.Helper()
	for range 200 {
		if rows := queriesOf(r, "call-insert"); len(rows) > 0 {
			return rows[len(rows)-1]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no call row")
	return queryRec{}
}

// The provider finds a cached prompt only by the same text. So the request
// must be that of the scene's last turn in every part, with only the limit of
// the answer changed.
func TestKeepCacheSendsTheLastTurnAgain(t *testing.T) {
	for _, p := range keepProviders {
		t.Run(p.provider, func(t *testing.T) {
			u := &keepUpstream{answers: []string{p.turn, p.kept(343655, 0)}}
			// The turn sees the rows without its own answer.
			var rows []json.RawMessage
			if err := json.Unmarshal([]byte(keepRows), &rows); err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(rows[1:])
			s, r := newKeepService(t, p, p.conf(), u, "0", string(before), keepRows)

			turn := keepInput()
			turn.AckReplyOnInsert = true
			if _, err := s.HandleDirectChat(context.Background(), turn); err != nil {
				t.Fatal(err)
			}
			waitForCall(t, r)
			chatRows := len(queriesOf(r, "chat-send"))

			kept, err := s.KeepCache(context.Background(), keepInput(), always)
			if err != nil {
				t.Fatal(err)
			}
			if !kept.Kept || kept.ReadTokens != 343655 || kept.Reason != "" {
				t.Errorf("answer %+v", kept)
			}
			if len(u.bodies) != 2 {
				t.Fatalf("%d requests, want 2", len(u.bodies))
			}
			if got := u.bodies[1]["max_tokens"]; got != p.limit {
				t.Errorf("max_tokens %v, want %v", got, p.limit)
			}
			if u.bodies[0]["max_tokens"] != 8192.0 {
				t.Errorf("the turn's max_tokens is %v", u.bodies[0]["max_tokens"])
			}
			delete(u.bodies[0], "max_tokens")
			delete(u.bodies[1], "max_tokens")
			if !reflect.DeepEqual(u.bodies[0], u.bodies[1]) {
				a, _ := json.Marshal(u.bodies[0])
				b, _ := json.Marshal(u.bodies[1])
				t.Errorf("not the same request:\n turn %s\n keep %s", a, b)
			}
			if !strings.Contains(fmt.Sprint(u.bodies[1]["messages"]), "She holds 4 coins.") {
				t.Errorf("the history is missing: %v", u.bodies[1]["messages"])
			}

			// No chat row, but a usage row with its own context and a call row.
			if n := len(queriesOf(r, "chat-send")); n != chatRows {
				t.Errorf("%d chat rows, want %d", n, chatRows)
			}
			usage := queriesOf(r, "usage-insert")
			last := usage[len(usage)-1].Params
			if len(usage) != 2 || *last[6] != "343655" || *last[4] != fmt.Sprint(p.limit) || *last[8] != "keep-cache" || *last[9] != "success" || *last[7] == "0" {
				t.Errorf("usage rows %v", usage)
			}
		})
	}
}

// What a keep-cache call answers and leaves behind when it does not keep.
func TestKeepCacheThatKeepsNothing(t *testing.T) {
	p := keepProviders[0]
	off := `{"_configVersion":1,"max_tokens":8192,"thinking_effort":"medium"}`
	notAnswered := `[{"from_agent":"salem-engine","to_agent":"salem-magistrate","message":"x","sent_at":"2026-11-06T18:33:29.000Z","tool_calls":null,"tool_call_id":null}]`
	onlyAnswer := `[{"from_agent":"salem-magistrate","to_agent":"salem-engine","message":"x","sent_at":"2026-11-06T18:33:29.000Z","tool_calls":null,"tool_call_id":null}]`
	for _, c := range []struct {
		name, conf, spent, history, answer string
		status                             int
		reason                             string
		err                                any // a pointer to the error type wanted
		requests, usage                    int
		late, tooLate                      bool
	}{
		{name: "caching off", conf: off, spent: "0", history: keepRows, reason: "no_cache"},
		{name: "no turn yet", conf: p.conf(), spent: "0", history: `[]`, reason: "no_history"},
		{name: "only his own row", conf: p.conf(), spent: "0", history: onlyAnswer, reason: "no_history"},
		{name: "budget spent", conf: p.conf(), spent: "10.01", history: keepRows, err: new(*chat.OverBudgetError)},
		{name: "cache gone", conf: p.conf(), spent: "0", history: keepRows, answer: p.kept(0, 343655), reason: "gone", requests: 1, usage: 1},
		{name: "only the system prompt cached", conf: p.conf(), spent: "0", history: keepRows, answer: p.kept(5000, 338655), reason: "gone", requests: 1, usage: 1},
		{name: "a large part written again", conf: p.conf(), spent: "0", history: keepRows, answer: p.kept(330000, 13655), reason: "gone", requests: 1, usage: 1},
		{name: "not wanted any more", conf: p.conf(), spent: "0", history: keepRows, late: true, tooLate: true},
		{name: "no answer yet", conf: p.conf(), spent: "0", history: notAnswered, reason: "no_history"},
		{name: "provider error", conf: p.conf(), spent: "0", history: keepRows, answer: `{"error":{"message":"overloaded"}}`, status: 529, err: new(*providers.APIError), requests: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := &keepUpstream{answers: []string{c.answer}, status: c.status}
			s, r := newKeepService(t, p, c.conf, u, c.spent, c.history)
			kept, err := s.KeepCache(context.Background(), keepInput(), func() bool { return !c.late })
			if c.tooLate {
				if !errors.Is(err, providers.ErrTooLate) {
					t.Errorf("error %v, want ErrTooLate", err)
				}
			} else if c.err != nil {
				if err == nil || !errors.As(err, c.err) {
					t.Errorf("error %v, want %T", err, c.err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if kept.Kept || kept.Reason != c.reason {
				t.Errorf("answer %+v, want reason %q", kept, c.reason)
			}
			if len(u.bodies) != c.requests {
				t.Errorf("%d model calls, want %d", len(u.bodies), c.requests)
			}
			if c.requests > 0 {
				waitForCall(t, r)
			}
			if n := len(queriesOf(r, "usage-insert")); n != c.usage {
				t.Errorf("%d usage rows, want %d", n, c.usage)
			}
			// Never a chat row, also not the "[Error] ... is unavailable" of a turn.
			if n := len(queriesOf(r, "chat-send")); n != 0 {
				t.Errorf("%d chat rows", n)
			}
			// The slot is given back.
			s.limiter.mu.Lock()
			defer s.limiter.mu.Unlock()
			if n := s.limiter.inFlight["salem-magistrate"]; n != 0 {
				t.Errorf("%d slots still held", n)
			}
		})
	}
}

// Rows that came after the last answer, such as tool results that no turn has
// sent yet, are not in the cache and must not be written to it. And at the row
// cap a turn's window ends one row before its own answer, so that answer must
// not push the oldest row out.
func TestKeepCacheReplaysTheAnsweredTurn(t *testing.T) {
	p := keepProviders[0]
	cap := historyCapFor("salem-magistrate")
	var rows []json.RawMessage // newest first
	if err := json.Unmarshal([]byte(keepRows), &rows); err != nil {
		t.Fatal(err)
	}
	list := func(rows []json.RawMessage) string { b, _ := json.Marshal(rows); return string(b) }
	trailing := json.RawMessage(`{"from_agent":"salem-engine","to_agent":"salem-magistrate","message":"Not sent yet.","sent_at":"2026-11-06T18:33:30.000Z","tool_calls":null,"tool_call_id":"c3"}`)
	long := append([]json.RawMessage(nil), rows...)
	for i := len(long); i < cap+24; i += 2 {
		at := time.Date(2026, 11, 6, 18, 33, 0, 0, time.UTC).Add(-time.Duration(i) * time.Second)
		stamp := func(d time.Duration) string { return at.Add(d).Format("2006-01-02T15:04:05.000Z") }
		long = append(long,
			json.RawMessage(fmt.Sprintf(`{"from_agent":"salem-magistrate","to_agent":"salem-engine","message":"Answer %d.","sent_at":%q,"tool_calls":null,"tool_call_id":null}`, i, stamp(0))),
			json.RawMessage(fmt.Sprintf(`{"from_agent":"salem-engine","to_agent":"salem-magistrate","message":"Word %d.","sent_at":%q,"tool_calls":null,"tool_call_id":null}`, i, stamp(-time.Second))))
	}
	// What the query gives is the newest rows up to its limit.
	for _, c := range []struct {
		name       string
		turn, keep []json.RawMessage
	}{
		{"a result that was not sent", rows[1:], append([]json.RawMessage{trailing}, rows...)},
		{"at the row cap", long[1 : cap+1], long[:cap+20]},
		{"both", long[1 : cap+1], append([]json.RawMessage{trailing}, long[:cap+19]...)},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := &keepUpstream{answers: []string{p.turn, p.kept(343655, 0)}}
			s, r := newKeepService(t, p, p.conf(), u, "0", list(c.turn), list(c.keep))
			if _, err := s.HandleDirectChat(context.Background(), keepInput()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.KeepCache(context.Background(), keepInput(), always); err != nil {
				t.Fatal(err)
			}
			if len(u.bodies) != 2 || !reflect.DeepEqual(u.bodies[0]["messages"], u.bodies[1]["messages"]) {
				t.Errorf("%d requests, and the messages differ", len(u.bodies))
			}
			if q := queriesOf(r, "chat-history"); *q[0].Params[3] != fmt.Sprint(cap) || *q[1].Params[3] != fmt.Sprint(cap+1+chat.MaxToolCallResults) || *q[1].Params[4] != keepScene {
				t.Errorf("history queries %v", q)
			}
		})
	}
}
