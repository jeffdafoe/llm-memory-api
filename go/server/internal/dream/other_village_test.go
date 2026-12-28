package dream

import (
	"strings"
	"testing"
)

func ledgersOf(log, self string) map[string]string {
	got := map[string]string{}
	for _, s := range buildPersonExcerptSections(log, self, extractSpeakers(log, self)) {
		got[s.slug] = strings.Join(s.ledger, "\n")
	}
	return got
}

// A person of another village has a name that holds a neighbor's name.
func TestSectionsKeepNamesakesApart(t *testing.T) {
	log := strings.Join([]string{
		`[Tuesday 10:24 Lewis Walker] "Josiah, I'll see to your boards today."`,
		`[Tuesday 10:25 Josiah Thorne] (paid Lewis Walker 4 coins for work)`,
		`[Tuesday 16:49 Lewis Walker of Beverly] "Evening to you, Master Thorne. Tell Lewis Walker of Salem I greet him."`,
		`[Tuesday 16:50 Josiah Thorne] (Lewis Walker of Beverly bought 6 spools of thread from you for 24 coins.)`,
		`[Tuesday 16:51 Josiah Thorne of Beverly] "Lewis Walker of Beverly is a fair man."`,
	}, "\n")
	got := ledgersOf(log, "zbbs-josiah-thorne")
	if l := got["lewis-walker"]; !strings.Contains(l, "4 coins for work") || strings.Contains(l, "Beverly") {
		t.Errorf("the neighbor's ledger: %q", l)
	}
	if l := got["lewis-walker-of-beverly"]; !strings.Contains(l, "24 coins") || strings.Contains(l, "4 coins for work") {
		t.Errorf("the other man's ledger: %q", l)
	}
	if _, ok := got["josiah-thorne-of-beverly"]; !ok {
		t.Error("the namesake has no section")
	}
}

// The other man trades and says nothing, so he is not among the day's people.
func TestSilentNamesakeIsNotTheNeighbor(t *testing.T) {
	const bought = `[Tuesday 16:50 Josiah Thorne] (Lewis Walker of Beverly bought 6 spools of thread from you for 24 coins.)`
	for _, c := range []struct {
		name, line string
		neighbor   bool
	}{
		{"the namesake", bought, false},
		{"both in one line", `[Tuesday 16:50 Josiah Thorne] (paid Lewis Walker of Beverly 2 coins for a letter to Lewis Walker)`, true},
		{"the neighbor before a small word", `[Tuesday 16:50 Josiah Thorne] (told Lewis Walker of the mill)`, true},
		{"the neighbor at the end", `[Tuesday 16:50 Josiah Thorne] (paid Lewis Walker)`, true},
	} {
		log := `[Tuesday 10:24 Lewis Walker] "Josiah, I'll see to your boards today."` + "\n" + c.line
		if got := ledgersOf(log, "zbbs-josiah-thorne")["lewis-walker"] != ""; got != c.neighbor {
			t.Errorf("%s: in the neighbor's file %v, want %v", c.name, got, c.neighbor)
		}
	}
}

// Speech that names the namesake is not addressed to the neighbor or to the
// villager himself.
func TestSpeechAboutNamesakes(t *testing.T) {
	log := strings.Join([]string{
		`[Tuesday 16:49 Lewis Walker] "Good day."`,
		`[Tuesday 16:49 Josiah Thorne of Beverly] "Good day."`,
		`[Tuesday 16:49 Lewis Walker of Beverly] "Good day."`,
		`[Tuesday 16:50 Hannah Boggs] "Lewis Walker of Beverly, sit down."`,
		`[Tuesday 16:51 Hannah Boggs] "Josiah Thorne of Beverly, sit down."`,
		`[Tuesday 16:52 Hannah Boggs] "Josiah Thorne, sit down by Lewis Walker of Beverly."`,
	}, "\n")
	found := false
	for _, s := range buildPersonExcerptSections(log, "zbbs-josiah-thorne", extractSpeakers(log, "zbbs-josiah-thorne")) {
		if s.slug != "hannah-boggs" {
			continue
		}
		if found = len(s.said) == 3; !found {
			t.Fatalf("Hannah said %q, want 3 lines", s.said)
		}
		for i, want := range []string{"addressed to Lewis Walker of Beverly)", "addressed to Josiah Thorne of Beverly)", ""} {
			_, mark, _ := strings.Cut(s.said[i], "(overheard — ")
			if mark != want {
				t.Errorf("%s: marked %q, want %q", s.said[i], mark, want)
			}
		}
	}
	if !found {
		t.Error("Hannah has no section")
	}
}
