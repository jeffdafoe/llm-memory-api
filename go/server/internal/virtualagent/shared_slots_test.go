package virtualagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
)

// manyAccounts adds n agents to agents, "acct-1" and up, each of an account
// of its own.
func manyAccounts(agents map[string]slotAgent, n int) map[string]slotAgent {
	for i := 1; i <= n; i++ {
		agents[fmt.Sprintf("acct-%d", i)] = slotAgent{id: 500 + i, creator: 700 + i}
	}
	return agents
}

// wantNoSlots checks that no count of running calls is left.
func wantNoSlots(t *testing.T, s *Service) {
	t.Helper()
	s.limiter.mu.Lock()
	defer s.limiter.mu.Unlock()
	if l := &s.limiter; len(l.inFlight) != 0 || len(l.ownerInFlight) != 0 || l.sharedInFlight != 0 {
		t.Errorf("counts left: agents %v, owners %v, shared %d", l.inFlight, l.ownerInFlight, l.sharedInFlight)
	}
}

// Accounts that each keep to their own limit are still limited together
// (LLM-1443), and a refused call leaves nothing behind.
func TestAccountsShareALimit(t *testing.T) {
	s := ownerService(t, manyAccounts(map[string]slotAgent{"village": {id: 55, creator: 1, exempt: true}}, 10), nil)
	var held []*admission
	for i := 1; i <= 10; i++ {
		name := fmt.Sprintf("acct-%d", i)
		got := admitAll(t, s, name, 4)
		held = append(held, got...)
		if n := s.limiter.inFlight[name]; n != len(got) {
			t.Errorf("%s: %d calls counted, %d admitted", name, n, len(got))
		}
		// A refused call is in none of the counts, the rate window included.
		if h := s.limiter.history[name]; len(h.calls) != len(got) {
			t.Errorf("%s: %d calls in the rate window, %d admitted", name, len(h.calls), len(got))
		}
	}
	if len(held) != 24 || s.limiter.sharedInFlight != 24 {
		t.Fatalf("ten accounts hold %d calls (%d counted), want 24", len(held), s.limiter.sharedInFlight)
	}
	if _, ok := s.limiter.ownerInFlight[710]; ok {
		t.Error("a refused account has a count")
	}
	// The refusal starts no cooldown: a call that ends makes room at once.
	held[0].release()
	if n := len(admitAll(t, s, "acct-10", 4)); n != 1 {
		t.Errorf("%d calls admitted after one ended, want 1", n)
	}
	// An exempt agent is neither refused nor counted.
	village := admitAll(t, s, "village", 9)
	if len(village) != 4 || s.limiter.sharedInFlight != 24 {
		t.Errorf("the exempt agent got %d calls, want its own limit of 4; %d counted for the accounts", len(village), s.limiter.sharedInFlight)
	}
	if n := s.limiter.ownerInFlight[1]; n != 0 {
		t.Errorf("%d of the exempt agent's calls count for its creator", n)
	}
}

// Every way a call ends gives all its counts back, once.
func TestSharedSlotGoesBackOnce(t *testing.T) {
	s := ownerService(t, manyAccounts(map[string]slotAgent{}, 8), nil)
	var held []*admission
	for i := 1; i <= 8; i++ {
		held = append(held, admitAll(t, s, fmt.Sprintf("acct-%d", i), 4)...)
	}
	for i, a := range held {
		if i%2 == 0 {
			a.release()
			a.refund()
		} else {
			a.refund()
			a.release()
		}
	}
	wantNoSlots(t, s)
}

// A call refused by one limit takes nothing from the others, whichever limit
// is full.
func TestRefusedCallTakesNoSharedSlot(t *testing.T) {
	agents := map[string]slotAgent{"a": {id: 1, creator: 40}, "b": {id: 2, creator: 40}, "c": {id: 3, creator: 41}}
	for _, c := range []struct {
		name                  string
		agent, owner, shared  string
		first, refused        string
		wantOwner, wantShared int
	}{
		{"the agent's limit", "1", "8", "24", "a", "a", 1, 1},
		{"the owner's limit", "4", "1", "24", "a", "b", 1, 1},
		{"the shared limit", "4", "8", "1", "a", "c", 0, 1},
	} {
		s := ownerService(t, agents, map[string]string{
			"virtual_agent_max_in_flight":        c.agent,
			"virtual_agent_owner_max_in_flight":  c.owner,
			"virtual_agent_shared_max_in_flight": c.shared,
		})
		held := admitAll(t, s, c.first, 1)
		if n := len(admitAll(t, s, c.refused, 3)); n != 0 {
			t.Errorf("%s: %d calls admitted, want none", c.name, n)
		}
		if got := s.limiter.ownerInFlight[agents[c.refused].creator]; got != c.wantOwner {
			t.Errorf("%s: owner count %d, want %d", c.name, got, c.wantOwner)
		}
		if got := s.limiter.sharedInFlight; got != c.wantShared {
			t.Errorf("%s: shared count %d, want %d", c.name, got, c.wantShared)
		}
		held[0].release()
		wantNoSlots(t, s)
	}
}

