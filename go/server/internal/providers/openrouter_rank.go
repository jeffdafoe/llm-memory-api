package providers

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
)

// Host ranking for OpenRouter (LLM-1229).
//
// OpenRouter serves one model id from many upstream hosts. An agent's
// configuration.provider.order names the hosts to try, in order. Prompt
// caching is per host, so one host (the head) should carry nearly all the
// calls. With a fixed order two things go wrong:
//
//   - A dead head costs every call its timeout (~28 s) before OpenRouter
//     falls back. OpenRouter skips its own outage breaker when an order is
//     given, so it keeps trying the dead host.
//   - Prices and cache behaviour change without notice (a sale ends, a host
//     stops caching), so the cheapest head changes too.
//
// An agent opts in with "auto_rank": true next to "order". The order it
// configures is then its list of allowed hosts and its preference, and the
// ranker reorders it for each call:
//
//   - Health: a head that fails (calls served by another host) or that
//     OpenRouter lists as down goes to the end. It comes back after a wait
//     that doubles each time it fails again within a day.
//   - Price: the head is the healthy host with the lowest measured cost per
//     token (billed cost over input + cache read + output), so a host that
//     caches well wins. A price change of head needs a minimum gain and a
//     hold time, because each change costs a cold cache.
//   - Trials: a host never measured gets a short run of calls in a row when
//     its catalog price could win, so its real cost (with a warm cache) can be
//     measured.
//
// All of it is memory only. A restart starts from the configured order; the
// cost samples of the last day are read back once per model (Providers.RankSeed)
// so a deploy does not forget which host is cheaper.
//
// Agents with the same model and the same configured order share one ladder,
// so they all keep the same host's cache warm.

// RankSample is one billed call: what it cost and its tokens.
type RankSample struct {
	At        time.Time
	ServedBy  string  // OpenRouter's provider name, as in virtual_agent_calls.served_by
	Input     float64 // prompt tokens not read from the cache, those written to it included
	CacheRead float64
	Output    float64
	Cost      float64
}

// RankAlert is a head host moved down because it failed, at most once a day
// per model and host, for the optional Providers.RankAlert handler.
type RankAlert struct {
	Model  string
	Host   string
	Reason string
	Order  []string // the order calls of the affected ladder use from now on
	At     time.Time
}

// rankSettings are the config keys, read on each use so an edit on the admin
// Config page applies at once. A missing or bad key keeps its default.
type rankSettings struct {
	enabled       bool
	failWindow    int
	failThreshold int
	refresh       time.Duration
	recoveryBase  time.Duration
	recoveryMax   time.Duration
	sampleWindow  int
	minSamples    int
	priceGain     float64 // a fraction: 0.15 is 15%
	priceHold     time.Duration
	trialCalls    int
	trialWarmup   int
	trialRetry    time.Duration
}

// sampleMaxAge drops cost samples older than this, so an old price does not
// decide the head.
const sampleMaxAge = 7 * 24 * time.Hour

// endpointFetchTimeout bounds one read of OpenRouter's endpoint list.
const endpointFetchTimeout = 15 * time.Second

