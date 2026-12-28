package dream

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

// LLM-1324: a sim NPC's relationship file holds impressions only, has a
// word limit, and is never about the NPC itself.

// constableDay is a day of Gideon Marsh, agent zbbs-gideon-marsh, whose log
// names him with his office.
var constableDay = strings.Join([]string{
	"[Monday 13:05 Constable Gideon Marsh] (paid Hannah Boggs 7 coins for fried_meat)",
	`[Monday 13:05 Constable Gideon Marsh] "Goodwife Boggs, has any strange face come to your door?"`,
	`[Monday 13:06 Hannah Boggs] "None that I saw, Constable, and I'd tell you plain."`,
	`[Monday 13:07 Hannah Boggs] "Lewis Walker, your porridge is hot."`,
	`[Monday 13:08 Lewis Walker] "My thanks, Hannah."`,
}, "\n")

// An NPC whose name carries an office is still itself: it gets no file about
// itself, its payments go to the person it paid, and speech to its office is
// speech to it.
func TestOwnNameWithTitleIsSelf(t *testing.T) {
	s := sectionsFor(constableDay, "zbbs-gideon-marsh")
	if s["constable-gideon-marsh"] != nil {
		t.Error("the constable got a section about himself")
	}
	hannah := s["hannah-boggs"]
	if hannah == nil {
		t.Fatal("no section for Hannah")
	}
	equalLines(t, "his payment", hannah.ledger, []string{"[Monday 13:05 Constable Gideon Marsh] (paid Hannah Boggs 7 coins for fried_meat)"})
	if strings.Contains(hannah.said[0], "overheard") {
		t.Errorf("speech to his office labeled: %q", hannah.said[0])
	}
	if !strings.HasSuffix(hannah.said[1], "(overheard — addressed to Lewis Walker)") {
		t.Errorf("third-party speech not labeled: %q", hannah.said[1])
	}

	// To everyone else he is another person, and the title is his.
	s = sectionsFor(constableDay, "zbbs-lewis-walker")
	if s["constable-gideon-marsh"] == nil {
		t.Error("Lewis has no section for the constable")
	}
	if said := s["hannah-boggs"].said[0]; !strings.HasSuffix(said, "(overheard — addressed to Constable Gideon Marsh)") {
		t.Errorf("speech to the constable not labeled for Lewis: %q", said)
	}
}

