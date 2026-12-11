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

// withDreamMode returns raw (a load-agent answer: an array of agent rows)
// with each row's dream_mode set (nil for SQL NULL).
func withDreamMode(t *testing.T, raw json.RawMessage, mode any) json.RawMessage {
	t.Helper()
	v, err := jsutil.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range v.([]any) {
		row.(*jsutil.Object).Set("dream_mode", mode)
	}
	return json.RawMessage(jsutil.Marshal(v))
}

// copyRows copies a scenario's rows, so a subtest's edit stays its own.
func copyRows(rows map[string]json.RawMessage) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for k, raw := range rows {
		out[k] = raw
	}
	return out
}

// waitForNotes waits until the recorder holds n saved notes. A chat or
// discussion transcript is saved by detached work after the reply returns;
// reading the notes before it lands would check nothing.
func waitForNotes(t *testing.T, r *recorder, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		got := len(r.notes)
		r.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d notes saved, want %d", got, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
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
// and discussion all go through loadSoul.
func TestOldSoulStaysOutOfRepliesOutsideTheVillage(t *testing.T) {
	old := localZone
	localZone = time.UTC
	defer func() { localZone = old }()

	modes := []struct {
		mode     any
		wantSoul bool
	}{
		{"companion", false}, {"technical", false}, {"none", false}, {"sim-shared", false}, {nil, false}, {"sim", true},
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
	discussionGolden, discussionIndex := loadDiscussionGoldens(t), -1
	for i := range discussionGolden.Scenarios {
		if discussionGolden.Scenarios[i].Name == "context and recall" {
			discussionIndex = i
		}
	}
	if mailIndex < 0 || chatIndex < 0 || discussionIndex < 0 {
		t.Fatalf("golden cases not found: mail %d, chat %d, discussion %d", mailIndex, chatIndex, discussionIndex)
	}

	for _, m := range modes {
		name, _ := m.mode.(string)
		if name == "" {
			name = "null"
		}
		t.Run("mail/"+name, func(t *testing.T) {
			c := mailGolden.Mail[mailIndex]
			c.Rows = copyRows(c.Rows)
			c.Rows["load-agent"] = withDreamMode(t, c.Rows["load-agent"], m.mode)
			c.NotesIn = map[string]string{"context/soul": privateSoul}
			s, r := newService(t, &c.scenario)
			if err := s.HandleDirectMail(context.Background(), c.Agent, c.From, c.MailID); err != nil {
				t.Fatalf("mail: %v", err)
			}
			waitForNotes(t, r, len(c.Notes))
			if inPrompt, read := soulSeen(r); inPrompt != m.wantSoul || read != m.wantSoul {
				t.Errorf("soul in prompt %v, read %v; want %v", inPrompt, read, m.wantSoul)
			}
		})
		t.Run("chat/"+name, func(t *testing.T) {
			c := chatGolden.Chat[chatIndex]
			c.Rows = copyRows(c.Rows)
			c.Rows["load-agent"] = withDreamMode(t, c.Rows["load-agent"], m.mode)
			c.NotesIn = map[string]string{"context/soul": privateSoul}
			s, r := newChatService(t, &c)
			for _, in := range c.Inputs {
				if _, err := s.HandleDirectChat(context.Background(), directChatFrom(t, in)); err != nil {
					t.Fatalf("chat: %v", err)
				}
			}
			waitForNotes(t, r, len(c.Notes))
			if inPrompt, read := soulSeen(r); inPrompt != m.wantSoul || read != m.wantSoul {
				t.Errorf("soul in prompt %v, read %v; want %v", inPrompt, read, m.wantSoul)
			}
		})
		t.Run("discussion/"+name, func(t *testing.T) {
			c := discussionGolden.Scenarios[discussionIndex]
			byName := map[string]json.RawMessage{}
			for agent, raw := range c.RowsBy["load-agent"] {
				byName[agent] = withDreamMode(t, raw, m.mode)
			}
			c.RowsBy = map[string]map[string]json.RawMessage{}
			for kind, rows := range discussionGolden.Scenarios[discussionIndex].RowsBy {
				c.RowsBy[kind] = rows
			}
			c.RowsBy["load-agent"] = byName
			c.NotesIn = map[string]string{"context/soul": privateSoul}
			s, r := newDiscussionService(t, &c)
			runDiscussion(t, s, r, &c)
			waitForNotes(t, r, len(c.Notes))
			if inPrompt, read := soulSeen(r); inPrompt != m.wantSoul || read != m.wantSoul {
				t.Errorf("soul in prompt %v, read %v; want %v", inPrompt, read, m.wantSoul)
			}
		})
	}
}
