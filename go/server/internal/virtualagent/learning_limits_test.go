package virtualagent

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

// The learning extraction after a reply is a provider call of its own, so
// it keeps the agent's cost limit and takes an in-flight slot (LLM-1308).
// Each case runs the "saved" learning golden (which saves a learning when
// the call goes out) with one limit reached: the call must not go out, and
// no learning is saved.
func TestLearningExtractionKeepsTheLimits(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(sc *scenario)
		// hold takes the agent's slots before the extraction.
		hold bool
		want func(error) bool
	}{
		{
			name: "over the daily cost limit",
			setup: func(sc *scenario) {
				budget := regexp.MustCompile(`"cost_budget_daily":\s*null`)
				if !budget.Match(sc.Rows["load-agent"]) {
					panic("the golden agent row has no cost_budget_daily")
				}
				sc.Rows["load-agent"] = budget.ReplaceAll(sc.Rows["load-agent"], []byte(`"cost_budget_daily":"0.50"`))
				sc.Rows["cost-sums"] = json.RawMessage(`[{"cost_today":"0.75","cost_monthly":"0.75"}]`)
			},
			want: func(err error) bool { var oc *OverCostLimitError; return errors.As(err, &oc) },
		},
		{
			name:  "every in-flight slot taken",
			setup: func(sc *scenario) { sc.Config["virtual_agent_max_in_flight"] = "1" },
			hold:  true,
			want:  func(err error) bool { var rl *RateLimitedError; return errors.As(err, &rl) },
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			var sc *scenario
			var args []json.RawMessage
			for _, g := range loadGoldens(t).Learning {
				if g.Name == "saved" {
					sc = &g.scenario
					json.Unmarshal(g.Args, &args)
				}
			}
			if sc == nil || len(args) < 6 {
				t.Fatal("no \"saved\" learning golden")
			}
			if sc.Config == nil {
				sc.Config = map[string]string{}
			}
			c.setup(sc)
			s, r := newService(t, sc)
			if c.hold {
				a, err := s.takeSlot(context.Background(), "va")
				if err != nil {
					t.Fatal(err)
				}
				defer a.release()
			}
			// The golden's own arguments: an interaction long enough to be
			// worth a learning.
			a := agentFrom(t, args[0])
			sys, _ := jsutil.Parse(args[1])
			resp, _ := jsutil.Parse(args[3])
			var user, typ, hint string
			json.Unmarshal(args[2], &user)
			json.Unmarshal(args[4], &typ)
			json.Unmarshal(args[5], &hint)
			err := s.ExtractLearnings(context.Background(), a, systemFrom(sys), user, resp, typ, hint, "")
			if !c.want(err) {
				t.Fatalf("got %v, want the limit's refusal", err)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if len(r.calls) != 0 || len(r.notes) != 0 {
				t.Fatalf("the refused extraction made %d provider calls and saved %d notes", len(r.calls), len(r.notes))
			}
		})
	}
}

// Each reply path frees its own in-flight slot before it starts the
// learning extraction, which takes a slot of its own (LLM-1308). With
// max_in_flight 1 and the extraction run in place (goDetached made
// synchronous, so it starts before the handler returns and its defers
// run), a path that still held the reply's slot would refuse its own
// learning every time. Each golden below saves a learning when the
// extraction reaches the provider.
func TestLearningRunsAfterTheReplyFreesItsSlot(t *testing.T) {
	saved := func(t *testing.T, r *recorder) {
		t.Helper()
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, n := range r.notes {
			if strings.HasPrefix(n.Slug, "learnings/") {
				return
			}
		}
		t.Fatalf("no learning saved at max_in_flight 1; notes %v", r.notes)
	}
	inPlace := func(t *testing.T) {
		t.Helper()
		prev := goDetached
		goDetached = func(fn func(context.Context)) { fn(context.Background()) }
		t.Cleanup(func() { goDetached = prev })
	}
	oneSlot := func(sc *scenario) {
		if sc.Config == nil {
			sc.Config = map[string]string{}
		}
		sc.Config["virtual_agent_max_in_flight"] = "1"
	}

	t.Run("mail", func(t *testing.T) {
		inPlace(t)
		for _, c := range loadMailGoldens(t).Mail {
			if c.Name != "learning on" {
				continue
			}
			oneSlot(&c.scenario)
			s, r := newService(t, &c.scenario)
			if err := s.HandleDirectMail(context.Background(), c.Agent, c.From, c.MailID); err != nil {
				t.Fatal(err)
			}
			saved(t, r)
			return
		}
		t.Fatal("no \"learning on\" mail golden")
	})
	t.Run("chat", func(t *testing.T) {
		inPlace(t)
		for _, c := range loadChatGoldens(t).Chat {
			if c.Name != "companion learning" {
				continue
			}
			oneSlot(&c.scenario)
			s, r := newChatService(t, &c)
			for _, in := range c.Inputs {
				if _, err := s.HandleDirectChat(context.Background(), directChatFrom(t, in)); err != nil {
					t.Fatal(err)
				}
			}
			saved(t, r)
			return
		}
		t.Fatal("no \"companion learning\" chat golden")
	})
	t.Run("discussion", func(t *testing.T) {
		inPlace(t)
		for _, c := range loadDiscussionGoldens(t).Scenarios {
			if c.Name != "learning on" {
				continue
			}
			oneSlot(&c.scenario)
			s, r := newDiscussionService(t, &c)
			runDiscussion(t, s, r, &c)
			saved(t, r)
			return
		}
		t.Fatal("no \"learning on\" discussion golden")
	})
}
