package dream

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

// The nights about visits to other villages (visits.go), over fakes: what the
// writers are told, and the cases that need a lock, a budget or a database that
// fails. simapi's visit_night_db_test.go runs the walk tables of LLM-1548 on a
// real Postgres, from the push to the notes.

const homeDay = `Day: 2026-11-05 — Josiah Thorne

[Thursday 09:00 Lewis Walker] "I want a bowl, Josiah."
[Thursday 09:01 Josiah Thorne] (paid Lewis Walker 4 coins for work)
`

const beverlyDay = `Day: 2026-11-05 — Josiah Thorne — away from home, in the village of Beverly

[Thursday 16:00 Lewis Walker of Beverly] "I want six spools."
[Thursday 16:01 Josiah Thorne] (Lewis Walker of Beverly bought 6 spools of thread from you for 24 coins.)
`

// recordAgents answers every writer and keeps the messages. refuse, when set,
// decides over each call first.
type recordAgents struct {
	calls  []string // "<context>: <message>" of each call that was answered
	tried  int      // all calls, refused ones too
	refuse func(o virtualagent.InvokeOptions) error
}

func (a *recordAgents) Invoke(_ context.Context, _ string, o virtualagent.InvokeOptions) (*virtualagent.InvokeResult, error) {
	a.tried++
	if a.refuse != nil {
		if err := a.refuse(o); err != nil {
			return nil, err
		}
	}
	a.calls = append(a.calls, o.Context+": "+o.UserMessage)
	reply := "# A quiet day\n\n- [2026-11-05] Kept a promise."
	return &virtualagent.InvokeResult{Text: reply, FinishReason: "stop"}, nil
}

func (a *recordAgents) contexts() string {
	var out []string
	for _, c := range a.calls {
		name, _, _ := strings.Cut(c, ":")
		out = append(out, name)
	}
	return strings.Join(out, " ")
}

// travelFixture is a run over one villager whose home day is homeDay and who
// has the given visit logs.
func travelFixture(shared bool, home bool, visits [][]any) (*cronFixture, *recordAgents, *stream) {
	since := testNow.Add(-2 * time.Hour)
	prefix := ""
	db := &routeDB{agentRows: [][]any{{"zbbs-josiah-thorne", dedicatedActorID, "sim", "conversation", since, nil, true}}}
	if shared {
		prefix = "josiah-thorne/"
		db.agentRows = [][]any{sharedAgentRow()}
		db.rosterRows = [][]any{rosterRowOf(prefix, "Josiah Thorne", since)}
	}
	db.chunk = func(int) ([][]any, error) {
		if !home {
			return nil, nil
		}
		return [][]any{{prefix + "conversations/2026-11-05-sim-day", homeDay, testNow.Add(-time.Hour)}}, nil
	}
	db.visits = func(pattern string) ([][]any, error) {
		if pattern != prefix+"villages/%/conversations/%-sim-day" {
			return nil, errors.New("visit logs asked for with " + pattern)
		}
		return visits, nil
	}
	f := newCronFixture(db)
	s := &stream{}
	agents := &recordAgents{}
	f.job.Notes, f.job.Agents = &fakeNotes{s: s}, agents
	return f, agents, s
}

func beverlyLog(prefix string) []any {
	return []any{501, prefix + "villages/beverly/conversations/2026-11-05-sim-day", beverlyDay}
}

func saves(s *stream) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, e := range s.events {
		if e["kind"] == "save" {
			out[e["slug"].(string)] = e
		}
	}
	return out
}

func TestVisitIsANightOfItsOwn(t *testing.T) {
	f, agents, s := travelFixture(false, true, [][]any{beverlyLog("")})
	result := run(t, f)
	if got := agents.contexts(); got != "dream soul people learnings dream people learnings" {
		t.Fatalf("calls %s", got)
	}
	// Neither night reads a word of the other one.
	for i, c := range agents.calls {
		if visit := i >= 4; strings.Contains(c, "Beverly") != visit || strings.Contains(c, "4 coins for work") && visit {
			t.Errorf("call %d is of the wrong village: %s", i, c)
		}
	}
	const place = "Beverly, another village (a visit, away from home)"
	for i, want := range map[int]string{
		4: `Conversation logs for agent "zbbs-josiah-thorne" on 2026-11-05, in ` + place + ":\n\n",
		5: "## Person: Lewis Walker of Beverly\n## Today's date: 2026-11-05\n## Place: " + place + "\n\n",
		6: "## Agent: zbbs-josiah-thorne\n## Date: 2026-11-05\n## Place: " + place + "\n\n",
	} {
		if !strings.Contains(agents.calls[i], want) {
			t.Errorf("call %d has no %q: %s", i, want, agents.calls[i])
		}
	}
	got := saves(s)
	for slug, title := range map[string]string{
		"dreams/2026-11-06-a-quiet-day":                  "A quiet day (2026-11-06)",
		"context/soul":                                   "Soul",
		"context/people/lewis-walker":                    "People — Lewis Walker",
		"learnings/2026-11-06-sim-day":                   "Learnings — 2026-11-06",
		"villages/beverly/dreams/2026-11-06-a-quiet-day": "A quiet day — Beverly (2026-11-06)",
		"context/people/lewis-walker-of-beverly":         "People — Lewis Walker of Beverly",
		"villages/beverly/learnings/2026-11-06-sim-day":  "Learnings — Beverly — 2026-11-06",
	} {
		if got[slug] == nil || got[slug]["title"] != title {
			t.Errorf("%s: saved %v, want the title %q", slug, got[slug], title)
		}
	}
	if len(got) != 7 {
		t.Errorf("%d notes saved, want 7", len(got))
	}
	if fmt.Sprint(f.db.marked) != "[501]" {
		t.Errorf("marked %v", f.db.marked)
	}
	last := value(result, "results").([]logger.Fields)[0]
	if visits, _ := value(last, "visits").([]logger.Fields); len(visits) != 1 || value(visits[0], "village") != "Beverly" {
		t.Errorf("result %v", last)
	}
}

