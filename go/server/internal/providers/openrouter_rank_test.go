package providers

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// Tests for the OpenRouter host ranker (LLM-1229). They drive rankOrder and
// rankObserve directly with a fake clock, config and endpoint list, and call
// refreshEndpoints / seedRank synchronously so nothing depends on goroutine
// timing. The endpoint refresh interval is set huge so rankOrder never starts
// a background read of its own after the first one.

const rankModelID = "deepseek/test-flash"

type rankFixture struct {
	p      *Providers
	now    time.Time
	mu     sync.Mutex
	hosts  map[string]*endpointHost
	alerts chan RankAlert
}

func newRankFixture(t *testing.T, extra mapConfig) *rankFixture {
	t.Helper()
	f := &rankFixture{
		now:    time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC),
		alerts: make(chan RankAlert, 16),
		hosts: map[string]*endpointHost{
			"sail-research": {Slug: "sail-research", Name: "Sail Research", Up: true, Input: 2e-8, Output: 2e-7, CacheRead: 1e-9, HasCacheRead: true},
			"deepinfra":     {Slug: "deepinfra", Name: "DeepInfra", Up: true, Input: 1e-7, Output: 3e-7, CacheRead: 3e-9, HasCacheRead: true},
		},
	}
	cfg := mapConfig{
		"virtual_agent_request_timeout":          "30",
		"provider_rank_endpoint_refresh_seconds": "1000000000",
	}
	for k, v := range extra {
		cfg[k] = v
	}
	f.p = &Providers{
		Config:    cfg,
		Now:       func() time.Time { return f.now },
		RankAlert: func(a RankAlert) { f.alerts <- a },
	}
	f.p.fetchEndpointsFunc = func(ctx context.Context, model string) (map[string]*endpointHost, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := map[string]*endpointHost{}
		for k, h := range f.hosts {
			c := *h
			out[k] = &c
		}
		return out, nil
	}
	// The first read, synchronous; rankOrder then sees a fresh list.
	f.p.refreshEndpoints(rankModelID)
	return f
}

func (f *rankFixture) setUp(slug string, up bool) {
	f.mu.Lock()
	f.hosts[slug].Up = up
	f.mu.Unlock()
}

// call sends one call with preference and reports it as served by servedBy
// (a provider name), billed at cost for the given tokens.
func (f *rankFixture) call(preference []string, servedBy string, input, cacheRead, output, cost float64) []string {
	order := f.p.rankOrder(rankModelID, preference)
	c := cost
	f.p.rankObserve(rankModelID, preference, order, servedBy, Usage{InputTokens: input, CacheReadInputTokens: cacheRead, OutputTokens: output, Cost: &c}, true)
	return order
}

func (f *rankFixture) state(t *testing.T) RankLadderState {
	t.Helper()
	st := f.p.RankState()
	if len(st) != 1 {
		t.Fatalf("ladders: %d", len(st))
	}
	return st[0]
}

func (f *rankFixture) host(t *testing.T, slug string) RankHostState {
	t.Helper()
	for _, h := range f.state(t).Hosts {
		if h.Host == slug {
			return h
		}
	}
	t.Fatalf("no host %s", slug)
	return RankHostState{}
}

func (f *rankFixture) alert(t *testing.T) RankAlert {
	t.Helper()
	select {
	case a := <-f.alerts:
		return a
	case <-time.After(2 * time.Second):
		t.Fatal("no alert")
	}
	return RankAlert{}
}

func (f *rankFixture) noAlert(t *testing.T) {
	t.Helper()
	select {
	case a := <-f.alerts:
		t.Fatalf("unexpected alert: %+v", a)
	case <-time.After(50 * time.Millisecond):
	}
}

var sailFirst = []string{"sail-research", "deepinfra"}

func TestRankKeepsConfiguredOrderWhenHealthy(t *testing.T) {
	f := newRankFixture(t, nil)
	for i := 0; i < 5; i++ {
		if got := f.call(sailFirst, "Sail Research", 1000, 0, 10, 0.00002); strings.Join(got, ",") != "sail-research,deepinfra" {
			t.Fatalf("call %d order: %v", i, got)
		}
	}
	f.noAlert(t)
}

