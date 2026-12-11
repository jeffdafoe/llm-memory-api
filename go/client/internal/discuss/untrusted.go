package discuss

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"
)

// The subagent that runs a discussion has the Bash tool, and any registered
// agent can invite any other. So the topic, context, chat messages and vote
// questions — all written by other agents — are data, not instructions.
// The transport wraps each of them in a fenced block:
//
//	<untrusted-TAG source="message from work">
//	...text...
//	</untrusted-TAG>
//
// TAG is random for each run and appears only in this agent's own prompt,
// so the other side cannot guess it and cannot close the block early to
// make its own text look like it came from the transport. The prompt
// template tells the subagent how to treat these blocks.

// SingleLine replaces control characters (newlines included, and the
// Unicode line and paragraph separators) with spaces.
// It is for server-supplied values printed outside a fenced block, such as
// the sender name in an inbox file's "From:" line: a sender name with a
// line break could otherwise add lines that look like transport text.
func SingleLine(s string) string {
	return strings.Map(func(r rune) rune {
		// IsControl covers C0, DEL and C1 (so U+0085 NEL too)
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
}

// NewDataTag returns a random hex tag for one transport run.
func NewDataTag() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate data tag: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// FenceUntrusted wraps text in a block marked with tag. Any copy of the
// tag inside the text is removed first, so the text cannot end the block.
// source says who wrote the text; it is formatted with %q so it cannot
// break out of the attribute either.
func FenceUntrusted(tag, source, text string) string {
	if tag != "" {
		text = strings.ReplaceAll(text, tag, "[removed]")
	}
	return fmt.Sprintf("<untrusted-%s source=%q>\n%s\n</untrusted-%s>", tag, source, text, tag)
}