func TestSharedVillagerVisit(t *testing.T) {
	f, agents, s := travelFixture(true, true, [][]any{beverlyLog("josiah-thorne/")})
	run(t, f)
	if got := agents.contexts(); got != "dream learnings dream learnings" {
		t.Fatalf("calls %s", got)
	}
	got := saves(s)
	for _, slug := range []string{
		"josiah-thorne/dreams/2026-11-06-a-quiet-day", "josiah-thorne/learnings/2026-11-06-sim-day",
		"josiah-thorne/villages/beverly/dreams/2026-11-06-a-quiet-day", "josiah-thorne/villages/beverly/learnings/2026-11-06-sim-day",
	} {
		if got[slug] == nil {
			t.Errorf("%s is not saved", slug)
		}
	}
	if len(got) != 4 {
		t.Errorf("%d notes saved, want 4", len(got))
	}
}

// The night at home is the same with and without a visit: the same calls, in
// the same order, with the same text, and the same notes. (TestPassesMatchNode
// compares the runs without a visit with those recorded before there were any.)
func TestVisitChangesNothingAtHome(t *testing.T) {
	for _, shared := range []bool{false, true} {
		prefix, homeCalls, homeEvents := "", 4, 0
		if shared {
			prefix, homeCalls = "josiah-thorne/", 2
		}
		f, stay, stayNotes := travelFixture(shared, true, nil)
		stayResult := run(t, f)
		homeEvents = len(stayNotes.events)
		g, travel, travelNotes := travelFixture(shared, true, [][]any{beverlyLog(prefix)})
		run(t, g)
		if len(stay.calls) != homeCalls || strings.Join(stay.calls, "|") != strings.Join(travel.calls[:homeCalls], "|") {
			t.Errorf("shared %v: the calls about home differ:\n%q\n%q", shared, stay.calls, travel.calls)
		}
		if fmt.Sprint(stayNotes.events) != fmt.Sprint(travelNotes.events[:homeEvents]) {
			t.Errorf("shared %v: the notes about home differ", shared)
		}
		if strings.Contains(jsonutilString(stayResult), "visits") {
			t.Errorf("shared %v: a run without a visit reports visits: %v", shared, stayResult)
		}
	}
}

func overBudget() error {
	return &virtualagent.OverCostLimitError{Agent: "dream-sim", Reason: "Daily dream_daily_budget exceeded"}
}

// The budget table of LLM-1548. refuse says from which call on the budget is
// spent.
func TestVisitAndTheDreamBudget(t *testing.T) {
	for _, c := range []struct {
		name          string
		refuseFrom    int // the number of calls answered before
		tried         int
		calls         string
		cursor        int
		marked        string
		partial, stop int
	}{
		{"B1 before home", 0, 1, "", 0, "[]", 0, 1},
		{"B2 on the last call of home", 3, 4, "dream soul people", 1, "[]", 1, 1},
		{"B3 on the visit's dream", 4, 5, "dream soul people learnings", 1, "[]", 0, 1},
		{"B4 after the visit's dream", 5, 6, "dream soul people learnings dream", 1, "[501]", 1, 1},
		{"not spent", 99, 9, "dream soul people learnings dream people learnings dream learnings", 1, "[501 502]", 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			second := []any{502, "villages/ipswich/conversations/2026-11-05-sim-day", "\n[Thursday 18:00 Josiah Thorne] (walked to the mill)\n"}
			f, agents, _ := travelFixture(false, true, [][]any{second, beverlyLog("")})
			agents.refuse = func(virtualagent.InvokeOptions) error {
				if len(agents.calls) >= c.refuseFrom {
					return overBudget()
				}
				return nil
			}
			run(t, f)
			// The call that is refused is the last one tried.
			if got := agents.contexts(); got != c.calls || agents.tried != c.tried {
				t.Errorf("%d tried, answered %q; want %d, %q", agents.tried, got, c.tried, c.calls)
			}
			if len(f.db.agentCursorUpdates) != c.cursor || fmt.Sprint(f.db.marked) != c.marked && !(c.marked == "[]" && len(f.db.marked) == 0) {
				t.Errorf("%d cursor writes, marks %v; want %d, %s", len(f.db.agentCursorUpdates), f.db.marked, c.cursor, c.marked)
			}
			if p, s := len(f.log.named("chunk-partial")), len(f.log.named("budget-stop")); p != c.partial || s != c.stop {
				t.Errorf("%d partial and %d stop lines, want %d and %d", p, s, c.partial, c.stop)
			}
		})
	}
}

