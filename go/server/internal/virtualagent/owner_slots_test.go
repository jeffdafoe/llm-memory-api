package virtualagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
)

// slotAgent is one agent of an owner test: its actor id, its creator (0 is
// none) and whether that creator is system or a superadmin.
type slotAgent struct {
	id, creator int
	exempt      bool
}

// ownerService is a Service over these agents, with room in the rate window.
// config adds to or replaces the settings.
func ownerService(t *testing.T, agents map[string]slotAgent, config map[string]string) *Service {
	t.Helper()
	sc := &scenario{
		Config: map[string]string{
			"virtual_agent_rate_limit":          "1000",
			"virtual_agent_rate_window_seconds": "60",
			"virtual_agent_cooldown_seconds":    "0",
			"virtual_agent_max_in_flight":       "4",
			"virtual_agent_owner_max_in_flight": "8",
		},
		RowsBy: map[string]map[string]json.RawMessage{"slot-owner": slotOwnerRows(agents)},
	}
	for k, v := range config {
		sc.Config[k] = v
	}
	s, _ := newService(t, sc)
	return s
}

// slotOwnerRows are the answers to slotOwner's query, by agent name.
func slotOwnerRows(agents map[string]slotAgent) map[string]json.RawMessage {
	rows := map[string]json.RawMessage{}
	for name, a := range agents {
		creator := "null"
		if a.creator != 0 {
			creator = fmt.Sprint(a.creator)
		}
		rows[name] = json.RawMessage(fmt.Sprintf(`[{"id":%d,"created_by":%s,"exempt":%t}]`, a.id, creator, a.exempt))
	}
	return rows
}

// setMaxInFlight gives an agent its own max_in_flight, in its configuration.
// Call it before the agent's first call: the service caches what it read.
func setMaxInFlight(s *Service, agent string, n int) {
	rows := s.DB.(fakeDB).r.sc.RowsBy
	if rows["rate-overrides"] == nil {
		rows["rate-overrides"] = map[string]json.RawMessage{}
	}
	rows["rate-overrides"][agent] = json.RawMessage(fmt.Sprintf(`[{"configuration":"{\"max_in_flight\":%d}"}]`, n))
}

// admitAll starts up to n calls of an agent and returns those let through.
func admitAll(t *testing.T, s *Service, agent string, n int) []*admission {
	t.Helper()
	var out []*admission
	for range n {
		a, err := s.admit(context.Background(), agent, "")
		var rl *RateLimitedError
		switch {
		case err == nil:
			out = append(out, a)
		case !errors.As(err, &rl):
			t.Fatalf("admit %s: %v", agent, err)
		}
	}
	return out
}

// The agents of one account share a limit, however many it has (LLM-1436).
// Ten agents with the default of 4 calls each are 40, more than the 32 slots
// of the whole server.
func TestOneOwnersAgentsShareALimit(t *testing.T) {
	agents := map[string]slotAgent{"neighbor": {id: 200, creator: 41}}
	for i := range 10 {
		agents[fmt.Sprintf("greedy-%d", i)] = slotAgent{id: 100 + i, creator: 40}
	}
	s := ownerService(t, agents, nil)
	var held []*admission
	for i := range 10 {
		held = append(held, admitAll(t, s, fmt.Sprintf("greedy-%d", i), 4)...)
	}
	if len(held) != 8 {
		t.Fatalf("one owner's agents hold %d calls at once, want 8", len(held))
	}
	if n := len(admitAll(t, s, "neighbor", 4)); n != 4 {
		t.Fatalf("another owner's agent got %d calls, want its 4", n)
	}
	// A call that ends makes room for one more of the same owner.
	held[0].release()
	if n := len(admitAll(t, s, "greedy-9", 4)); n != 1 {
		t.Fatalf("%d calls admitted after one ended, want 1", n)
	}
}

// slotProviders is the real provider layer over a fake transport, with keys
// that need no decryption.
type slotProviders struct{ *providers.Providers }