func (p *Providers) rankSettings() rankSettings {
	read := func(key string) (string, bool) {
		if p.Config == nil {
			return "", false
		}
		v, err := p.Config.Get(key)
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(v), true
	}
	intOf := func(key string, def int) int {
		if v, ok := read(key); ok {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				return n
			}
		}
		return def
	}
	boolOf := func(key string, def bool) bool {
		if v, ok := read(key); ok {
			if b, err := strconv.ParseBool(v); err == nil {
				return b
			}
		}
		return def
	}
	s := rankSettings{
		enabled:       boolOf("provider_rank_auto", true),
		failWindow:    intOf("provider_rank_fail_window", 5),
		failThreshold: intOf("provider_rank_fail_threshold", 3),
		refresh:       time.Duration(intOf("provider_rank_endpoint_refresh_seconds", 300)) * time.Second,
		recoveryBase:  time.Duration(intOf("provider_rank_recovery_minutes", 15)) * time.Minute,
		recoveryMax:   time.Duration(intOf("provider_rank_recovery_max_hours", 24)) * time.Hour,
		sampleWindow:  intOf("provider_rank_sample_window", 200),
		minSamples:    intOf("provider_rank_min_samples", 15),
		priceGain:     float64(intOf("provider_rank_price_gain_percent", 15)) / 100,
		priceHold:     time.Duration(intOf("provider_rank_price_hold_hours", 6)) * time.Hour,
		trialCalls:    intOf("provider_rank_trial_calls", 20),
		trialWarmup:   intOf("provider_rank_trial_warmup_calls", 5),
		trialRetry:    time.Duration(intOf("provider_rank_trial_retry_hours", 24)) * time.Hour,
	}
	// Guards against settings that would make the rules meaningless.
	if s.failWindow < 1 {
		s.failWindow = 1
	}
	if s.failThreshold < 1 {
		s.failThreshold = 1
	}
	if s.failThreshold > s.failWindow {
		s.failThreshold = s.failWindow
	}
	if s.minSamples < 1 {
		s.minSamples = 1
	}
	if s.sampleWindow < s.minSamples {
		s.sampleWindow = s.minSamples
	}
	if s.trialWarmup >= s.trialCalls {
		s.trialWarmup = 0
	}
	if s.recoveryMax < s.recoveryBase {
		s.recoveryMax = s.recoveryBase
	}
	return s
}

// priceTuple is one endpoint's full price set, per token.
type priceTuple struct {
	Input        float64
	Output       float64
	CacheRead    float64
	HasCacheRead bool
}

// endpointHost is one host of a model in OpenRouter's endpoint list. A host
// can list several endpoints (quantizations, regions, tiers); it is up when
// any of them is. Prices holds the complete price set of each endpoint that is
// up, so an estimate always prices an endpoint that really exists.
type endpointHost struct {
	Slug   string
	Name   string
	Up     bool
	Prices []priceTuple
}

// hostStats is a host's recent billed calls, oldest first.
type hostStats struct {
	samples []RankSample
}

// rankModel is what the ranker knows about one model: OpenRouter's endpoint
// list and the cost samples per host (keyed by slug).
type rankModel struct {
	hosts      map[string]*endpointHost // by slug; nil until the first good read
	slugByName map[string]string
	fetchedAt  time.Time // last attempt, good or not
	fetching   bool
	stats      map[string]*hostStats
	// seedFrom is when the read-back of the last day's calls began (zero: not
	// begun). Live samples are all newer, so the read-back stops there and no
	// call is counted twice.
	seedFrom time.Time
}

type demotion struct {
	since  time.Time
	until  time.Time
	level  int
	reason string
}

// rankTrial is a run of trialCalls calls sent first to one host. Each call is
// given a slot when it is sent, so its outcome is matched to this trial and to
// its place in the run, whatever order the answers come back in.
type rankTrial struct {
	id         int64
	host       string
	dispatched int // slots handed out
	resolved   int // slots whose outcome came back
	// pending holds the trial's cost samples until every slot has answered
	// without a fallback. The stats are shared by all ladders of the model,
	// so publishing earlier could let another ladder promote the host on a
	// trial that then fails.
	pending []RankSample
}

// rankTicket goes with one ranked call and comes back with its outcome.
// trialID is 0 for a call that is not part of a trial.
type rankTicket struct {
	trialID int64
	slot    int
}

// RankChange is the last change of a ladder's head, for the admin view.
type RankChange struct {
	At     time.Time `json:"at"`
	From   string    `json:"from"`
	To     string    `json:"to"`
	Reason string    `json:"reason"`
}

// rankLadder is the live order of one (model, configured order).
type rankLadder struct {
	model      string
	preference []string
	head       string
	demoted    map[string]*demotion
	// lastLevel and lastRecovered set the next wait when a host fails again
	// within a day of recovering.
	lastLevel       map[string]int
	lastRecovered   map[string]time.Time
	firstOutcomes   map[string][]bool // per host, recent calls it was first for: true = it served
	lastPriceSwitch time.Time
	trial           *rankTrial
	trialDone       bool // a trial just finished: the next price check skips the hold
	lastTrial       map[string]time.Time
	lastChange      *RankChange
}

