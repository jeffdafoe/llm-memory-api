package virtualagent

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/chat"
)

// A sim NPC's Impressions are of the people the engine names in
// nearby_people on that very call, and only of them (LLM-1324).
func TestSimImpressionsComeFromNearbyPeople(t *testing.T) {
	const heading = "## Your impressions of "
	type service struct {
		s *Service
		r *recorder
	}
	start := func(t *testing.T, scenario string) (service, []chat.DirectChat) {
		t.Helper()
		for _, g := range loadChatGoldens(t).Chat {
			if g.Name != scenario {
				continue
			}
			s, r := newChatService(t, &g)
			var calls []chat.DirectChat
			for _, in := range g.Inputs {
				calls = append(calls, directChatFrom(t, in))
			}
			return service{s, r}, calls
		}
		t.Fatalf("no scenario %q", scenario)
		return service{}, nil
	}
	// turn runs one engine call and tells whether the provider got any
	// Impressions.
	turn := func(t *testing.T, sv service, d chat.DirectChat, nearby []string) bool {
		t.Helper()
		d.NearbyPeople = nearby
		if _, err := sv.s.HandleDirectChat(context.Background(), d); err != nil {
			t.Fatal(err)
		}
		sv.r.mu.Lock()
		defer sv.r.mu.Unlock()
		if len(sv.r.calls) == 0 {
			t.Fatal("the provider was not called")
		}
		return strings.Contains(jsonOf(sv.r.calls[len(sv.r.calls)-1]), heading)
	}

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
			sv, calls := start(t, "sim turn with tool history")
			// The line the server once read the names from.
			if !slices.Contains(strings.Split(*calls[0].Message, "\n"), "huddle: with Anne Hale") {
				t.Fatal("the perception does not name Anne Hale")
			}
			if got := turn(t, sv, calls[0], c.nearby); got != c.want {
				t.Errorf("Impressions in the request: %v, want %v", got, c.want)
			}
		})
	}

	t.Run("a tool-result call uses its own names, not the last call's", func(t *testing.T) {
		sv, calls := start(t, "sim people nearby on each call")
		if !calls[1].IsToolResultCall || *calls[0].SceneID != *calls[1].SceneID {
			t.Fatal("the second call is not a tool-result call of the same scene")
		}
		if !turn(t, sv, calls[0], []string{"Anne Hale"}) {
			t.Error("no Impressions on the first call")
		}
		if turn(t, sv, calls[1], nil) {
			t.Error("a call with no names got the Impressions of the call before")
		}
	})
}
