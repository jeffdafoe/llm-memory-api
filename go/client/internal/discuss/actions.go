package discuss

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The worker has no network access and no shell beyond `discuss next`
// (LLM-1307). It asks the transport to vote or conclude by writing a JSON
// action file to outbox/, next to its *.txt messages:
//
//	{"action": "vote_propose", "question": "Adopt X? 1=yes 2=no", "type": "general", "threshold": "unanimous"}
//	{"action": "vote_cast", "vote_id": 12, "choice": 1, "reason": "..."}
//	{"action": "conclude"}
//
// The transport makes the API call as the agent and writes the outcome back
// to the inbox as action-<name>.txt, which the worker reads with its next
// `discuss next`. This replaces the local HTTP proxy the worker used to
// reach with curl.
type workerAction struct {
	Action    string `json:"action"`
	Question  string `json:"question"`
	Type      string `json:"type"`
	Threshold string `json:"threshold"`
	VoteID    int    `json:"vote_id"`
	Choice    int    `json:"choice"`
	Reason    string `json:"reason"`
}

// actionNameRe limits the inbox name built from an action file's name.
var actionNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// runAction carries out one action file and reports the result in the
// inbox. It returns true when the action concluded the discussion.
func (t *Transport) runAction(item OutboxItem) (concluded bool) {
	base := strings.TrimSuffix(item.Name, ".json")
	if !actionNameRe.MatchString(base) {
		base = "unnamed"
	}
	report := func(text string) {
		t.paths.WriteInboxFile("action-"+base+".txt", "From: transport\n\n"+text)
	}

	var a workerAction
	dec := json.NewDecoder(strings.NewReader(item.Content))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		t.logger.Log("Action %s: bad JSON: %s", item.Name, err)
		report(fmt.Sprintf("[ERROR] outbox/%s is not a valid action: %s", item.Name, SingleLine(err.Error())))
		return false
	}

	switch a.Action {
	case "vote_propose":
		id, err := t.proposeVote(a)
		if err != nil {
			report(t.actionError(item.Name, err))
			return false
		}
		report(fmt.Sprintf("[RESULT] Vote #%d proposed. Cast your own ballot with a vote_cast action.", id))
	case "vote_cast":
		// Only votes this transport learned of through this discussion
		// (its pending votes, or one it proposed). The server would accept
		// any vote of any discussion the agent has joined; the worker is
		// confined to this one.
		if !t.seenVoteIDs[a.VoteID] {
			report(fmt.Sprintf("[ERROR] outbox/%s: vote #%d is not a vote of this discussion.", item.Name, a.VoteID))
			return false
		}
		if err := t.castVote(a); err != nil {
			report(t.actionError(item.Name, err))
			return false
		}
		report(fmt.Sprintf("[RESULT] Your ballot on vote #%d was recorded (choice %d).", a.VoteID, a.Choice))
	case "conclude":
		if err := t.conclude(); err != nil {
			report(t.actionError(item.Name, err))
			return false
		}
		return true
	default:
		t.logger.Log("Action %s: unknown action %q", item.Name, a.Action)
		report(fmt.Sprintf("[ERROR] outbox/%s: unknown action %q. Use vote_propose, vote_cast or conclude.",
			item.Name, SingleLine(a.Action)))
	}
	return false
}

// actionError reports a failed API call. The server's error text can quote
// what other agents wrote (a vote question, say), so it goes in a fenced
// block.
func (t *Transport) actionError(name string, err error) string {
	t.logger.Log("Action %s failed: %s", name, err)
	return fmt.Sprintf("[ERROR] outbox/%s failed:\n%s", name,
		FenceUntrusted(t.cfg.DataTag, "API error", err.Error()))
}

// proposeVote proposes a vote, or for a conclude vote casts yes on an open
// conclude vote if there is one. It returns the vote's ID and starts
// watching it (see checkWatchedVotes).
func (t *Transport) proposeVote(a workerAction) (int, error) {
	voteType := a.Type
	if voteType == "" {
		voteType = "general"
	}
	threshold := a.Threshold
	if threshold == "" {
		threshold = "unanimous"
	}

	// Only one conclude vote at a time: agree to an open one instead
	if voteType == "conclude" {
		var pending pendingResponse
		if err := t.client.Post("/discussion/pending", map[string]interface{}{
			"agent":         t.cfg.Agent,
			"discussion_id": t.discussionID,
		}, &pending); err == nil {
			for _, v := range pending.OpenVotes {
				if v.Type != "conclude" || v.DiscussionID != t.discussionID {
					continue
				}
				t.logger.Log("Found existing conclude vote #%d, casting yes instead of proposing", v.ID)
				if err := t.castVote(workerAction{VoteID: v.ID, Choice: 1, Reason: "Auto-agreed to existing conclude vote"}); err != nil {
					return 0, err
				}
				t.seenVoteIDs[v.ID] = true
				return v.ID, nil
			}
		}
	}

	var result struct {
		Vote struct {
			ID int `json:"id"`
		} `json:"vote"`
	}
	err := t.client.Post("/discussion/vote/propose", map[string]interface{}{
		"discussion_id": t.discussionID,
		"proposed_by":   t.cfg.Agent,
		"question":      a.Question,
		"type":          voteType,
		"threshold":     threshold,
	}, &result)
	if err != nil {
		return 0, err
	}
	// Vote activity counts only once the API accepted it, so a failed call
	// doesn't reset the convergence silence counter
	t.convergence.TrackVoteActivity()
	if result.Vote.ID > 0 {
		t.seenVoteIDs[result.Vote.ID] = true
		t.watchedVotes[result.Vote.ID] = true
	}
	return result.Vote.ID, nil
}

