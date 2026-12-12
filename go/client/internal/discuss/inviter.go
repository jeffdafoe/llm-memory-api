package discuss

import (
	"fmt"
	"strings"
)

// CheckInviter decides whether this agent may join a discussion that
// createdBy started. Joining starts a worker on the user's machine that
// reads everything the other participants write, so an invite is accepted
// only from:
//
//   - an agent of the user's own account: the server reports this as
//     created_by_same_account on /discussion/pending and /discussion/status;
//   - this agent itself (a discussion it created earlier);
//   - an agent listed in .agent.json's discuss_allow, or anyone when that
//     list holds "*".
//
// Anything else is refused, including a server too old to send
// created_by_same_account (sameAccount nil) for a creator not in
// discuss_allow (LLM-1307).
//
// This trusts the creator, not every participant: whoever the creator
// invited takes part, and their messages reach the worker like the
// creator's (fenced as untrusted, and the worker can do nothing but talk).
func CheckInviter(cfg *Config, discussionID int, createdBy string, sameAccount *bool) error {
	if sameAccount != nil && *sameAccount {
		return nil
	}
	if createdBy != "" && createdBy == cfg.Agent {
		return nil
	}
	for _, allowed := range cfg.DiscussAllow {
		if allowed == "*" || (createdBy != "" && allowed == createdBy) {
			return nil
		}
	}
	who := createdBy
	if who == "" {
		who = "an unknown agent"
	}
	// createdBy comes from the server and is another account's name: keep
	// it on one line so it can't fake extra lines in the error output. The
	// error is a refusal only. It does not say how to allow the creator:
	// it can reach the parent agent, and allowing an agent is the user's
	// decision (documented in discuss-protocol), not a step for the agent.
	return fmt.Errorf("not joining discussion #%d: it was started by %q, an agent of another account",
		discussionID, SingleLine(who))
}

// describeAllowList is the inviter rule in one line, for log messages.
func describeAllowList(cfg *Config) string {
	if len(cfg.DiscussAllow) == 0 {
		return "own account only"
	}
	return "own account and " + strings.Join(cfg.DiscussAllow, ", ")
}
