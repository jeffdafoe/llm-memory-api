package virtualagent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/chat"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
)

// busyProviders fails the first n provider calls with providers.ErrBusy, as
// a call that got none of the server's slots, then passes to next.
type busyProviders struct {
	Providers
	n     int
	tries int
}

func (b *busyProviders) CreateProvider(provider, model, apiKey string, conf any) (providers.Call, error) {
	call, err := b.Providers.CreateProvider(provider, model, apiKey, conf)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, system providers.SystemPrompt, user string, opts *providers.RawOpts) (*providers.Result, error) {
		b.tries++
		if b.tries <= b.n {
			return nil, providers.ErrBusy
		}
		return call(ctx, system, user, opts)
	}, nil
}

const okAnswer = `[{"result":{"text":"ok","tool_calls":[],"usage":{"input_tokens":1,"output_tokens":1},"finish_reason":"end_turn","truncated":false}}]`

// wantUncounted checks that no call of the agent is in the rate window and
// that no in-flight slot is held.
func wantUncounted(t *testing.T, s *Service, agent string) {
	t.Helper()
	s.limiter.mu.Lock()
	defer s.limiter.mu.Unlock()
	if h := s.limiter.history[agent]; h != nil && len(h.calls) != 0 {
		t.Errorf("%d calls in the rate window, want none: no call was made", len(h.calls))
	}
	if len(s.limiter.inFlight) != 0 || len(s.limiter.scenes[agent]) != 0 {
		t.Errorf("left behind: in flight %v, scenes %v", s.limiter.inFlight, s.limiter.scenes[agent])
	}
}

// A call that found the server busy was never made (LLM-1436): Invoke
// returns the error, counts and records nothing, and clears the activity
// mark it set.
func TestInvokeBusyIsNotCounted(t *testing.T) {
	s, r := newService(t, bookkeepingScenario(okAnswer))
	s.Providers = &busyProviders{Providers: r, n: 1}
	if _, err := s.Invoke(context.Background(), "va", InvokeOptions{UserMessage: "Hi"}); !errors.Is(err, providers.ErrBusy) {
		t.Fatalf("got %v, want ErrBusy", err)
	}
	wantUncounted(t, s, "va")
	got := r.kinds()
	if slices.Contains(got, "usage-insert") || slices.Contains(got, "call-insert") {
		t.Errorf("a call that was not made was recorded: %v", got)
	}
	if !slices.Contains(got, "active-off") {
		t.Errorf("the agent stays marked active: %v", got)
	}
}

// With retries on, a busy try is retried like any failure, and only the try
// that went out counts.
func TestInvokeBusyThenAnswered(t *testing.T) {
	s, r := newService(t, bookkeepingScenario(okAnswer))
	s.Providers = &busyProviders{Providers: r, n: 1}
	if _, err := s.Invoke(context.Background(), "va", InvokeOptions{UserMessage: "Hi", Retry: true}); err != nil {
		t.Fatal(err)
	}
	if n := len(s.limiter.history["va"].calls); n != 1 {
		t.Errorf("%d calls in the rate window, want 1", n)
	}
	if len(s.limiter.inFlight) != 0 {
		t.Errorf("slots left behind: %v", s.limiter.inFlight)
	}
}

// A busy last try does not hide the tries before it: they reached the
// provider, so the call stays counted and its failure is recorded.
func TestInvokeFailedThenBusyIsCounted(t *testing.T) {
	sc := bookkeepingScenario(`[{"error":"provider down","status":503}]`)
	s, r := newService(t, sc)
	b := &busyProviders{Providers: r}
	s.Providers = b
	// Once the first try has gone out, every later one finds the server busy.
	r.onCall = func() { b.n = 100 }
	if _, err := s.Invoke(context.Background(), "va", InvokeOptions{UserMessage: "Hi", Retry: true}); !errors.Is(err, providers.ErrBusy) {
		t.Fatalf("got %v, want the last try's ErrBusy", err)
	}
	if n := len(s.limiter.history["va"].calls); n != 1 {
		t.Errorf("%d calls in the rate window, want the one that went out", n)
	}
	if !slices.Contains(r.kinds(), "usage-insert") {
		t.Error("the failure was not recorded")
	}
	if len(s.limiter.inFlight) != 0 {
		t.Errorf("slots left behind: %v", s.limiter.inFlight)
	}
}

// The village engine's turn gets a 429 at once, with no retry: it says that
// the model did not run, and the engine ticks again.
func TestDirectChatBusy(t *testing.T) {
	for _, c := range loadChatGoldens(t).Chat {
		if c.Name != "wait sim tick provider error" {
			continue
		}
		s, r := newChatService(t, &c)
		busy := &busyProviders{Providers: s.Providers, n: 100}
		s.Providers = busy
		in := directChatFrom(t, c.Inputs[0])
		_, err := s.HandleDirectChat(context.Background(), in)
		var limited *chat.RateLimitedError
		if !errors.As(err, &limited) || !strings.Contains(limited.Message, "Server busy") {
			t.Fatalf("got %v, want a chat.RateLimitedError that says the server is busy", err)
		}
		if busy.tries != 1 {
			t.Errorf("%d tries, want 1", busy.tries)
		}
		wantUncounted(t, s, in.VirtualAgent)
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.calls) != 0 {
			t.Errorf("%d provider calls", len(r.calls))
		}
		return
	}
	t.Fatal("no \"wait sim tick provider error\" chat golden")
}

// A mail that finds the server busy is not lost: it is tried again on the
// backoff and answered.
func TestDirectMailBusyIsRetried(t *testing.T) {
	for _, c := range loadMailGoldens(t).Mail {
		if c.Name != "learning on" {
			continue
		}
		s, r := newService(t, &c.scenario)
		busy := &busyProviders{Providers: r, n: 1}
		s.Providers = busy
		if err := s.HandleDirectMail(context.Background(), c.Agent, c.From, c.MailID); err != nil {
			t.Fatal(err)
		}
		if busy.tries < 2 {
			t.Fatalf("%d tries, want a retry", busy.tries)
		}
		s.limiter.mu.Lock()
		defer s.limiter.mu.Unlock()
		if n := len(s.limiter.history[c.Agent].calls); n != 1 {
			t.Errorf("%d calls in the rate window, want only the one that went out", n)
		}
		return
	}
	t.Fatal("no \"learning on\" mail golden")
}

// In a discussion a busy server gives an error line, as a rate limit does.
// The agent stays: a provider failure would make it leave, with an error
// status.
func TestDiscussionBusyKeepsTheAgent(t *testing.T) {
	for _, c := range loadDiscussionGoldens(t).Scenarios {
		if c.Name != "provider failure single agent" {
			continue
		}
		s, r := newDiscussionService(t, &c)
		s.Providers = &busyProviders{Providers: s.Providers, n: 100}
		runDiscussion(t, s, r, &c)
		wantUncounted(t, s, "va")
		r.mu.Lock()
		defer r.mu.Unlock()
		told := false
		for _, q := range r.queries {
			switch q.Kind {
			case "chat-send":
				told = told || strings.HasPrefix(*q.Params[3], "[Error: Server busy")
			case "discussion-leave", "status", "usage-insert", "call-insert":
				t.Errorf("a %s for a call that was not made", q.Kind)
			}
		}
		if !told {
			t.Error("no error line in the discussion")
		}
		for _, l := range r.errors {
			t.Errorf("error log: %s %s", l.Action, l.Details)
		}
		return
	}
	t.Fatal("no \"provider failure single agent\" discussion golden")
}
