package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/chat"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/system"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

// errorLineFixture is discussion 50 of bob with both virtual agents joined.
// Neither has an API key, so each can only post an error line.
func errorLineFixture(t *testing.T) *accountFixture {
	t.Helper()
	fx := newAgentFixture(t)
	for key, value := range map[string]string{
		"virtual_agent_rate_limit": "100", "virtual_agent_rate_window_seconds": "60", "virtual_agent_cooldown_seconds": "60",
		"virtual_agent_default_daily_budget": "10", "virtual_agent_default_monthly_budget": "10", "virtual_agent_learning_enabled": "false",
		"global_bootstrap": "",
	} {
		fx.s.Config.Set(key, value)
	}
	fx.s.Agents.Memory = noRecall{}
	fx.exec(`INSERT INTO discussions (id, topic, status, created_by_actor_id) VALUES (50, 't', 'active', 3)`)
	for _, actorID := range []int{3, 5, 6} {
		fx.setParticipant(50, actorID, "joined")
	}
	return fx
}

// wantPosts waits for the error lines and replies of helper (5) and everyones
// (6) in discussion 50, then checks that no more of them come.
func (fx *accountFixture) wantPosts(when, want string) {
	fx.t.Helper()
	posts := func() string {
		n := func(actorID int, isError bool) int {
			return fx.count("SELECT count(*) FROM chat_message_texts WHERE discussion_id = 50 AND from_actor_id = $1 AND is_error = $2", actorID, isError)
		}
		return fmt.Sprintf("helper %d errors %d replies, everyones %d errors %d replies", n(5, true), n(5, false), n(6, true), n(6, false))
	}
	deadline := time.Now().Add(5 * time.Second)
	for posts() != want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if got := posts(); got != want {
		fx.t.Fatalf("%s: %s, want %s", when, got, want)
	}
}

// wantTriggers checks how many virtual-agent triggers the posts have sent.
func (fx *accountFixture) wantTriggers(want int) {
	fx.t.Helper()
	if n := fx.count(`SELECT count(*) FROM chat_message_texts WHERE message LIKE '{"type":"virtual-agent"%'`); n != want {
		fx.t.Errorf("%d triggers, want %d", n, want)
	}
}

// trigger runs the virtual agents' handler for discussion 50, as the server
// does for its own message.
func (fx *accountFixture) trigger(ctx context.Context, fields string) {
	fx.t.Helper()
	if err := fx.s.Agents.HandleVirtualAgent(ctx, json.RawMessage(`{"type":"virtual-agent","discussionId":50,"triggerType":`+fields+`}`), system.Meta{}); err != nil {
		fx.t.Error(err)
	}
}

func (fx *accountFixture) say(message string) {
	fx.t.Helper()
	fx.want("bob-token", "/chat/send", `{"discussion_id":50,"message":"`+message+`"}`, 200)
}

// cannedProvider answers every provider call with the same text, or fails
// every one.
// The tests use it with an OpenRouter model: a made-up model of any other
// provider has no price and is refused before the call (LLM-1438).
type cannedProvider struct{ fail bool }

func (cannedProvider) DecryptAPIKey(string) (string, error) { return "key", nil }

func (c cannedProvider) CreateProvider(provider, model, apiKey string, configuration any) (providers.Call, error) {
	return func(context.Context, providers.SystemPrompt, string, *providers.RawOpts) (*providers.Result, error) {
		if c.fail {
			return nil, errors.New("provider down")
		}
		cost := 0.0
		return &providers.Result{Text: "an answer", Usage: providers.Usage{Cost: &cost}}, nil
	}, nil
}

// noRecall finds no notes. The real search asks OpenAI for an embedding.
type noRecall struct{}

func (noRecall) Search(context.Context, memory.SearchInput) (memory.SearchResults, error) {
	return memory.SearchResults{}, nil
}

// chatEvents keeps the live events of chat messages.
type chatEvents struct {
	mu     sync.Mutex
	events []string
}

func (c *chatEvents) Broadcast(event string, data any) {
	text, _ := json.Marshal(data)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, event+" "+string(text))
}

