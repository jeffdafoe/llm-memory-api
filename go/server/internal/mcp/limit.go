package mcp

import (
	"context"
	"errors"
	"sync"
)

// Per-agent tool-call limit (LLM-1284). One request can carry a batch of up
// to maxBatchSize calls, each run in its own goroutine and kept running after
// the client goes away (detached), and the database pool is small. Without a
// bound, one agent could hold every database connection for minutes. A call
// past maxAgentToolCalls waits for a slot; a call past the queue bound is
// refused at once, so one agent cannot park an unbounded number of
// goroutines either.
const (
	// maxAgentToolCalls is how many tool calls of one agent run at once.
	// Clients run a few calls in parallel (Claude Code sends one request per
	// call); the rest wait their turn, which costs them latency, not errors.
	maxAgentToolCalls = 4
	// maxAgentQueuedToolCalls is how many more may wait for a slot: two
	// full batches, so a legitimate batch is never refused.
	maxAgentQueuedToolCalls = 2 * maxBatchSize
)

// slotHolder, put in a tool call's context, takes over the release of the
// call's slot from callTool. A 2025-era batch worker uses it to keep the slot
// until the batch's writer has taken its answer: a client that reads slowly
// then holds up the agent's next calls, instead of letting finished answers
// pile up in memory (at most maxAgentToolCalls answers wait per agent).
type slotHolder struct {
	// release is nil when the call never got a slot (refused before, or the
	// wait timed out).
	release func()
}

type slotHolderKey struct{}

var errToolCallQueueFull = errors.New("too many tool calls in progress for this agent; wait for some to finish and try again")

// agentSlots is a counting semaphore per agent. The zero value is ready to
// use. An agent's entry exists only while it has a call running or waiting,
// so the map does not grow with every agent ever seen.
type agentSlots struct {
	mu     sync.Mutex
	agents map[string]*agentSlot
}

type agentSlot struct {
	// sem is a buffered channel used as a semaphore: a send takes a slot
	// (blocking when all are taken), a receive gives one back.
	sem chan struct{}
	// users counts calls running and waiting; guarded by agentSlots.mu.
	users int
}

// acquire takes one of the agent's slots, waiting until one is free or ctx
// ends. The returned release gives the slot back and must be called once.
func (a *agentSlots) acquire(ctx context.Context, agent string) (release func(), err error) {
	a.mu.Lock()
	if a.agents == nil {
		a.agents = map[string]*agentSlot{}
	}
	slot := a.agents[agent]
	if slot == nil {
		slot = &agentSlot{sem: make(chan struct{}, maxAgentToolCalls)}
		a.agents[agent] = slot
	}
	if slot.users >= maxAgentToolCalls+maxAgentQueuedToolCalls {
		a.mu.Unlock()
		return nil, errToolCallQueueFull
	}
	slot.users++
	a.mu.Unlock()

	leave := func() {
		a.mu.Lock()
		slot.users--
		if slot.users == 0 {
			delete(a.agents, agent)
		}
		a.mu.Unlock()
	}
	select {
	case slot.sem <- struct{}{}:
		return func() {
			<-slot.sem
			leave()
		}, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}