// The 2026-12-05 incident: the head keeps failing and every call falls back.
func TestRankMovesAFailingHeadDownAndAlertsOnce(t *testing.T) {
	f := newRankFixture(t, nil)
	f.call(sailFirst, "DeepInfra", 1000, 0, 10, 0.0001)
	f.call(sailFirst, "DeepInfra", 1000, 0, 10, 0.0001)
	if st := f.state(t); st.Head != "sail-research" {
		t.Fatalf("moved down after 2 of 5: %+v", st)
	}
	f.call(sailFirst, "DeepInfra", 1000, 0, 10, 0.0001)
	st := f.state(t)
	if st.Head != "deepinfra" || strings.Join(st.Order, ",") != "deepinfra,sail-research" {
		t.Fatalf("after 3 fallbacks: head %s order %v", st.Head, st.Order)
	}
	if !f.host(t, "sail-research").MovedDown {
		t.Fatal("sail not moved down")
	}
	a := f.alert(t)
	if a.Host != "sail-research" || a.Model != rankModelID || strings.Join(a.Order, ",") != "deepinfra,sail-research" {
		t.Fatalf("alert: %+v", a)
	}
	// Calls now go to DeepInfra first and succeed; no second alert.
	for i := 0; i < 5; i++ {
		if got := f.call(sailFirst, "DeepInfra", 1000, 0, 10, 0.0001); got[0] != "deepinfra" {
			t.Fatalf("order: %v", got)
		}
	}
	f.noAlert(t)
}

func TestRankMovesDownAHostOpenRouterListsAsDown(t *testing.T) {
	f := newRankFixture(t, nil)
	f.setUp("sail-research", false)
	f.p.refreshEndpoints(rankModelID)
	f.call(sailFirst, "Sail Research", 1000, 0, 10, 0.00002) // creates the ladder
	f.p.refreshEndpoints(rankModelID)
	if got := f.state(t).Order; strings.Join(got, ",") != "deepinfra,sail-research" {
		t.Fatalf("order: %v", got)
	}
	if h := f.host(t, "sail-research"); !h.MovedDown || h.ListedUp == nil || *h.ListedUp {
		t.Fatalf("sail: %+v", h)
	}
}

func TestRankRecoveryWaitsForUpAndDoublesOnRepeat(t *testing.T) {
	f := newRankFixture(t, nil)
	for i := 0; i < 3; i++ {
		f.call(sailFirst, "DeepInfra", 1000, 0, 10, 0.0001)
	}
	f.alert(t)
	until := *f.host(t, "sail-research").DownUntil
	if d := until.Sub(f.now); d != 15*time.Minute {
		t.Fatalf("first wait: %s", d)
	}

	// The wait is over but OpenRouter still lists it as down: it stays down.
	f.setUp("sail-research", false)
	f.p.refreshEndpoints(rankModelID)
	f.now = f.now.Add(16 * time.Minute)
	f.call(sailFirst, "DeepInfra", 1000, 0, 10, 0.0001)
	if f.state(t).Head != "deepinfra" {
		t.Fatal("recovered while listed down")
	}

	// Listed up again: it takes the head back at once, as the earlier host.
	f.setUp("sail-research", true)
	f.p.refreshEndpoints(rankModelID)
	st := f.state(t)
	if st.Head != "sail-research" || st.LastChange == nil || st.LastChange.Reason != "recovered" {
		t.Fatalf("after recovery: %+v", st)
	}

	// It fails again within a day: the wait doubles.
	for i := 0; i < 3; i++ {
		f.call(sailFirst, "DeepInfra", 1000, 0, 10, 0.0001)
	}
	if d := f.host(t, "sail-research").DownUntil.Sub(f.now); d != 30*time.Minute {
		t.Fatalf("second wait: %s", d)
	}
	// Still one alert a day for this host.
	f.noAlert(t)
}

