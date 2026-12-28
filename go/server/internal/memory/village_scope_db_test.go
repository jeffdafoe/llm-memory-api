package memory

import (
	"encoding/json"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// The search that keeps a villager's notes about other villages apart from
// those of home (LLM-1548), through the route and against a real Postgres, in
// both search modes. "zbbs-josiah" has an agent of his own; "vendor" is shared
// by Lewis and Silence. Both know two people named Hannah.
func TestSearchKeepsVillagesApart(t *testing.T) {
	notes := map[string][]string{
		"zbbs-josiah": {
			"dreams/home", "learnings/home", "context/people/hannah-boggs", "context/people/hannah-boggs-of-beverly", "context/people/hannah-boggs-of-ipswich",
			"villages/beverly/dreams/visit", "villages/beverly/conversations/2026-12-24-sim-day", "villages/ipswich/learnings/visit",
			"villages/beverly-farms/dreams/visit", "notes/villages/beverly",
		},
		"vendor": {
			"lewis-walker/dreams/home", "lewis-walker/villages/beverly/dreams/visit", "lewis-walker/villages/ipswich/dreams/visit",
			"silence-walker/dreams/home", "silence-walker/villages/beverly/dreams/visit",
		},
	}
	home := []string{"dreams/home", "learnings/home", "context/people/hannah-boggs", "notes/villages/beverly"}
	beverly := []string{"villages/beverly/dreams/visit", "villages/beverly/conversations/2026-12-24-sim-day", "context/people/hannah-boggs-of-beverly"}
	const lewis = `,"slug_prefix":"lewis-walker/"`

	for _, mode := range []struct {
		name     string
		embedder Embedder
	}{{"vector", fixedEmbedder{}}, {"keyword", failingEmbedder{outage}}} {
		t.Run(mode.name, func(t *testing.T) {
			s, pool, _ := fallbackService(t, mode.embedder)
			exec(t, pool, "INSERT INTO actors (id, name) VALUES (7, 'zbbs-josiah'), (8, 'vendor')")
			for namespace, slugs := range notes {
				for _, slug := range slugs {
					seedChunk(t, pool, namespace, slug, "Hannah Boggs keeps the inn.", someVector)
				}
			}
			rt := &Routes{Service: s, Namespaces: &permissions.Namespaces{DB: pool}}
			for _, c := range []struct {
				name, namespace, fields string
				want                    []string
			}{
				{"no field", "zbbs-josiah", ``, notes["zbbs-josiah"]},
				{"both fields empty", "zbbs-josiah", `,"village":null,"home_only":false`, notes["zbbs-josiah"]},
				{"home", "zbbs-josiah", `,"home_only":true`, home},
				{"home, empty prefix", "zbbs-josiah", `,"home_only":true,"slug_prefix":""`, home},
				{"Beverly", "zbbs-josiah", `,"village":"Beverly"`, beverly},
				{"a village never visited", "zbbs-josiah", `,"village":"Marblehead"`, nil},
				{"shared, no field", "vendor", lewis, notes["vendor"][:3]},
				{"shared, home", "vendor", lewis + `,"home_only":true`, []string{"lewis-walker/dreams/home"}},
				{"shared, Beverly", "vendor", lewis + `,"village":"Beverly"`, []string{"lewis-walker/villages/beverly/dreams/visit"}},
			} {
				actor := 7
				if c.namespace == "vendor" {
					actor = 8
				}
				r := httptest.NewRequest("POST", "/v1/memory/search", nil)
				r = httpapi.WithStateValue(r, &httpapi.State{AuthenticatedAgent: c.namespace, ActorID: actor, Body: json.RawMessage(
					`{"query":"Hannah Boggs inn","limit":50,"no_access_stamp":true,"namespace":"` + c.namespace + `"` + c.fields + `}`)})
				rec := httptest.NewRecorder()
				if err := rt.search(rec, r); err != nil {
					t.Fatal(err)
				}
				var res struct {
					Results []struct {
						SourceFile string `json:"source_file"`
					} `json:"results"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, hit := range res.Results {
					got = append(got, hit.SourceFile)
				}
				want := append([]string(nil), c.want...)
				sort.Strings(got)
				sort.Strings(want)
				if !sameList(got, want) {
					t.Errorf("%s: found %v, want %v", c.name, got, want)
				}
			}
		})
	}
}

// A value that cannot be used is a 400 before any search: a search that
// ignored it would mix the villages.
func TestSearchRefusesBadVillageFields(t *testing.T) {
	for fields, want := range map[string]string{
		`"village":""`:                         "Invalid village",
		`"village":"beverly"`:                  "Invalid village",
		`"village":"Bev%"`:                     "Invalid village",
		`"village":7`:                          "village must be a string",
		`"home_only":"true"`:                   "home_only must be a boolean",
		`"home_only":1`:                        "home_only must be a boolean",
		`"village":"Beverly","home_only":true`: "not both",
		`"home_only":true,"slug_prefix":"lewis-walker"`:        "slug_prefix",
		`"home_only":true,"slug_prefix":"lewis-walker/notes/"`: "slug_prefix",
		`"village":"Beverly","slug_prefix":"Lewis-Walker/"`:    "slug_prefix",
		`"home_only":true,"slug_prefix":7`:                     "slug_prefix",
	} {
		r := httptest.NewRequest("POST", "/v1/memory/search", nil)
		r = httpapi.WithStateValue(r, &httpapi.State{AuthenticatedAgent: "zbbs-josiah", ActorID: 7, Body: json.RawMessage(
			`{"query":"inn","namespace":"zbbs-josiah",` + fields + `}`)})
		rec := httptest.NewRecorder()
		// No service: a request that is let through panics.
		if err := (&Routes{}).search(rec, r); err != nil {
			t.Fatal(err)
		}
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("{%s}: %d %s, want a 400 about %q", fields, rec.Code, rec.Body.String(), want)
		}
	}
}
