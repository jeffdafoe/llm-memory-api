package virtualagent

import (
	"context"
	"errors"
	"fmt"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/chat"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
)

// keepCacheContext is the context of a keep-cache call in virtual_agent_usage
// and virtual_agent_calls, so its cost can be told apart from the turns'.
const keepCacheContext = "keep-cache"

// KeepCache keeps the provider's prompt cache of a scene alive while the
// village engine waits (LLM-1507). A provider forgets a cached prompt five
// minutes after the last request that used it. Then the next turn pays the
// full price for the whole history again; for the Magistrate that was 1.7
// dollars. This sends the last turn's request once more and asks for no
// answer, which costs only the reading of the cache.
//
// It is no turn: nothing is written to the chat, not even for an error, and
// it does not count toward the rate limit. Its cost is recorded and counts
// toward the agent's cost limits, which can refuse it.
//
// Kept is false, with the reason, when the call was not made because it could
// not work, and when it was made and the cache was gone already.
//
// wanted is asked right before the request is sent, and none is sent when it
// says no: the cache can be gone by then, or the engine has stopped waiting, so
// its next turn can be under way.
func (s *Service) KeepCache(ctx context.Context, in chat.DirectChat, wanted func() bool) (chat.CacheKept, error) {
	kept, err := s.keepCache(ctx, in, wanted)
	var limited *chat.RateLimitedError
	var over *chat.OverBudgetError
	// A refusal by a limit is no failure.
	if err != nil && !errors.As(err, &limited) && !errors.As(err, &over) {
		s.Log.LogError("virtual-agent", "keep-cache-error", logger.ErrorOpts{
			Agent: in.VirtualAgent, Context: keepCacheContext, Message: err.Error(), Detail: fmt.Sprintf("%+v", err), StatusCode: 502,
		})
	}
	return kept, err
}