// D7: the visit is reported as failed when its mark cannot be written, for a
// shared villager also in the count that the scheduler reports.
func TestFailedMarkIsReported(t *testing.T) {
	for _, shared := range []bool{false, true} {
		prefix := ""
		if shared {
			prefix = "josiah-thorne/"
		}
		f, _, _ := travelFixture(shared, true, [][]any{beverlyLog(prefix)})
		f.db.markErr = errors.New("simulated mark failure")
		result := run(t, f)
		if e := f.log.errorNamed("visit-error"); e == nil || e.Message != "simulated mark failure" {
			t.Errorf("shared %v: error log %v", shared, f.log.errAct)
		}
		if n := value(result, "failedSharedActorCount"); shared && n != 1 {
			t.Errorf("failedSharedActorCount %v", n)
		}
	}
}

// A villager whose day at home and whose visit both fail is one failed
// villager. The visits are tried although home failed.
func TestVisitLogsUnreadable(t *testing.T) {
	f, _, _ := travelFixture(true, true, nil)
	f.db.chunk = failingChunks
	f.db.visits = func(string) ([][]any, error) { return nil, errors.New("simulated visit query failure") }
	result := run(t, f)
	if n := value(result, "failedSharedActorCount"); n != 1 {
		t.Errorf("failedSharedActorCount %v, want 1", n)
	}
	if f.log.errorNamed("visit-error") == nil || f.log.errorNamed("chunk-error") == nil {
		t.Errorf("error log %v, want both failures", f.log.errAct)
	}
}

// An error that ends the days at home before their first night (here: the
// villager's earliest log cannot be asked for) does not keep the visits back.
func TestHomeErrorDoesNotStopVisits(t *testing.T) {
	f, agents, _ := travelFixture(true, true, [][]any{beverlyLog("josiah-thorne/")})
	f.db.rosterRows = [][]any{rosterRowOf("josiah-thorne/", "Josiah Thorne", nil)}
	result := run(t, f)
	if f.log.errorNamed("shared-actor-error") == nil || value(result, "failedSharedActorCount") != 1 {
		t.Errorf("home did not fail: %v", result)
	}
	if got := agents.contexts(); got != "dream learnings" || fmt.Sprint(f.db.marked) != "[501]" {
		t.Errorf("calls %q and marks %v, want the visit's", got, f.db.marked)
	}
}

// D9: a lock lost while a visit is dreamed ends the run before its mark and
// before the next visit, and one lost at home before any visit.
func TestLockLostDuringVisitSetsNoMark(t *testing.T) {
	for _, c := range []struct {
		name string
		at   int // the call during which the lock is lost
		want string
	}{{"in the visit", 5, "dream soul people learnings dream people learnings"}, {"at home", 1, "dream soul people learnings"}} {
		second := []any{502, "villages/ipswich/conversations/2026-11-05-sim-day", beverlyDay}
		f, agents, _ := travelFixture(false, true, [][]any{beverlyLog(""), second})
		agents.refuse = func(virtualagent.InvokeOptions) error {
			if len(agents.calls) == c.at {
				f.lock.killConnection()
			}
			return nil
		}
		runFails(t, f, errRunLockLost.Error())
		if got := agents.contexts(); got != c.want || len(f.db.marked) != 0 {
			t.Errorf("%s: calls %q and marks %v, want %q and none", c.name, got, f.db.marked, c.want)
		}
	}
}

// The server stops while a visit is dreamed: no mark, and the run ends.
func TestCancelDuringVisitSetsNoMark(t *testing.T) {
	f, agents, _ := travelFixture(false, true, [][]any{beverlyLog("")})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agents.refuse = func(virtualagent.InvokeOptions) error {
		if len(agents.calls) == 4 {
			cancel()
			return context.Canceled
		}
		return nil
	}
	if _, err := f.job.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("run error %v", err)
	}
	if len(f.db.marked) != 0 || f.log.errorNamed("visit-error") != nil {
		t.Errorf("marks %v, errors %v; want none", f.db.marked, f.log.errAct)
	}
}

// Other modes have no visits, whatever their notes are called.
func TestOnlySimVillagersTravel(t *testing.T) {
	for _, mode := range []string{"companion", "technical"} {
		f := newCronFixture(&routeDB{
			agentRows: [][]any{dedicatedAgentRow(mode, midnightAlignedSince(0))},
			chunk:     emptyChunks,
			fallback:  []any{true, true, nil},
			visits:    func(string) ([][]any, error) { return nil, errors.New("asked for visits") },
		})
		run(t, f)
		if len(f.log.errAct) != 0 {
			t.Errorf("%s: errors %v", mode, f.log.errAct)
		}
	}
}
