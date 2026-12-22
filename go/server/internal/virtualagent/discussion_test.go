package virtualagent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/discussion"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/system"
)

// A trigger for an agent whose generation is finishing is never lost: it
// either marks a rerun the finishing generation then checks, or it finds the
// slot free and runs its own generation. Node could not interleave the two
// (its rerun check and its slot release had no await between them); Go
// can, so the check and the release are one locked step.
func TestDiscussionTriggerAtGenerationEndIsNotLost(t *testing.T) {
	var base *discussionScenario
	for _, c := range loadDiscussionGoldens(t).Scenarios {
		if c.Name == "message addressed" {
			base = &c
			break
		}
	}
	if base == nil {
		t.Fatal("scenario missing")
	}
	payload := json.RawMessage(base.Payloads[0])
	// The second trigger lands before the check (waited for), or at about
	// the same time (not waited for, after a short pause): both orders run.
	for _, delay := range []time.Duration{-1, 0, 50 * time.Microsecond, 200 * time.Microsecond, time.Millisecond} {
		for i := 0; i < 8; i++ {
			sc := *base
			s, r := newDiscussionService(t, &sc)
			var once sync.Once
			var wg sync.WaitGroup
			s.beforeRerunCheck = func(string) {
				once.Do(func() {
					wg.Add(1)
					run := func() {
						defer wg.Done()
						if err := s.HandleVirtualAgent(context.Background(), payload, system.Meta{}); err != nil {
							t.Error(err)
						}
					}
					if delay < 0 {
						run()
						return
					}
					go func() {
						time.Sleep(delay)
						run()
					}()
				})
			}
			if err := s.HandleVirtualAgent(context.Background(), payload, system.Meta{}); err != nil {
				t.Fatal(err)
			}
			wg.Wait()

			r.mu.Lock()
			coalesced, checked := 0, 0
			for _, l := range r.logs {
				switch l.Action {
				case "coalesce-trigger":
					coalesced++
				case "rerun", "rerun-skip-no-new-message":
					checked++
				}
			}
			generations := len(r.calls)
			r.mu.Unlock()
			s.inFlightMu.Lock()
			left := len(s.inFlight)
			s.inFlightMu.Unlock()

			// Coalesced: the first generation's check took it. Not
			// coalesced: the second trigger ran a generation of its own.
			if coalesced == 1 && checked != 1 || coalesced == 0 && generations != 2 || coalesced > 1 {
				t.Fatalf("delay %v: coalesced %d, rerun checks %d, generations %d", delay, coalesced, checked, generations)
			}
			if left != 0 {
				t.Fatalf("delay %v: %d slots left taken", delay, left)
			}
		}
	}
}

// logHook calls on for each log action, after the recorder has it.
type logHook struct {
	*recorder
	on func(action string)
}

func (l logHook) Log(subsystem, action string, details logger.Fields) {
	l.recorder.Log(subsystem, action, details)
	l.on(action)
}

// A message that comes after a rerun check's history read, and before the
// slot is free, is answered: its trigger only marks a rerun on the slot.
func TestDiscussionMessageDuringRerunCheckIsAnswered(t *testing.T) {
	var sc *discussionScenario
	for _, c := range loadDiscussionGoldens(t).Scenarios {
		if c.Name == "message addressed" {
			sc = &c
			break
		}
	}
	if sc == nil {
		t.Fatal("scenario missing")
	}
	s, r := newDiscussionService(t, sc)
	trigger := func() {
		if err := s.HandleVirtualAgent(context.Background(), json.RawMessage(sc.Payloads[0]), system.Meta{}); err != nil {
			t.Error(err)
		}
	}
	// A trigger with no new message has the generation's end check for one.
	var mark, late sync.Once
	s.beforeRerunCheck = func(string) { mark.Do(trigger) }
	// The check logs the skip between its history read and the release.
	s.Log = logHook{r, func(action string) {
		if action != "rerun-skip-no-new-message" {
			return
		}
		late.Do(func() {
			r.mu.Lock()
			r.sc.Rows["discussion-history"] = json.RawMessage(`[
				{"id": 92, "from_agent": "wendy", "message": "Prudence, shall we walk?", "sent_at": "2026-11-06T18:33:12.000Z"},
				{"id": 94, "from_agent": "wendy", "message": "Prudence, bring a lantern.", "sent_at": "2026-11-06T18:33:14.000Z"}]`)
			r.mu.Unlock()
			trigger()
		})
	}}
	trigger()

	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calls) != 2 || !strings.Contains(jsonOf(r.calls[len(r.calls)-1]), "bring a lantern") {
		t.Errorf("%d generations, want 2, the last one with the late message", len(r.calls))
	}
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	if len(s.inFlight) != 0 {
		t.Errorf("%d slots left taken", len(s.inFlight))
	}
}