// hostRanker holds every ladder. One mutex guards all of it: the work under
// it is small map and slice updates, and calls are a few a second at most.
type hostRanker struct {
	mu          sync.Mutex
	models      map[string]*rankModel
	ladders     map[string]*rankLadder
	lastAlerts  map[string]time.Time // model + "\x00" + host
	nextTrialID int64
}

func (p *Providers) ranker() *hostRanker {
	p.rankOnce.Do(func() {
		p.rank = &hostRanker{
			models:     map[string]*rankModel{},
			ladders:    map[string]*rankLadder{},
			lastAlerts: map[string]time.Time{},
		}
	})
	return p.rank
}

// slugify turns a provider name into OpenRouter's slug form when the endpoint
// list has not been read yet: "Sail Research" → "sail-research".
func slugify(name string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), " ", "-")
}

func (m *rankModel) slugOf(servedBy string) string {
	if s, ok := m.slugByName[servedBy]; ok {
		return s
	}
	return slugify(servedBy)
}

func (r *hostRanker) model(name string) *rankModel {
	m := r.models[name]
	if m == nil {
		m = &rankModel{stats: map[string]*hostStats{}, slugByName: map[string]string{}}
		r.models[name] = m
	}
	return m
}

// ladderKey is the model and the configured order as a JSON array, so no two
// different configurations can share a ladder.
func ladderKey(model string, preference []string) string {
	b, _ := json.Marshal(append([]string{model}, preference...))
	return string(b)
}

func (r *hostRanker) ladder(model string, preference []string) *rankLadder {
	key := ladderKey(model, preference)
	l := r.ladders[key]
	if l == nil {
		l = &rankLadder{
			model:         model,
			preference:    append([]string(nil), preference...),
			head:          preference[0],
			demoted:       map[string]*demotion{},
			lastLevel:     map[string]int{},
			lastRecovered: map[string]time.Time{},
			firstOutcomes: map[string][]bool{},
			lastTrial:     map[string]time.Time{},
		}
		r.ladders[key] = l
	}
	return l
}

// keepNewest sorts samples by time and keeps the newest `window` that are
// not older than sampleMaxAge.
func keepNewest(samples []RankSample, window int, now time.Time) []RankSample {
	sort.SliceStable(samples, func(i, j int) bool { return samples[i].At.Before(samples[j].At) })
	cut := 0
	for cut < len(samples) && now.Sub(samples[cut].At) > sampleMaxAge {
		cut++
	}
	if extra := len(samples) - cut - window; extra > 0 {
		cut += extra
	}
	return append([]RankSample(nil), samples[cut:]...)
}

// addSamples merges samples into a host's window by time, so an older batch
// (the start-up read-back) never pushes out newer live ones.
func (m *rankModel) addSamples(slug string, add []RankSample, window int, now time.Time) {
	st := m.stats[slug]
	if st == nil {
		st = &hostStats{}
		m.stats[slug] = st
	}
	st.samples = keepNewest(append(st.samples, add...), window, now)
}

// rate is a host's billed cost per million tokens (input + cache read +
// output) over its recent samples, and whether there are enough samples to
// trust it. Every host gets the same prompts, so this tracks the cost of a
// call and counts each host's caching in full.
func (m *rankModel) rate(slug string, minSamples int, now time.Time) (float64, bool) {
	st := m.stats[slug]
	if st == nil {
		return 0, false
	}
	var cost, tokens float64
	n := 0
	for _, s := range st.samples {
		if now.Sub(s.At) > sampleMaxAge {
			continue
		}
		cost += s.Cost
		tokens += s.Input + s.CacheRead + s.Output
		n++
	}
	if n < minSamples || tokens <= 0 {
		return 0, false
	}
	return cost / tokens * 1e6, true
}

