package virtualagent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
)

// admitService is a Service whose limiter allows limit calls per minute,
// no cooldown, and maxInFlight calls at once.
func admitService(t *testing.T, limit, maxInFlight string) *Service {
	t.Helper()
	s, _ := newService(t, &scenario{Config: map[string]string{
		"virtual_agent_rate_limit":          limit,
		"virtual_agent_rate_window_seconds": "60",
		"virtual_agent_cooldown_seconds":    "0",
		"virtual_agent_max_in_flight":       maxInFlight,
	}})
	return s
}

// Calls that start together cannot get past the limit (LLM-1286): the
// check and the count are one step, so the 6th call sees the first 5.
func TestAdmitConcurrentCallsCannotExceedLimit(t *testing.T) {
	s := admitService(t, "5", "1000")
	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted, refused := 0, 0
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := s.admit(ctx, "va", "")
			mu.Lock()
			defer mu.Unlock()
			var rl *RateLimitedError
			switch {
			case err == nil:
				admitted++
				a.release()
			case errors.As(err, &rl):
				refused++
			default:
				t.Errorf("admit: %v", err)
			}
		}()
	}
	wg.Wait()
	if admitted != 5 || refused != 45 {
		t.Fatalf("admitted %d, refused %d; want 5 and 45", admitted, refused)
	}
}