func (slotProviders) DecryptAPIKey(k string) (string, error) { return k, nil }

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// slotAgentRow is an agent's load-agent row, with its own max_in_flight of 32.
func slotAgentRow(id int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`[{"actor_id":%d,"agent":"va-%d","virtual":true,"provider":"perplexity","model":"sonar","api_key":"k-%d","configuration":"{\"_configVersion\":1,\"max_in_flight\":32}","startup_instructions":"S","personality":null,"expertise":[],"cost_budget_daily":null,"cost_budget_monthly":null,"cache_prompts":false,"learning_enabled":true,"max_tokens":null,"temperature":null,"dream_mode":null}]`, id, id, id))
}

// Through Invoke and the real 32 slots: while every agent of one account
// waits on a provider that does not answer, another account's call goes out.
func TestAnotherOwnersCallStartsWhileOneOwnerIsBusy(t *testing.T) {
	const greedy, callsEach = 10, 10
	agents := map[string]slotAgent{"va-200": {id: 200, creator: 41}}
	load := map[string]json.RawMessage{"200": slotAgentRow(200)}
	overrides := map[string]json.RawMessage{}
	for id := 100; id < 100+greedy; id++ {
		agents[fmt.Sprintf("va-%d", id)] = slotAgent{id: id, creator: 40}
		load[fmt.Sprint(id)] = slotAgentRow(id)
	}
	for name := range agents {
		overrides[name] = json.RawMessage(`[{"configuration":"{\"max_in_flight\":32}"}]`)
	}
	s, _ := newService(t, &scenario{
		Config: map[string]string{
			"virtual_agent_rate_limit": "1000", "virtual_agent_rate_window_seconds": "60",
			"virtual_agent_cooldown_seconds": "0", "virtual_agent_max_in_flight": "4",
			"virtual_agent_owner_max_in_flight": "8", "virtual_agent_request_timeout": "120",
		},
		Rows:   map[string]json.RawMessage{"cost-sums": json.RawMessage(`[{"cost_today":"0","cost_monthly":"0"}]`)},
		RowsBy: map[string]map[string]json.RawMessage{"slot-owner": slotOwnerRows(agents), "load-agent": load, "rate-overrides": overrides},
	})
	started := make(chan string, greedy*callsEach+1) // the key each request carried
	s.Providers = slotProviders{&providers.Providers{Config: s.Config.(mapConfig), Client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		started <- r.Header.Get("Authorization")
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}}}

	ctx, cancel := context.WithCancel(context.Background())
	refused := make(chan struct{}, greedy*callsEach)
	var running sync.WaitGroup
	defer running.Wait()
	defer cancel()
	for id := 100; id < 100+greedy; id++ {
		for range callsEach {
			running.Go(func() {
				var rl *RateLimitedError
				if _, err := s.Invoke(ctx, "", InvokeOptions{AgentID: id, UserMessage: "Hi"}); errors.As(err, &rl) {
					refused <- struct{}{}
				}
			})
		}
	}
	// Each call of the greedy owner either reaches the provider or is refused.
	busy, timeout := 0, time.After(5*time.Second)
	for n := 0; n < greedy*callsEach; n++ {
		select {
		case <-started:
			busy++
		case <-refused:
		case <-timeout:
			t.Fatalf("%d of the owner's calls run, and others wait for a slot; want 8 running and the rest refused", busy)
		}
	}
	if busy != 8 {
		t.Errorf("one owner's agents run %d calls, want 8", busy)
	}
	running.Go(func() { s.Invoke(ctx, "", InvokeOptions{AgentID: 200, UserMessage: "Hi"}) })
	select {
	case key := <-started:
		if key != "Bearer k-200" {
			t.Errorf("a call with %q started, want the other owner's", key)
		}
	case <-time.After(5 * time.Second):
		t.Error("another owner's call did not start")
	}
}

// Agents created by system or a superadmin have no owner limit: together they
// hold as many calls as their own limits allow, as the village's do today.
func TestExemptAgentsHaveNoOwnerLimit(t *testing.T) {
	s := ownerService(t, map[string]slotAgent{
		"salem-a": {id: 51, creator: 11, exempt: true},
		"salem-b": {id: 52, creator: 11, exempt: true},
	}, nil)
	setMaxInFlight(s, "salem-a", 20)
	if n := len(admitAll(t, s, "salem-a", 30)); n != 20 {
		t.Errorf("an exempt agent with max_in_flight 20 got %d calls, want 20", n)
	}
	if n := len(admitAll(t, s, "salem-b", 30)); n != 4 {
		t.Errorf("an exempt agent got %d calls, want the default 4", n)
	}
	if len(s.limiter.ownerInFlight) != 0 {
		t.Errorf("exempt calls are counted for an owner: %v", s.limiter.ownerInFlight)
	}
}

