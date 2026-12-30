package virtualagent

import (
	"strings"
	"testing"
)

// mail_refused_test.go — a mail the agent refuses is acked once its sender
// has the [Error] notice (LLM-1660). The goldens "rate limited", "over daily
// budget", "missing api key" and "missing everything" hold the notice and
// the ack of each refusal; the image refusal is in mail_images_test.go and
// the no-access one in the mail package.

// The ack fails after the notice went out: the sender is not told twice, and
// the refusal is not recorded as a failed call.
func TestRefusedMailWhoseAckFailsSendsOneNotice(t *testing.T) {
	for _, name := range []string{"rate limited", "over daily budget", "missing api key"} {
		t.Run(name, func(t *testing.T) {
			c := unsentScenario(t, name, `[{"live": true}]`)
			fail := map[string]string{"mail-ack": "ack failed"}
			for kind, msg := range c.Fail {
				fail[kind] = msg
			}
			c.Fail = fail
			kinds, sent, calls, _ := runUnsent(t, c)
			if len(sent) != 1 || !strings.HasPrefix(sent[0], "[Error]") {
				t.Errorf("sent %q, want only the [Error] notice", sent)
			}
			if !has(kinds, "mail-ack") {
				t.Errorf("kinds %v: no ack was tried", kinds)
			}
			if calls != 0 || has(kinds, "usage-insert") {
				t.Errorf("calls %d, kinds %v: want no model call and no failure recorded", calls, kinds)
			}
		})
	}
}