// An agent that cannot answer says so once for each human message, and does
// not keep another agent from answering. It answers again when it can.
func TestErrorLineOncePerMessageDB(t *testing.T) {
	fx := errorLineFixture(t)
	fx.s.Agents.Providers = cannedProvider{}
	live := &chatEvents{}
	fx.s.Chat.Events = live

	fx.say("first")
	fx.wantPosts("both fail", "helper 1 errors 0 replies, everyones 1 errors 0 replies")
	fx.wantTriggers(1)

	// The people in the discussion still see the line: live, and as a
	// message to read.
	live.mu.Lock()
	if len(live.events) != 3 {
		t.Errorf("live events %v, want bob's message and two error lines", live.events)
	}
	live.mu.Unlock()
	fx.want("bob-token", "/chat/receive", `{"agent":"bob","discussion_id":50}`, 200, "[Error: No API key configured]")

	fx.exec(`UPDATE agent_configuration SET api_key = 'k', provider = 'openrouter', model = 'm' WHERE actor_id = 6`)
	fx.say("second")
	fx.wantPosts("one fails", "helper 2 errors 0 replies, everyones 1 errors 1 replies")

	fx.exec(`UPDATE agent_configuration SET api_key = 'k', provider = 'openrouter', model = 'm', cost_budget_daily = 0 WHERE actor_id = 5`)
	fx.say("third")
	fx.wantPosts("one over budget", "helper 3 errors 0 replies, everyones 1 errors 2 replies")

	fx.exec(`UPDATE agent_configuration SET cost_budget_daily = 10 WHERE actor_id = 5`)
	fx.say("fourth")
	fx.wantPosts("both answer", "helper 3 errors 1 replies, everyones 1 errors 3 replies")
}

// An agent that fails on its provider call posts a [Malfunction] and leaves.
// That post sends no trigger: once its agent has left it would pass for a
// human message, which the other agent would answer.
func TestMalfunctionSendsNoTriggerDB(t *testing.T) {
	fx := errorLineFixture(t)
	fx.s.Agents.Providers = cannedProvider{fail: true}
	fx.exec(`UPDATE agent_configuration SET api_key = 'k', provider = 'openrouter', model = 'm' WHERE actor_id = 6`)
	fx.say("hello")
	fx.wantPosts("one leaves", "helper 1 errors 0 replies, everyones 0 errors 1 replies")
	if got := fx.participant(50, 6); got != "left" {
		t.Errorf("everyones is %q, want left", got)
	}
	if n := fx.count("SELECT count(*) FROM chat_message_texts WHERE discussion_id = 50 AND from_actor_id = 6 AND message LIKE '%provider down%'"); n != 1 {
		t.Errorf("%d posts name the provider's error, want 1", n)
	}
	fx.wantTriggers(1)
}

// Each kind of trigger gives one error line. Two triggers that read the same
// newest human message, as they can after the response delay, give one
// between them; a vote always gets its own.
func TestErrorLineForEachTriggerDB(t *testing.T) {
	fx := errorLineFixture(t)
	fx.trigger(t.Context(), `"discussion-active"`)
	fx.wantPosts("start", "helper 1 errors 0 replies, everyones 1 errors 0 replies")

	fx.exec(`INSERT INTO chat_message_texts (message, from_actor_id, discussion_id, sent_at) VALUES ('hello', 3, 50, NOW())`)
	for range 2 {
		fx.trigger(t.Context(), `"message"`)
		fx.trigger(t.Context(), `"discussion-active"`)
		fx.wantPosts("one message", "helper 2 errors 0 replies, everyones 2 errors 0 replies")
	}

	fx.exec(`INSERT INTO discussion_votes (id, discussion_id, question, status, proposed_by_actor_id) VALUES (50, 50, 'q', 'open', 3)`)
	fx.trigger(t.Context(), `"vote-proposed","voteId":50`)
	fx.wantPosts("vote", "helper 3 errors 0 replies, everyones 3 errors 0 replies")
}

// messageDuringError has a new human message and its trigger arrive while
// helper's first error line is being posted.
type messageDuringError struct {
	virtualagent.ChatSender
	fx   *accountFixture
	once sync.Once
}

func (m *messageDuringError) Send(ctx context.Context, in chat.SendInput) (*chat.Sent, chat.PendingReply, error) {
	sent, pending, err := m.ChatSender.Send(ctx, in)
	m.once.Do(func() {
		m.fx.exec(`INSERT INTO chat_message_texts (message, from_actor_id, discussion_id, sent_at) VALUES ('helper, again', 3, 50, NOW())`)
		m.fx.trigger(ctx, `"message"`)
	})
	return sent, pending, err
}

// A message that arrives while the agent posts its error line gets its own.
func TestMessageDuringErrorLineDB(t *testing.T) {
	fx := errorLineFixture(t)
	fx.s.Agents.Chat = &messageDuringError{ChatSender: fx.s.Agents.Chat, fx: fx}
	fx.say("helper, hello")
	fx.wantPosts("message during the error line", "helper 2 errors 0 replies, everyones 0 errors 0 replies")
}