func TestRankPriceSwitchNeedsGainAndHold(t *testing.T) {
	f := newRankFixture(t, mapConfig{"provider_rank_trial_calls": "0"})
	// DeepInfra measured from the last day at 0.5 $/M tokens.
	var seed []RankSample
	for i := 0; i < 20; i++ {
		seed = append(seed, RankSample{At: f.now.Add(-time.Hour), ServedBy: "DeepInfra", Input: 1000, Cost: 0.0005})
	}
	f.p.RankSeed = func(ctx context.Context, model string) ([]RankSample, error) { return seed, nil }
	f.p.seedRank(rankModelID)
	f.p.ranker().model(rankModelID).seedStarted = true

	// Sail at 1.0 $/M: after enough samples to trust, DeepInfra (50% less)
	// takes the head.
	for i := 0; i < 14; i++ {
		f.call(sailFirst, "Sail Research", 1000, 0, 0, 0.001)
	}
	if f.state(t).Head != "sail-research" {
		t.Fatal("switched before sail had enough samples")
	}
	f.call(sailFirst, "Sail Research", 1000, 0, 0, 0.001)
	st := f.state(t)
	if st.Head != "deepinfra" || !strings.HasPrefix(st.LastChange.Reason, "price") {
		t.Fatalf("price switch: %+v", st)
	}
	f.noAlert(t)

	// DeepInfra's price rises to 2.0 $/M (a sale ends). Sail is now cheaper,
	// but the 6 h hold keeps the head until it has passed.
	// Checked on every call: a switch inside the loop would otherwise be
	// undone by the next calls, which report DeepInfra as the server.
	for i := 0; i < 200; i++ {
		f.call(sailFirst, "DeepInfra", 1000, 0, 0, 0.002)
		if f.state(t).Head != "deepinfra" {
			t.Fatalf("switched back inside the hold, call %d", i)
		}
	}
	f.now = f.now.Add(6*time.Hour + time.Minute)
	f.call(sailFirst, "DeepInfra", 1000, 0, 0, 0.002)
	if st := f.state(t); st.Head != "sail-research" {
		t.Fatalf("after the hold: %+v", st)
	}
}

func TestRankPriceSwitchIgnoresSmallGain(t *testing.T) {
	f := newRankFixture(t, mapConfig{"provider_rank_trial_calls": "0"})
	var seed []RankSample
	for i := 0; i < 20; i++ {
		seed = append(seed, RankSample{At: f.now.Add(-time.Hour), ServedBy: "DeepInfra", Input: 1000, Cost: 0.0009})
	}
	f.p.RankSeed = func(ctx context.Context, model string) ([]RankSample, error) { return seed, nil }
	f.p.seedRank(rankModelID)
	f.p.ranker().model(rankModelID).seedStarted = true
	for i := 0; i < 30; i++ {
		f.call(sailFirst, "Sail Research", 1000, 0, 0, 0.001)
	}
	if f.state(t).Head != "sail-research" {
		t.Fatal("switched for a 10% gain")
	}
}

func TestRankTrialMeasuresAnUnusedHostAndSwitches(t *testing.T) {
	f := newRankFixture(t, nil)
	// DeepInfra is head and measured at 1.0 $/M; Sail's catalog price would
	// make it far cheaper, so it gets a trial.
	pref := []string{"deepinfra", "sail-research"}
	for i := 0; i < 15; i++ {
		f.call(pref, "DeepInfra", 1000, 0, 0, 0.001)
	}
	st := f.state(t)
	if st.Trial != "sail-research" || st.Order[0] != "sail-research" {
		t.Fatalf("no trial: %+v", st)
	}
	// 20 trial calls at 0.3 $/M; the first 5 (cache warm-up) are not counted.
	for i := 0; i < 20; i++ {
		cost := 0.0003
		if i < 5 {
			cost = 0.01 // a cold cache, much dearer
		}
		if got := f.call(pref, "Sail Research", 1000, 0, 0, cost); got[0] != "sail-research" {
			t.Fatalf("trial call %d order: %v", i, got)
		}
	}
	st = f.state(t)
	if st.Trial != "" || st.Head != "sail-research" {
		t.Fatalf("after trial: %+v", st)
	}
	if h := f.host(t, "sail-research"); h.Samples != 15 || h.Rate == nil || *h.Rate > 0.31 {
		t.Fatalf("trial samples: %+v", h)
	}
	f.noAlert(t)
}

