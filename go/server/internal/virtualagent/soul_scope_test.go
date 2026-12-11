package virtualagent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

// privateSoul stands for a soul the dream wrote from one correspondent's
// mail before LLM-1298, or one left when an agent changed modes.
const privateSoul = "PRIVATE-SOUL-MARKER: alice's plans, told to me in confidence."

// withDreamMode returns a copy of the scenario's rows with the load-agent
// row's dream_mode set (nil for SQL NULL).
func withDreamMode(t *testing.T, rows map[string]json.RawMessage, mode any) map[string]json.RawMessage {
	t.Helper()
	v, err := jsutil.Parse(rows["load-agent"])
	if err != nil {
		t.Fatal(err)
	}
	v.([]any)[0].(*jsutil.Object).Set("dream_mode", mode)
	out := map[string]json.RawMessage{}
	for k, raw := range rows {
		out[k] = raw
	}
	out["load-agent"] = json.RawMessage(jsutil.Marshal(v))
	return out
}

// soulSeen reports whether the private soul reached a provider call or a
// saved note, and whether the soul note was read at all.
func soulSeen(r *recorder) (inPrompt, read bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.calls {
		for _, p := range []*string{c.System.Text, c.System.Static, c.System.Dynamic} {
			if p != nil && strings.Contains(*p, "PRIVATE-SOUL-MARKER") {
				inPrompt = true
			}
		}
		if strings.Contains(c.User, "PRIVATE-SOUL-MARKER") {
			inPrompt = true
		}
	}
	for _, n := range r.notes {
		if strings.Contains(string(n.Content), "PRIVATE-SOUL-MARKER") {
			inPrompt = true
		}
	}
	for _, rd := range r.reads {
		if rd.Slug == "context/soul" {
			read = true
		}
	}
	return inPrompt, read
}

// A soul already in a virtual agent's namespace never reaches a reply
// unless the agent is a village NPC (dream_mode sim): the dream built it
// from every correspondent's transcripts (LLM-1298). Mail and direct chat
// both go through loadSoul; discussion uses the same call.
func TestOldSoulStaysOutOfRepliesOutsideTheVillage(t *testing.T) {
	old := localZone
	localZone = time.UTC
	defer func() { localZone = old }()

	modes := []struct {
		mode     any
		wantSoul bool
	}{
		{"companion", false}, {"technical", false}, {"none", false}, {nil, false}, {"sim", true},
	}

	mailGolden, mailIndex := loadMailGoldens(t), -1
	for i := range mailGolden.Mail {
		if mailGolden.Mail[i].Name == "happy path" {
			mailIndex = i
		}
	}
	chatGolden, chatIndex := loadChatGoldens(t), -1
	for i := range chatGolden.Chat {
		if chatGolden.Chat[i].Name == "companion with rag and history" {
			chatIndex = i
		}
	}
	if mailIndex < 0 || chatIndex < 0 {
		t.Fatalf("golden cases not found: mail %d, chat %d", mailIndex, chatIndex)
	}

	for _, m := range modes {
		name, _ := m.mode.(string)
		if name == "" {
			name = "null"
		}
		t.Run("mail/"+name, func(t *testing.T) {
			c := mailGolden.Mail[mailIndex]
			c.Rows = withDreamMode(t, c.Rows, m.mode)
			c.NotesIn = map[string]string{"context/soul": privateSoul}
			s, r := newService(t, &c.scenario)
			if err := s.HandleDirectMail(context.Background(), c.Agent, c.From, c.MailID); err != nil {
				t.Fatalf("mail: %v", err)
			}
			if inPrompt, read := soulSeen(r); inPrompt != m.wantSoul || read != m.wantSoul {
				t.Errorf("soul in prompt %v, read %v; want %v", inPrompt, read, m.wantSoul)
			}
		})
		t.Run("chat/"+name, func(t *testing.T) {
			c := chatGolden.Chat[chatIndex]
			c.Rows = withDreamMode(t, c.Rows, m.mode)
			c.NotesIn = map[string]string{"context/soul": privateSoul}
			s, r := newChatService(t, &c)
			for _, in := range c.Inputs {
				if _, err := s.HandleDirectChat(context.Background(), directChatFrom(t, in)); err != nil {
					t.Fatalf("chat: %v", err)
				}
			}
			// The transcript save runs detached; let it land before reading.
			time.Sleep(50 * time.Millisecond)
			if inPrompt, read := soulSeen(r); inPrompt != m.wantSoul || read != m.wantSoul {
				t.Errorf("soul in prompt %v, read %v; want %v", inPrompt, read, m.wantSoul)
			}
		})
	}
}