func TestSharedMaxInFlightSetting(t *testing.T) {
	s := ownerService(t, nil, nil)
	config := s.Config.(mapConfig)
	for setting, want := range map[string]float64{"12": 12, "0": 1, "-5": 1, "x": defaultSharedMaxInFlight, "": defaultSharedMaxInFlight} {
		config["virtual_agent_shared_max_in_flight"] = setting
		if got := s.sharedMaxInFlight(); got != want {
			t.Errorf("%q: %v, want %v", setting, got, want)
		}
	}
	// The migration may come after the server: a missing key is the default.
	delete(config, "virtual_agent_shared_max_in_flight")
	if got := s.sharedMaxInFlight(); got != defaultSharedMaxInFlight {
		t.Errorf("missing setting: %v", got)
	}
}

// anyActor resolves every name, to actor 100.
type anyActor struct{}

func (anyActor) RequireByName(_ context.Context, name string) (actors.Actor, error) {
	return actors.Actor{ID: 100, Name: name}, nil
}

// slotsService is a Service whose calls go through Invoke and the real
// provider layer, with its 32 slots, to transport. An agent's key is its
// load-agent row's ("k-<id>").
func slotsService(t *testing.T, agents map[string]slotAgent, transport roundTrip) *Service {
	t.Helper()
	load, overrides := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	byName := map[string]slotAgent{}
	for _, a := range agents {
		name := fmt.Sprintf("va-%d", a.id) // the name in slotAgentRow
		load[fmt.Sprint(a.id)], load[name] = slotAgentRow(a.id), slotAgentRow(a.id)
		byName[name] = a
		overrides[name] = json.RawMessage(`[{"configuration":"{}"}]`)
	}
	s, _ := newService(t, &scenario{
		Config: map[string]string{
			"virtual_agent_rate_limit": "1000", "virtual_agent_rate_window_seconds": "60",
			"virtual_agent_cooldown_seconds": "0", "virtual_agent_max_in_flight": "4",
			"virtual_agent_owner_max_in_flight": "8", "virtual_agent_shared_max_in_flight": "24",
			"virtual_agent_request_timeout": "120",
		},
		Rows:   map[string]json.RawMessage{"cost-sums": json.RawMessage(`[{"cost_today":"0","cost_monthly":"0"}]`)},
		RowsBy: map[string]map[string]json.RawMessage{"slot-owner": slotOwnerRows(byName), "load-agent": load, "rate-overrides": overrides},
	})
	s.Providers = slotProviders{&providers.Providers{Config: s.Config.(mapConfig), Client: &http.Client{Transport: transport}}}
	return s
}

