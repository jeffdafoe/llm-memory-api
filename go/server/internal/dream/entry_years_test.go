package dream

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

// entriesOf writes a relationship file: a first line, then one entry for each
// "date text".
func entriesOf(entries ...string) string {
	s := "A steady man."
	for i, e := range entries {
		if i == 0 {
			s += "\n"
		}
		s += "\n- [" + e[:10] + "]" + e[10:]
	}
	return s
}

// The rule of LLM-1607, one row for each case in its table.
func TestFixEntryYears(t *testing.T) {
	night := []string{"2026-12-27"}
	for _, c := range []struct {
		name            string
		existing, reply string
		night           []string
		want            string
		corrected       []string
		unclear         []string
	}{
		{"new file, right year", "", entriesOf("2026-12-27 a"), night, entriesOf("2026-12-27 a"), nil, nil},
		{"new file, last year", "", entriesOf("2025-12-27 a"), night, entriesOf("2026-12-27 a"), []string{"2025-12-27 to 2026-12-27"}, nil},
		{"new file, next year", "", entriesOf("2027-12-27 a"), night, entriesOf("2026-12-27 a"), []string{"2027-12-27 to 2026-12-27"}, nil},
		{"existing file, the new entry goes to its place",
			entriesOf("2026-12-20 a", "2026-12-24 b"), entriesOf("2025-12-27 c", "2026-12-20 a", "2026-12-24 b"), night,
			entriesOf("2026-12-20 a", "2026-12-24 b", "2026-12-27 c"), []string{"2025-12-27 to 2026-12-27"}, nil},
		{"an old entry keeps its date", entriesOf("2026-10-05 a"), entriesOf("2026-10-05 a", "2026-12-27 b"), night,
			entriesOf("2026-10-05 a", "2026-12-27 b"), nil, nil},
		{"an old entry comes back with an earlier year",
			entriesOf("2026-08-10 a", "2026-10-05 b"), entriesOf("2018-10-05 b", "2026-08-10 a", "2026-12-27 c"), night,
			entriesOf("2026-08-10 a", "2026-10-05 b", "2026-12-27 c"), []string{"2018-10-05 to 2026-10-05"}, nil},
		{"an old entry comes back with a year after the night",
			entriesOf("2026-10-05 a"), entriesOf("2027-10-05 a"), night, entriesOf("2026-10-05 a"), []string{"2027-10-05 to 2026-10-05"}, nil},
		{"the writer repairs a wrong old year",
			entriesOf("2024-12-24 a"), entriesOf("2026-12-24 a"), night, entriesOf("2026-12-24 a"), nil, []string{"2026-12-24"}},
		{"the writer repairs an old year after the night",
			entriesOf("2027-12-24 a"), entriesOf("2026-12-24 a"), night, entriesOf("2026-12-24 a"), nil, nil},
		{"an old year after the night is no source",
			entriesOf("2028-12-24 a"), entriesOf("2025-12-24 a"), night, entriesOf("2025-12-24 a"), nil, []string{"2025-12-24"}},
		{"an old wrong year stays", entriesOf("2025-12-25 a"), entriesOf("2025-12-25 a", "2025-12-27 b"), night,
			entriesOf("2025-12-25 a", "2026-12-27 b"), []string{"2025-12-27 to 2026-12-27"}, nil},
		{"the evening before, right", "", entriesOf("2026-12-26 a", "2026-12-27 b"), []string{"2026-12-27", "2026-12-26"},
			entriesOf("2026-12-26 a", "2026-12-27 b"), nil, nil},
		{"the evening before, another year", "", entriesOf("2025-12-26 a"), []string{"2026-12-27", "2026-12-26"},
			entriesOf("2026-12-26 a"), []string{"2025-12-26 to 2026-12-26"}, nil},
		{"night of 12-31", entriesOf("2026-12-29 a"), entriesOf("2026-12-29 a", "2026-12-30 b", "2027-12-31 c"), []string{"2026-12-31", "2026-12-30"},
			entriesOf("2026-12-29 a", "2026-12-30 b", "2026-12-31 c"), []string{"2027-12-31 to 2026-12-31"}, nil},
		{"night of 01-01, both dates right", entriesOf("2026-12-29 a"), entriesOf("2026-12-29 a", "2026-12-31 b", "2027-01-01 c"), []string{"2027-01-01", "2026-12-31"},
			entriesOf("2026-12-29 a", "2026-12-31 b", "2027-01-01 c"), nil, nil},
		{"night of 01-01, both dates wrong", entriesOf("2026-12-29 a"), entriesOf("2026-01-01 c", "2026-12-29 a", "2027-12-31 b"), []string{"2027-01-01", "2026-12-31"},
			entriesOf("2026-12-29 a", "2026-12-31 b", "2027-01-01 c"), []string{"2026-01-01 to 2027-01-01", "2027-12-31 to 2026-12-31"}, nil},
		{"after New Year, an old December entry moves ahead a year", entriesOf("2026-12-29 a"), entriesOf("2027-01-02 b", "2027-12-29 a"), []string{"2027-01-02"},
			entriesOf("2026-12-29 a", "2027-01-02 b"), []string{"2027-12-29 to 2026-12-29"}, nil},
		{"a new date after the night", "", entriesOf("2026-12-29 a"), night, entriesOf("2026-12-29 a"), nil, []string{"2026-12-29"}},
		{"a new date before the night", "", entriesOf("2026-12-24 a"), night, entriesOf("2026-12-24 a"), nil, nil},
		{"a new date in another year, no match", "", entriesOf("2025-12-24 a"), night, entriesOf("2025-12-24 a"), nil, []string{"2025-12-24"}},
		{"29 February, a year without one", "", entriesOf("2027-02-29 a"), []string{"2028-02-29"}, entriesOf("2028-02-29 a"), []string{"2027-02-29 to 2028-02-29"}, nil},
		{"29 February of an old entry", entriesOf("2028-02-29 a"), entriesOf("2029-02-29 a"), []string{"2028-03-02"}, entriesOf("2028-02-29 a"), []string{"2029-02-29 to 2028-02-29"}, nil},
		{"29 February, no match", "", entriesOf("2027-02-29 a"), []string{"2027-03-01"}, entriesOf("2027-02-29 a"), nil, []string{"2027-02-29"}},
		{"an old date that does not exist is no source", entriesOf("2026-02-30 a"), entriesOf("2025-02-30 a"), night, entriesOf("2025-02-30 a"), nil, []string{"2025-02-30"}},
		{"two new entries of one day keep their order", "", entriesOf("2025-12-27 z", "2025-12-27 a"), night,
			entriesOf("2026-12-27 z", "2026-12-27 a"), []string{"2025-12-27 to 2026-12-27", "2025-12-27 to 2026-12-27"}, nil},
		{"two old entries of one day", entriesOf("2026-12-25 z", "2026-12-25 a"), entriesOf("2025-12-25 z", "2025-12-25 a", "2026-12-27 c"), night,
			entriesOf("2026-12-25 z", "2026-12-25 a", "2026-12-27 c"), []string{"2025-12-25 to 2026-12-25", "2025-12-25 to 2026-12-25"}, nil},
		{"two years are possible", entriesOf("2025-12-27 a"), entriesOf("2024-12-27 a"), night, entriesOf("2024-12-27 a"), nil, []string{"2024-12-27"}},
		{"tonight's, or an older year repaired", entriesOf("2024-12-27 a"), entriesOf("2025-12-27 a"), night, entriesOf("2025-12-27 a"), nil, []string{"2025-12-27"}},
		{"nothing to correct, an odd order stays", entriesOf("2026-12-20 a", "2026-12-10 b"), entriesOf("2026-12-20 a", "2026-12-10 b", "2026-12-27 c"), night,
			entriesOf("2026-12-20 a", "2026-12-10 b", "2026-12-27 c"), nil, nil},
		{"dates and years inside the text stay", "", entriesOf("2025-12-27 Spoke of 2025-12-27 and [2025-12-27]."), night,
			entriesOf("2026-12-27 Spoke of 2025-12-27 and [2025-12-27]."), []string{"2025-12-27 to 2026-12-27"}, nil},
		{"an old entry that is still there is no source", entriesOf("2026-10-05 Bought a coat."), entriesOf("2025-10-05 Moved here.", "2026-10-05 Bought a coat."), night,
			entriesOf("2025-10-05 Moved here.", "2026-10-05 Bought a coat."), nil, []string{"2025-10-05"}},
		{"one of two old entries of a day comes back with another year", entriesOf("2026-10-05 a", "2026-10-05 b"), entriesOf("2025-10-05 a", "2026-10-05 b"), night,
			entriesOf("2026-10-05 a", "2026-10-05 b"), []string{"2025-10-05 to 2026-10-05"}, nil},
		{"tonight's, with an old wrong year still there", entriesOf("2024-12-27 a"), entriesOf("2024-12-27 a", "2025-12-27 b"), night,
			entriesOf("2024-12-27 a", "2026-12-27 b"), []string{"2025-12-27 to 2026-12-27"}, nil},
		{"a date that does not exist is no repair", entriesOf("2024-02-29 a"), entriesOf("2027-02-29 a"), []string{"2027-03-01"},
			entriesOf("2024-02-29 a"), []string{"2027-02-29 to 2024-02-29"}, nil},
		{"two dates of the night with one month and day", "", entriesOf("2024-12-27 a"), []string{"2026-12-27", "2025-12-27"}, entriesOf("2024-12-27 a"), nil, []string{"2024-12-27"}},
		{"night of 01-01, a new date of December", "", entriesOf("2026-12-20 a"), []string{"2027-01-01", "2026-12-31"}, entriesOf("2026-12-20 a"), nil, nil},
		{"spaces after an entry go with it", "", "He.\n- [2025-12-27] c  \n- [2026-12-20] a", night,
			"He.\n- [2026-12-20] a\n- [2026-12-27] c  ", []string{"2025-12-27 to 2026-12-27"}, nil},
		{"no dash, blank lines, Windows line breaks",
			"[2026-12-20] a", "He.\r\n\r\n[2025-12-27] c\r\n\r\n[2026-12-20] a", night,
			"He.\r\n\r\n[2026-12-20] a\r\n\r\n[2026-12-27] c", []string{"2025-12-27 to 2026-12-27"}, nil},
		{"a closing line stays last, so nothing moves", "", "He.\n- [2025-12-27] c\n- [2026-12-20] a\n\nClosing note.", night,
			"He.\n- [2026-12-27] c\n- [2026-12-20] a\n\nClosing note.", []string{"2025-12-27 to 2026-12-27"}, nil},
		{"two entries could be the one old entry", entriesOf("2026-10-05 a"), entriesOf("2024-10-05 b", "2025-10-05 a"), night,
			entriesOf("2024-10-05 b", "2025-10-05 a"), nil, []string{"2024-10-05", "2025-10-05"}},
		{"a second line of an entry, so nothing moves",
			"[2026-12-20] a", "He.\r\n\r\n[2025-12-27] c\r\n  more of c\r\n\r\n[2026-12-20] a", night,
			"He.\r\n\r\n[2026-12-27] c\r\n  more of c\r\n\r\n[2026-12-20] a", []string{"2025-12-27 to 2026-12-27"}, nil},
		{"no entries", "", "The file is unchanged.", night, "The file is unchanged.", nil, nil},
		{"empty reply", entriesOf("2026-12-20 a"), "", night, "", nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, corrected, unclear := fixEntryYears(c.existing, c.reply, c.night)
			if got != c.want {
				t.Errorf("file:\n%q, want\n%q", got, c.want)
			}
			if !slices.Equal(corrected, c.corrected) || !slices.Equal(unclear, c.unclear) {
				t.Errorf("corrected %v, unclear %v; want %v, %v", corrected, unclear, c.corrected, c.unclear)
			}
		})
	}
}

