package sim

import (
	"strings"
	"testing"
)

func TestParseVillageName(t *testing.T) {
	for in, want := range map[string]string{
		"Beverly": "Beverly", " Beverly ": "Beverly", "St Johns": "St Johns", "Marlborough-on-Sea": "Marlborough-on-Sea",
		"Martha's Vineyard": "Martha's Vineyard", "Offton": "Offton", strings.Repeat("A", 40): strings.Repeat("A", 40),
	} {
		if got, err := ParseVillageName(in); err != nil || got != want {
			t.Errorf("ParseVillageName(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{
		"", " ", "beverly", "Isle of Wight", "Isle Of Wight", "Isle-of-Wight", "St  Johns", "Beverly-", "Beverly 2",
		"../Beverly", "Beverly/x", "Beverly\nSalem", "Bev%", "Béverly", strings.Repeat("A", 41),
	} {
		if got, err := ParseVillageName(in); err == nil {
			t.Errorf("ParseVillageName(%q) = %q, want an error", in, got)
		}
	}
}

func TestVillageSlug(t *testing.T) {
	for in, want := range map[string]string{"Beverly": "beverly", "St Johns": "st-johns", "Martha's Vineyard": "marthas-vineyard"} {
		if got := VillageSlug(in); got != want {
			t.Errorf("VillageSlug(%q) = %q, want %q", in, got, want)
		}
		// Every valid name gives a folder whose logs are found again.
		if village, day, ok := ParseVisitLog(VisitFolder(VillageSlug(in)) + "conversations/2026-12-24-sim-day"); !ok || village != want || day.Format("2006-01-02") != "2026-12-24" {
			t.Errorf("the log of %q reads back as %q, %v, %v", in, village, day, ok)
		}
	}
}

func TestParseVisitLogRefusesOtherNotes(t *testing.T) {
	for _, slug := range []string{
		"conversations/2026-12-24-sim-day", "lewis-walker/villages/beverly/conversations/2026-12-24-sim-day",
		"villages/conversations/2026-12-24-sim-day", "villages/a/b/conversations/2026-12-24-sim-day",
		"villages/beverly/conversations/2026-12-24-sim-day-2", "villages/beverly/conversations/2026-02-31-sim-day",
		"villages/beverly/conversations/x/2026-12-24-sim-day", "villages/beverly/dreams/2026-12-24-sim-day", "villages/Beverly/conversations/2026-12-24-sim-day",
	} {
		if v, _, ok := ParseVisitLog(slug); ok {
			t.Errorf("%s is taken for a visit to %q", slug, v)
		}
	}
}

func TestVisitVillageReadsTheHeader(t *testing.T) {
	const log = "\n\n[Tuesday 16:50 Josiah Thorne] \"I am away from home, in the village of Ipswich.\"\n"
	for _, c := range []struct{ content, slug, want string }{
		{DayHeader("2026-12-24", "Josiah Thorne", "Martha's Vineyard") + log, "marthas-vineyard", "Martha's Vineyard"},
		{DayHeader("2026-12-24", "Josiah Thorne", "Beverly") + "\r" + log, "beverly", "Beverly"},
		// Changed by hand: the folder decides.
		{DayHeader("2026-12-24", "Josiah Thorne", "Ipswich") + log, "st-johns", "St Johns"},
		{DayHeader("2026-12-24", "Josiah Thorne", "") + log, "beverly", "Beverly"},
		{"", "beverly", "Beverly"},
	} {
		if got := VisitVillage(c.content, c.slug); got != c.want {
			t.Errorf("VisitVillage(%.60q, %q) = %q, want %q", c.content, c.slug, got, c.want)
		}
	}
	if got := DayHeader("2026-12-24", "Josiah Thorne", ""); got != "Day: 2026-12-24 — Josiah Thorne" {
		t.Errorf("a day at home begins %q", got)
	}
}