func (s *Service) keepCache(ctx context.Context, in chat.DirectChat, wanted func() bool) (chat.CacheKept, error) {
	d := directChat{DirectChat: in, stableContext: deref(in.StableContext)}
	tools, err := jsutil.Parse(in.ToolsOffered)
	if err != nil {
		return chat.CacheKept{}, err
	}
	d.toolsOffered, d.isToolUse = tools, nonEmptyArray(tools)

	agent, err := s.LoadAgent(ctx, in.VirtualAgent)
	if err != nil {
		return chat.CacheKept{}, err
	}
	if agent == nil || !agent.Virtual || str(agent.APIKey) == "" || str(agent.Provider) == "" || str(agent.Model) == "" {
		return chat.CacheKept{Reason: chat.NotKeptNoCache}, nil
	}
	if err := checkPrice(agent); err != nil {
		return chat.CacheKept{}, err
	}
	conf, err := BuildProviderConf(agent)
	if err != nil {
		return chat.CacheKept{}, err
	}
	if !d.isToolUse || !providers.KeepsCache(*agent.Provider, *agent.Model, conf) {
		return chat.CacheKept{Reason: chat.NotKeptNoCache}, nil
	}
	apiKey, err := s.Providers.DecryptAPIKey(*agent.APIKey)
	if err != nil {
		return chat.CacheKept{}, err
	}

	// The last turn's request ended before the agent's answer to it. That
	// answer, and the tool results of one round that can stand after it, take
	// places in the window, so that many rows more than a turn loads.
	historyCap := historyCapFor(agent.Name)
	history, err := s.loadHistory(ctx, agent, &d, historyCap+1+chat.MaxToolCallResults)
	if err != nil {
		return chat.CacheKept{}, err
	}
	history = beforeLastAnswer(history, agent.Name)
	if len(history) == 0 {
		return chat.CacheKept{Reason: chat.NotKeptNoHistory}, nil
	}
	if len(history) > historyCap {
		history = history[len(history)-historyCap:]
	}
	prompt, err := s.buildTurnPrompt(ctx, agent, &d, history, historyCap)
	if err != nil {
		return chat.CacheKept{}, err
	}

	// A model call slot, and the cost limits; no place in the rate window.
	adm, err := s.takeSlot(ctx, agent.Name)
	var limited *RateLimitedError
	if errors.As(err, &limited) {
		return chat.CacheKept{}, &chat.RateLimitedError{Message: "Rate limited — too many API calls"}
	}
	if err != nil {
		return chat.CacheKept{}, err
	}
	// Held until the usage is written, as a turn holds its own: until then the
	// cost check of another call cannot see what this one cost.
	defer adm.release()
	reason, err := s.isOverCostLimit(ctx, agent)
	if err != nil {
		return chat.CacheKept{}, err
	}
	if reason != "" {
		return chat.CacheKept{}, &chat.OverBudgetError{Message: reason}
	}

	call, err := s.Providers.CreateProvider(*agent.Provider, *agent.Model, apiKey, conf)
	if err != nil {
		return chat.CacheKept{}, err
	}
	// The turn context is left out. It is behind the last cache mark, so it is
	// not part of what is kept.
	start := s.now()
	result, err := call(ctx, prompt.system, "", &providers.RawOpts{
		KeepCache: true, KeepWanted: wanted, Cache: true, Tools: d.toolsOffered, Messages: objects(prompt.messages),
	})
	row := CallLog{
		ActorID: agent.ActorID, AgentName: agent.Name, Context: keepCacheContext,
		Provider: *agent.Provider, Model: *agent.Model,
		// The prompt is that of the turn before, which is in the log already,
		// and can be more than a megabyte.
		UserMessage: "(the prompt of this scene's last turn, sent again to keep it cached)",
		Duration:    s.now().Sub(start), Err: err,
		SceneID: deref(d.SceneID), SimActorID: deref(d.SimActorID), SimActorName: deref(d.SimActorName),
		ToolNames: offeredToolNames(d.toolsOffered),
	}
	// No request was sent, so there is no call to log. The engine can ask
	// again while the cache is still there.
	if errors.Is(err, providers.ErrTooLate) {
		return chat.CacheKept{}, err
	}
	if errors.Is(err, providers.ErrBusy) {
		return chat.CacheKept{}, &chat.RateLimitedError{Message: err.Error()}
	}
	if err != nil {
		s.goLogCall(row)
		return chat.CacheKept{}, err
	}
	usage := result.Usage
	usageID, err := s.recordUsage(ctx, agent.Name, *agent.Provider, *agent.Model, usage, keepCacheContext, "", "")
	if err != nil {
		return chat.CacheKept{}, err
	}
	row.Usage, row.UsageID = &usage, &usageID
	row.Cost, _ = callCost(*agent.Provider, *agent.Model, usage)
	s.goLogCall(row)

	out := chat.CacheKept{ReadTokens: tokenCount(usage.CacheReadInputTokens), WrittenTokens: tokenCount(usage.CacheCreationInputTokens) + tokenCount(usage.InputTokens)}
	// All but a few tokens must have come from the cache. The system prompt
	// alone can still be cached (it has a mark of its own) when the history is
	// gone. A written token costs about 25 times a read one, so more than a
	// hundredth would make this much dearer than the engine counts on.
	out.Kept = out.ReadTokens > 0 && out.WrittenTokens <= out.ReadTokens/100
	if !out.Kept {
		out.Reason = chat.NotKeptGone
	}
	s.logVA("keep-cache", logger.Fields{
		{Key: "agent", Value: agent.Name}, {Key: "kept", Value: out.Kept},
		{Key: "read", Value: jsNumber(out.ReadTokens)}, {Key: "written", Value: jsNumber(out.WrittenTokens)},
	})
	return out, nil
}

// beforeLastAnswer is the history as the agent's last answered turn sent it:
// the rows before that answer. Rows after it, such as tool results that no
// turn has sent yet, are not in the cache. It is empty when the agent has not
// answered yet.
func beforeLastAnswer(history []chatRow, agentName string) []chatRow {
	name := jsutil.ToLower(agentName)
	for i := len(history) - 1; i >= 0; i-- {
		if jsutil.ToLower(history[i].FromAgent) == name {
			return history[:i]
		}
	}
	return nil
}

// tokenCount is a provider's token count as a number; what cannot be read is
// 0.
func tokenCount(v any) float64 {
	if f, ok := jsutil.AsFloat(v); ok && f > 0 {
		return f
	}
	return 0
}
