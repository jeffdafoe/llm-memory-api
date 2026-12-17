package dream

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestSimDayOf(t *testing.T) {
	for slug, want := range map[string]string{
		"conversations/2026-12-15-sim-day":                 "2026-12-15",
		"constance-scott/conversations/2026-12-15-sim-day": "2026-12-15",
		"conversations/2026-12-15-2aabd5c8":                "",
		"learnings/2026-12-15-sim-day":                     "",
		"conversations/2026-12-15-sim-day-notes":           "",
	} {
		if got := simDayOf(slug); got != want {
			t.Errorf("%s: %q, want %q", slug, got, want)
		}
	}
}

func TestLineDates(t *testing.T) {
	// 2026-12-15 is a Tuesday.
	for line, want := range map[string]string{
		`[Tuesday 18:32 Malcolm Reid] "Evening."`:     "2026-12-15",
		`[Monday 20:46 Elizabeth Ellis] "Evening."`:   "2026-12-14",
		`[Wednesday 01:00 John Ellis] "Good morrow."`: "2026-12-16",
		`[Thursday 09:00 John Ellis] (had stew)`:      "",
		"and a second line of speech":                 "",
		"[18:32 Malcolm Reid] no weekday":             "",
		"[Someday 18:32 Malcolm Reid] no such day":    "",
	} {
		d := lineDates{}
		d.add("Day: 2026-12-15 — John Ellis\n\n"+line, "2026-12-15")
		if got := d[line]; got != want {
			t.Errorf("%s: %q, want %q", line, got, want)
		}
	}
	const evening = `[Monday 20:46 Elizabeth Ellis] "Evening."`
	d := lineDates{}
	d.add(evening, "2027-01-05")
	d.add(evening, "2026-12-15")
	d.add(evening, "")
	if got := d.last([]string{"no header", evening}, "2027-01-05"); got != "2027-01-04" {
		t.Errorf("the same line in two logs: %q, want the newer date", got)
	}
	if got := d.last([]string{"no header"}, "2027-01-05"); got != "2027-01-05" {
		t.Errorf("no dated line: %q, want the log's date", got)
	}
}

// tavernDay is John Ellis's log of 2026-12-15, a UTC day, in village time. It
// starts on Monday evening. Elizabeth Ellis is in it only then.
var tavernDay = strings.Join([]string{
	"Day: 2026-12-15 — John Ellis",
	"",
	`[Monday 20:46 John Ellis] (Elizabeth Ellis bought 1 flask of water from you for 1 coin.)`,
	`[Monday 20:46 Elizabeth Ellis] "I want water for the walk, John."`,
	`[Monday 21:10 Malcolm Reid] "I want my bed, John."`,
	`[Tuesday 18:32 John Ellis] (Malcolm Reid bought 1 bowl of stew from you for 6 coins.)`,
}, "\n")

func runTavernDay(t *testing.T, mode, slug string, sc scope) (*optsAgents, *stream) {
	t.Helper()
	return runLogs(t, mode, sc, [][2]string{{slug, tavernDay}})
}

// runLogs runs the chunk of 2026-12-16 over the logs, each a slug and its
// content: the run a day after the log of 2026-12-15. It returns the writers'
// messages and the saves.
func runLogs(t *testing.T, mode string, sc scope, logs [][2]string) (*optsAgents, *stream) {
	t.Helper()
	s := &stream{}
	agents := &optsAgents{}
	run := time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC)
	db := &routeDB{chunk: func(int) ([][]any, error) {
		var rows [][]any
		for _, l := range logs {
			rows = append(rows, []any{l[0], l[1], run.Add(-4 * time.Hour).Add(4 * time.Minute)})
		}
		return rows, nil
	}}
	j := &Job{DB: db, Config: storeOf(nil), Log: fakeLog{s}, Notes: &fakeNotes{s: s}, Agents: agents}
	agent := &agentRow{name: "zbbs-john-ellis", actorID: 1, dreamMode: mode, dreamSource: "conversation"}
	names := agentNames{
		dream: DreamAgent{ID: 11, Name: "dream-writer"}, learnings: DreamAgent{ID: 13, Name: "learnings-writer"},
	}
	if mode != "sim-shared" {
		names.soul = DreamAgent{ID: 14, Name: "soul-writer"}
		names.people = DreamAgent{ID: 12, Name: "people-writer"}
	}
	if _, err := j.processChunk(context.Background(), agent, names, chunk{from: run.Add(-4 * time.Hour), to: run}, sc); err != nil {
		t.Fatal(err)
	}
	return agents, s
}

