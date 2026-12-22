package server

import (
	"context"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
)

const (
	yesReason = "We have said it all."
	yesBallot = `{"choice": 1, "reason": "` + yesReason + `"}`
)

// ballotProvider answers every provider call with yesBallot.
type ballotProvider struct{ cannedProvider }

func (ballotProvider) CreateProvider(provider, model, apiKey string, configuration any) (providers.Call, error) {
	return func(context.Context, providers.SystemPrompt, string, *providers.RawOpts) (*providers.Result, error) {
		cost := 0.0
		return &providers.Result{Text: yesBallot, Usage: providers.Usage{Cost: &cost}}, nil
	}, nil
}

// voteFixture is discussion 50 of bob (3) and the virtual agent helper (5),
// with vote 50 of the given type open.
func voteFixture(t *testing.T, voteType string) *accountFixture {
	t.Helper()
	fx := errorLineFixture(t)
	fx.s.Agents.Providers = ballotProvider{}
	fx.setParticipant(50, 6, "left")
	fx.exec(`UPDATE agent_configuration SET api_key = 'k', provider = 'openrouter', model = 'm' WHERE actor_id = 5`)
	fx.exec(`INSERT INTO discussion_votes (id, discussion_id, question, status, type, proposed_by_actor_id) VALUES (50, 50, 'q', 'open', $1, 3)`, voteType)
	return fx
}

func (fx *accountFixture) wantCount(what string, want int, sql string, args ...any) {
	fx.t.Helper()
	if got := fx.count(sql, args...); got != want {
		fx.t.Errorf("%s: %d, want %d", what, got, want)
	}
}

// wantHelperVoted checks helper's ballot, and its reason as a message bob can
// read, and that helper did not fail. A failure writes its usage row before
// the trigger's handler returns, so there is nothing to wait for.
func (fx *accountFixture) wantHelperVoted() {
	fx.t.Helper()
	fx.wantCount("ballots with the reason", 1, "SELECT count(*) FROM discussion_ballots WHERE vote_id = 50 AND actor_id = 5 AND reason = $1", yesReason)
	fx.wantCount("helper's posts", 1, "SELECT count(*) FROM chat_message_texts WHERE discussion_id = 50 AND from_actor_id = 5")
	fx.wantCount("posts with the reason", 1, "SELECT count(*) FROM chat_message_texts WHERE discussion_id = 50 AND from_actor_id = 5 AND message = $1", yesReason)
	fx.wantCount("failures", 0, "SELECT count(*) FROM virtual_agent_usage WHERE status = 'error'")
	fx.wantCount("agents in error status", 0, "SELECT count(*) FROM actors WHERE status = 'error'")
}

func (fx *accountFixture) wantDiscussion(discussionStatus, voteStatus, helper string) {
	fx.t.Helper()
	fx.wantCount("discussion "+discussionStatus, 1, "SELECT count(*) FROM discussions WHERE id = 50 AND status = $1", discussionStatus)
	fx.wantCount("vote "+voteStatus, 1, "SELECT count(*) FROM discussion_votes WHERE id = 50 AND status = $1", voteStatus)
	if got := fx.participant(50, 5); got != helper {
		fx.t.Errorf("helper is %q, want %q", got, helper)
	}
}

const reasonBeforeClose = `SELECT count(*) FROM chat_message_texts m JOIN discussion_votes v ON v.discussion_id = m.discussion_id
    WHERE v.id = 50 AND m.from_actor_id = 5 AND m.sent_at <= v.closed_at`

// The virtual agent's ballot is the last one, and it passes the conclude vote:
// its reason is in the discussion, from before the end.
func TestLastBallotReasonIsInConcludedDiscussionDB(t *testing.T) {
	fx := voteFixture(t, "conclude")
	fx.exec(`INSERT INTO discussion_ballots (vote_id, actor_id, choice) VALUES (50, 3, 1)`)
	fx.trigger(t.Context(), `"vote-proposed","voteId":50`)
	fx.wantHelperVoted()
	fx.wantDiscussion("concluded", "closed", "left")
	fx.wantCount("reasons from before the end", 1, reasonBeforeClose)
}

// A general vote closes with the last ballot, and the discussion goes on.
func TestLastBallotReasonOfGeneralVoteDB(t *testing.T) {
	fx := voteFixture(t, "general")
	fx.exec(`INSERT INTO discussion_ballots (vote_id, actor_id, choice) VALUES (50, 3, 1)`)
	fx.trigger(t.Context(), `"vote-proposed","voteId":50`)
	fx.wantHelperVoted()
	fx.wantDiscussion("active", "closed", "joined")
}

// A conclude vote stays open after the virtual agent's ballot until bob's.
func TestLaterBallotConcludesDB(t *testing.T) {
	fx := voteFixture(t, "conclude")
	fx.trigger(t.Context(), `"vote-proposed","voteId":50`)
	fx.wantHelperVoted()
	fx.wantDiscussion("active", "open", "joined")

	fx.want("bob-token", "/discussion/vote/cast", `{"vote_id":50,"choice":1}`, 200)
	fx.wantHelperVoted()
	fx.wantDiscussion("concluded", "closed", "left")
}
