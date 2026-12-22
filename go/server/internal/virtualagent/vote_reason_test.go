package virtualagent

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/chat"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/discussion"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/system"
)

// voteEnds is a discussion with a vote that closes when voters ballots are in.
// With concludes set, that also ends the discussion, as a passed conclude vote
// does: every participant has left, and a post is refused the way chat.Service
// refuses it.
//
// The two embedded interfaces pass every method not written out here on to the
// stubs the service had.
type voteEnds struct {
	Discussions
	ChatSender
	r         *recorder
	voters    int
	concludes bool
	// beforePost has somebody else evaluate the vote between the last ballot
	// and its reason. Reading a discussion's status does that.
	beforePost bool
	ended      bool
}

func (v *voteEnds) evaluate() {
	if v.concludes && len(queriesOf(v.r, "ballot-insert")) >= v.voters {
		v.ended = true
	}
}

func (v *voteEnds) EvaluateVote(ctx context.Context, voteID discussion.ID) error {
	v.evaluate()
	return v.Discussions.EvaluateVote(ctx, voteID)
}

func (v *voteEnds) AgentStanding(ctx context.Context, discussionID discussion.ID, actorID int) (joined, allowed bool, err error) {
	return !v.ended, true, nil
}

func (v *voteEnds) Send(ctx context.Context, in chat.SendInput) (*chat.Sent, chat.PendingReply, error) {
	if v.beforePost {
		v.evaluate()
	}
	if v.ended {
		return nil, nil, apierr.WithCode(http.StatusForbidden, "NOT_JOINED", "Agent has not joined this discussion")
	}
	return v.ChatSender.Send(ctx, in)
}

// voteValid is the recorded scenario in which two agents vote with a reason.
func voteValid(t *testing.T) *discussionScenario {
	t.Helper()
	for _, c := range loadDiscussionGoldens(t).Scenarios {
		if c.Name == "vote valid" {
			return &c
		}
	}
	t.Fatal("scenario missing")
	return nil
}

func (r *recorder) logged(action string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, l := range r.logs {
		if l.Action == action {
			n++
		}
	}
	return n
}

// Each agent's reason is in the discussion, also when its ballot is the one
// that ends it. When the discussion ends before the reason is posted, the
// ballot still counts, and the agent has not failed.
func TestVoteReasonIsPosted(t *testing.T) {
	for _, c := range []struct {
		name  string
		vote  voteEnds
		posts int
	}{
		{"general vote", voteEnds{voters: 2}, 2},
		{"last ballot passes a conclude vote", voteEnds{voters: 2, concludes: true}, 2},
		{"a later ballot closes the conclude vote", voteEnds{voters: 3, concludes: true}, 2},
		{"somebody else ends the discussion before the post", voteEnds{voters: 2, concludes: true, beforePost: true}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			sc := voteValid(t)
			s, r := newDiscussionService(t, sc)
			vote := c.vote
			vote.Discussions, vote.ChatSender, vote.r = s.Discussions, s.Chat, r
			s.Discussions, s.Chat = &vote, &vote

			if err := s.HandleVirtualAgent(context.Background(), json.RawMessage(sc.Payloads[0]), system.Meta{}); err != nil {
				t.Errorf("the vote failed: %v", err)
			}
			for kind, want := range map[string]int{
				"ballot-insert": 2, "evaluate-vote": 2, "chat-send": c.posts,
				// What a failed agent does: leave, and go to error status.
				"discussion-leave": 0, "status": 0,
			} {
				if got := len(queriesOf(r, kind)); got != want {
					t.Errorf("%d of %s, want %d", got, kind, want)
				}
			}
			if got, want := r.logged("vote-reason-not-posted"), 2-c.posts; got != want {
				t.Errorf("%d reasons logged as not posted, want %d", got, want)
			}
		})
	}
}

// A reason that cannot be posted for another cause is a failure of that agent
// alone. The vote is evaluated first: it would otherwise stay open with every
// ballot in. When that ends the discussion, the agent's [Malfunction] notice is
// refused, and the agent still leaves and goes to error status.
func TestVoteIsEvaluatedWhenReasonFails(t *testing.T) {
	down := "chat is down"
	for _, c := range []struct {
		name  string
		fails []*string
		posts int
	}{
		// The first agent's reason, its notice, the second agent's reason.
		{"first ballot", []*string{&down}, 3},
		// Both reasons: the notice never reaches the recorder.
		{"last ballot", []*string{nil, &down}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			sc := voteValid(t)
			sc.FailNth = map[string][]*string{"chat-send": c.fails}
			s, r := newDiscussionService(t, sc)
			vote := &voteEnds{Discussions: s.Discussions, ChatSender: s.Chat, r: r, voters: 2, concludes: true}
			s.Discussions, s.Chat = vote, vote
			if err := s.HandleVirtualAgent(context.Background(), json.RawMessage(sc.Payloads[0]), system.Meta{}); err != nil {
				t.Errorf("the vote failed: %v", err)
			}
			if !vote.ended {
				t.Error("the vote did not end the discussion")
			}
			for kind, want := range map[string]int{
				"ballot-insert": 2, "evaluate-vote": 2, "chat-send": c.posts, "discussion-leave": 1, "status": 1,
			} {
				if got := len(queriesOf(r, kind)); got != want {
					t.Errorf("%d of %s, want %d", got, kind, want)
				}
			}
		})
	}
}
