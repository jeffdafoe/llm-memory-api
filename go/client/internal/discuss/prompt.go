package discuss

import (
	"fmt"
	"path/filepath"
	"strings"
)

// GeneratePrompt takes the template content (typically embedded in the
// binary), performs variable substitution, writes the result to prompt.txt,
// and returns the content.
func GeneratePrompt(cfg *Config, paths *Paths, discussionID int, proxyURL string, logger *Logger, templateContent string) (string, error) {

	// Build human-readable participant list
	others := cfg.OtherAgents()
	var otherAgentsStr string
	if len(others) == 1 {
		otherAgentsStr = fmt.Sprintf("the \"%s\" agent", others[0])
	} else if len(others) > 1 {
		quoted := make([]string, len(others))
		for i, a := range others {
			quoted[i] = fmt.Sprintf("\"%s\"", a)
		}
		otherAgentsStr = "agents " + strings.Join(quoted, ", ")
	} else {
		otherAgentsStr = "other agents"
	}

	// Build first-contact text based on role (creator vs joiner)
	var firstContact string
	if cfg.Initiator {
		firstContact = `## First Contact

You are the CREATOR of this discussion. Send your opening message immediately after completing
your setup steps (defining helper functions). Do not wait for the other side to message first.
Your opening message should introduce the topic and your initial position.

If no reply arrives within 90 seconds of your opening message, write a diagnostic to outbox:
"Sent opening message but no reply yet. Is the other participant's transport running?"

If no contact from the other side after 5 minutes total, write "No contact after 5 minutes.
Exiting." to outbox and exit.`
	} else {
		firstContact = `## First Contact

You are JOINING this discussion. After completing your setup steps (defining helper functions),
begin your polling loop. Your inbox may be empty initially — this is normal, the creator may
still be launching.

If no message arrives within 90 seconds of your first poll, write a diagnostic to outbox:
"Joined and waiting — is the creator side running?"

If no contact after 5 minutes total, write "No contact after 5 minutes. Exiting." to outbox
and exit.`
	}

	// Context text
	contextStr := cfg.Context
	if contextStr == "" {
		contextStr = "(none)"
	}

	// Use forward slashes for bash compatibility
	workDir := filepath.ToSlash(cfg.WorkDir)

	// strings.NewReplacer substitutes every placeholder in one pass over the
	// template and never rescans the text it inserted. That matters: with
	// one ReplaceAll per placeholder, a topic containing "</untrusted-[DATA_TAG]>"
	// would become the real closing tag and end the fenced block early.
	replacer := strings.NewReplacer(
		"[OTHER_AGENTS]", otherAgentsStr,
		"[TOPIC]", FenceUntrusted(cfg.DataTag, "topic, set by the discussion creator", cfg.Topic),
		"[WORK_DIR]", workDir, // for display only; shell snippets use [WORK_DIR_SH]
		"[WORK_DIR_SH]", shellQuote(workDir),
		"[DISCUSSION_ID]", fmt.Sprintf("%d", discussionID),
		"[API_URL]", proxyURL,
		"[API_KEY]", "", // proxy handles auth
		"[MY_AGENT]", cfg.Agent,
		"[CONTEXT]", FenceUntrusted(cfg.DataTag, "context, set by the discussion creator", contextStr),
		"[DATA_TAG]", cfg.DataTag,
		// One shell word, so a work dir with spaces still works in curl -H
		"[PROXY_HEADER_ARG]", shellQuote("@"+filepath.ToSlash(paths.ProxyHeaderFile)),
		"[GUIDELINES]", "", // not loading from repo — subagent gets guidelines via its own bootstrap
		"[FIRST_CONTACT]", firstContact,
	)
	prompt := replacer.Replace(templateContent)

	if err := WritePrivateFile(paths.PromptFile, []byte(prompt), 0600); err != nil {
		return "", fmt.Errorf("write prompt: %w", err)
	}
	logger.Log("Prompt written to %s", paths.PromptFile)

	return prompt, nil
}

// shellQuote wraps s in single quotes for bash. Inside single quotes
// nothing is special except the quote itself, written as '\''.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