// Through Invoke and the real 32 slots: ten accounts at their limits leave 8
// slots free, and the village's agents get them without a wait. When the
// accounts' calls end, however they end, nothing stays counted.
func TestAccountsLeaveSlotsForTheVillage(t *testing.T) {
	const accounts, callsEach = 10, 4
	agents := manyAccounts(map[string]slotAgent{}, accounts)
	village := []int{54, 55}
	for _, id := range village {
		agents[fmt.Sprintf("village-%d", id)] = slotAgent{id: id, creator: 1, exempt: true}
	}
	started := make(chan string, 64) // the key each request carried
	s := slotsService(t, agents, func(r *http.Request) (*http.Response, error) {
		started <- r.Header.Get("Authorization")
		<-r.Context().Done()
		return nil, r.Context().Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	defer running.Wait()
	defer cancel()
	refused := make(chan struct{}, 64)
	call := func(id int) {
		running.Go(func() {
			var rl *RateLimitedError
			if _, err := s.Invoke(ctx, "", InvokeOptions{AgentID: id, UserMessage: "Hi"}); errors.As(err, &rl) {
				refused <- struct{}{}
			}
		})
	}
	for i := 1; i <= accounts; i++ {
		for range callsEach {
			call(500 + i)
		}
	}
	// Each of the accounts' calls either reaches the provider or is refused.
	// None waits for a slot: a wait lasts 30 s, longer than this timeout.
	busy, timeout := 0, time.After(5*time.Second)
	for range accounts * callsEach {
		select {
		case <-started:
			busy++
		case <-refused:
		case <-timeout:
			t.Fatalf("%d of the accounts' calls run, and others wait for a slot; want 24 running and the rest refused", busy)
		}
	}
	if busy != 24 {
		t.Errorf("the accounts run %d calls, want 24", busy)
	}
	for _, id := range village {
		for range 4 {
			call(id)
		}
	}
	for n := range 8 {
		select {
		case key := <-started:
			if !slices.Contains([]string{"Bearer k-54", "Bearer k-55"}, key) {
				t.Errorf("a call with %q started, want the village's", key)
			}
		case <-refused:
			t.Error("a call of the village was refused")
		case <-time.After(5 * time.Second):
			t.Fatalf("%d of the village's calls started, want 8", n)
		}
	}
	cancel()
	running.Wait()
	wantNoSlots(t, s)
}

// pingService is a slotsService for the ping of va-100, an ordinary account's
// agent whose provider fails, and the count of the requests that went out.
func pingService(t *testing.T) (*Service, *int) {
	requests := new(int)
	agents := manyAccounts(map[string]slotAgent{"one": {id: 100, creator: 40}}, 6)
	s := slotsService(t, agents, func(*http.Request) (*http.Response, error) {
		*requests++
		return nil, errors.New("connection refused")
	})
	s.Actors = anyActor{}
	return s, requests
}

// The error ping counts like any other call: an ordinary account's agent is not
// pinged while the accounts hold all their slots, and its status stays. With
// room it is pinged, and the slot goes back.
func TestErrorPingTakesASlot(t *testing.T) {
	s, requests := pingService(t)
	r := s.DB.(fakeDB).r
	var held []*admission
	for i := 1; i <= 6; i++ {
		held = append(held, admitAll(t, s, fmt.Sprintf("va-%d", 500+i), 4)...)
	}
	s.pingAgent(context.Background(), "va-100")
	if *requests != 0 || slices.Contains(r.kinds(), "status") {
		t.Errorf("a refused ping made %d requests; queries %v", *requests, r.kinds())
	}
	if s.limiter.sharedInFlight != 24 || s.limiter.inFlight["va-100"] != 0 {
		t.Errorf("a refused ping is counted: %d, %v", s.limiter.sharedInFlight, s.limiter.inFlight)
	}
	for _, a := range held {
		a.release()
	}
	s.pingAgent(context.Background(), "va-100")
	if *requests != 1 {
		t.Errorf("%d requests with room for the ping, want 1", *requests)
	}
	wantNoSlots(t, s)
}

// A ping that gets no server slot gives its own slot back, and is no news
// about the agent. It has a service of its own: the call log of a ping before
// it is written in the background, and could land among its queries.
func TestErrorPingOnABusyServer(t *testing.T) {
	s, requests := pingService(t)
	r := s.DB.(fakeDB).r
	s.Providers = &busyProviders{Providers: s.Providers, n: 1}
	s.pingAgent(context.Background(), "va-100")
	got := r.kinds()
	if *requests != 0 || slices.Contains(got, "status") || slices.Contains(got, "call-insert") || slices.Contains(got, "usage-insert") {
		t.Errorf("a ping without a server slot: %d requests, queries %v", *requests, got)
	}
	wantNoSlots(t, s)
}

// A failed call holds no slot through the backoff, and when the accounts have
// taken them all by then, its retry is refused and leaves nothing behind.
func TestRefusedRetryLeavesNoCount(t *testing.T) {
	s := ownerService(t, manyAccounts(map[string]slotAgent{"one": {id: 100, creator: 40}}, 6), nil)
	ctx := context.Background()
	gate := func(ctx context.Context) (*admission, error) { return s.admit(ctx, "one", "") }
	first, err := gate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	attempt, held := gatedAttempts(s, "one", first, gate, func(context.Context) (int, error) {
		calls++
		return 0, errors.New("provider down")
	})
	if _, err := attempt(ctx); err == nil {
		t.Fatal("the first try did not fail")
	}
	wantNoSlots(t, s)
	var others []*admission
	for i := 1; i <= 6; i++ {
		others = append(others, admitAll(t, s, fmt.Sprintf("acct-%d", i), 4)...)
	}
	var rl *RateLimitedError
	if _, err := attempt(ctx); !errors.As(err, &rl) || calls != 1 {
		t.Errorf("the retry: %v after %d provider calls, want RateLimitedError after 1", err, calls)
	}
	held.release()
	for _, a := range others {
		a.release()
	}
	wantNoSlots(t, s)
}

// A call gives its counts back however it ends: the provider fails, the
// request times out, the caller goes away, or it never got a server slot.
func TestEndedCallFreesItsSlots(t *testing.T) {
	agents := map[string]slotAgent{"one": {id: 100, creator: 40}}
	requests := 0
	wait := func(r *http.Request) (*http.Response, error) {
		requests++
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	fail := func(*http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("connection refused")
	}
	soon := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 50*time.Millisecond)
	}
	for _, c := range []struct {
		name      string
		transport roundTrip
		ctx       func() (context.Context, context.CancelFunc)
		timeout   string
		busy      bool
	}{
		{name: "provider failure", transport: fail},
		{name: "request timeout", transport: wait, timeout: "1"},
		{name: "caller gone", transport: wait, ctx: soon},
		{name: "no server slot", transport: wait, busy: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			requests = 0
			s := slotsService(t, agents, c.transport)
			if c.timeout != "" {
				s.Config.(mapConfig)["virtual_agent_request_timeout"] = c.timeout
			}
			if c.busy {
				s.Providers = &busyProviders{Providers: s.Providers, n: 1}
			}
			ctx := context.Background()
			if c.ctx != nil {
				var cancel context.CancelFunc
				ctx, cancel = c.ctx()
				defer cancel()
			}
			if _, err := s.Invoke(ctx, "", InvokeOptions{AgentID: 100, UserMessage: "Hi"}); err == nil {
				t.Error("the call did not fail")
			}
			// Only the call without a server slot stops before the provider.
			if (requests == 0) != c.busy {
				t.Errorf("%d requests went out", requests)
			}
			wantNoSlots(t, s)
		})
	}
}
