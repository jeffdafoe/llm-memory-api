package dream

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

// optsAgents records every Invoke's agent name and options and answers
// each with a short text; past budgetCalls answers (when set) it refuses
// as the dream budget does.
type optsAgents struct {
	names       []string
	opts        []virtualagent.InvokeOptions
	budgetCalls int
}

func (a *optsAgents) Invoke(_ context.Context, agent string, opts virtualagent.InvokeOptions) (*virtualagent.InvokeResult, error) {
	a.names = append(a.names, agent)
	a.opts = append(a.opts, opts)
	if a.budgetCalls > 0 && len(a.opts) > a.budgetCalls {
		return nil, &virtualagent.OverCostLimitError{Agent: agent, Reason: "Daily dream_daily_budget exceeded"}
	}
	return &virtualagent.InvokeResult{Text: "# Day\n\nA quiet day.", FinishReason: "stop"}, nil
}

// runCappedChunk runs one sim chunk whose log has five speakers, with the
// given config, and returns what was sent to the writers.
func runCappedChunk(t *testing.T, cfg map[string]string) *optsAgents {
	t.Helper()
	agents, _, _ := runChunkWith(t, cfg, &optsAgents{})
	return agents
}

func runChunkWith(t *testing.T, cfg map[string]string, agents *optsAgents) (*optsAgents, *Job, logger.Fields) {
	t.Helper()
	var lines []string
	for _, who := range []string{"Bea", "Cal", "Dot", "Eli", "Fay"} {
		lines = append(lines, `[Monday 09:00 `+who+`] "I want bread"`)
	}
	db := &routeDB{chunk: func(int) ([][]any, error) {
		return [][]any{{"conversations/x", strings.Join(lines, "\n"), testNow}}, nil
	}}
	s := &stream{}
	j := &Job{DB: db, Config: storeOf(cfg), Log: fakeLog{s}, Notes: &fakeNotes{s: s}, Agents: agents}
	agent := &agentRow{name: "npc", actorID: 1, dreamMode: "sim", dreamSource: "conversation"}
	names := agentNames{
		dream:  DreamAgent{ID: 11, Name: "dream-writer"},
		people: DreamAgent{ID: 12, Name: "people-writer"},
	}
	names.learnings = DreamAgent{ID: 13, Name: "learnings-writer"}
	r, err := j.processChunk(context.Background(), agent, names,
		chunk{from: testNow.Add(-time.Hour), to: testNow}, scope{selfName: "npc"})
	if err != nil {
		t.Fatal(err)
	}
	return agents, j, r
}

// The budget runs out right after the dream is saved: the people pass
// stops at its first refusal, the learnings pass is not called, and the
// chunk reports itself partial with the passes it dropped.
func TestDreamBudgetSpentAfterDream(t *testing.T) {
	agents, j, r := runChunkWith(t, nil, &optsAgents{budgetCalls: 1})
	if len(agents.opts) != 2 || agents.opts[1].Context != "people" {
		t.Fatalf("calls %v, want the dream and one refused people call", agents.names)
	}
	if !j.budgetSpent.Load() {
		t.Fatal("budget not marked spent")
	}
	if p, _ := get(r, "partial"); p != true {
		t.Fatalf("result %v, want partial", r)
	}
	if d, _ := get(r, "droppedPasses"); strings.Join(d.([]string), ",") != "people,learnings" {
		t.Fatalf("dropped %v, want people,learnings", d)
	}
}

// Once the budget is spent, the chunk loop starts no more days and moves
// no cursor.
func TestDreamBudgetStopsChunkLoop(t *testing.T) {
	s := &stream{}
	agents := &optsAgents{}
	j := &Job{DB: &routeDB{}, Config: storeOf(map[string]string{"dream_interchunk_delay": "0"}), Log: fakeLog{s}, Notes: &fakeNotes{s: s}, Agents: agents}
	j.budgetSpent.Store(true)
	agent := &agentRow{name: "npc", actorID: 1, dreamMode: "sim", dreamSource: "conversation"}
	advanced := 0
	results, err := j.runChunkLoop(context.Background(), agent, agentNames{dream: DreamAgent{ID: 11, Name: "d"}},
		[]chunk{{from: testNow.Add(-48 * time.Hour), to: testNow.Add(-24 * time.Hour)}, {from: testNow.Add(-24 * time.Hour), to: testNow}},
		scope{selfName: "npc"}, func(time.Time) error { advanced++; return nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents.opts) != 0 || advanced != 0 || len(results) != 1 {
		t.Fatalf("calls %d, cursor moves %d, results %v; want none, none and one skipped day", len(agents.opts), advanced, results)
	}
}

// Every dream-job call loads its writer by id and carries the shared
// dream budget (LLM-1286).
func TestDreamCallsUseIDAndBudget(t *testing.T) {
	agents := runCappedChunk(t, nil)
	if len(agents.opts) < 2 {
		t.Fatalf("got %d calls, want the dream and the people calls", len(agents.opts))
	}
	for i, o := range agents.opts {
		wantID := map[string]int{"dream": 11, "people": 12, "learnings": 13}[o.Context]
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