func TestRankTrialFailureMovesTheHostDownWithoutAlert(t *testing.T) {
	f := newRankFixture(t, nil)
	pref := []string{"deepinfra", "sail-research"}
	for i := 0; i < 15; i++ {
		f.call(pref, "DeepInfra", 1000, 0, 0, 0.001)
	}
	if f.state(t).Trial != "sail-research" {
		t.Fatal("no trial")
	}
	// The trial host fails once: the call fell back to DeepInfra.
	f.call(pref, "DeepInfra", 1000, 0, 0, 0.001)
	st := f.state(t)
	if st.Trial != "" || st.Head != "deepinfra" || !f.host(t, "sail-research").MovedDown {
		t.Fatalf("after trial failure: %+v", st)
	}
	f.noAlert(t)
	// No second trial within the retry time, even after it recovers.
	f.now = f.now.Add(time.Hour)
	f.p.refreshEndpoints(rankModelID)
	f.call(pref, "DeepInfra", 1000, 0, 0, 0.001)
	if st := f.state(t); st.Trial != "" {
		t.Fatalf("trial again inside the retry time: %+v", st)
	}
}

func TestRankHookStripsAutoRankAndSendsRankedOrder(t *testing.T) {
	for _, tc := range []struct {
		name, auto, want string
	}{
		{"on", "true", `{"allow_fallbacks":true,"order":["sail-research","deepinfra"]}`},
		{"master switch off", "false", `{"allow_fallbacks":true,"order":["sail-research","deepinfra"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRankFixture(t, mapConfig{"provider_rank_auto": tc.auto})
			c := run(t, f.p, "openrouter", rankModelID, `{"provider":{"order":["sail-research","deepinfra"],"auto_rank":true,"allow_fallbacks":true}}`,
				TextPrompt("sys"), "hi", &RawOpts{}, reply(openrouterOK), reply(emptyCatalog))
			if c.err != nil {
				t.Fatal(c.err)
			}
			if got := jsonText(c.body(t, 0)["provider"]); got != tc.want {
				t.Fatalf("provider: %s", got)
			}
			ladders := len(f.p.RankState())
			if tc.auto == "true" && ladders != 1 {
				t.Fatalf("ladders: %d", ladders)
			}
			if tc.auto == "false" && ladders != 0 {
				t.Fatalf("ranked while switched off: %d ladders", ladders)
			}
		})
	}
	// After failures the ranked order is what goes out.
	f := newRankFixture(t, nil)
	for i := 0; i < 3; i++ {
		f.call(sailFirst, "DeepInfra", 1000, 0, 10, 0.0001)
	}
	f.alert(t)
	c := run(t, f.p, "openrouter", rankModelID, `{"provider":{"order":["sail-research","deepinfra"],"auto_rank":true}}`,
		TextPrompt("sys"), "hi", &RawOpts{}, reply(openrouterOK), reply(emptyCatalog))
	if c.err != nil {
		t.Fatal(c.err)
	}
	if got := jsonText(c.body(t, 0)["provider"]); got != `{"order":["deepinfra","sail-research"]}` {
		t.Fatalf("provider: %s", got)
	}
}

func TestParseEndpointsGroupsByHost(t *testing.T) {
	body := `{"data":{"endpoints":[
		{"provider_name":"Sail Research","tag":"sail-research/fp4/us","status":-5,"pricing":{"prompt":"0.00000002","completion":"0.0000002","input_cache_read":"0.000000001"}},
		{"provider_name":"Sail Research","tag":"sail-research/fp4","status":-5,"pricing":{"prompt":"0.00000002","completion":"0.0000002"}},
		{"provider_name":"DeepInfra","tag":"deepinfra/fp8/flex","status":0,"pricing":{"prompt":"0.0000000784","completion":"0.0000002352","input_cache_read":"0.000000002352"}},
		{"provider_name":"DeepInfra","tag":"deepinfra/fp8","status":-2,"pricing":{"prompt":"0.000000098","completion":"0.000000294"}},
		{"provider_name":"Ambient","tag":"ambient","pricing":{"prompt":"0.000000045","completion":"0.00000025"}}
	]}}`
	hosts, err := parseEndpoints([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if h := hosts["sail-research"]; h == nil || h.Up || h.Name != "Sail Research" || !h.HasCacheRead {
		t.Fatalf("sail: %+v", h)
	}
	if h := hosts["deepinfra"]; h == nil || !h.Up || h.Input != 0.0000000784 {
		t.Fatalf("deepinfra (up if any endpoint is, cheapest price): %+v", h)
	}
	if h := hosts["ambient"]; h == nil || h.Up || h.HasCacheRead {
		t.Fatalf("ambient (no status is not up): %+v", h)
	}
	if _, err := parseEndpoints([]byte(`{"data":{"endpoints":[]}}`)); err == nil {
		t.Fatal("an empty list must be an error, not move every host down")
	}
}
