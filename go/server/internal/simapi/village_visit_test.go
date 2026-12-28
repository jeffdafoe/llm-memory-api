package simapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
)

// pushDay posts one "had stew" day through the route, with extra added to the
// body's fields, for a dedicated or a shared agent, and returns the saved note
// (nil when none) and the error.
func pushDay(t *testing.T, mode, extra string) (map[string]any, *stream, error) {
	t.Helper()
	s := &stream{}
	script := []scriptStep{{Match: "FROM actors ac", Rows: [][]any{{float64(7), "zbbs-john-ellis", mode}}}}
	if mode == "sim-shared" {
		script = append(script, scriptStep{Match: "INSERT INTO sim_shared_actor"})
	}
	svc, _ := newService(t, scenario{Script: script}, s)
	r := httptest.NewRequest(http.MethodPost, "/v1/sim/conversation-day", nil)
	r = httpapi.WithStateValue(r, &httpapi.State{Body: json.RawMessage(`{"agent":"zbbs-john-ellis","day":"2026-12-15"` + extra +
		`,"events":[{"at":"2026-12-15T23:32:00Z","kind":"consumed","payload":{"item":"stew"}}]}`)})
	err := (&Routes{Service: svc}).conversationDay(httptest.NewRecorder(), r)
	for _, e := range s.events {
		if e["kind"] == "save" {
			return e, s, err
		}
	}
	return nil, s, err
}

func TestVisitIsStoredInTheVillagesFolder(t *testing.T) {
	const shared = `,"slug_prefix":"john-ellis/","actor":"John Ellis"`
	for _, c := range []struct{ name, mode, extra, slug, title, header string }{
		{"home", "sim", ``, "conversations/2026-12-15-sim-day", "Sim day — John Ellis — 2026-12-15", "Day: 2026-12-15 — John Ellis"},
		{"home, null", "sim", `,"village":null`, "conversations/2026-12-15-sim-day", "Sim day — John Ellis — 2026-12-15", "Day: 2026-12-15 — John Ellis"},
		{"visit", "sim", `,"village":"Beverly"`, "villages/beverly/conversations/2026-12-15-sim-day",
			"Sim day — John Ellis in Beverly — 2026-12-15", "Day: 2026-12-15 — John Ellis — away from home, in the village of Beverly"},
		{"shared home", "sim-shared", shared, "john-ellis/conversations/2026-12-15-sim-day",
			"Sim day — John Ellis — 2026-12-15", "Day: 2026-12-15 — John Ellis"},
		{"shared visit", "sim-shared", shared + `,"village":"Martha's Vineyard"`, "john-ellis/villages/marthas-vineyard/conversations/2026-12-15-sim-day",
			"Sim day — John Ellis in Martha's Vineyard — 2026-12-15", "Day: 2026-12-15 — John Ellis — away from home, in the village of Martha's Vineyard"},
	} {
		t.Run(c.name, func(t *testing.T) {
			note, _, err := pushDay(t, c.mode, c.extra)
			if err != nil {
				t.Fatal(err)
			}
			if note["slug"] != c.slug || note["title"] != c.title {
				t.Errorf("saved %v, %v", note["slug"], note["title"])
			}
			if want := c.header + "\n\n[Tuesday 23:32 John Ellis] (had stew)\n"; note["content"] != want {
				t.Errorf("content %q, want %q", note["content"], want)
			}
		})
	}
}

// A visit whose village cannot be used is refused, and never becomes a day at
// home. The engine skips a day on a 400, so the refusal is in the error log.
func TestBadVillageIsRefused(t *testing.T) {
	for _, village := range []string{`""`, `" "`, `"beverly"`, `"Isle of Wight"`, `"../Beverly"`, `"` + strings.Repeat("A", 41) + `"`, `7`, `false`, `["Beverly"]`, `{}`} {
		note, s, err := pushDay(t, "sim", `,"village":`+village)
		var apiErr *apierr.Error
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Errorf("%s: error %v, want a 400", village, err)
		}
		if note != nil {
			t.Errorf("%s: saved %v", village, note["slug"])
		}
		logged := false
		for _, e := range s.events {
			logged = logged || e["kind"] == "error" && e["action"] == "invalid-village"
		}
		if !logged {
			t.Errorf("%s: not in the error log", village)
		}
	}
}
