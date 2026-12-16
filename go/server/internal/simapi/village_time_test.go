package simapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
)

// distillAt distills one "had stew" event at each instant for a dedicated NPC
// and returns the saved note's lines and the recorded stream.
func distillAt(t *testing.T, day string, timezone any, instants ...string) ([]string, *stream) {
	t.Helper()
	s := &stream{}
	svc, _ := newService(t, scenario{Script: []scriptStep{
		{Match: "FROM actors ac", Rows: [][]any{{float64(7), "zbbs-john-ellis", "sim"}}},
	}}, s)
	events := make([]map[string]any, len(instants))
	for i, at := range instants {
		events[i] = map[string]any{"at": at, "kind": "consumed", "payload": map[string]any{"item": "stew"}}
	}
	raw, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Distill(context.Background(), DistillInput{
		Agent: "zbbs-john-ellis", AgentIsString: true, Day: day, Events: parse(t, raw), Timezone: timezone,
		SlugPrefix: jsutil.Undefined, Actor: jsutil.Undefined,
	}); err != nil {
		t.Fatal(err)
	}
	for _, e := range s.events {
		if e["kind"] == "save" {
			if want := "conversations/" + day + "-sim-day"; e["slug"] != want {
				t.Errorf("slug %v, want %s", e["slug"], want)
			}
			_, body, _ := strings.Cut(strings.TrimSpace(e["content"].(string)), "\n\n")
			return strings.Split(body, "\n"), s
		}
	}
	t.Fatal("no note saved")
	return nil, nil
}

// The labels are in the village's time, not UTC (LLM-1346): the dream
// writers believe them, and an evening sale labeled 23:32 was remembered as
// one past midnight.
func TestLabelsAreInVillageTime(t *testing.T) {
	const newYork = "America/New_York"
	for _, c := range []struct {
		name, day string
		timezone  any
		at, want  []string
	}{
		{"winter", "2026-12-15", newYork,
			[]string{"2026-12-15T00:34:00Z", "2026-12-15T04:59:59Z", "2026-12-15T05:00:00Z", "2026-12-15T23:32:00Z"},
			[]string{"Monday 19:34", "Monday 23:59", "Tuesday 00:00", "Tuesday 18:32"}},
		{"summer", "2026-07-15", newYork,
			[]string{"2026-07-15T00:00:00Z", "2026-07-15T23:32:00Z"},
			[]string{"Tuesday 20:00", "Wednesday 19:32"}},
		// Clocks go forward at 07:00 UTC: 01:59 is followed by 03:00.
		{"spring change", "2027-03-14", newYork,
			[]string{"2027-03-14T00:00:00Z", "2027-03-14T06:59:00Z", "2027-03-14T07:00:00Z", "2027-03-14T23:59:00Z"},
			[]string{"Saturday 19:00", "Sunday 01:59", "Sunday 03:00", "Sunday 19:59"}},
		// Clocks go back at 06:00 UTC: the hour from 01:00 comes twice, and
		// the lines stay in the order things happened.
		{"autumn change", "2026-11-01", newYork,
			[]string{"2026-11-01T00:00:00Z", "2026-11-01T05:59:00Z", "2026-11-01T06:00:00Z", "2026-11-01T23:59:00Z"},
			[]string{"Saturday 20:00", "Sunday 01:59", "Sunday 01:00", "Sunday 18:59"}},
		{"no timezone", "2026-12-15", jsutil.Undefined, []string{"2026-12-15T23:32:00Z"}, []string{"Tuesday 23:32"}},
		{"empty timezone", "2026-12-15", "", []string{"2026-12-15T23:32:00Z"}, []string{"Tuesday 23:32"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			lines, s := distillAt(t, c.day, c.timezone, c.at...)
			if len(lines) != len(c.want) {
				t.Fatalf("lines %q, want %d", lines, len(c.want))
			}
			for i, want := range c.want {
				if !strings.HasPrefix(lines[i], "["+want+" John Ellis] (") {
					t.Errorf("line %d: %q, want the label %s", i, lines[i], want)
				}
			}
			if n := unknownTimezones(s); n != 0 {
				t.Errorf("%d unknown-timezone errors", n)
			}
		})
	}
}

func unknownTimezones(s *stream) int {
	n := 0
	for _, e := range s.events {
		if e["kind"] == "error" && e["action"] == "unknown-timezone" {
			n++
		}
	}
	return n
}

// A timezone that cannot be used does not refuse the push, which would lose
// the day: the note is saved with UTC labels and the error is logged.
func TestUnknownTimezoneKeepsTheDay(t *testing.T) {
	for _, timezone := range []any{"Salem/Village", "Local", "../etc/passwd", "a\nb", true, false, 0.0} {
		lines, s := distillAt(t, "2026-12-15", timezone, "2026-12-15T23:32:00Z")
		if len(lines) != 1 || !strings.HasPrefix(lines[0], "[Tuesday 23:32 ") {
			t.Errorf("%v: lines %q, want one UTC label", timezone, lines)
		}
		if n := unknownTimezones(s); n != 1 {
			t.Errorf("%v: %d errors logged, want 1", timezone, n)
		}
	}
}

// The route hands the body's timezone to the distiller.
func TestConversationDayRouteReadsTimezone(t *testing.T) {
	s := &stream{}
	svc, _ := newService(t, scenario{Script: []scriptStep{
		{Match: "FROM actors ac", Rows: [][]any{{float64(7), "zbbs-john-ellis", "sim"}}},
	}}, s)
	rt := &Routes{Service: svc}
	r := httptest.NewRequest(http.MethodPost, "/v1/sim/conversation-day", nil)
	r = httpapi.WithStateValue(r, &httpapi.State{Body: []byte(`{"agent":"zbbs-john-ellis","day":"2026-12-15","timezone":"America/New_York",` +
		`"events":[{"at":"2026-12-15T23:32:00Z","kind":"consumed","payload":{"item":"stew"}}]}`)})
	if err := rt.conversationDay(httptest.NewRecorder(), r); err != nil {
		t.Fatal(err)
	}
	for _, e := range s.events {
		if e["kind"] == "save" && strings.Contains(e["content"].(string), "[Tuesday 18:32 John Ellis]") {
			return
		}
	}
	t.Errorf("no note with a village-time label: %v", s.events)
}
