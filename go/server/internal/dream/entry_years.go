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
// put in date order again, if each entry is one line. With nothing to correct the reply is returned as it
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
	reply := make([]string, len(matches))
	for i, m := range matches {
		reply[i] = updated[m[2]:m[3]]
	}
	missing := missingDates(old, reply, night)
	type entry struct{ date, text string }
	entries := make([]entry, len(matches))
	// gaps[i] is the line breaks after the entry in place i. They stay in their
	// place when the entries change theirs: the last entry has none.
	gaps := make([]string, len(matches))
	oneLineEach := true
	for i, m := range matches {
		end := len(updated)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		date := reply[i]
		right, sure := entryDate(date, old, missing, night)
		if right != date {
			corrected = append(corrected, date+" to "+right)
		} else if !sure {
			unclear = append(unclear, date)
		}
		text := strings.TrimRight(updated[m[3]:end], "\r\n")
		// Something other than an entry stands after this one, a closing line
		// for example. What belongs together is then not known.
		oneLineEach = oneLineEach && !strings.Contains(text, "\n")
		gaps[i] = updated[m[3]+len(text) : end]
		entries[i] = entry{date: right, text: updated[m[0]:m[2]] + right + text}
	}
	if len(corrected) == 0 {
		return updated, nil, unclear
	}
	if oneLineEach {
		// A stable sort keeps two entries of one day in the order they had. The
		// YYYY-MM-DD form sorts by date.
		slices.SortStableFunc(entries, func(a, b entry) int { return strings.Compare(a.date, b.date) })
	}
	var b strings.Builder
	b.WriteString(updated[:matches[0][0]])
	for i, e := range entries {
		b.WriteString(e.text)
		b.WriteString(gaps[i])
	}
	return b.String(), corrected, unclear
}

// entryDate is the date that an entry dated date should have. old is every date
// of the old file, and missing those that are no longer in the reply. sure is
// false when the date is doubtful and nothing says which one is right.
func entryDate(date string, old, missing, night []string) (right string, sure bool) {
	if slices.Contains(old, date) || slices.Contains(night, date) {
		return date, true
	}
	lastNight := slices.Max(night)
	// The dates this entry may really have: those with its month and day.
	var possible []string
	for _, n := range night {
		if monthDay(n) == monthDay(date) {
			possible = append(possible, n)
		}
	}
	// repaired: the entry may be an old one whose wrong year the writer put
	// right itself, which must not be undone.
	repaired := false
	for _, o := range missing {
		if monthDay(o) != monthDay(date) {
			continue
		}
		if isDate(date) && o < date && date <= lastNight {
			repaired = true
		} else {
			possible = append(possible, o)
		}
	}
	slices.Sort(possible)
	possible = slices.Compact(possible) // drops the repeats
	if len(possible) == 1 && !repaired {
		return possible[0], true
	}
	if len(possible) > 0 || repaired {
		return date, false
	}
	// With no match, a date before the night, in a year that the night has, is
	// taken as meant: "two days back, he heard a knock".
	inNightsYear := slices.ContainsFunc(night, func(n string) bool { return n[:yearLen] == date[:yearLen] })
	return date, isDate(date) && date <= lastNight && inNightsYear
}

// missingDates is the dates of the old file that the reply has fewer times than
// the old file had: an entry of that day was dropped, or has another date now.
// An old entry that is still in its place says nothing about another entry. A
// date after the night, or one that does not exist, is wrong itself and left
// out. So is one that more entries of the reply could come from than it lacks.
func missingDates(old, reply, night []string) []string {
	count := func(dates []string, date string) int {
		n := 0
		for _, d := range dates {
			if d == date {
				n++
			}
		}
		return n
	}
	var missing []string
	for _, o := range old {
		couldBe := 0
		for _, r := range reply {
			if monthDay(r) == monthDay(o) && !slices.Contains(old, r) && !slices.Contains(night, r) {
				couldBe++
			}
		}
		lacks := count(old, o) - count(reply, o)
		if lacks > 0 && couldBe <= lacks && isDate(o) && o <= slices.Max(night) {
			missing = append(missing, o)
		}
	}
	return missing
}

// yearLen is where the year ends in a date, "2026" in "2026-12-27".
const yearLen = 4

// monthDay is "-12-27" for "2026-12-27".
func monthDay(date string) string { return date[yearLen:] }

// isDate tells a date that exists from one like 2027-02-29.
func isDate(s string) bool {
	_, err := time.Parse(time.DateOnly, s)
	return err == nil
}
