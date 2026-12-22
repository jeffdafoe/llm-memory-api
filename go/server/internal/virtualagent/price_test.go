package virtualagent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/system"
)

// price_test.go — calls whose cost cannot be known (LLM-1438). Every path to
// a provider (Invoke, mail, chat, discussion) replays a golden scenario with
// the agent moved to another provider and model.

// moveAgents puts every agent the scenario loads on this provider and model,
// with learning off, so the reply is the only call and the only usage row.
// The goldens are shared between tests, so the row maps are copied.
func moveAgents(t *testing.T, sc *scenario, provider, model string) {
	t.Helper()
	move := func(raw json.RawMessage) json.RawMessage {
		// jsutil keeps the row's column order, which the harness scans by.
		v, err := jsutil.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range v.([]any) {
			row.(*jsutil.Object).Set("provider", provider)
			row.(*jsutil.Object).Set("model", model)
			row.(*jsutil.Object).Set("learning_enabled", false)
		}
		return json.RawMessage(jsutil.Marshal(v))
	}
	rows := map[string]json.RawMessage{}
	for k, v := range sc.Rows {
		rows[k] = v
	}
	if raw, ok := rows["load-agent"]; ok {
		rows["load-agent"] = move(raw)
	}
	rowsBy := map[string]map[string]json.RawMessage{}
	for k, v := range sc.RowsBy {
		rowsBy[k] = v
	}
	if byName, ok := rowsBy["load-agent"]; ok {
		moved := map[string]json.RawMessage{}
		for name, raw := range byName {
			moved[name] = move(raw)
		}
		rowsBy["load-agent"] = moved
	}
	sc.Rows, sc.RowsBy = rows, rowsBy
}

// pricePath is one path to a provider: run plays one interaction with an
// agent on the given provider and model and returns the error the caller
// gets, and sends is the kind of query that carries the answer to the other
// side ("" for Invoke, which returns it).
type pricePath struct {
	name  string
	sends string
	run   func(t *testing.T, provider, model string, answers []answer) (*recorder, error)
}

func pricePaths() []pricePath {
	return []pricePath{
		{"invoke", "", func(t *testing.T, provider, model string, answers []answer) (*recorder, error) {
			sc := bookkeepingScenario(`[]`)
			sc.Answers = answers
			moveAgents(t, sc, provider, model)
			s, r := newService(t, sc)
			res, err := s.Invoke(context.Background(), "va", InvokeOptions{UserMessage: "Hi"})
			if err == nil && res.Text != "An answer." {
				t.Errorf("Invoke returned %v", res.Text)
			}
			return r, err
		}},
		{"mail", "mail-send", func(t *testing.T, provider, model string, answers []answer) (*recorder, error) {
			c, _ := imageScenario(t, "", "")
			delete(c.Rows, "mail-attachments")
			c.Answers = answers
			moveAgents(t, &c.scenario, provider, model)
			s, r := newService(t, &c.scenario)
			return r, s.HandleDirectMail(context.Background(), c.Agent, c.From, c.MailID)
		}},
		{"chat", "chat-send", func(t *testing.T, provider, model string, answers []answer) (*recorder, error) {
			for _, c := range loadChatGoldens(t).Chat {
				if c.Name != "companion long message no rag" {
					continue
				}
				c.Answers = answers
				moveAgents(t, &c.scenario, provider, model)
				s, r := newChatService(t, &c)
				_, err := s.HandleDirectChat(context.Background(), directChatFrom(t, c.Inputs[0]))
				return r, err
			}
			t.Fatal("no chat scenario")
			return nil, nil
		}},
		{"discussion", "chat-send", func(t *testing.T, provider, model string, answers []answer) (*recorder, error) {
			for _, c := range loadDiscussionGoldens(t).Scenarios {
				if c.Name != "message addressed" {
					continue
				}
				c.Answers = answers
				moveAgents(t, &c.scenario, provider, model)
				s, r := newDiscussionService(t, &c)
				return r, s.HandleVirtualAgent(context.Background(), json.RawMessage(c.Payloads[0]), system.Meta{})
			}
			t.Fatal("no discussion scenario")
			return nil, nil
		}},
	}
}