// estimate is a host's cost per million tokens from its catalog prices, on
// the token mix of the head's recent calls: the cheapest of its endpoints that
// are up, each priced as a whole. It assumes the host caches as well as the
// head does, so it is optimistic for a host that caches badly; a trial
// measures the truth before the host can lead.
func (m *rankModel) estimate(slug, head string) (float64, bool) {
	h := m.hosts[slug]
	st := m.stats[head]
	if h == nil || st == nil || len(st.samples) == 0 || len(h.Prices) == 0 {
		return 0, false
	}
	var in, cr, out float64
	for _, s := range st.samples {
		in += s.Input
		cr += s.CacheRead
		out += s.Output
	}
	tokens := in + cr + out
	if tokens <= 0 {
		return 0, false
	}
	best, found := 0.0, false
	for _, pt := range h.Prices {
		cacheRate := pt.Input
		if pt.HasCacheRead {
			cacheRate = pt.CacheRead
		}
		rate := (in*pt.Input + cr*cacheRate + out*pt.Output) / tokens * 1e6
		if !found || rate < best {
			best, found = rate, true
		}
	}
	return best, found
}

func (l *rankLadder) healthy() []string {
	var out []string
	for _, h := range l.preference {
		if l.demoted[h] == nil {
			out = append(out, h)
		}
	}
	return out
}