// Every way out of a generation frees the slot: after a failure, after a
// stop before the call, and after a reply, the next trigger is served.
func TestDiscussionSlotFreedOnEveryExit(t *testing.T) {
	names := []string{"message addressed", "provider failure single agent", "over budget", "post error fails", "reply send fails"}
	for _, name := range names {
		var sc *discussionScenario
		for _, c := range loadDiscussionGoldens(t).Scenarios {
			if c.Name == name {
				sc = &c
				break
			}
		}
		if sc == nil {
			t.Fatalf("scenario %q missing", name)
		}
		s, r := newDiscussionService(t, sc)
		for i := 0; i < 2; i++ {
			s.HandleVirtualAgent(context.Background(), json.RawMessage(sc.Payloads[0]), system.Meta{})
		}
		s.inFlightMu.Lock()
		left := len(s.inFlight)
		s.inFlightMu.Unlock()
		r.mu.Lock()
		var actions []string
		for _, l := range r.logs {
			actions = append(actions, l.Action)
		}
		r.mu.Unlock()
		if left != 0 || strings.Contains(strings.Join(actions, " "), "coalesce-trigger") {
			t.Errorf("%s: %d slots left, logs %v", name, left, actions)
		}
	}
}

// failNextHistory makes the next n history reads fail.
func failNextHistory(r *recorder, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	down := "history down"
	nth := make([]*string, r.nth["discussion-history"]) // nil entries pass
	for i := 0; i < n; i++ {
		nth = append(nth, &down)
	}
	r.sc.FailNth = map[string][]*string{"discussion-history": nth}
}

// A failure between taking an agent's slot and its generation (the stagger
// wait, the history read after it) frees the slot: the other agent still
// answers, and the next trigger is served. A trigger that marked a rerun
// meanwhile gets a read of its own.
func TestDiscussionSlotFreedOnFailureBeforeGeneration(t *testing.T) {
	var sc *discussionScenario
	for _, c := range loadDiscussionGoldens(t).Scenarios {
		if c.Name == "message broadcast" {
			sc = &c
			break
		}
	}
	if sc == nil {
		t.Fatal("scenario missing")
	}
	payload := json.RawMessage(sc.Payloads[0])
	for _, c := range []struct {
		name string
		// trigger: a second trigger arrives during the second agent's wait.
		failFirst, failWait, trigger bool
		// failSecond is how many of the second agent's reads fail.
		failSecond int
		wantErr    string
		// calls are the generations of the failing pass, of two agents.
		calls int
	}{
		{name: "first agent's read fails", failFirst: true, wantErr: "history down", calls: 1},
		{name: "second agent's read fails", failSecond: 1, wantErr: "history down", calls: 1},
		{name: "second agent's wait fails", failWait: true, wantErr: "wait failed", calls: 1},
		// The first agent answers both triggers; the second agent answers
		// with the read its marked rerun gave it.
		{name: "read fails with a rerun marked", trigger: true, failSecond: 1, calls: 3},
		{name: "both reads fail with a rerun marked", trigger: true, failSecond: 2, wantErr: "history down", calls: 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := *sc
			s, r := newDiscussionService(t, &run)
			s.Config.(mapConfig)["virtual_agent_response_stagger_seconds"] = "1"
			handle := func() error {
				return s.HandleVirtualAgent(context.Background(), payload, system.Meta{})
			}
			// Only the stagger waits 1000 ms: the base delay is 0, and the
			// activity spinner's timer waits longer.
			staggered := false
			timer := s.Sleep
			s.Sleep = func(ctx context.Context, ms float64) error {
				if ms != 1000 {
					return timer(ctx, ms)
				}
				if staggered {
					return nil
				}
				staggered = true
				if c.trigger {
					if err := handle(); err != nil {
						t.Error(err)
					}
				}
				failNextHistory(r, c.failSecond)
				if c.failWait {
					return errors.New("wait failed")
				}
				return nil
			}
			if c.failFirst {
				// The handler's first read passes, the first agent's fails.
				down := "history down"
				r.sc.FailNth = map[string][]*string{"discussion-history": {nil, &down}}
			}

			got := ""
			if err := handle(); err != nil {
				got = err.Error()
			}
			if got != c.wantErr {
				t.Errorf("error %q, want %q", got, c.wantErr)
			}
			r.mu.Lock()
			calls := len(r.calls)
			r.mu.Unlock()
			if calls != c.calls {
				t.Errorf("%d generations, want %d", calls, c.calls)
			}
			s.inFlightMu.Lock()
			left := len(s.inFlight)
			s.inFlightMu.Unlock()
			if left != 0 {
				t.Errorf("%d slots left taken", left)
			}

			// The next trigger is served by both agents.
			if err := handle(); err != nil {
				t.Error(err)
			}
			r.mu.Lock()
			next := len(r.calls) - calls
			r.mu.Unlock()
			if next != 2 {
				t.Errorf("next trigger: %d generations, want 2", next)
			}
		})
	}
}