// The in-flight cap refuses a call while maxInFlight are running and lets
// one through once a slot is given back.
func TestAdmitInFlightCap(t *testing.T) {
	s := admitService(t, "100", "2")
	ctx := context.Background()
	a1, err := s.admit(ctx, "va", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.admit(ctx, "va", ""); err != nil {
		t.Fatal(err)
	}
	var rl *RateLimitedError
	if _, err := s.admit(ctx, "va", ""); !errors.As(err, &rl) {
		t.Fatalf("third call: got %v, want RateLimitedError", err)
	}
	// Another agent has its own slots.
	if _, err := s.admit(ctx, "other", ""); err != nil {
		t.Fatalf("other agent: %v", err)
	}
	a1.release()
	a1.release() // a second release gives back nothing more
	if _, err := s.admit(ctx, "va", ""); err != nil {
		t.Fatalf("after release: %v", err)
	}
	if _, err := s.admit(ctx, "va", ""); !errors.As(err, &rl) {
		t.Fatalf("double release freed two slots: got %v", err)
	}
}

// A refunded call leaves the window, so a call refused for cost does not
// use up the rate limit.
func TestAdmitRefund(t *testing.T) {
	s := admitService(t, "1", "10")
	ctx := context.Background()
	a, err := s.admit(ctx, "va", "")
	if err != nil {
		t.Fatal(err)
	}
	a.refund()
	b, err := s.admit(ctx, "va", "")
	if err != nil {
		t.Fatalf("after refund: %v", err)
	}
	b.release()
	var rl *RateLimitedError
	if _, err := s.admit(ctx, "va", ""); !errors.As(err, &rl) {
		t.Fatalf("released (not refunded) call left the window: got %v", err)
	}
}

// The later calls of a counted scene pass the limit and the in-flight cap:
// they are the next steps of a tick already running.
func TestAdmitSceneContinuationPasses(t *testing.T) {
	s := admitService(t, "1", "1")
	ctx := context.Background()
	if _, err := s.admit(ctx, "va", "scene-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.admit(ctx, "va", "scene-1"); err != nil {
		t.Fatalf("continuation: %v", err)
	}
	var rl *RateLimitedError
	if _, err := s.admit(ctx, "va", "scene-2"); !errors.As(err, &rl) {
		t.Fatalf("new scene: got %v, want RateLimitedError", err)
	}
}

// A per-agent max_in_flight overrides the config value.
func TestMaxInFlightOverride(t *testing.T) {
	s := admitService(t, "100", "5")
	n := 1.0
	s.overrideCache = map[string]overrideEntry{"va": {at: s.nowMs(), overrides: &rateOverrides{maxInFlight: &n}}}
	ctx := context.Background()
	if _, err := s.admit(ctx, "va", ""); err != nil {
		t.Fatal(err)
	}
	var rl *RateLimitedError
	if _, err := s.admit(ctx, "va", ""); !errors.As(err, &rl) {
		t.Fatalf("got %v, want RateLimitedError at the override's cap", err)
	}
}

// A retry passes the gate again; a refused retry fails that attempt
// without calling the provider.
func TestGatedAttemptsGateEveryRetry(t *testing.T) {
	s := admitService(t, "100", "10")
	ctx := context.Background()
	first, err := s.admit(ctx, "va", "")
	if err != nil {
		t.Fatal(err)
	}
	gates, calls := 0, 0
	refuse := errors.New("refused")
	gate := func(ctx context.Context) (*admission, error) {
		gates++
		if gates == 2 {
			return nil, refuse
		}
		return s.admit(ctx, "va", "")
	}
	attempt := gatedAttempts(s, "va", first, gate, func(context.Context) (int, error) {
		calls++
		return 0, errors.New("provider down")
	})
	for i := 0; i < 3; i++ {
		attempt(ctx)
	}
	if gates != 2 || calls != 2 {
		t.Fatalf("gates %d, calls %d; want 2 gates (retries only) and 2 calls (the refused retry made none)", gates, calls)
	}
	if n := s.limiter.inFlight["va"]; n != 0 {
		t.Fatalf("in flight after the attempts: %d, want 0", n)
	}
}

// A call with AgentID loads the agent by id and takes the name it has
// now; a non-virtual agent is refused (LLM-1286).
func TestInvokeByID(t *testing.T) {
	answer := `[{"result":{"text":"ok","tool_calls":[],"usage":{"input_tokens":1,"output_tokens":1},"finish_reason":"end_turn","truncated":false}}]`
	s, r := newService(t, bookkeepingScenario(answer))
	if _, err := s.Invoke(context.Background(), "stale-name", InvokeOptions{UserMessage: "Hi", AgentID: 7}); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	first := r.queries[0]
	r.mu.Unlock()
	if first.Kind != "load-agent" || len(first.Params) != 1 || first.Params[0] == nil || *first.Params[0] != "7" {
		t.Fatalf("first query %v, want load-agent by id 7", first)
	}

	sc := bookkeepingScenario(`[]`)
	sc.Rows["load-agent"] = json.RawMessage(strings.Replace(string(sc.Rows["load-agent"]), `"virtual":true`, `"virtual":false`, 1))
	s, _ = newService(t, sc)
	if _, err := s.Invoke(context.Background(), "va", InvokeOptions{UserMessage: "Hi", AgentID: 7}); err == nil || !strings.Contains(err.Error(), "Virtual agent not found") {
		t.Fatalf("non-virtual agent: got %v", err)
	}
}

// A call with a shared budget is refused once today's spend of its
// contexts reaches the budget, and goes through under it or with no
// budget set.
func TestInvokeSharedBudget(t *testing.T) {
	answer := `[{"result":{"text":"ok","tool_calls":[],"usage":{"input_tokens":1,"output_tokens":1},"finish_reason":"end_turn","truncated":false}}]`
	for _, c := range []struct {
		limit string
		set   bool
		ok    bool
	}{{"2.50", true, false}, {"5", true, true}, {"", true, true}, {"", false, true}} {
		sc := bookkeepingScenario(answer)
		sc.Rows["shared-budget"] = json.RawMessage(`[{"spent":"2.5"}]`)
		if c.set {
			sc.Config = map[string]string{"dream_daily_budget": c.limit}
		}
		s, _ := newService(t, sc)
		_, err := s.Invoke(context.Background(), "va", InvokeOptions{
			UserMessage: "Hi", Context: "dream", SkipRateLimit: true, SkipCostLimit: true, DreamBudget: true,
		})
		var oc *OverCostLimitError
		if c.ok && err != nil {
			t.Errorf("limit %q (set %v): got %v, want the call", c.limit, c.set, err)
		}
		if !c.ok && (!errors.As(err, &oc) || !strings.Contains(err.Error(), "dream_daily_budget exceeded")) {
			t.Errorf("limit %q: got %v, want OverCostLimitError", c.limit, err)
		}
	}
}
