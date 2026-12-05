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

func upHost(slug, name string, in, out, cacheRead float64) *endpointHost {
	return &endpointHost{Slug: slug, Name: name, Up: true, Prices: []priceTuple{{Input: in, Output: out, CacheRead: cacheRead, HasCacheRead: true}}}
}

func newRankFixture(t *testing.T, extra mapConfig) *rankFixture {
	t.Helper()
	f := &rankFixture{
		now:    time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC),
		alerts: make(chan RankAlert, 16),
		hosts: map[string]*endpointHost{
			"sail-research": upHost("sail-research", "Sail Research", 2e-8, 2e-7, 1e-9),
			"deepinfra":     upHost("deepinfra", "DeepInfra", 1e-7, 3e-7, 3e-9),
			"ambient":       upHost("ambient", "Ambient", 4.5e-8, 2.5e-7, 2.5e-9),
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
			c.Prices = append([]priceTuple(nil), h.Prices...)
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

func (f *rankFixture) delist(slug string) {
	f.mu.Lock()
	delete(f.hosts, slug)
	f.mu.Unlock()
}

// seed loads samples as the start-up read-back would.
func (f *rankFixture) seed(samples []RankSample) {
	f.p.RankSeed = func(ctx context.Context, model string, before time.Time) ([]RankSample, error) { return samples, nil }
	f.p.seedRank(rankModelID, f.now.Add(time.Second))
	f.p.RankSeed = nil
}

func samplesAt(at time.Time, servedBy string, n int, input, cost float64) []RankSample {
	var out []RankSample
	for i := 0; i < n; i++ {
		out = append(out, RankSample{At: at, ServedBy: servedBy, Input: input, Cost: cost})
	}
	return out
}

// dispatch sends a call and returns its order and ticket without an answer.
func (f *rankFixture) dispatch(preference []string) ([]string, rankTicket) {
	return f.p.rankOrder(rankModelID, preference)
}

func (f *rankFixture) answer(preference, order []string, ticket rankTicket, servedBy string, input, cost float64) {
	c := cost
	f.p.rankObserve(rankModelID, preference, order, ticket, servedBy, Usage{InputTokens: input, Cost: &c}, true)
}

// call sends one call and answers it at once as served by servedBy.
func (f *rankFixture) call(preference []string, servedBy string, input, cost float64) []string {
	order, ticket := f.dispatch(preference)
	f.answer(preference, order, ticket, servedBy, input, cost)
	return order
}

func (f *rankFixture) ladder(t *testing.T, preference []string) RankLadderState {
	t.Helper()
	for _, l := range f.p.RankState() {
		if strings.Join(l.Preference, ",") == strings.Join(preference, ",") {
			return l
		}
	}
	t.Fatalf("no ladder %v", preference)
	return RankLadderState{}
}

func (f *rankFixture) host(t *testing.T, preference []string, slug string) RankHostState {
	t.Helper()
	for _, h := range f.ladder(t, preference).Hosts {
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

func joined(s []string) string { return strings.Join(s, ",") }

var sailFirst = []string{"sail-research", "deepinfra"}

func TestRankKeepsConfiguredOrderWhenHealthy(t *testing.T) {
	f := newRankFixture(t, mapConfig{"provider_rank_trial_calls": "0"})
	for i := 0; i < 5; i++ {
		if got := f.call(sailFirst, "Sail Research", 1000, 0.00002); joined(got) != "sail-research,deepinfra" {
			t.Fatalf("call %d order: %v", i, got)
		}
	}
	f.noAlert(t)
}

// The 2026-12-05 incident: the head keeps failing and every call falls back.
func TestRankMovesAFailingHeadDownAndAlertsOnce(t *testing.T) {
	f := newRankFixture(t, nil)
	f.call(sailFirst, "DeepInfra", 1000, 0.0001)
	f.call(sailFirst, "DeepInfra", 1000, 0.0001)
	if st := f.ladder(t, sailFirst); st.Head != "sail-research" {
		t.Fatalf("moved down after 2 of 5: %+v", st)
	}
	f.call(sailFirst, "DeepInfra", 1000, 0.0001)
	st := f.ladder(t, sailFirst)
	if st.Head != "deepinfra" || joined(st.Order) != "deepinfra,sail-research" {
		t.Fatalf("after 3 fallbacks: head %s order %v", st.Head, st.Order)
	}
	a := f.alert(t)
	if a.Host != "sail-research" || a.Model != rankModelID || joined(a.Order) != "deepinfra,sail-research" {
		t.Fatalf("alert: %+v", a)
	}
	for i := 0; i < 5; i++ {
		if got := f.call(sailFirst, "DeepInfra", 1000, 0.0001); got[0] != "deepinfra" {
			t.Fatalf("order: %v", got)
		}
	}
	f.noAlert(t)
}

// A ladder made after the endpoint list already shows an outage avoids the
// down host on its very first call, with no second read.
func TestRankNewLadderUsesTheCachedOutage(t *testing.T) {
	f := newRankFixture(t, nil)
	f.setUp("sail-research", false)
	f.p.refreshEndpoints(rankModelID)
	if got, _ := f.dispatch(sailFirst); joined(got) != "deepinfra,sail-research" {
		t.Fatalf("first order: %v", got)
	}
	if h := f.host(t, sailFirst, "sail-research"); !h.MovedDown || h.ListedUp == nil || *h.ListedUp {
		t.Fatalf("sail: %+v", h)
	}
}

func TestRankRecoveryWaitsForUpAndDoublesOnRepeat(t *testing.T) {
	f := newRankFixture(t, nil)
	for i := 0; i < 3; i++ {
		f.call(sailFirst, "DeepInfra", 1000, 0.0001)
	}
	f.alert(t)
	if d := f.host(t, sailFirst, "sail-research").DownUntil.Sub(f.now); d != 15*time.Minute {
		t.Fatalf("first wait: %s", d)
	}
	// The wait is over but OpenRouter lists it as down: it stays down.
	f.setUp("sail-research", false)
	f.p.refreshEndpoints(rankModelID)
	f.now = f.now.Add(16 * time.Minute)
	f.call(sailFirst, "DeepInfra", 1000, 0.0001)
	if f.ladder(t, sailFirst).Head != "deepinfra" {
		t.Fatal("recovered while listed down")
	}
	// Listed up again: it takes the head back at once, as the earlier host.
	f.setUp("sail-research", true)
	f.p.refreshEndpoints(rankModelID)
	st := f.ladder(t, sailFirst)
	if st.Head != "sail-research" || st.LastChange == nil || st.LastChange.Reason != "recovered" {
		t.Fatalf("after recovery: %+v", st)
	}
	// It fails again within a day: the wait doubles; still one alert a day.
	for i := 0; i < 3; i++ {
		f.call(sailFirst, "DeepInfra", 1000, 0.0001)
	}
	if d := f.host(t, sailFirst, "sail-research").DownUntil.Sub(f.now); d != 30*time.Minute {
		t.Fatalf("second wait: %s", d)
	}
	f.noAlert(t)
}

// One host stays delisted for good: recovery of another host and the normal
// price rules still work.
func TestRankOneHostDownForGoodDoesNotBlockRanking(t *testing.T) {
	f := newRankFixture(t, mapConfig{"provider_rank_trial_calls": "0"})
	pref := []string{"sail-research", "deepinfra", "ambient"}
	f.delist("ambient")
	f.p.refreshEndpoints(rankModelID)
	f.call(pref, "Sail Research", 1000, 0.00002)
	if !f.host(t, pref, "ambient").MovedDown {
		t.Fatal("ambient not moved down")
	}
	// Sail fails, DeepInfra leads; Sail recovers and takes the head back.
	for i := 0; i < 3; i++ {
		f.call(pref, "DeepInfra", 1000, 0.001)
	}
	if f.ladder(t, pref).Head != "deepinfra" {
		t.Fatal("no health switch")
	}
	f.now = f.now.Add(16 * time.Minute)
	f.call(pref, "DeepInfra", 1000, 0.001)
	if st := f.ladder(t, pref); st.Head != "sail-research" || st.LastChange.Reason != "recovered" {
		t.Fatalf("no recovery: %+v", st)
	}
	// Price rules run with ambient still down: Sail at 2.0 $/M, DeepInfra
	// measured at 1.0 $/M by the fallbacks above plus the read-back.
	f.seed(samplesAt(f.now.Add(-time.Hour), "DeepInfra", 20, 1000, 0.001))
	f.now = f.now.Add(7 * time.Hour)
	for i := 0; i < 15; i++ {
		f.call(pref, "Sail Research", 1000, 0.002)
	}
	st := f.ladder(t, pref)
	if st.Head != "deepinfra" || !strings.HasPrefix(st.LastChange.Reason, "price") {
		t.Fatalf("no price switch while ambient is down: %+v", st)
	}
	if !f.host(t, pref, "ambient").MovedDown {
		t.Fatal("ambient came back without being listed")
	}
}

func TestRankPriceSwitchNeedsGainAndHold(t *testing.T) {
	f := newRankFixture(t, mapConfig{"provider_rank_trial_calls": "0"})
	f.seed(samplesAt(f.now.Add(-time.Hour), "DeepInfra", 20, 1000, 0.0005))
	for i := 0; i < 14; i++ {
		f.call(sailFirst, "Sail Research", 1000, 0.001)
	}
	if f.ladder(t, sailFirst).Head != "sail-research" {
		t.Fatal("switched before sail had enough samples")
	}
	f.call(sailFirst, "Sail Research", 1000, 0.001)
	st := f.ladder(t, sailFirst)
	if st.Head != "deepinfra" || !strings.HasPrefix(st.LastChange.Reason, "price") {
		t.Fatalf("price switch: %+v", st)
	}
	f.noAlert(t)
	// DeepInfra's price rises to 2.0 $/M (a sale ends). Sail is now cheaper,
	// but the hold keeps the head. Checked on every call: a switch inside the
	// loop would otherwise be undone by the next calls.
	for i := 0; i < 200; i++ {
		f.call(sailFirst, "DeepInfra", 1000, 0.002)
		if f.ladder(t, sailFirst).Head != "deepinfra" {
			t.Fatalf("switched back inside the hold, call %d", i)
		}
	}
	f.now = f.now.Add(6*time.Hour + time.Minute)
	f.call(sailFirst, "DeepInfra", 1000, 0.002)
	if st := f.ladder(t, sailFirst); st.Head != "sail-research" {
		t.Fatalf("after the hold: %+v", st)
	}
}

func TestRankPriceSwitchIgnoresSmallGain(t *testing.T) {
	f := newRankFixture(t, mapConfig{"provider_rank_trial_calls": "0"})
	f.seed(samplesAt(f.now.Add(-time.Hour), "DeepInfra", 20, 1000, 0.0009))
	for i := 0; i < 30; i++ {
		f.call(sailFirst, "Sail Research", 1000, 0.001)
	}
	if f.ladder(t, sailFirst).Head != "sail-research" {
		t.Fatal("switched for a 10% gain")
	}
}

var deepinfraFirst = []string{"deepinfra", "sail-research"}

// measureDeepInfra makes DeepInfra the measured head at 1.0 $/M, so Sail's
// catalog price starts a trial.
func measureDeepInfra(t *testing.T, f *rankFixture) {
	t.Helper()
	for i := 0; i < 15; i++ {
		f.call(deepinfraFirst, "DeepInfra", 1000, 0.001)
	}
	if st := f.ladder(t, deepinfraFirst); st.Trial != "sail-research" {
		t.Fatalf("no trial: %+v", st)
	}
}

// Answers come back in reverse order: the warm-up is by slot, not by arrival,
// and the head changes only once every slot has answered.
func TestRankTrialMeasuresAnUnusedHostAndSwitches(t *testing.T) {
	f := newRankFixture(t, nil)
	measureDeepInfra(t, f)
	type sent struct {
		order  []string
		ticket rankTicket
	}
	var calls []sent
	for i := 0; i < 20; i++ {
		o, tk := f.dispatch(deepinfraFirst)
		if o[0] != "sail-research" || tk.trialID == 0 || tk.slot != i {
			t.Fatalf("trial call %d: %v %+v", i, o, tk)
		}
		calls = append(calls, sent{o, tk})
	}
	// Past the 20 slots, calls go to the head again.
	if o, tk := f.dispatch(deepinfraFirst); o[0] != "deepinfra" || tk.trialID != 0 {
		t.Fatalf("call past the trial: %v %+v", o, tk)
	}
	for i := 19; i >= 0; i-- {
		cost := 0.0003
		if calls[i].ticket.slot < 5 {
			cost = 0.01 // a cold cache, much dearer
		}
		if i == 0 && f.ladder(t, deepinfraFirst).Head != "deepinfra" {
			t.Fatal("head changed before every slot answered")
		}
		f.answer(deepinfraFirst, calls[i].order, calls[i].ticket, "Sail Research", 1000, cost)
	}
	st := f.ladder(t, deepinfraFirst)
	if st.Trial != "" || st.Head != "sail-research" {
		t.Fatalf("after trial: %+v", st)
	}
	if h := f.host(t, deepinfraFirst, "sail-research"); h.Samples != 15 || h.Rate == nil || *h.Rate > 0.31 {
		t.Fatalf("trial samples: %+v", h)
	}
	f.noAlert(t)
}

// 19 slots succeed and the last answer, late, is a fallback: the trial fails
// and the host is moved down, without an alert.
func TestRankLateTrialFallbackStillFailsTheTrial(t *testing.T) {
	f := newRankFixture(t, nil)
	measureDeepInfra(t, f)
	var orders [][]string
	var tickets []rankTicket
	for i := 0; i < 20; i++ {
		o, tk := f.dispatch(deepinfraFirst)
		orders, tickets = append(orders, o), append(tickets, tk)
	}
	for i := 0; i < 19; i++ {
		f.answer(deepinfraFirst, orders[i], tickets[i], "Sail Research", 1000, 0.0003)
	}
	if st := f.ladder(t, deepinfraFirst); st.Head != "deepinfra" || st.Trial != "sail-research" {
		t.Fatalf("decided before the last slot: %+v", st)
	}
	f.answer(deepinfraFirst, orders[19], tickets[19], "DeepInfra", 1000, 0.001)
	st := f.ladder(t, deepinfraFirst)
	if st.Trial != "" || st.Head != "deepinfra" || !f.host(t, deepinfraFirst, "sail-research").MovedDown {
		t.Fatalf("after the late fallback: %+v", st)
	}
	f.noAlert(t)
	// No new trial within the retry time.
	f.now = f.now.Add(time.Hour)
	f.p.refreshEndpoints(rankModelID)
	f.call(deepinfraFirst, "DeepInfra", 1000, 0.001)
	if st := f.ladder(t, deepinfraFirst); st.Trial != "" {
		t.Fatalf("trial again inside the retry time: %+v", st)
	}
}

// A trial's samples count only when it finishes: while a warm-up slot is
// still out, another ladder of the same model must not promote the host, and
// a late fallback must leave no samples behind.
func TestRankUnfinishedTrialDoesNotLeakToOtherLadders(t *testing.T) {
	f := newRankFixture(t, nil)
	measureDeepInfra(t, f)
	other := []string{"deepinfra", "sail-research", "ambient"}
	f.call(other, "DeepInfra", 1000, 0.001)
	var orders [][]string
	var tickets []rankTicket
	for i := 0; i < 20; i++ {
		o, tk := f.dispatch(deepinfraFirst)
		orders, tickets = append(orders, o), append(tickets, tk)
	}
	// Every slot but warm-up slot 0 answers, cheap.
	for i := 1; i < 20; i++ {
		f.answer(deepinfraFirst, orders[i], tickets[i], "Sail Research", 1000, 0.0003)
	}
	if h := f.host(t, other, "sail-research"); h.Samples != 0 {
		t.Fatalf("trial samples published early: %+v", h)
	}
	f.call(other, "DeepInfra", 1000, 0.001)
	if st := f.ladder(t, other); st.Head != "deepinfra" {
		t.Fatalf("other ladder promoted the trial host: %+v", st)
	}
	// The warm-up slot falls back late: the trial fails, nothing is kept.
	f.answer(deepinfraFirst, orders[0], tickets[0], "DeepInfra", 1000, 0.001)
	if h := f.host(t, deepinfraFirst, "sail-research"); !h.MovedDown || h.Samples != 0 {
		t.Fatalf("after the late fallback: %+v", h)
	}
}

// A trial call that errors reports with no host: the slot is resolved and
// the trial can still finish.
func TestRankTrialSlotResolvedOnError(t *testing.T) {
	f := newRankFixture(t, mapConfig{"provider_rank_trial_calls": "3", "provider_rank_trial_warmup_calls": "0", "provider_rank_min_samples": "2"})
	for i := 0; i < 2; i++ {
		f.call(deepinfraFirst, "DeepInfra", 1000, 0.001)
	}
	o, tk := f.dispatch(deepinfraFirst)
	if tk.trialID == 0 {
		t.Fatalf("no trial: %+v", f.ladder(t, deepinfraFirst))
	}
	f.p.rankObserve(rankModelID, deepinfraFirst, o, tk, "", Usage{}, false) // the call errored
	f.call(deepinfraFirst, "Sail Research", 1000, 0.0003)
	f.call(deepinfraFirst, "Sail Research", 1000, 0.0003)
	if st := f.ladder(t, deepinfraFirst); st.Trial != "" || st.Head != "sail-research" {
		t.Fatalf("trial did not finish: %+v", st)
	}
}

// A host with no endpoint that is up and fully priced never gets a trial.
func TestRankNoTrialWithoutAUsablePrice(t *testing.T) {
	f := newRankFixture(t, nil)
	f.mu.Lock()
	f.hosts["sail-research"].Prices = nil
	f.mu.Unlock()
	f.p.refreshEndpoints(rankModelID)
	for i := 0; i < 20; i++ {
		f.call(deepinfraFirst, "DeepInfra", 1000, 0.001)
	}
	if st := f.ladder(t, deepinfraFirst); st.Trial != "" {
		t.Fatalf("trial with no usable price: %+v", st)
	}
}

func TestRankEveryHostDownSendsTheConfiguredOrder(t *testing.T) {
	f := newRankFixture(t, nil)
	for i := 0; i < 3; i++ {
		f.call(sailFirst, "DeepInfra", 1000, 0.0001)
	}
	if f.ladder(t, sailFirst).Head != "deepinfra" {
		t.Fatal("no switch")
	}
	f.setUp("deepinfra", false)
	f.p.refreshEndpoints(rankModelID)
	if got, _ := f.dispatch(sailFirst); joined(got) != "sail-research,deepinfra" {
		t.Fatalf("all down: %v", got)
	}
}

// The alert carries the order of the ladder that moved, not of another ladder
// of the same model holding the host.
func TestRankAlertOrderIsTheAffectedLadders(t *testing.T) {
	f := newRankFixture(t, nil)
	other := []string{"ambient", "sail-research"}
	f.call(other, "Ambient", 1000, 0.0001)
	for i := 0; i < 3; i++ {
		f.call(sailFirst, "DeepInfra", 1000, 0.0001)
	}
	if a := f.alert(t); joined(a.Order) != "deepinfra,sail-research" {
		t.Fatalf("alert order: %v", a.Order)
	}
}

func TestRankLadderKeyIsUnambiguous(t *testing.T) {
	if ladderKey("m", []string{"a,b"}) == ladderKey("m", []string{"a", "b"}) {
		t.Fatal("keys collide")
	}
	for _, conf := range []string{
		`{"auto_rank":true,"order":["deepinfra",3]}`,
		`{"auto_rank":true,"order":["deepinfra",""]}`,
		`{"auto_rank":true,"order":["deepinfra","deepinfra"]}`,
		`{"auto_rank":true,"order":[" deepinfra"]}`,
		`{"auto_rank":"true","order":["deepinfra"]}`,
	} {
		v, _ := value(t, conf).(*object)
		if _, ok := rankPreference(v); ok {
			t.Errorf("%s: accepted", conf)
		}
	}
}

// The read-back of the last day must not push out newer live samples.
func TestRankSeedKeepsNewerLiveSamples(t *testing.T) {
	f := newRankFixture(t, mapConfig{"provider_rank_sample_window": "20", "provider_rank_min_samples": "1", "provider_rank_trial_calls": "0"})
	f.call(sailFirst, "Sail Research", 1000, 0.005) // live: 5 $/M
	f.seed(samplesAt(f.now.Add(-2*time.Hour), "Sail Research", 50, 1000, 0.001))
	h := f.host(t, sailFirst, "sail-research")
	// One live sample at 5.0 $/M plus the newest 19 read back at 1.0: 1.2.
	if h.Samples != 20 || h.Rate == nil || *h.Rate < 1.19 || *h.Rate > 1.21 {
		t.Fatalf("live sample pushed out: %+v", h)
	}
}

func TestRankHookStripsAutoRankAndSendsRankedOrder(t *testing.T) {
	for _, tc := range []struct {
		name, auto, conf, want string
		ladders                int
	}{
		{"on", "true", `{"provider":{"order":["sail-research","deepinfra"],"auto_rank":true,"allow_fallbacks":true}}`,
			`{"allow_fallbacks":true,"order":["sail-research","deepinfra"]}`, 1},
		{"master switch off", "false", `{"provider":{"order":["sail-research","deepinfra"],"auto_rank":true,"allow_fallbacks":true}}`,
			`{"allow_fallbacks":true,"order":["sail-research","deepinfra"]}`, 0},
		{"no auto_rank key", "true", `{"provider":{"order":["sail-research","deepinfra"],"allow_fallbacks":true}}`,
			`{"allow_fallbacks":true,"order":["sail-research","deepinfra"]}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRankFixture(t, mapConfig{"provider_rank_auto": tc.auto})
			c := run(t, f.p, "openrouter", rankModelID, tc.conf, TextPrompt("sys"), "hi", &RawOpts{}, reply(openrouterOK), reply(emptyCatalog))
			if c.err != nil {
				t.Fatal(c.err)
			}
			if got := jsonText(c.body(t, 0)["provider"]); got != tc.want {
				t.Fatalf("provider: %s", got)
			}
			if n := len(f.p.RankState()); n != tc.ladders {
				t.Fatalf("ladders: %d", n)
			}
		})
	}
	// After failures the ranked order is what goes out.
	f := newRankFixture(t, nil)
	for i := 0; i < 3; i++ {
		f.call(sailFirst, "DeepInfra", 1000, 0.0001)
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
		{"provider_name":"DeepInfra","tag":"deepinfra/fp8","status":-2,"pricing":{"prompt":"0.00000001","completion":"0.00000001"}},
		{"provider_name":"Cohere","tag":"cohere/fp8","status":0,"pricing":{"completion":"0.00000027"}},
		{"provider_name":"Ambient","tag":"ambient","pricing":{"prompt":"0.000000045","completion":"0.00000025"}}
	]}}`
	hosts, err := parseEndpoints([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if h := hosts["sail-research"]; h == nil || h.Up || h.Name != "Sail Research" || len(h.Prices) != 0 {
		t.Fatalf("sail (down endpoints are not priced): %+v", h)
	}
	if h := hosts["deepinfra"]; h == nil || !h.Up || len(h.Prices) != 1 || h.Prices[0].Input != 0.0000000784 || !h.Prices[0].HasCacheRead {
		t.Fatalf("deepinfra (up if any endpoint is; the down endpoint's lower price is not used): %+v", h)
	}
	if h := hosts["cohere"]; h == nil || !h.Up || len(h.Prices) != 0 {
		t.Fatalf("cohere (no prompt price, not priced): %+v", h)
	}
	if h := hosts["ambient"]; h == nil || h.Up {
		t.Fatalf("ambient (no status is not up): %+v", h)
	}
	if _, err := parseEndpoints([]byte(`{"data":{"endpoints":[]}}`)); err == nil {
		t.Fatal("an empty list must be an error, not move every host down")
	}
}
