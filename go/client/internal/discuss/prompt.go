package discuss

import (
	"fmt"
	"path/filepath"
	"strings"
)

// TopicFileName is the inbox file that carries the topic and context.
const TopicFileName = "000-topic.txt"

// GeneratePrompt takes the template content (typically embedded in the
// binary), performs variable substitution, writes the result to prompt.txt,
// and returns the content. nextCmd is the worker's `discuss next` command
// (NextCommand), the only shell command its agent hook allows.
//
// The prompt holds no text written by other agents. The topic and context,
// set by the discussion's creator, go to the inbox as TopicFileName, so the
// worker gets them from its first `discuss next`, which hands over nothing
// unless the discuss-worker hook is active. The parent agent, which copies
// the prompt into the Agent call, never sees them either.
func GeneratePrompt(cfg *Config, paths *Paths, discussionID int, nextCmd string, logger *Logger, templateContent string) (string, error) {
	contextText := cfg.Context
	if contextText == "" {
		contextText = "(none)"
	}
	topic := fmt.Sprintf("From: transport\n\n[TOPIC] The discussion topic and context, set by the discussion's creator:\n\n%s\n\n%s",
		FenceUntrusted(cfg.DataTag, "topic, set by the discussion creator", cfg.Topic),
		FenceUntrusted(cfg.DataTag, "context, set by the discussion creator", contextText))
	if err := paths.WriteInboxFile(TopicFileName, topic); err != nil {
		return "", fmt.Errorf("write topic: %w", err)
	}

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

You are the CREATOR of this discussion. Run the wait command once to get the topic and context,
then send your opening message right away. Do not wait for the other side to message first.
Your opening message should introduce the topic and your initial position.

If no reply arrives within 90 seconds of your opening message, write a diagnostic to outbox:
"Sent opening message but no reply yet. Is the other participant's transport running?"

If no contact from the other side after 5 minutes total, write "No contact after 5 minutes.
Exiting." to outbox and exit.`
	} else {
		firstContact = `## First Contact

You are JOINING this discussion. Begin your loop right away: the first wait gives you the topic
and context. Later waits may return nothing at first; this is normal, the creator may still be
launching.

If no message arrives within 90 seconds of your first wait, write a diagnostic to outbox:
"Joined and waiting — is the creator side running?"

If no contact after 5 minutes total, write "No contact after 5 minutes. Exiting." to outbox
and exit.`
	}

	// Forward slashes: the Write tool takes them on every platform
	workDir := filepath.ToSlash(cfg.WorkDir)

	// strings.NewReplacer substitutes every placeholder in one pass over the
	// template and never rescans the text it inserted. That matters: with
	// one ReplaceAll per placeholder, a topic containing "</untrusted-[DATA_TAG]>"
	// would become the real closing tag and end the fenced block early.
	replacer := strings.NewReplacer(
		"[OTHER_AGENTS]", otherAgentsStr,
		"[WORK_DIR]", workDir,
		// The worker's own directory for this run (outbox, result.md)
		"[WORKER_DIR]", filepath.ToSlash(paths.WorkerDir),
		"[NEXT_CMD]", nextCmd,
		"[DISCUSSION_ID]", fmt.Sprintf("%d", discussionID),
		"[MY_AGENT]", cfg.Agent,
		"[DATA_TAG]", cfg.DataTag,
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
// nothing is special except the quote itself, written as '\”.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