// yearRun gives one reply to one pass of the people writer, and returns the
// saved file ("" for none) and the dates of the two log lines.
func yearRun(t *testing.T, existing, reply string, run func(j *Job)) (saved string, logged map[string]any) {
	t.Helper()
	s := &stream{}
	store := &fakeNotes{s: s}
	if existing != "" {
		store.in = map[string]string{"context/people/josiah-thorne": existing}
	}
	run(&Job{Config: storeOf(nil), Log: fakeLog{s}, Notes: store, Agents: &answerAgents{answers: []virtualagent.InvokeResult{text(reply)}}})
	logged = map[string]any{}
	for _, e := range s.events {
		if e["kind"] == "save" {
			saved = e["content"].(string)
		}
		if a, _ := e["action"].(string); strings.HasPrefix(a, "person-context-") {
			logged[a] = e
		}
	}
	return saved, logged
}

// The corrected file is what is saved and compared with the old one, and only a
// sim NPC's file is corrected.
func TestPersonUpdateCorrectsYears(t *testing.T) {
	old := entriesOf("2026-12-20 a", "2026-12-24 b")
	for _, c := range []struct {
		name, reply string
		companion   bool
		saved       string
		logs        []string
	}{
		{"saved with the right year", entriesOf("2025-12-27 c", "2026-12-20 a", "2026-12-24 b"), false,
			entriesOf("2026-12-20 a", "2026-12-24 b", "2026-12-27 c"), []string{"person-context-year-corrected"}},
		{"only a wrong year is no change", entriesOf("2025-12-24 b", "2026-12-20 a"), false, "", []string{"person-context-year-corrected"}},
		{"a doubtful date is saved as it is", entriesOf("2026-12-20 a", "2026-12-24 b", "2027-01-09 c"), false,
			entriesOf("2026-12-20 a", "2026-12-24 b", "2027-01-09 c"), []string{"person-context-date-unclear"}},
		{"a companion's file is not touched", entriesOf("2025-12-27 c", "2026-12-20 a"), true, entriesOf("2025-12-27 c", "2026-12-20 a"), nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			saved, logged := yearRun(t, old, c.reply, func(j *Job) {
				res, err := j.RunPersonContextUpdate(context.Background(), "zbbs-hannah-boggs", DreamAgent{ID: 12, Name: "dream-sim-people"},
					"josiah-thorne", "Josiah Thorne", "x", "2026-12-27", PersonOptions{Impressions: !c.companion})
				if err != nil {
					t.Fatal(err)
				}
				if res.Written != (c.saved != "") || res.Changed != res.Written {
					t.Errorf("written %v, changed %v", res.Written, res.Changed)
				}
			})
			if saved != c.saved {
				t.Errorf("saved %q, want %q", saved, c.saved)
			}
			for _, action := range c.logs {
				if logged[action] == nil {
					t.Errorf("no %s in the log", action)
				}
			}
			if len(logged) != len(c.logs) {
				t.Errorf("log lines %v, want %v", logged, c.logs)
			}
		})
	}
}

// The log of 2027-01-01 starts on the evening of 12-31 in village time. A person
// met on both evenings may have an entry of each, and the pass knows both dates.
func TestPeoplePassKnowsTheEveningBefore(t *testing.T) {
	// 2026-12-31 is a Thursday.
	log := `[Thursday 21:00 Josiah Thorne] "A good new year to you."` + "\n" + `[Friday 09:00 Josiah Thorne] "Good morrow."`
	dates := lineDates{}
	dates.add(log, "2027-01-01")
	saved, _ := yearRun(t, "", entriesOf("2026-01-01 b", "2027-12-31 a"), func(j *Job) {
		j.peoplePass(context.Background(), &agentRow{name: "zbbs-hannah-boggs", actorID: 1, dreamMode: "sim"},
			DreamAgent{ID: 12, Name: "dream-sim-people"}, log, "zbbs-hannah-boggs", "",
			night{chunkDate: "2027-01-02", logDate: "2027-01-01", dates: dates, fullLog: log, logCount: 1})
	})
	if want := entriesOf("2026-12-31 a", "2027-01-01 b"); saved != want {
		t.Errorf("saved %q, want %q", saved, want)
	}
}
