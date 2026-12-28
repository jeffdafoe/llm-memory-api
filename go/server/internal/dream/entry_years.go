package dream

import (
	"slices"
	"strings"
	"time"
)

// entry_years.go: the years of the dated entries in a sim NPC's relationship
// file (LLM-1607).
//
// The people writer is told the date and returns the whole file. In about one
// new entry of thirteen it writes the right month and day with another year,
// and now and then it changes the year of an entry that was already there. The
// file is in the NPC's prompt when that person is near, so a meeting of
// yesterday then reads as one of a year ago. The year is corrected here only
// where the month and day leave one possible date. Otherwise the entry stays
// as the writer gave it, and the caller logs it.

// fixEntryYears corrects the years in updated, the writer's reply. existing is
// the file as it was, and night the dates the reply may rightly give to a new
// entry: the day the writer was told and the village dates of the person's
// lines. night is never empty.
//
// Only the four digits of a year change, never the text of an entry. The writer
// sorted the entries by the dates it gave them, so after a correction they are
// put in date order again. With nothing to correct the reply is returned as it
// is. corrected ("2025-12-27 to 2026-12-27") and unclear list what was done and
// what was left alone.
func fixEntryYears(existing, updated string, night []string) (fixed string, corrected, unclear []string) {
	var old []string
	for _, m := range impressionEntry.FindAllStringSubmatch(existing, -1) {
		old = append(old, m[1])
	}
	// Each match is a list of positions in updated: m[0] is where the entry's
	// line starts, and m[2] to m[3] is the date.
	matches := impressionEntry.FindAllStringSubmatchIndex(updated, -1)
	type entry struct{ date, text string }
	entries := make([]entry, len(matches))
	// gaps[i] is the white space after the entry in place i. It stays in its
	// place when the entries change theirs, so the file keeps its line breaks.
	gaps := make([]string, len(matches))
	for i, m := range matches {
		end := len(updated)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		date := updated[m[2]:m[3]]
		right, sure := entryDate(date, old, night)
		if right != date {
			corrected = append(corrected, date+" to "+right)
		} else if !sure {
			unclear = append(unclear, date)
		}
		// An entry runs to the next one, in case it has more than one line.
		text := strings.TrimRight(updated[m[3]:end], " \t\r\n")
		gaps[i] = updated[m[3]+len(text) : end]
		entries[i] = entry{date: right, text: updated[m[0]:m[2]] + right + text}
	}
	if len(corrected) == 0 {
		return updated, nil, unclear
	}
	// A stable sort keeps two entries of one day in the order they had. The
	// YYYY-MM-DD form sorts by date.
	slices.SortStableFunc(entries, func(a, b entry) int { return strings.Compare(a.date, b.date) })
	var b strings.Builder
	b.WriteString(updated[:matches[0][0]])
	for i, e := range entries {
		b.WriteString(e.text)
		b.WriteString(gaps[i])
	}
	return b.String(), corrected, unclear
}

// entryDate is the date that an entry dated date should have. sure is false
// when that date is doubtful and nothing says which one is right.
func entryDate(date string, old, night []string) (right string, sure bool) {
	if slices.Contains(old, date) || slices.Contains(night, date) {
		return date, true
	}
	lastNight := slices.Max(night)
	sameDay := func(other string) bool { return other[len("2026"):] == date[len("2026"):] }
	var possible []string
	for _, n := range night {
		if sameDay(n) {
			possible = append(possible, n)
		}
	}
	// An old entry with this month and day is probably this entry, with its
	// year changed. A change to a later year that is not in the future may be
	// the writer's own repair of a wrong year, so that one is not undone.
	repaired := false
	for _, o := range old {
		if !sameDay(o) || !isDate(o) || o > lastNight {
			continue
		}
		if date < o || date > lastNight {
			possible = append(possible, o)
		} else {
			repaired = true
		}
	}
	slices.Sort(possible)
	possible = slices.Compact(possible) // drops the repeats
	if len(possible) == 1 && !repaired {
		return possible[0], true
	}
	// With no match, a date of the night's year that is not after the night is
	// taken as meant: "two days back, he heard a knock".
	inNightsYear := slices.ContainsFunc(night, func(n string) bool { return n[:len("2026")] == date[:len("2026")] })
	return date, len(possible) == 0 && !repaired && isDate(date) && date <= lastNight && inNightsYear
}

// isDate tells a date that exists from one like 2027-02-29.
func isDate(s string) bool {
	_, err := time.Parse(time.DateOnly, s)
	return err == nil
}
