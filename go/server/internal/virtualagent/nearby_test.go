package virtualagent

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A sim NPC's Impressions are of the people the engine names in
// nearby_people, and only of them: names in the text of the perception load
// nothing (LLM-1324).
func TestSimImpressionsComeFromNearbyPeople(t *testing.T) {
	const scenario = "sim turn with tool history"
	for _, c := range []struct {
		name   string
		nearby []string
		want   bool
	}{
		{"one known person nearby", []string{"Anne Hale"}, true},
		{"someone with no file", []string{"Moses James"}, false},
		{"nobody nearby, a name in the text", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var sc *chatScenario
			for _, g := range loadChatGoldens(t).Chat {
				if g.Name == scenario {
					sc = &g
					break
				}
			}
			if sc == nil {
				t.Fatal("scenario missing")
			}
			s, r := newChatService(t, sc)
			d := directChatFrom(t, sc.Inputs[0])
			if !strings.Contains(*d.Message, "Anne Hale") {
				t.Fatal("the perception does not name Anne Hale")
			}
			d.NearbyPeople = c.nearby
			if _, err := s.HandleDirectChat(context.Background(), d); err != nil {
				t.Fatal(err)
			}
			time.Sleep(20 * time.Millisecond)
			r.mu.Lock()
			defer r.mu.Unlock()
			if len(r.calls) != 1 {
				t.Fatalf("provider called %d times", len(r.calls))
			}
			if got := strings.Contains(jsonOf(r.calls[0]), "## Your impressions of Anne Hale"); got != c.want {
				t.Errorf("impressions of Anne Hale in the request: %v, want %v", got, c.want)
			}
		})
	}
}
