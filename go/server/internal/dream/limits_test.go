package dream

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

// optsAgents records every Invoke's agent name and options and answers
// each with a short text.
type optsAgents struct {
	names []string
	opts  []virtualagent.InvokeOptions
}

func (a *optsAgents) Invoke(_ context.Context, agent string, opts virtualagent.InvokeOptions) (*virtualagent.InvokeResult, error) {
	a.names = append(a.names, agent)
	a.opts = append(a.opts, opts)
	return &virtualagent.InvokeResult{Text: "# Day\n\nA quiet day.", FinishReason: "stop"}, nil
}

// runCappedChunk runs one sim chunk whose log has five speakers, with the
// given config, and returns what was sent to the writers.
func runCappedChunk(t *testing.T, cfg map[string]string) *optsAgents {
	t.Helper()
	var lines []string
	for _, who := range []string{"Bea", "Cal", "Dot", "Eli", "Fay"} {
		lines = append(lines, `[Monday 09:00 `+who+`] "I want bread"`)
	}
	db := &routeDB{chunk: func(int) ([][]any, error) {
		return [][]any{{"conversations/x", strings.Join(lines, "\n"), testNow}}, nil
	}}
	s := &stream{}
	agents := &optsAgents{}
	j := &Job{DB: db, Config: storeOf(cfg), Log: fakeLog{s}, Notes: &fakeNotes{s: s}, Agents: agents}
	agent := &agentRow{name: "npc", actorID: 1, dreamMode: "sim", dreamSource: "conversation"}
	names := agentNames{
		dream:  DreamAgent{ID: 11, Name: "dream-writer"},
		people: DreamAgent{ID: 12, Name: "people-writer"},
	}
	if _, err := j.processChunk(context.Background(), agent, names,
		chunk{from: testNow.Add(-time.Hour), to: testNow}, scope{selfName: "npc"}); err != nil {
		t.Fatal(err)
	}
	return agents
}

// Every dream-job call loads its writer by id and carries the shared
// dream budget (LLM-1286).
func TestDreamCallsUseIDAndBudget(t *testing.T) {
	agents := runCappedChunk(t, nil)
	if len(agents.opts) < 2 {
		t.Fatalf("got %d calls, want the dream and the people calls", len(agents.opts))
	}
	for i, o := range agents.opts {
		wantID := 12
		if o.Context == "dream" {
			wantID = 11
		}
		if o.AgentID != wantID {
			t.Errorf("call %d (%s, %s): AgentID %d, want %d", i, agents.names[i], o.Context, o.AgentID, wantID)
		}
		if !o.DreamBudget {
			t.Errorf("call %d (%s): no shared dream budget", i, o.Context)
		}
	}
}

// The people cap bounds the people-writer calls of a day.
func TestDreamPeopleCap(t *testing.T) {
	count := func(a *optsAgents) int {
		n := 0
		for _, o := range a.opts {
			if o.Context == "people" {
				n++
			}
		}
		return n
	}
	if n := count(runCappedChunk(t, nil)); n != 5 {
		t.Fatalf("uncapped: %d people calls, want 5", n)
	}
	if n := count(runCappedChunk(t, map[string]string{"dream_max_people_per_chunk": "2"})); n != 2 {
		t.Fatalf("capped at 2: %d people calls", n)
	}
	if n := count(runCappedChunk(t, map[string]string{"dream_max_people_per_chunk": "0"})); n != 5 {
		t.Fatalf("0 is no cap: %d people calls, want 5", n)
	}
}

// The log cap bounds what the dream writer is sent.
func TestDreamLogCap(t *testing.T) {
	agents := runCappedChunk(t, map[string]string{"dream_max_log_chars": "60"})
	msg := agents.opts[0].UserMessage
	if strings.Contains(msg, "Cal") || !strings.Contains(msg, "Bea") {
		t.Fatalf("log not cut at the first line:\n%s", msg)
	}
}

func TestCapLog(t *testing.T) {
	if out, cut := capLog("abc\ndef", 0); cut || out != "abc\ndef" {
		t.Errorf("0 cut: %q", out)
	}
	if out, cut := capLog("abc\ndef", 7); cut || out != "abc\ndef" {
		t.Errorf("at the limit: %q", out)
	}
	if out, cut := capLog("abc\ndefgh", 6); !cut || out != "abc" {
		t.Errorf("cut at the line break: %q", out)
	}
	if out, cut := capLog("ééééé", 3); !cut || out != "ééé" {
		t.Errorf("no line break, multibyte: %q", out)
	}
}

func TestCapPeople(t *testing.T) {
	mk := func(slug string, n int) *personSection {
		return &personSection{slug: slug, said: make([]string, n)}
	}
	in := []*personSection{mk("a", 1), mk("b", 3), mk("c", 1), mk("d", 2)}
	var got []string
	for _, s := range capPeople(in, 2) {
		got = append(got, s.slug)
	}
	if strings.Join(got, ",") != "b,d" {
		t.Fatalf("got %v, want the two with the most lines in first-seen order", got)
	}
}