// checkDates wants each line in the message of one writer, for the people
// writer in the message about one person.
func checkDates(t *testing.T, agents *optsAgents, want map[string]string) {
	t.Helper()
	for key, line := range want {
		writer, person, _ := strings.Cut(key, " ")
		found := false
		for _, o := range agents.opts {
			if o.Context != writer || person != "" && !strings.Contains(o.UserMessage, "## Person: "+person) {
				continue
			}
			found = true
			if !strings.Contains(o.UserMessage, line) {
				t.Errorf("%s: no %q in %q", key, line, o.UserMessage)
			}
		}
		if !found {
			t.Errorf("%s: not called", key)
		}
	}
}

func savedSlugs(s *stream) string {
	var slugs []string
	for _, e := range s.events {
		if e["kind"] == "save" {
			slugs = append(slugs, e["slug"].(string))
		}
	}
	return strings.Join(slugs, "\n")
}

// A sim villager's writers get the day the log is about, and the people
// writer the day each person was last in it. The dream and learnings notes
// keep the run's date in their slugs: with the log's date, the first night
// would rewrite the learnings of the night before.
func TestSimWritersGetTheLogDate(t *testing.T) {
	agents, s := runTavernDay(t, "sim", "conversations/2026-12-15-sim-day", scope{selfName: "zbbs-john-ellis"})
	checkDates(t, agents, map[string]string{
		"dream":                  `Conversation logs for agent "zbbs-john-ellis" on 2026-12-15:`,
		"soul":                   "## Dream snapshot for 2026-12-15\n",
		"learnings":              "## Date: 2026-12-15\n",
		"people Elizabeth Ellis": "## Today's date: 2026-12-14\n",
		"people Malcolm Reid":    "## Today's date: 2026-12-15\n",
	})
	slugs := savedSlugs(s)
	if !strings.Contains(slugs, "dreams/2026-12-16-day") || !strings.Contains(slugs, "learnings/2026-12-16-sim-day") {
		t.Errorf("saved %s, want the run's date in the dream and learnings slugs", slugs)
	}
}

func TestSharedVillagerWritersGetTheLogDate(t *testing.T) {
	agents, s := runTavernDay(t, "sim-shared", "john-ellis/conversations/2026-12-15-sim-day",
		scope{prefix: scopePrefix{value: "john-ellis/"}, selfName: "John Ellis"})
	checkDates(t, agents, map[string]string{
		"dream":     `Conversation logs for agent "John Ellis" on 2026-12-15:`,
		"learnings": "## Date: 2026-12-15\n",
	})
	if slugs := savedSlugs(s); !strings.Contains(slugs, "john-ellis/learnings/2026-12-16-sim-day") {
		t.Errorf("saved %s", slugs)
	}
}

// A companion's dream keeps the run's date everywhere, even over a log that
// looks like a villager's.
func TestCompanionWritersKeepTheRunDate(t *testing.T) {
	agents, _ := runTavernDay(t, "companion", "conversations/2026-12-15-sim-day", scope{selfName: "zbbs-john-ellis"})
	checkDates(t, agents, map[string]string{
		"dream":                  `on 2026-12-16:`,
		"soul":                   "## Dream snapshot for 2026-12-16\n",
		"people Elizabeth Ellis": "## Today's date: 2026-12-16\n",
		"people Malcolm Reid":    "## Today's date: 2026-12-16\n",
	})
}

// After an engine outage one chunk holds several logs. Each person's date
// comes from the log the person is in: on weekdays alone, the Wednesday of the
// older log would be the one after the newer log.
func TestCatchUpKeepsEachLogsOwnDates(t *testing.T) {
	older := `[Wednesday 18:00 Nathaniel Cole] "I want a bowl, John."`
	agents, _ := runLogs(t, "sim", scope{selfName: "zbbs-john-ellis"}, [][2]string{
		{"conversations/2026-12-09-sim-day", older}, {"conversations/2026-12-15-sim-day", tavernDay},
	})
	checkDates(t, agents, map[string]string{
		"dream":                  "on 2026-12-15:",
		"people Nathaniel Cole":  "## Today's date: 2026-12-09\n",
		"people Elizabeth Ellis": "## Today's date: 2026-12-14\n",
		"people Malcolm Reid":    "## Today's date: 2026-12-15\n",
	})
}

// Speech marked as overheard still has its date.
func TestOverheardSpeechIsDated(t *testing.T) {
	log := strings.Join([]string{
		`[Monday 20:00 Lewis Walker] "I want my bed."`,
		`[Monday 20:05 Moses James] "Lewis Walker, I want that gate mended."`,
	}, "\n")
	agents, _ := runLogs(t, "sim", scope{selfName: "zbbs-john-ellis"}, [][2]string{{"conversations/2026-12-15-sim-day", log}})
	checkDates(t, agents, map[string]string{"people Moses James": "(overheard — addressed to Lewis Walker)"})
	checkDates(t, agents, map[string]string{"people Moses James": "## Today's date: 2026-12-14\n"})
}
