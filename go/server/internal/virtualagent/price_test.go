package virtualagent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/system"
)

// price_test.go — calls whose cost cannot be known (LLM-1438). Every path to
// a provider (Invoke, mail, chat, discussion) replays a golden scenario with
// the agent moved to another provider and model.

// moveAgents puts every agent the scenario loads on this provider and model.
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

// queriesOf waits until the background writes stop, then returns the queries
// of one kind.
func queriesOf(r *recorder, kind string) []queryRec {
	time.Sleep(30 * time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []queryRec
	for _, q := range r.queries {
		if q.Kind == kind {
			out = append(out, q)
		}
	}
	return out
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
			// The first row is the call's; a learning call may add its own.
			rows := queriesOf(r, "usage-insert")
			if len(rows) == 0 {
				t.Fatal("no usage row")
			}
			row := rows[0].Params
			if *row[3] != "120" || *row[4] != "30" || *row[7] != "0" || *row[9] != "success" {
				t.Errorf("usage row %s, want 120 and 30 tokens, cost 0, success", paramsText(rows[0]))
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			warnings := 0
			for _, l := range r.logs {
				if l.Action == "usage-cost-unknown" {
					warnings++
				}
			}
			if warnings != len(rows) {
				t.Errorf("%d warnings for %d usage rows", warnings, len(rows))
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
			r.mu.Lock()
			defer r.mu.Unlock()
			for _, l := range r.logs {
				if l.Action == "usage-cost-unknown" {
					t.Errorf("a warning for a call with no answer: %s", l.Details)
				}
			}
		})
	}
}