// noVotes refuses every ballot, as for a vote of another discussion.
type noVotes struct{ Discussions }

func (noVotes) AgentMayVote(ctx context.Context, discussionID, voteID discussion.ID, actorID int) (bool, error) {
	return false, nil
}

// A refused ballot writes nothing: no ballot, no evaluation and no reason
// posted. The same reply with the vote allowed writes all three.
func TestRefusedBallotWritesNothing(t *testing.T) {
	var sc *discussionScenario
	for _, c := range loadDiscussionGoldens(t).Scenarios {
		if c.Name == "vote valid" {
			sc = &c
			break
		}
	}
	if sc == nil {
		t.Fatal("scenario missing")
	}
	for _, refuse := range []bool{false, true} {
		s, r := newDiscussionService(t, sc)
		if refuse {
			s.Discussions = noVotes{s.Discussions}
		}
		if err := s.HandleVirtualAgent(context.Background(), json.RawMessage(sc.Payloads[0]), system.Meta{}); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		written := map[string]bool{}
		for _, q := range r.queries {
			written[q.Kind] = true
		}
		r.mu.Unlock()
		for _, kind := range []string{"ballot-insert", "evaluate-vote", "chat-send"} {
			if written[kind] == refuse {
				t.Errorf("refuse %v: %s written %v", refuse, kind, written[kind])
			}
		}
	}
}

// A reason of any length still gives a ballot, so the vote does not wait for
// it: the ballot holds the first part and the discussion gets all of it.
func TestLongBallotReasonIsCut(t *testing.T) {
	for _, length := range []int{discussion.MaxReasonChars, discussion.MaxReasonChars + 1, 50000} {
		var sc *discussionScenario
		for _, c := range loadDiscussionGoldens(t).Scenarios {
			if c.Name == "vote valid" {
				sc = &c
				break
			}
		}
		if sc == nil {
			t.Fatal("scenario missing")
		}
		reason := strings.Repeat("x", length)
		sc.Answers[0].Result = json.RawMessage(strings.Replace(string(sc.Answers[0].Result), "Pies sell.", reason, 1))
		s, r := newDiscussionService(t, sc)
		if err := s.HandleVirtualAgent(context.Background(), json.RawMessage(sc.Payloads[0]), system.Meta{}); err != nil {
			t.Fatal(err)
		}
		ballots, evaluated, posted := queriesOf(r, "ballot-insert"), queriesOf(r, "evaluate-vote"), queriesOf(r, "chat-send")
		if len(ballots) == 0 || len(evaluated) != len(ballots) || len(posted) != len(ballots) {
			t.Fatalf("%d characters: %d ballots, %d evaluations, %d posts", length, len(ballots), len(evaluated), len(posted))
		}
		if got := *ballots[0].Params[3]; got != discussion.CutReason(reason) {
			t.Errorf("%d characters: the ballot holds %d", length, len(got))
		}
		if got := *posted[0].Params[3]; got != reason {
			t.Errorf("%d characters: the discussion got %d", length, len(got))
		}
	}
}

// leavesDuringCall has one agent leave while its reply is generated.
type leavesDuringCall struct {
	Discussions
	mu      sync.Mutex
	actorID int
	asked   int
}

func (l *leavesDuringCall) AgentStanding(ctx context.Context, discussionID discussion.ID, actorID int) (joined, allowed bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.actorID == 0 {
		l.actorID = actorID
	}
	if actorID == l.actorID {
		l.asked++
		return l.asked == 1, true, nil
	}
	return true, true, nil
}

// An agent that left during its own call posts nothing, and the next agent
// still answers.
func TestAgentThatLeftDoesNotStopTheOthers(t *testing.T) {
	var sc *discussionScenario
	for _, c := range loadDiscussionGoldens(t).Scenarios {
		if c.Name == "message broadcast" {
			sc = &c
			break
		}
	}
	if sc == nil {
		t.Fatal("scenario missing")
	}
	s, r := newDiscussionService(t, sc)
	s.Discussions = &leavesDuringCall{Discussions: s.Discussions}
	if err := s.HandleVirtualAgent(context.Background(), json.RawMessage(sc.Payloads[0]), system.Meta{}); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	posts := 0
	for _, q := range r.queries {
		if q.Kind == "chat-send" {
			posts++
		}
	}
	if len(r.calls) != 2 || posts != 1 {
		t.Errorf("%d calls and %d posts, want 2 and 1", len(r.calls), posts)
	}
}
