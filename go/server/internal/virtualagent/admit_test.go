package virtualagent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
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

// The later calls of a counted scene pass the limit and the cooldown (the
// next steps of a tick already running), but not the in-flight cap.
func TestAdmitSceneContinuation(t *testing.T) {
	s := admitService(t, "1", "2")
	ctx := context.Background()
	first, err := s.admit(ctx, "va", "scene-1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.admit(ctx, "va", "scene-1")
	if err != nil {
		t.Fatalf("continuation past the limit: %v", err)
	}
	var rl *RateLimitedError
	if _, err := s.admit(ctx, "va", "scene-2"); !errors.As(err, &rl) {
		t.Fatalf("new scene: got %v, want RateLimitedError", err)
	}
	// Both slots are taken: a third step of the scene waits for one.
	if _, err := s.admit(ctx, "va", "scene-1"); !errors.As(err, &rl) {
		t.Fatalf("continuation past the in-flight cap: got %v, want RateLimitedError", err)
	}
	first.release()
	second.release()
	if _, err := s.admit(ctx, "va", "scene-1"); err != nil {
		t.Fatalf("continuation after release: %v", err)
	}
}

// takeSlot holds an in-flight slot without a rate-window entry.
func TestTakeSlot(t *testing.T) {
	s := admitService(t, "1", "1")
	ctx := context.Background()
	a, err := s.takeSlot(ctx, "va")
	if err != nil {
		t.Fatal(err)
	}
	var rl *RateLimitedError
	if _, err := s.takeSlot(ctx, "va"); !errors.As(err, &rl) {
		t.Fatalf("second slot: got %v, want RateLimitedError", err)
	}
	a.refund()
	// Nothing was counted, so the one call the limit allows is still free.
	if _, err := s.admit(ctx, "va", ""); err != nil {
		t.Fatalf("rate-limited call after a slot-only one: %v", err)
	}
}

// A per-agent max_in_flight overrides the config value.
func TestMaxInFlightOverride(t *testing.T) {
	s := admitService(t, "100", "5")
	n := 1.0
	cache := s.overrides()
	cache.SetIfCurrent(cache.Generation(), "va", &rateOverrides{maxInFlight: &n}, s.now().Add(time.Minute))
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
// without calling the provider. A failed attempt frees its slot; the one
// that succeeds keeps it until the caller releases it.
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
	attempt, held := gatedAttempts(s, "va", first, gate, func(context.Context) (int, error) {
		calls++
		if calls < 3 {
			return 0, errors.New("provider down")
		}
		return 1, nil
	})
	for i := 0; i < 4; i++ {
		attempt(ctx)
	}
	if gates != 3 || calls != 3 {
		t.Fatalf("gates %d, calls %d; want 3 gates (retries only) and 3 calls (the refused retry made none)", gates, calls)
	}
	if n := s.limiter.inFlight["va"]; n != 1 {
		t.Fatalf("in flight after a success: %d, want the successful attempt's 1", n)
	}
	held.release()
	held.release()
	if n := s.limiter.inFlight["va"]; n != 0 {
		t.Fatalf("in flight after release: %d, want 0", n)
	}
}

// The slot of the call that answered stays taken until its usage is
// written: with max_in_flight 1, no other call gets a slot while the
// usage write is under way, and one does once Invoke has returned.
func TestInvokeHoldsSlotUntilUsageWritten(t *testing.T) {
	answer := `[{"result":{"text":"ok","tool_calls":[],"usage":{"input_tokens":1,"output_tokens":1},"finish_reason":"end_turn","truncated":false}}]`
	for _, retry := range []bool{false, true} {
		sc := bookkeepingScenario(answer)
		sc.Config = map[string]string{"virtual_agent_max_in_flight": "1"}
		s, r := newService(t, sc)
		release := make(chan struct{})
		r.hold = map[string]chan struct{}{"usage-insert": release}
		r.started = make(chan string, 1)
		done := make(chan error, 1)
		go func() {
			_, err := s.Invoke(context.Background(), "va", InvokeOptions{UserMessage: "Hi", Retry: retry})
			done <- err
		}()
		select {
		case <-r.started:
		case err := <-done:
			t.Fatalf("retry %v: Invoke returned (%v) before its usage write", retry, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("retry %v: the usage write never started", retry)
		}
		var rl *RateLimitedError
		if _, err := s.admit(context.Background(), "va", ""); !errors.As(err, &rl) {
			t.Fatalf("retry %v: a call got a slot during the usage write (err %v)", retry, err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("retry %v: Invoke: %v", retry, err)
		}
		a, err := s.admit(context.Background(), "va", "")
		if err != nil {
			t.Fatalf("retry %v: slot not given back after Invoke returned: %v", retry, err)
		}
		a.release()
	}
}

// A failure before the provider is reached takes the call back out of
// the rate window; a provider error keeps it counted.
func TestInvokeSetupFailureRefunds(t *testing.T) {
	sc := bookkeepingScenario(`[]`)
	sc.Config = map[string]string{"virtual_agent_rate_limit": "1"}
	sc.Fail = map[string]string{"active-on": "db down"}
	s, _ := newService(t, sc)
	if _, err := s.Invoke(context.Background(), "va", InvokeOptions{UserMessage: "Hi"}); err == nil || err.Error() != "db down" {
		t.Fatalf("setup failure: got %v", err)
	}
	if a, err := s.admit(context.Background(), "va", ""); err != nil {
		t.Fatalf("setup failure used the rate entry: %v", err)
	} else {
		a.refund()
	}

	sc = bookkeepingScenario(`[{"error":"provider down","status":503}]`)
	sc.Config = map[string]string{"virtual_agent_rate_limit": "1"}
	s, _ = newService(t, sc)
	if _, err := s.Invoke(context.Background(), "va", InvokeOptions{UserMessage: "Hi"}); err == nil {
		t.Fatal("provider error: want an error")
	}
	var rl *RateLimitedError
	if _, err := s.admit(context.Background(), "va", ""); !errors.As(err, &rl) {
		t.Fatalf("provider error: the failed call should stay counted, got %v", err)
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