// answered is one provider answer with no cost of its own.
func answered(t *testing.T) []answer {
	t.Helper()
	var a []answer
	if err := json.Unmarshal([]byte(`[{"result":{"text":"An answer.","tool_calls":[],"usage":{"input_tokens":120,"output_tokens":30},"finish_reason":"end_turn","truncated":false}}]`), &a); err != nil {
		t.Fatal(err)
	}
	return a
}

// queriesOf returns the queries of one kind. The sends and the usage row are
// written before the call returns, so only the call log ("call-insert", written
// in the background) is waited for.
func queriesOf(r *recorder, kind string) []queryRec {
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		var out []queryRec
		for _, q := range r.queries {
			if q.Kind == kind {
				out = append(out, q)
			}
		}
		r.mu.Unlock()
		if len(out) > 0 || kind != "call-insert" || time.Now().After(deadline) {
			return out
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// warnings is how many usage-cost-unknown lines were logged. Each names its
// usage row, by the id the scenario gives it.
func warnings(t *testing.T, r *recorder) int {
	t.Helper()
	var ids []struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(r.sc.Rows["usage-insert"], &ids); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, l := range r.logs {
		if l.Action == "usage-cost-unknown" {
			n++
			if !strings.Contains(l.Details, fmt.Sprintf(`"usageId":%d,`, ids[0].ID)) {
				t.Errorf("warning %s, want usage id %d", l.Details, ids[0].ID)
			}
		}
	}
	return n
}

func paramsText(q queryRec) string {
	var parts []string
	for _, p := range q.Params {
		if p != nil {
			parts = append(parts, *p)
		}
	}
	return strings.Join(parts, "|")
}

// A model with no price, on a provider that does not report the cost, is
// refused before the provider is reached, and the message names the model and
// says what the agent's owner can do.
func TestModelWithoutAPriceIsNotCalled(t *testing.T) {
	const want = "no price is known for the model anthropic/not-a-model, so it was not called; the owner of "
	for _, p := range pricePaths() {
		t.Run(p.name, func(t *testing.T) {
			r, err := p.run(t, "anthropic", "not-a-model", answered(t))
			said := ""
			if p.sends == "" {
				if err == nil {
					t.Fatal("no error")
				}
				said = err.Error()
			} else {
				for _, q := range queriesOf(r, p.sends) {
					said += paramsText(q) + "\n"
				}
			}
			if !strings.Contains(said, want) {
				t.Errorf("the other side was told %q, want %q in it", said, want)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if len(r.calls) != 0 || len(r.created) != 0 {
				t.Errorf("%d provider calls, %d created; want none", len(r.calls), len(r.created))
			}
		})
	}
}

// An answered OpenRouter call whose cost is not known has been paid for: it
// gets a success usage row with its tokens and cost 0, one warning in the log,
// and its reply goes out.
func TestAnswerWithoutACostIsRecordedAndDelivered(t *testing.T) {
	for _, p := range pricePaths() {
		t.Run(p.name, func(t *testing.T) {
			r, err := p.run(t, "openrouter", "deepseek/deepseek-v4-flash", answered(t))
			if err != nil {
				t.Fatal(err)
			}
			if p.sends != "" {
				sent := queriesOf(r, p.sends)
				if len(sent) != 1 || !strings.Contains(paramsText(sent[0]), "An answer.") {
					t.Errorf("sent %v, want the answer", sent)
				}
			}
			rows := queriesOf(r, "usage-insert")
			if len(rows) != 1 {
				t.Fatalf("%d usage rows, want 1", len(rows))
			}
			row := rows[0].Params
			if *row[3] != "120" || *row[4] != "30" || *row[7] != "0" || *row[9] != "success" {
				t.Errorf("usage row %s, want 120 and 30 tokens, cost 0, success", paramsText(rows[0]))
			}
			if n := warnings(t, r); n != 1 {
				t.Errorf("%d warnings, want 1", n)
			}
		})
	}
}

// realProviders is the real provider layer behind the harness's key decryption.
type realProviders struct {
	*providers.Providers
	r *recorder
}

func (p realProviders) DecryptAPIKey(k string) (string, error) { return p.r.DecryptAPIKey(k) }

// The game engine's call (wait=true: it reads the reply inline), through the
// real OpenRouter adapter and a local HTTP server. With no cost in the answer
// and no such model in the catalog the cost is 0 with a warning; a billed cost
// is recorded as it is. Either way the engine gets the reply, the reply's row
// is acked as it is written, and the call log points at the usage row.
func TestEngineChatThroughOpenRouter(t *testing.T) {
	for _, c := range []struct {
		name, usage, cost, source string
		warnings                  int
	}{
		{"no cost", `{"prompt_tokens":120,"completion_tokens":30}`, "0", "", 1},
		{"billed", `{"prompt_tokens":120,"completion_tokens":30,"cost":0.0125}`, "0.0125", "billed", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Write([]byte(`{"data":[]}`))
					return
				}
				w.Write([]byte(`{"choices":[{"message":{"content":"Good day.","tool_calls":[]},"finish_reason":"stop"}],"usage":` + c.usage + `}`))
			}))
			defer srv.Close()
			t.Setenv("OPENROUTER_API_BASE", srv.URL)

			var sc *chatScenario
			for _, g := range loadChatGoldens(t).Chat {
				if g.Name == "companion long message no rag" {
					sc = &g
				}
			}
			if sc == nil {
				t.Fatal("no chat scenario")
			}
			sc.Config = map[string]string{"virtual_agent_request_timeout": "30"}
			moveAgents(t, &sc.scenario, "openrouter", "deepseek/deepseek-v4-flash")
			s, r := newChatService(t, sc)
			s.Providers = realProviders{&providers.Providers{Config: s.Config, Log: r}, r}

			in := directChatFrom(t, sc.Inputs[0])
			in.FromAgent = "salem-engine"
			in.AckReplyOnInsert = true
			reply, err := s.HandleDirectChat(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(reply), "Good day.") {
				t.Errorf("inline reply %s", reply)
			}
			sent := queriesOf(r, "chat-send")
			// The last parameter is ackOnInsert.
			if len(sent) != 1 || *sent[0].Params[2] != "Good day." || *sent[0].Params[8] != "true" {
				t.Errorf("sent %v, want the reply, acked", sent)
			}
			rows := queriesOf(r, "usage-insert")
			if len(rows) != 1 || *rows[0].Params[7] != c.cost || *rows[0].Params[9] != "success" {
				t.Errorf("usage rows %v, want one success row with cost %s", rows, c.cost)
			}
			if n := warnings(t, r); n != c.warnings {
				t.Errorf("%d warnings, want %d", n, c.warnings)
			}
			calls := queriesOf(r, "call-insert")
			if len(calls) != 1 {
				t.Fatalf("%d call rows, want 1", len(calls))
			}
			// Cost, usage id (41 is the scenario's usage row) and cost source.
			p := calls[0].Params
			source := ""
			if p[24] != nil {
				source = *p[24]
			}
			if *p[15] != c.cost || p[17] == nil || *p[17] != "41" || source != c.source {
				t.Errorf("call row %s, want cost %s, usage id 41, source %q", paramsText(calls[0]), c.cost, c.source)
			}
		})
	}
}

// A failed OpenRouter call gets its error usage row, as other providers'
// calls do. It has no answer to price, so there is no warning.
func TestFailedOpenRouterCallIsRecorded(t *testing.T) {
	status := 400
	for _, p := range pricePaths() {
		t.Run(p.name, func(t *testing.T) {
			r, _ := p.run(t, "openrouter", "deepseek/deepseek-v4-flash", []answer{{Error: "bad request", Status: &status}})
			rows := queriesOf(r, "usage-insert")
			if len(rows) != 1 || *rows[0].Params[7] != "0" || *rows[0].Params[9] != "error" {
				t.Errorf("usage rows %v, want one error row with cost 0", rows)
			}
			if n := warnings(t, r); n != 0 {
				t.Errorf("%d warnings for a call with no answer", n)
			}
		})
	}
}