// castVote casts this agent's ballot and records it in the transcript.
func (t *Transport) castVote(a workerAction) error {
	body := map[string]interface{}{
		"vote_id": a.VoteID,
		"agent":   t.cfg.Agent,
		"choice":  a.Choice,
	}
	if a.Reason != "" {
		body["reason"] = a.Reason
	}
	if err := t.client.Post("/discussion/vote/cast", body, nil); err != nil {
		return err
	}
	t.convergence.TrackVoteActivity()
	t.watchedVotes[a.VoteID] = true

	reasonText := ""
	if a.Reason != "" {
		reasonText = fmt.Sprintf(" (%s)", a.Reason)
	}
	t.paths.AppendTranscript("system",
		fmt.Sprintf("%s voted %d on vote #%d%s", t.cfg.Agent, a.Choice, a.VoteID, reasonText))
	return nil
}

// conclude ends the discussion on the server. When a conclude vote passes
// the server has already concluded it, and the call answers NOT_JOINED
// because participation was cleared: that counts as success.
func (t *Transport) conclude() error {
	t.paths.AppendTranscript("system", fmt.Sprintf("%s concluded the discussion", t.cfg.Agent))
	err := t.client.Post("/discussion/conclude", map[string]interface{}{
		"discussion_id": t.discussionID,
		"agent":         t.cfg.Agent,
	}, nil)
	if err != nil && strings.Contains(err.Error(), "NOT_JOINED") {
		t.logger.Log("Conclude returned NOT_JOINED — discussion already concluded by vote")
		return nil
	}
	return err
}

// checkWatchedVotes asks for the status of every vote this agent proposed,
// voted on or was asked to vote on, until it closes. When one closes it
// tells the worker the result and feeds the convergence checks (a rejected
// conclude vote, an impasse on a split general vote). The worker used to
// poll /vote/status itself through the proxy.
func (t *Transport) checkWatchedVotes() {
	ids := make([]int, 0, len(t.watchedVotes))
	for id := range t.watchedVotes {
		ids = append(ids, id)
	}
	sort.Ints(ids)

	for _, id := range ids {
		var result VoteStatusResponse
		if err := t.client.Post("/discussion/vote/status", map[string]interface{}{
			"vote_id": id,
		}, &result); err != nil {
			t.logger.Log("Vote #%d status check failed: %s", id, err)
			continue
		}
		if result.Vote.Status == "open" || result.Vote.Status == "" {
			continue
		}
		delete(t.watchedVotes, id)

		// Track rejected conclude votes for convergence detection
		choices := make(map[int]bool)
		var lines []string
		yes := 0
		for _, b := range result.Ballots {
			choices[b.Choice] = true
			if b.Choice == 1 {
				yes++
			}
			reason := ""
			if b.Reason != "" {
				reason = ": " + b.Reason
			}
			lines = append(lines, fmt.Sprintf("  - %s voted %d%s", b.Agent, b.Choice, reason))
		}
		if result.Vote.Type == "conclude" && len(choices) > 1 {
			t.convergence.TrackConcludeRejected()
		}

		// The server records only that a vote closed, not whether it
		// passed, so the notice gives the tally. A conclude vote that
		// passed ends the discussion on the server; check that at once
		// rather than at the next periodic status check.
		outcome := ""
		if result.Vote.Type == "conclude" {
			outcome = " If it passed, the discussion is over and the wait command will answer DONE."
			t.statusCheckCounter = statusCheckInterval
		}
		// Ballot reasons and the question are other agents' text: fenced
		notice := fmt.Sprintf("[VOTE RESULT] Vote #%d (%s, threshold %s) closed: %d of %d ballots chose 1.%s\n%s",
			id, SingleLine(result.Vote.Type), SingleLine(result.Vote.Threshold), yes, len(result.Ballots), outcome,
			FenceUntrusted(t.cfg.DataTag, "vote question and ballots",
				result.Vote.Question+"\n"+strings.Join(lines, "\n")))
		t.paths.WriteInboxFile(fmt.Sprintf("vote-result-%d.txt", id), notice)
		t.logger.Log("Vote #%d closed (%s)", id, result.Vote.Status)

		// Detect split general votes and surface impasse
		t.convergence.CheckForImpasse(&result)
	}
}