// order is the order sent to OpenRouter: the trial host first when this call
// is a trial call, then the head, the other healthy hosts in preference order,
// and the moved-down hosts last (still allowed, as a last resort). When every
// host is moved down, it is the configured order as written: there is nothing
// better to go on, and OpenRouter still tries them all.
func (l *rankLadder) order(trialFirst bool) []string {
	if len(l.healthy()) == 0 {
		return append([]string(nil), l.preference...)
	}
	out := make([]string, 0, len(l.preference))
	seen := map[string]bool{}
	add := func(h string) {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	if trialFirst && l.trial != nil {
		add(l.trial.host)
	}
	if l.demoted[l.head] == nil {
		add(l.head)
	}
	for _, h := range l.preference {
		if l.demoted[h] == nil {
			add(h)
		}
	}
	for _, h := range l.preference {
		add(h)
	}
	return out
}

// rankEvent is something to log or mail, gathered under the lock and sent
// after it is released.
type rankEvent struct {
	action string
	fields logger.Fields
	alert  *RankAlert
	ladder *rankLadder
}

// finishEvents fills each alert with the order of its own ladder after every
// change of this step. It runs under the lock, so the order is the one calls
// use from now on.
func finishEvents(events []rankEvent) {
	for i := range events {
		if events[i].alert != nil {
			events[i].alert.Order = events[i].ladder.order(false)
		}
	}
}

func (l *rankLadder) setHead(to, reason string, now time.Time, events *[]rankEvent) {
	if to == l.head {
		return
	}
	from := l.head
	l.head = to
	l.lastChange = &RankChange{At: now, From: from, To: to, Reason: reason}
	*events = append(*events, rankEvent{action: "rank-head", fields: logger.Fields{
		{Key: "model", Value: l.model}, {Key: "from", Value: from}, {Key: "to", Value: to},
		{Key: "reason", Value: reason}, {Key: "order", Value: strings.Join(l.order(false), ",")},
	}})
}

// demote moves a host to the end of the ladder for a wait that doubles when it
// fails again within a day of its last recovery. A trial of the host ends.
func (r *hostRanker) demote(l *rankLadder, host, reason string, s rankSettings, now time.Time, events *[]rankEvent) {
	if l.demoted[host] != nil {
		return
	}
	level := 0
	if t, ok := l.lastRecovered[host]; ok && now.Sub(t) < 24*time.Hour {
		level = l.lastLevel[host] + 1
	}
	wait := s.recoveryBase
	for i := 0; i < level && wait < s.recoveryMax; i++ {
		wait *= 2
	}
	if wait > s.recoveryMax {
		wait = s.recoveryMax
	}
	l.demoted[host] = &demotion{since: now, until: now.Add(wait), level: level, reason: reason}
	l.lastLevel[host] = level
	l.firstOutcomes[host] = nil
	if l.trial != nil && l.trial.host == host {
		l.trial = nil
		l.lastTrial[host] = now
	}
	ev := rankEvent{action: "rank-demote", ladder: l, fields: logger.Fields{
		{Key: "model", Value: l.model}, {Key: "host", Value: host}, {Key: "reason", Value: reason},
		{Key: "wait_minutes", Value: int(wait / time.Minute)},
	}}
	// Only the head's failure slowed calls, so only it is worth a mail; one a
	// day per model and host, however many ladders it is in.
	key := l.model + "\x00" + host
	if last, ok := r.lastAlerts[key]; host == l.head && (!ok || now.Sub(last) >= 24*time.Hour) {
		r.lastAlerts[key] = now
		ev.alert = &RankAlert{Model: l.model, Host: host, Reason: reason, At: now}
	}
	*events = append(*events, ev)
}

// step applies the rules that depend on time and state: the endpoint list,
// recoveries, the head choice, and starting a trial. It runs on every call,
// every outcome and every endpoint refresh, so a new ladder sees an outage
// the cached endpoint list already shows.
func (r *hostRanker) step(l *rankLadder, m *rankModel, s rankSettings, now time.Time, events *[]rankEvent) {
	// The endpoint list: a host it lists as down, or no longer lists, is moved
	// down.
	if m.hosts != nil {
		for _, h := range l.preference {
			switch eh := m.hosts[h]; {
			case eh == nil:
				r.demote(l, h, "OpenRouter no longer lists it for this model", s, now, events)
			case !eh.Up:
				r.demote(l, h, "OpenRouter lists it as down", s, now, events)
			}
		}
	}

	// Recoveries: the wait is over and OpenRouter lists the host as up. With
	// no endpoint list read yet (the read may be failing), the wait alone
	// decides; otherwise a host moved down for falling back could never return.
	var recovered []string
	for _, h := range l.preference {
		d := l.demoted[h]
		if d == nil || now.Before(d.until) {
			continue
		}
		if m.hosts != nil {
			if eh := m.hosts[h]; eh == nil || !eh.Up {
				continue
			}
		}
		delete(l.demoted, h)
		l.lastRecovered[h] = now
		recovered = append(recovered, h)
		*events = append(*events, rankEvent{action: "rank-recover", fields: logger.Fields{
			{Key: "model", Value: l.model}, {Key: "host", Value: h},
		}})
	}

	healthy := l.healthy()
	if len(healthy) == 0 {
		// Every host is moved down; order() sends the configured order.
		return
	}

	// best is the healthy host with the lowest measured rate; with no
	// measurements, the first healthy host in preference order.
	best := func() string {
		pick, pickRate := "", 0.0
		for _, h := range healthy {
			if rate, ok := m.rate(h, s.minSamples, now); ok && (pick == "" || rate < pickRate) {
				pick, pickRate = h, rate
			}
		}
		if pick == "" {
			return healthy[0]
		}
		return pick
	}

	if d := l.demoted[l.head]; d != nil {
		from := l.head
		l.setHead(best(), "health: "+from+" moved down ("+d.reason+")", now, events)
	} else {
		// A host that recovered in this step takes the head back at once (no
		// price hold) if it should lead: cheaper by measured rate, or earlier
		// in the configured order when either is unmeasured.
		for _, h := range recovered {
			if l.preferredOver(h, l.head, m, s, now) {
				l.setHead(h, "recovered", now, events)
			}
		}
	}

	if l.trial != nil {
		return
	}
	headRate, measured := m.rate(l.head, s.minSamples, now)
	if !measured {
		return
	}
	// Price: another measured healthy host is cheaper by the gain, and the
	// hold since the last price change has passed (or a trial just ended).
	trialDone := l.trialDone
	l.trialDone = false
	if trialDone || now.Sub(l.lastPriceSwitch) >= s.priceHold {
		if b := best(); b != l.head {
			if rate, ok := m.rate(b, s.minSamples, now); ok && rate <= headRate*(1-s.priceGain) {
				l.setHead(b, "price: "+formatRate(rate)+" vs "+formatRate(headRate)+" per M tokens", now, events)
				l.lastPriceSwitch = now
				return
			}
		}
	}
	// Trial: a healthy host with too few samples whose catalog price could
	// beat the head by the gain, not tried within the retry time.
	if m.hosts == nil || s.trialCalls <= 0 {
		return
	}
	for _, h := range healthy {
		if h == l.head {
			continue
		}
		if _, ok := m.rate(h, s.minSamples, now); ok {
			continue
		}
		if t, ok := l.lastTrial[h]; ok && now.Sub(t) < s.trialRetry {
			continue
		}
		est, ok := m.estimate(h, l.head)
		if !ok || est > headRate*(1-s.priceGain) {
			continue
		}
		r.nextTrialID++
		l.trial = &rankTrial{id: r.nextTrialID, host: h}
		l.lastTrial[h] = now
		*events = append(*events, rankEvent{action: "rank-trial", fields: logger.Fields{
			{Key: "model", Value: l.model}, {Key: "host", Value: h},
			{Key: "estimate", Value: formatRate(est)}, {Key: "head_rate", Value: formatRate(headRate)},
		}})
		return
	}
}

// preferredOver says whether a should lead instead of b: the cheaper by
// measured rate when both are measured, otherwise the earlier in the
// configured order.
func (l *rankLadder) preferredOver(a, b string, m *rankModel, s rankSettings, now time.Time) bool {
	if a == b {
		return false
	}
	ra, okA := m.rate(a, s.minSamples, now)
	rb, okB := m.rate(b, s.minSamples, now)
	if okA && okB {
		return ra < rb
	}
	return indexOf(l.preference, a) < indexOf(l.preference, b)
}

func indexOf(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return len(list)
}

func formatRate(r float64) string {
	return strconv.FormatFloat(r, 'f', 4, 64)
}

// rankPreference reads the configured order when the agent opted in with
// "auto_rank": true. ok is false when ranking does not apply, including an
// order with an entry that is not a non-empty string or that repeats: such a
// list is sent as written rather than rewritten.
func rankPreference(routing *object) ([]string, bool) {
	if v, _ := routing.Get("auto_rank"); v != true {
		return nil, false
	}
	list, ok := member(routing, "order").([]any)
	if !ok || len(list) == 0 {
		return nil, false
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(list))
	for _, x := range list {
		s, ok := x.(string)
		if !ok || s == "" || s != strings.TrimSpace(s) || seen[s] {
			return nil, false
		}
		seen[s] = true
		out = append(out, s)
	}
	return out, true
}

// rankOrder returns the order to send for this call and its ticket. It also
// starts a background read of the endpoint list and of the last day's samples
// when they are due.
func (p *Providers) rankOrder(model string, preference []string) ([]string, rankTicket) {
	s := p.rankSettings()
	r := p.ranker()
	now := p.now()
	var events []rankEvent

	r.mu.Lock()
	m := r.model(model)
	l := r.ladder(model, preference)
	r.step(l, m, s, now, &events)
	var ticket rankTicket
	trialCall := false
	if l.trial != nil && l.trial.dispatched < s.trialCalls {
		ticket = rankTicket{trialID: l.trial.id, slot: l.trial.dispatched}
		l.trial.dispatched++
		trialCall = true
	}
	order := l.order(trialCall)
	fetch := !m.fetching && (m.fetchedAt.IsZero() || now.Sub(m.fetchedAt) >= s.refresh)
	if fetch {
		m.fetching = true
	}
	seed := m.seedFrom.IsZero() && p.RankSeed != nil
	if seed {
		m.seedFrom = now
	}
	finishEvents(events)
	r.mu.Unlock()

	p.emitRank(events)
	if fetch {
		go p.refreshEndpoints(model)
	}
	if seed {
		go p.seedRank(model, now)
	}
	return order, ticket
}

// rankObserve records the outcome of a call sent with a ranked order. Every
// ranked call reports back exactly once, also when it failed (servedBy ""),
// so a trial never waits for a slot that will not come back. servedBy is the
// host that answered; billed says whether usage.Cost is OpenRouter's billed
// figure.
func (p *Providers) rankObserve(model string, preference, sent []string, ticket rankTicket, servedBy string, usage Usage, billed bool) {
	if len(sent) == 0 {
		return
	}
	s := p.rankSettings()
	r := p.ranker()
	now := p.now()
	var events []rankEvent

	r.mu.Lock()
	m := r.model(model)
	l := r.ladder(model, preference)
	first := sent[0]
	served := ""
	if servedBy != "" {
		served = m.slugOf(servedBy)
	}
	// billedSample is this call as a cost sample, if it was billed.
	billedSample := func() (RankSample, bool) {
		if !billed || usage.Cost == nil || served == "" {
			return RankSample{}, false
		}
		return RankSample{
			At: now, ServedBy: servedBy, Input: num0(usage.InputTokens) + num0(usage.CacheCreationInputTokens),
			CacheRead: num0(usage.CacheReadInputTokens), Output: num0(usage.OutputTokens), Cost: *usage.Cost,
		}, true
	}

	if ticket.trialID != 0 {
		// A trial call. An answer from a trial that has since ended (moved
		// down, or replaced) counts for nothing.
		if t := l.trial; t != nil && t.id == ticket.trialID {
			t.resolved++
			switch {
			case served != "" && served != t.host:
				// One fallback ends the trial: the host is moved down.
				r.demote(l, t.host, "trial call fell back to "+served, s, now, &events)
			case served == t.host && ticket.slot >= s.trialWarmup:
				// The first slots warm the host's cache; their cost would
				// make it look dearer than it is.
				if smp, ok := billedSample(); ok {
					t.pending = append(t.pending, smp)
				}
			}
			// The trial ends once every slot has answered, never earlier, so
			// a late fallback still counts. Only then do its samples count.
			if l.trial == t && t.resolved >= s.trialCalls {
				m.addSamples(t.host, t.pending, s.sampleWindow, now)
				l.trial = nil
				l.lastTrial[t.host] = now
				l.trialDone = true
			}
		}
	} else if served != "" {
		if smp, ok := billedSample(); ok {
			m.addSamples(served, []RankSample{smp}, s.sampleWindow, now)
		}
		outcomes := append(l.firstOutcomes[first], served == first)
		if len(outcomes) > s.failWindow {
			outcomes = outcomes[len(outcomes)-s.failWindow:]
		}
		l.firstOutcomes[first] = outcomes
		fails := 0
		for _, ok := range outcomes {
			if !ok {
				fails++
			}
		}
		if fails >= s.failThreshold {
			r.demote(l, first, "calls fell back to "+served, s, now, &events)
		}
	}
	r.step(l, m, s, now, &events)
	finishEvents(events)
	r.mu.Unlock()

	p.emitRank(events)
}

func num0(v any) float64 {
	n := &numbers{}
	f := n.of(v)
	if n.err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return f
}

// emitRank logs the events and starts the alerts. It runs after the lock is
// released.
func (p *Providers) emitRank(events []rankEvent) {
	for _, e := range events {
		p.logProvider(e.action, e.fields)
		if e.alert != nil && p.RankAlert != nil {
			// A handler may be slow, so it must not hold up the call.
			go p.RankAlert(*e.alert)
		}
	}
}

// refreshEndpoints reads OpenRouter's endpoint list for model and applies it
// to every ladder of the model (step moves down the hosts it lists as down).
func (p *Providers) refreshEndpoints(model string) {
	ctx, cancel := context.WithTimeout(context.Background(), endpointFetchTimeout)
	defer cancel()
	fetch := p.fetchEndpointsFunc
	if fetch == nil {
		fetch = p.fetchEndpoints
	}
	hosts, err := fetch(ctx, model)

	s := p.rankSettings()
	r := p.ranker()
	now := p.now()
	var events []rankEvent
	r.mu.Lock()
	m := r.model(model)
	m.fetching = false
	m.fetchedAt = now
	if err != nil {
		r.mu.Unlock()
		p.logProvider("rank-endpoints-error", logger.Fields{{Key: "model", Value: model}, {Key: "error", Value: err.Error()}})
		return
	}
	m.hosts = hosts
	m.slugByName = map[string]string{}
	for slug, h := range hosts {
		m.slugByName[h.Name] = slug
	}
	for _, l := range r.ladders {
		if l.model == model {
			r.step(l, m, s, now, &events)
		}
	}
	finishEvents(events)
	r.mu.Unlock()
	p.emitRank(events)
}

// seedRank reads back the billed calls of the last day for model, up to
// before (when the ranker first used the model), so a restart keeps the
// measured rates without counting a live call twice.
func (p *Providers) seedRank(model string, before time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	samples, err := p.RankSeed(ctx, model, before)
	if err != nil {
		p.logProvider("rank-seed-error", logger.Fields{{Key: "model", Value: model}, {Key: "error", Value: err.Error()}})
		return
	}
	s := p.rankSettings()
	r := p.ranker()
	now := p.now()
	r.mu.Lock()
	m := r.model(model)
	bySlug := map[string][]RankSample{}
	for _, smp := range samples {
		if smp.ServedBy == "" || !smp.At.Before(before) {
			continue
		}
		slug := m.slugOf(smp.ServedBy)
		bySlug[slug] = append(bySlug[slug], smp)
	}
	for slug, list := range bySlug {
		m.addSamples(slug, list, s.sampleWindow, now)
	}
	r.mu.Unlock()
	p.logProvider("rank-seeded", logger.Fields{{Key: "model", Value: model}, {Key: "samples", Value: len(samples)}})
}

// RankHostState is one host of a ladder, for the admin view.
type RankHostState struct {
	Host       string     `json:"host"`
	Name       string     `json:"name,omitempty"`
	ListedUp   *bool      `json:"listed_up"`
	Samples    int        `json:"samples"`
	Rate       *float64   `json:"rate_per_m_tokens"`
	MovedDown  bool       `json:"moved_down"`
	DownReason string     `json:"down_reason,omitempty"`
	DownUntil  *time.Time `json:"down_until,omitempty"`
}

// RankLadderState is one ladder, for the admin view.
type RankLadderState struct {
	Model       string          `json:"model"`
	Preference  []string        `json:"preference"`
	Order       []string        `json:"order"`
	Head        string          `json:"head"`
	Trial       string          `json:"trial,omitempty"`
	TrialCalls  int             `json:"trial_calls,omitempty"`
	LastChange  *RankChange     `json:"last_change"`
	EndpointsAt *time.Time      `json:"endpoints_read_at"`
	Hosts       []RankHostState `json:"hosts"`
}

// RankState is every ladder, sorted by model and configured order.
func (p *Providers) RankState() []RankLadderState {
	s := p.rankSettings()
	r := p.ranker()
	now := p.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	keys := make([]string, 0, len(r.ladders))
	for k := range r.ladders {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]RankLadderState, 0, len(keys))
	for _, k := range keys {
		l := r.ladders[k]
		m := r.model(l.model)
		st := RankLadderState{
			Model: l.model, Preference: append([]string(nil), l.preference...), Order: l.order(false),
			Head: l.head, LastChange: l.lastChange,
		}
		if l.trial != nil {
			st.Trial, st.TrialCalls = l.trial.host, l.trial.resolved
		}
		if m.hosts != nil {
			t := m.fetchedAt
			st.EndpointsAt = &t
		}
		for _, h := range l.preference {
			hs := RankHostState{Host: h}
			if m.hosts != nil {
				up := false
				if eh := m.hosts[h]; eh != nil {
					up = eh.Up
					hs.Name = eh.Name
				}
				hs.ListedUp = &up
			}
			if stats := m.stats[h]; stats != nil {
				hs.Samples = len(stats.samples)
			}
			if rate, ok := m.rate(h, s.minSamples, now); ok {
				hs.Rate = &rate
			}
			if d := l.demoted[h]; d != nil {
				hs.MovedDown, hs.DownReason = true, d.reason
				until := d.until
				hs.DownUntil = &until
			}
			st.Hosts = append(st.Hosts, hs)
		}
		out = append(out, st)
	}
	return out
}