// Who an agent's calls count toward. The village has agents with no creator
// and agents that are their own; each of those is a group of one.
func TestSlotOwner(t *testing.T) {
	s := ownerService(t, map[string]slotAgent{
		"no-creator-1": {id: 55}, "no-creator-2": {id: 54},
		"self": {id: 36, creator: 36}, "made-by-self": {id: 90, creator: 36},
		"trusted": {id: 51, creator: 11, exempt: true},
	}, nil)
	for name, want := range map[string]int{"no-creator-1": 55, "no-creator-2": 54, "self": 36, "made-by-self": 36, "trusted": noOwner} {
		if got, err := s.slotOwner(context.Background(), name); err != nil || got != want {
			t.Errorf("%s: owner %d, %v; want %d", name, got, err, want)
		}
	}
	// Agents with no creator do not share a limit.
	setMaxInFlight(s, "no-creator-1", 8)
	setMaxInFlight(s, "no-creator-2", 8)
	if a, b := len(admitAll(t, s, "no-creator-1", 9)), len(admitAll(t, s, "no-creator-2", 9)); a != 8 || b != 8 {
		t.Errorf("two agents with no creator got %d and %d calls, want 8 each", a, b)
	}
	// An account and its agents do.
	if n := len(admitAll(t, s, "self", 4)) + len(admitAll(t, s, "made-by-self", 4)); n != 8 {
		t.Errorf("an account and its agent got %d calls, want 8", n)
	}
	if n := len(admitAll(t, s, "self", 1)); n != 0 {
		t.Error("the account got a ninth call")
	}
}

// The agent's own max_in_flight cannot go past the owner limit, and a call
// refused for either limit leaves no count behind.
func TestOwnerLimitBoundsMaxInFlight(t *testing.T) {
	for _, c := range []struct {
		name, setting string
		want          int
	}{
		{"set", "8", 8}, {"lower", "3", 3}, {"zero", "0", 1}, {"garbage", "x", defaultOwnerMaxInFlight},
	} {
		s := ownerService(t, map[string]slotAgent{"va": {id: 7, creator: 40}}, map[string]string{"virtual_agent_owner_max_in_flight": c.setting})
		setMaxInFlight(s, "va", 1000000)
		held := admitAll(t, s, "va", 40)
		if len(held) != c.want {
			t.Errorf("%s: %d calls at once, want %d", c.name, len(held), c.want)
		}
		if h := s.limiter.history["va"]; len(h.calls) != len(held) {
			t.Errorf("%s: %d calls in the rate window, want %d", c.name, len(h.calls), len(held))
		}
		for i, a := range held {
			// Both ways to end, and each twice: the slot goes back once.
			if i%2 == 0 {
				a.release()
				a.release()
			} else {
				a.refund()
				a.refund()
			}
		}
		if len(s.limiter.inFlight) != 0 || len(s.limiter.ownerInFlight) != 0 {
			t.Errorf("%s: counts left: %v %v", c.name, s.limiter.inFlight, s.limiter.ownerInFlight)
		}
	}

	// The migration may come after the server: a missing key is the default.
	s := ownerService(t, nil, nil)
	delete(s.Config.(mapConfig), "virtual_agent_owner_max_in_flight")
	if got := s.ownerMaxInFlight(); got != defaultOwnerMaxInFlight {
		t.Errorf("missing setting: %v", got)
	}
}

// A call that takes only a slot (enrichment, learning) counts for the owner.
func TestTakeSlotCountsForTheOwner(t *testing.T) {
	s := ownerService(t, map[string]slotAgent{"a": {id: 7, creator: 40}, "b": {id: 8, creator: 40}},
		map[string]string{"virtual_agent_owner_max_in_flight": "1"})
	a, err := s.takeSlot(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	var rl *RateLimitedError
	if _, err := s.takeSlot(context.Background(), "b"); !errors.As(err, &rl) {
		t.Fatalf("got %v, want RateLimitedError", err)
	}
	a.release()
	if _, err := s.takeSlot(context.Background(), "b"); err != nil {
		t.Fatal(err)
	}
}