func TestOwnTitle(t *testing.T) {
	const ledger = " (walked to Well)"
	for _, c := range []struct{ name, log, agent, want string }{
		{"title", "[Monday 13:02 Constable Gideon Marsh]" + ledger, "zbbs-gideon-marsh", "Constable"},
		{"two-word title", "[Monday 13:02 Town Constable Gideon Marsh]" + ledger, "zbbs-gideon-marsh", "Town Constable"},
		{"other letter case", "[Monday 13:02 Constable GIDEON marsh]" + ledger, "zbbs-gideon-marsh", "Constable"},
		{"no title", "[Monday 13:02 Gideon Marsh]" + ledger, "zbbs-gideon-marsh", ""},
		{"someone else's ledger line", "[Monday 13:02 Goodwife Hannah Boggs]" + ledger, "zbbs-gideon-marsh", ""},
		// Speech is headed by whoever spoke, who may only share the name.
		{"speech only", `[Monday 13:02 Mary Anne Hale] "Good day."`, "zbbs-anne-hale", ""},
		{"one-word name", "[Monday 13:02 Goody Anne]" + ledger, "zbbs-anne", "Goody"},
		{"agent with no name", "[Monday 13:02 Goody Anne]" + ledger, "zbbs-", ""},
		{"not a village agent", "[Monday 13:02 My Home Server]" + ledger, "home-server", ""},
	} {
		if got := ownTitle(c.log, c.agent); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// A person whose name ends in the NPC's full name is someone else.
func TestLongerNameIsAnotherPerson(t *testing.T) {
	log := "[Monday 09:00 Anne Hale] (paid Mary Anne Hale 2 coins for bread)\n" + `[Monday 09:01 Mary Anne Hale] "Good day to you."`
	mary := sectionsFor(log, "zbbs-anne-hale")["mary-anne-hale"]
	if mary == nil || len(mary.said) != 1 {
		t.Fatalf("Mary Anne Hale's section: %+v", mary)
	}
	equalLines(t, "payment to her", mary.ledger, []string{"[Monday 09:00 Anne Hale] (paid Mary Anne Hale 2 coins for bread)"})
}

// answerAgents gives one answer per Invoke, in order.
type answerAgents struct {
	answers []virtualagent.InvokeResult
	errs    map[int]error
	opts    []virtualagent.InvokeOptions
	// onCall runs before call n (from 0) is answered.
	onCall func(n int)
}

func (a *answerAgents) Invoke(_ context.Context, _ string, opts virtualagent.InvokeOptions) (*virtualagent.InvokeResult, error) {
	n := len(a.opts)
	a.opts = append(a.opts, opts)
	if a.onCall != nil {
		a.onCall(n)
	}
	if err := a.errs[n]; err != nil {
		return nil, err
	}
	if n >= len(a.answers) {
		return nil, errors.New("an unexpected call to the people writer")
	}
	return &a.answers[n], nil
}

// file is a relationship file of n words, 0 or more than 2.
func file(n int) string {
	if n == 0 {
		return ""
	}
	return "- [2026-12-14]" + strings.Repeat(" word", n-2)
}

func text(s string) virtualagent.InvokeResult {
	return virtualagent.InvokeResult{Text: s, FinishReason: "stop"}
}

func TestImpressionWordLimit(t *testing.T) {
	const limit = maxImpressionWords
	cut := virtualagent.InvokeResult{Text: "cut", Truncated: true, FinishReason: "length"}
	for _, c := range []struct {
		name            string
		existing        int
		answers         []virtualagent.InvokeResult
		impressions     bool
		calls           int
		saved           int // words of the saved file, 0 for none
		tooLong, cutOff bool
	}{
		{"at the limit", 300, []virtualagent.InvokeResult{text(file(limit))}, true, 1, limit, false, false},
		{"second try fits", 300, []virtualagent.InvokeResult{text(file(limit + 1)), text(file(340))}, true, 2, 340, false, false},
		{"both too long", 300, []virtualagent.InvokeResult{text(file(700)), text(file(600))}, true, 2, 0, true, false},
		{"first file, both too long", 0, []virtualagent.InvokeResult{text(file(700)), text(file(600))}, true, 2, 0, true, false},
		{"an old long file still shrinks", 2000, []virtualagent.InvokeResult{text(file(700)), text(file(600))}, true, 2, 600, false, false},
		{"the shorter reply stands", 2000, []virtualagent.InvokeResult{text(file(700)), text(file(900))}, true, 2, 700, false, false},
		{"an old long file does not grow", 2000, []virtualagent.InvokeResult{text(file(2100)), text(file(2050))}, true, 2, 0, true, false},
		{"second try cut off", 2000, []virtualagent.InvokeResult{text(file(700)), cut}, true, 2, 700, false, false},
		{"second try empty", 2000, []virtualagent.InvokeResult{text(file(700)), text("")}, true, 2, 700, false, false},
		{"first try cut off", 300, []virtualagent.InvokeResult{cut}, true, 1, 0, false, true},
		{"companion files have no limit", 300, []virtualagent.InvokeResult{text(file(900))}, false, 1, 900, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &stream{}
			store := &fakeNotes{s: s}
			if c.existing > 0 {
				store.in = map[string]string{"context/people/josiah-thorne": file(c.existing)}
			}
			agents := &answerAgents{answers: c.answers}
			j := &Job{Log: fakeLog{s}, Notes: store, Agents: agents}
			res, err := j.RunPersonContextUpdate(context.Background(), "zbbs-hannah-boggs", DreamAgent{ID: 12, Name: "dream-sim-people"},
				"josiah-thorne", "Josiah Thorne", "x", "2026-12-15", PersonOptions{Impressions: c.impressions})
			if err != nil {
				t.Fatal(err)
			}
			if len(agents.opts) != c.calls {
				t.Errorf("%d calls, want %d", len(agents.opts), c.calls)
			}
			saved := savedWords(s)
			if saved != c.saved || res.Written != (c.saved > 0) {
				t.Errorf("saved %d words (written %v), want %d", saved, res.Written, c.saved)
			}
			if res.TooLong != c.tooLong || res.Truncated != c.cutOff {
				t.Errorf("tooLong %v, truncated %v; want %v, %v", res.TooLong, res.Truncated, c.tooLong, c.cutOff)
			}
			for i, o := range agents.opts {
				if !o.DreamBudget || o.AgentID != 12 || o.Context != "people" {
					t.Errorf("call %d: %+v", i, o)
				}
				if got := strings.Contains(o.UserMessage, "## Your last reply was too long"); got != (i == 1) {
					t.Errorf("call %d: too-long notice %v", i, got)
				}
			}
		})
	}
}

func TestHasImpressionEntry(t *testing.T) {
	for _, c := range []struct {
		name, text string
		want       bool
	}{
		{"summary and entry", "A steady man.\n\n- [2026-12-14] He kept his word.", true},
		{"entry only", "- [2026-12-14] He kept his word.", true},
		{"older file with no dash", "[2026-08-08] A polite drifter.", true},
		{"windows line breaks", "A steady man.\r\n\r\n- [2026-12-14] He kept his word.", true},
		{"indented entry", "A steady man.\n  - [2026-12-14] He kept his word.", true},
		{"a note about the file", "The file is unchanged \u2014 nothing new passed between us.", false},
		{"a question", "I can't return the file unchanged because its text isn't in the input.", false},
		{"a date with no text", "A steady man.\n- [2026-12-14] \nNothing new.", false},
		{"a date inside a sentence", "The entry - [2026-12-14] stays as it was.", false},
		{"empty marker", "(empty \u2014 first encounter)", false},
		{"nothing", "", false},
	} {
		if got := hasImpressionEntry(c.text); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A reply that is not a relationship file does not replace one (LLM-1324).
func TestReplyWithNoEntriesIsNotSaved(t *testing.T) {
	const stray = "The file is unchanged \u2014 nothing new passed between us."
	const undated = "A traveling factor, brisk and fair-spoken."
	for _, c := range []struct {
		name, existing string
		answers        []virtualagent.InvokeResult
		companion      bool
		saved          string
		noEntries      bool
		tooLong        bool
	}{
		{"stray reply, file kept", file(300), []virtualagent.InvokeResult{text(stray)}, false, "", true, false},
		{"stray reply, first meeting", "", []virtualagent.InvokeResult{text("(empty \u2014 first encounter)")}, false, "", true, false},
		{"an undated file returned as it was", undated, []virtualagent.InvokeResult{text(undated)}, false, "", false, false},
		{"an undated file gets its first entry", undated, []virtualagent.InvokeResult{text(file(20))}, false, file(20), false, false},
		{"stray second try, first may be saved", file(2000), []virtualagent.InvokeResult{text(file(700)), text(stray)}, false, file(700), false, false},
		{"stray second try, first too long", file(300), []virtualagent.InvokeResult{text(file(700)), text(stray)}, false, "", false, true},
		{"long stray reply, second try is a file", file(300), []virtualagent.InvokeResult{text(strings.Repeat("word ", 700)), text(file(340))}, false, file(340), false, false},
		{"long stray reply, second try as long", file(2000), []virtualagent.InvokeResult{text(strings.Repeat("word ", 700)), text(file(700))}, false, file(700), false, false},
		{"both tries stray, old long file", file(2000), []virtualagent.InvokeResult{text(strings.Repeat("word ", 700)), text(stray)}, false, "", true, false},
		{"companion files need no entry", file(300), []virtualagent.InvokeResult{text(undated)}, true, undated, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &stream{}
			store := &fakeNotes{s: s}
			if c.existing != "" {
				store.in = map[string]string{"context/people/josiah-thorne": c.existing}
			}
			agents := &answerAgents{answers: c.answers}
			j := &Job{Log: fakeLog{s}, Notes: store, Agents: agents}
			res, err := j.RunPersonContextUpdate(context.Background(), "zbbs-hannah-boggs", DreamAgent{ID: 12, Name: "dream-sim-people"},
				"josiah-thorne", "Josiah Thorne", "x", "2026-12-15", PersonOptions{Impressions: !c.companion})
			if err != nil {
				t.Fatal(err)
			}
			if len(agents.opts) != len(c.answers) {
				t.Errorf("%d calls, want %d", len(agents.opts), len(c.answers))
			}
			saved, logged := "", false
			for _, e := range s.events {
				if e["kind"] == "save" {
					saved = e["content"].(string)
				}
				logged = logged || e["kind"] == "log" && e["action"] == "person-context-no-entries"
			}
			if saved != c.saved || res.Written != (c.saved != "") {
				t.Errorf("saved %q (written %v), want %q", saved, res.Written, c.saved)
			}
			if res.NoEntries != c.noEntries || logged != c.noEntries || res.TooLong != c.tooLong {
				t.Errorf("noEntries %v (logged %v), tooLong %v; want %v, %v", res.NoEntries, logged, res.TooLong, c.noEntries, c.tooLong)
			}
		})
	}
}

// When the note a writer rewrites cannot be read, it is not asked for a new
// one: that would replace the note that is there.
func TestFailedReadOfExistingNoteWritesNothing(t *testing.T) {
	down := errors.New("connection refused")
	agent := &agentRow{name: "zbbs-hannah-boggs", actorID: 1, dreamMode: "sim"}
	writer := DreamAgent{ID: 12, Name: "writer"}
	for _, c := range []struct {
		name, slug string
		run        func(j *Job) error
	}{
		{"relationship file", "context/people/josiah-thorne", func(j *Job) error {
			_, err := j.RunPersonContextUpdate(context.Background(), agent.name, writer, "josiah-thorne", "Josiah Thorne", "x", "2026-12-15", PersonOptions{Impressions: true})
			return err
		}},
		{"soul", "context/soul", func(j *Job) error {
			return j.soulPass(context.Background(), agent, writer, "2026-12-15", "2026-12-15", "a dream")
		}},
		{"learnings", "learnings/2026-12-15-sim-day", func(j *Job) error {
			return j.learningsPass(context.Background(), agent, writer, "the day", agent.name, "", night{chunkDate: "2026-12-15", logDate: "2026-12-15"})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &stream{}
			agents := &answerAgents{answers: []virtualagent.InvokeResult{text(file(20))}}
			j := &Job{Config: storeOf(nil), Log: fakeLog{s}, Agents: agents, Notes: &fakeNotes{s: s, readErr: map[string]error{c.slug: down}}}
			if err := c.run(j); !errors.Is(err, down) {
				t.Errorf("error %v, want the failed read", err)
			}
			if len(agents.opts) != 0 || savedWords(s) != 0 {
				t.Errorf("%d calls and %d words saved, want none", len(agents.opts), savedWords(s))
			}
		})
	}
}

// A second try that fails leaves the first reply, if that may be saved; if
// not, the failure is reported.
func TestSecondTryFails(t *testing.T) {
	for _, c := range []struct {
		name            string
		existing, saved int
		fails           bool
	}{
		{"the first reply shortens an old long file", 2000, 700, false},
		{"the first reply may not be saved", 300, 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &stream{}
			agents := &answerAgents{answers: []virtualagent.InvokeResult{text(file(700))}, errs: map[int]error{1: errors.New("provider timed out")}}
			j := &Job{Log: fakeLog{s}, Agents: agents, Notes: &fakeNotes{s: s, in: map[string]string{"context/people/josiah-thorne": file(c.existing)}}}
			res, err := j.RunPersonContextUpdate(context.Background(), "zbbs-hannah-boggs", DreamAgent{ID: 12, Name: "dream-sim-people"},
				"josiah-thorne", "Josiah Thorne", "x", "2026-12-15", PersonOptions{Impressions: true})
			if (err != nil) != c.fails {
				t.Fatalf("error %v, want one: %v", err, c.fails)
			}
			if got := savedWords(s); got != c.saved {
				t.Errorf("saved %d words, want %d", got, c.saved)
			}
			if err == nil && !res.Written {
				t.Error("not reported as written")
			}
			// Where the first reply is saved, the log is the only report of
			// the failed second try.
			logged := false
			for _, e := range s.events {
				logged = logged || e["kind"] == "log" && e["action"] == "person-context-retry-error"
			}
			if logged == c.fails {
				t.Errorf("retry error logged: %v", logged)
			}
		})
	}
}

// A run cancelled during the second try saves nothing, even when that call
// still answers and the first reply could have been saved.
func TestCancelledDuringSecondTrySavesNothing(t *testing.T) {
	s := &stream{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agents := &answerAgents{answers: []virtualagent.InvokeResult{text(file(700)), text(file(300))}, onCall: func(n int) {
		if n == 1 {
			cancel()
		}
	}}
	j := &Job{Log: fakeLog{s}, Agents: agents, Notes: &fakeNotes{s: s, in: map[string]string{"context/people/josiah-thorne": file(2000)}}}
	_, err := j.RunPersonContextUpdate(ctx, "zbbs-hannah-boggs", DreamAgent{ID: 12, Name: "dream-sim-people"},
		"josiah-thorne", "Josiah Thorne", "x", "2026-12-15", PersonOptions{Impressions: true})
	if !errors.Is(err, context.Canceled) || savedWords(s) != 0 || len(agents.opts) != 2 {
		t.Errorf("error %v, %d words saved, %d calls", err, savedWords(s), len(agents.opts))
	}
}

// savedWords is the length of the last saved file, 0 when none was saved.
func savedWords(s *stream) int {
	n := 0
	for _, e := range s.events {
		if e["kind"] == "save" {
			n = wordCount(e["content"].(string))
		}
	}
	return n
}

// The budget can run out between the two tries. The whole pass then stops:
// no save, and no call for the next person.
func TestBudgetSpentOnSecondTryStopsThePass(t *testing.T) {
	s := &stream{}
	agents := &answerAgents{
		answers: []virtualagent.InvokeResult{text(file(700)), text("unused"), text(file(10))},
		errs:    map[int]error{1: &virtualagent.OverCostLimitError{Agent: "dream-sim-people", Reason: "Daily dream_daily_budget exceeded"}},
	}
	j := &Job{Config: storeOf(nil), Log: fakeLog{s}, Agents: agents,
		Notes: &fakeNotes{s: s, in: map[string]string{"context/people/hannah-boggs": file(2000)}}}
	agent := &agentRow{name: "zbbs-gideon-marsh", actorID: 1, dreamMode: "sim"}
	complete := j.peoplePass(context.Background(), agent, DreamAgent{ID: 12, Name: "dream-sim-people"}, constableDay, agent.name, "", night{chunkDate: "2026-12-15", logDate: "2026-12-15"})
	if complete || !j.budgetSpent.Load() {
		t.Errorf("complete %v, budget spent %v", complete, j.budgetSpent.Load())
	}
	if len(agents.opts) != 2 || savedWords(s) != 0 {
		t.Errorf("%d calls and %d words saved, want 2 and none", len(agents.opts), savedWords(s))
	}
}

// The pass sets the sim options: impressions, and the NPC's own title.
func TestPeoplePassSimOptions(t *testing.T) {
	for mode, want := range map[string]bool{"sim": true, "companion": false} {
		s := &stream{}
		agents := &answerAgents{answers: []virtualagent.InvokeResult{text(file(10)), text(file(11))}}
		j := &Job{Config: storeOf(nil), Log: fakeLog{s}, Agents: agents, Notes: &fakeNotes{s: s}}
		agent := &agentRow{name: "zbbs-gideon-marsh", actorID: 1, dreamMode: mode}
		if !j.peoplePass(context.Background(), agent, DreamAgent{ID: 12, Name: "writer"}, constableDay, agent.name, "", night{chunkDate: "2026-12-15", logDate: "2026-12-15"}) || len(agents.opts) != 2 {
			t.Fatalf("%s: %d calls", mode, len(agents.opts))
		}
		if got := strings.Contains(agents.opts[0].UserMessage, "You are Constable Gideon Marsh, and this file is about Hannah Boggs."); got != want {
			t.Errorf("%s: impressions message %v, want %v", mode, got, want)
		}
	}
}

// The rule on the NPC's own questions (LLM-1324): only a sim NPC's message has it.
const ownQuestionsRule = "Leave out your own questions to this person"

// The same rule for the person's questions and renewed promises (LLM-1403).
const repeatMattersRule = "a question they ask you again"

// A sim NPC's message names the NPC and the person and asks for no
// dealings; a companion's message keeps the ledger rules.
func TestImpressionsMessage(t *testing.T) {
	m := personMessage{selfLabel: "zbbs-gideon-marsh", display: "Hannah Boggs", today: "2026-12-15", said: "x", impressions: true}
	msg := buildPersonUserMessage(m)
	if !strings.Contains(msg, "You are Gideon Marsh, and this file is about Hannah Boggs.") || !strings.Contains(msg, "No sums, prices, wages") ||
		!strings.Contains(msg, ownQuestionsRule) || !strings.Contains(msg, repeatMattersRule) || strings.Contains(msg, ledgerPrecedenceDirective) {
		t.Errorf("sim message: %q", msg)
	}
	m.selfTitle = "Constable"
	if msg := buildPersonUserMessage(m); !strings.Contains(msg, `You are Constable Gideon Marsh, and this file is about Hannah Boggs. Where the text above says "Gideon Marsh", "Constable" or "the Constable", it means you: write "I" and "me".`) {
		t.Errorf("titled sim message: %q", msg)
	}
	m.impressions = false
	if msg := buildPersonUserMessage(m); !strings.HasSuffix(msg, ledgerPrecedenceDirective) || strings.Contains(msg, "You are Gideon Marsh") ||
		strings.Contains(msg, ownQuestionsRule) || strings.Contains(msg, repeatMattersRule) {
		t.Errorf("companion message: %q", msg)
	}
}
