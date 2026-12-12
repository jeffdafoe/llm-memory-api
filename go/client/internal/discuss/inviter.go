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
	// it on one line so it can't fake extra lines in the error output.
	return fmt.Errorf("discussion #%d was started by %q, which is not one of your account's agents. "+
		"To join it, add %q to \"discuss_allow\" in .agent.json", discussionID, SingleLine(who), SingleLine(who))
}

// describeAllowList is the inviter rule in one line, for log messages.
func describeAllowList(cfg *Config) string {
	if len(cfg.DiscussAllow) == 0 {
		return "own account only"
	}
	return "own account and " + strings.Join(cfg.DiscussAllow, ", ")
}
