package virtualagent

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/ttlcache"
)

// The rate limiter (Node's callHistory and countedScenes). Times are
// milliseconds as float64, and the limits are parseInt results, so a
// garbage setting is NaN and every comparison with it is false, as in Node.
//
// A salem tick makes several provider calls under one sceneId. Only the
// first call of a sceneId counts toward the limit, and the later calls of
// that tick bypass the limit and the cooldown, so the limit bounds ticks and
// a tool-use exchange is never cut off mid-tick (ZBBS-HOME-332). Calls with
// no sceneId count one by one.
type limiter struct {
	mu      sync.Mutex
	history map[string]*callHistory
	// scenes: agent -> sceneId -> when it was first counted.
	scenes map[string]map[string]float64
	// inFlight: agent -> provider calls admitted and not yet finished
	// (LLM-1286). The cost limit sums usage recorded after each call, so
	// calls running at once all see the same total; capping them bounds
	// how far a burst can go past the budget.
	inFlight map[string]int
	// ownerInFlight: owner -> the same calls, summed over the agents of one
	// account (LLM-1436; slotOwner). All agents share the server's model call
	// slots (providers.maxCalls), and this keeps one account from taking
	// them all. Agents that are exempt are not in it.
	ownerInFlight map[int]int
	// sharedInFlight is the sum of ownerInFlight: the calls of every account
	// that is not exempt (LLM-1443). Without a limit on it, a few accounts
	// that each keep to their own limit could still fill the server's slots.
	sharedInFlight int
}

type callHistory struct {
	calls []float64
	// cooldownUntil is Node's history._cooldownUntil; it is set when
	// truthy (not 0, not NaN).
	cooldownUntil float64
}

func cooldownSet(x float64) bool {
	return x != 0 && !math.IsNaN(x)
}

func (l *limiter) historyFor(agent string) *callHistory {
	if l.history == nil {
		l.history = map[string]*callHistory{}
	}
	h := l.history[agent]
	if h == nil {
		h = &callHistory{}
		l.history[agent] = h
	}
	return h
}

// pruneScenes drops sceneIds first counted before cutoff, and the agent's
// map once it is empty.
func (l *limiter) pruneScenes(agent string, cutoff float64) {
	scenes := l.scenes[agent]
	if scenes == nil {
		return
	}
	for id, first := range scenes {
		if first < cutoff {
			delete(scenes, id)
		}
	}
	if len(scenes) == 0 {
		delete(l.scenes, agent)
	}
}

// RateLimit is the limit the limiter enforces for an agent: calls per
// window, and the cooldown after the limit trips, in milliseconds.
type RateLimit struct {
	Limit      float64
	WindowMs   float64
	CooldownMs float64
}

// rateOverrides is an agent's own rate_limit / rate_window_seconds /
// cooldown_seconds; nil is not set. A set value may be NaN.
type rateOverrides struct {
	limit, windowMs, cooldownMs *float64
	// maxInFlight is the agent's max_in_flight (LLM-1286).
	maxInFlight *float64
}

const overrideCacheTTL = time.Minute

// mergeRateLimit is virtual-agent-rate-limit.js: each override that is set
// replaces its global.
func mergeRateLimit(globals RateLimit, o *rateOverrides) RateLimit {
	out := globals
	if o != nil {
		if o.limit != nil {
			out.Limit = *o.limit
		}
		if o.windowMs != nil {
			out.WindowMs = *o.windowMs
		}
		if o.cooldownMs != nil {
			out.CooldownMs = *o.cooldownMs
		}
	}
	return out
}

// parseIntValue is parseInt(v) for a JSON value: String(v), then parseInt.
func parseIntValue(v any) (float64, error) {
	s, err := jsutil.ValueString(v)
	if err != nil {
		return 0, err
	}
	return parseIntJS(s), nil
}

// parseIntJS is parseInt(s), NaN where JavaScript gives NaN.
func parseIntJS(s string) float64 {
	n, ok := jsutil.ParseInt(s)
	if !ok {
		return math.NaN()
	}
	return n
}

// configInt is parseInt(config.get(key)).
func (s *Service) configInt(key string) (float64, error) {
	v, err := s.Config.Get(key)
	if err != nil {
		return 0, err
	}
	return parseIntJS(v), nil
}

func isNullish(v any) bool {
	return v == nil || v == jsutil.Undefined
}

// overrides is the override cache. The first use gives it the service's
// clock: a Service is built as a plain struct with no constructor, and
// sync.Once runs the function exactly once however many goroutines call.
func (s *Service) overrides() *ttlcache.Cache[string, *rateOverrides] {
	s.overrideOnce.Do(func() { s.overrideCache.Now = s.now })
	return &s.overrideCache
}

// rateLimitOverrides reads one agent's overrides from its configuration
// JSON, cached for 60 seconds. A failure is logged and caches no overrides.
//
// It is for the limiter, whose agent the caller has already loaded. The
// names of a request body go through rateLimitOverridesFor, which never
// caches a name it did not find.
//
// An expired entry is not used again, but it stays in memory until the next
// write to the cache. There is at most one for each real agent's name.
func (s *Service) rateLimitOverrides(ctx context.Context, agentName string) *rateOverrides {
	cache := s.overrides()
	if o, ok := cache.Get(agentName); ok {
		return o
	}
	gen := cache.Generation()
	overrides, found, err := s.readRateLimitOverrides(ctx, agentName)
	if err != nil {
		s.logOverrideReadFailed(agentName, err)
		// Another call may have read the overrides while this read was
		// failing: use those, and do not replace them with none. Overrides
		// cached between this look and the store below are still replaced,
		// and the agent then has the default limits for up to 60 seconds.
		if o, ok := cache.Get(agentName); ok {
			return o
		}
		overrides = nil
	}
	if found || err != nil {
		cache.SetIfCurrent(gen, agentName, overrides, s.now().Add(overrideCacheTTL))
	}
	return overrides
}

// rateLimitOverridesFor is rateLimitOverrides for many names, with at most
// one query. Only agents that have overrides are in the result; reading a
// missing key of a Go map gives nil, which means no overrides.
//
// The names may be anything a caller sent (LLM-1435), so only a name whose
// agent_configuration row was read is cached: neither an unknown name nor
// a failed query leaves an entry.
func (s *Service) rateLimitOverridesFor(ctx context.Context, names []string) map[string]*rateOverrides {
	out := map[string]*rateOverrides{}
	cache := s.overrides()
	var uncached []string
	for _, name := range names {
		if o, ok := cache.Get(name); ok {
			out[name] = o
		} else if utf8.ValidString(name) && !strings.Contains(name, "\x00") {
			// Postgres text holds neither invalid UTF-8 nor a zero byte, so
			// no actor has such a name, and one in the array would fail the
			// query for every other name.
			uncached = append(uncached, name)
		}
	}
	if len(uncached) == 0 {
		return out
	}

	gen := cache.Generation()
	found, err := s.readConfigurations(ctx, uncached)
	if err != nil {
		s.logVA("rate-limit-override-read-failed", logger.Fields{{Key: "agents", Value: len(uncached)}, {Key: "error", Value: err.Error()}})
		return out
	}
	expires := s.now().Add(overrideCacheTTL)
	for name, raw := range found {
		o, err := parseRateOverrides(raw)
		if err != nil {
			s.logOverrideReadFailed(name, err)
			o = nil
		}
		cache.SetIfCurrent(gen, name, o, expires)
		out[name] = o
	}
	return out
}

func (s *Service) logOverrideReadFailed(agentName string, err error) {
	s.logVA("rate-limit-override-read-failed", logger.Fields{{Key: "agent", Value: agentName}, {Key: "error", Value: err.Error()}})
}

// readConfigurations reads the configuration text of the named agents, by
// name. A name with no agent_configuration row is not in the result.
func (s *Service) readConfigurations(ctx context.Context, names []string) (map[string]*string, error) {
	rows, err := s.DB.Query(ctx,
		`SELECT a.name, ac.configuration FROM agent_configuration ac
             JOIN actors a ON a.id = ac.actor_id
             WHERE a.name = ANY($1)`, names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := map[string]*string{}
	for rows.Next() {
		var name string
		var raw *string
		if err := rows.Scan(&name, &raw); err != nil {
			return nil, err
		}
		found[name] = raw
	}
	// Next also returns false when the connection fails part way, and only
	// Err tells that from the end of the rows.
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return found, nil
}

// readRateLimitOverrides reads one agent's overrides. found is whether the
// agent has an agent_configuration row.
func (s *Service) readRateLimitOverrides(ctx context.Context, agentName string) (o *rateOverrides, found bool, err error) {
	var raw *string
	err = s.DB.QueryRow(ctx,
		`SELECT ac.configuration FROM agent_configuration ac
             JOIN actors a ON a.id = ac.actor_id
             WHERE a.name = $1`, agentName).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	o, err = parseRateOverrides(raw)
	return o, true, err
}

// parseRateOverrides reads the overrides out of an agent's configuration
// JSON; nil when it sets none.
func parseRateOverrides(raw *string) (*rateOverrides, error) {
	if raw == nil || *raw == "" {
		return nil, nil
	}
	cfg, err := jsutil.Parse([]byte(*raw))
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, errors.New("Cannot read properties of null (reading 'rate_limit')")
	}
	member := func(k string) any {
		if o, ok := cfg.(*jsutil.Object); ok {
			return o.Value(k)
		}
		return jsutil.Undefined
	}
	limit, window, cooldown := member("rate_limit"), member("rate_window_seconds"), member("cooldown_seconds")
	maxInFlight := member("max_in_flight")
	if isNullish(limit) && isNullish(window) && isNullish(cooldown) && isNullish(maxInFlight) {
		return nil, nil
	}
	o := &rateOverrides{}
	if !isNullish(maxInFlight) {
		n, err := parseIntValue(maxInFlight)
		if err != nil {
			return nil, err
		}
		o.maxInFlight = &n
	}
	if !isNullish(limit) {
		n, err := parseIntValue(limit)
		if err != nil {
			return nil, err
		}
		o.limit = &n
	}
	if !isNullish(window) {
		n, err := parseIntValue(window)
		if err != nil {
			return nil, err
		}
		n *= 1000
		o.windowMs = &n
	}
	if !isNullish(cooldown) {
		n, err := parseIntValue(cooldown)
		if err != nil {
			return nil, err
		}
		n *= 1000
		o.cooldownMs = &n
	}
	return o, nil
}

// EffectiveRateLimit is effectiveRateLimit: the config-table limits with the
// agent's overrides applied.
func (s *Service) EffectiveRateLimit(ctx context.Context, agentName string) (RateLimit, error) {
	globals, err := s.globalRateLimit()
	if err != nil {
		return RateLimit{}, err
	}
	return mergeRateLimit(globals, s.rateLimitOverrides(ctx, agentName)), nil
}

// EffectiveRateLimits is EffectiveRateLimit for many names at once, with an
// entry for every name given. The /agent/rate-limit route reports these
// numbers, the same ones the limiter enforces, so the engine paces against
// what is enforced. A name with no agent gets the config-table limits.
func (s *Service) EffectiveRateLimits(ctx context.Context, agentNames []string) (map[string]RateLimit, error) {
	globals, err := s.globalRateLimit()
	if err != nil {
		return nil, err
	}
	overrides := s.rateLimitOverridesFor(ctx, agentNames)
	out := make(map[string]RateLimit, len(agentNames))
	for _, name := range agentNames {
		out[name] = mergeRateLimit(globals, overrides[name])
	}
	return out, nil
}

// globalRateLimit is the config-table limits, before any agent's overrides.
func (s *Service) globalRateLimit() (RateLimit, error) {
	limit, err := s.configInt("virtual_agent_rate_limit")
	if err != nil {
		return RateLimit{}, err
	}
	window, err := s.configInt("virtual_agent_rate_window_seconds")
	if err != nil {
		return RateLimit{}, err
	}
	cooldown, err := s.configInt("virtual_agent_cooldown_seconds")
	if err != nil {
		return RateLimit{}, err
	}
	return RateLimit{Limit: limit, WindowMs: window * 1000, CooldownMs: cooldown * 1000}, nil
}

// IsRateLimited is isRateLimited: whether a call should be refused. A call
// whose sceneId was already counted in the window is let through.
func (s *Service) IsRateLimited(ctx context.Context, agentName, sceneID string) (bool, error) {
	rl, err := s.EffectiveRateLimit(ctx, agentName)
	if err != nil {
		return false, err
	}
	l := &s.limiter
	l.mu.Lock()
	defer l.mu.Unlock()
	limited, _ := s.checkLocked(agentName, sceneID, rl, s.nowMs())
	return limited, nil
}

// checkLocked is IsRateLimited's check, run with l.mu held. continuing is
// true when the call belongs to a scene already counted in the window,
// which passes without a check.
func (s *Service) checkLocked(agentName, sceneID string, rl RateLimit, now float64) (limited, continuing bool) {
	l := &s.limiter
	cutoff := now - rl.WindowMs
	h := l.historyFor(agentName)
	for len(h.calls) > 0 && h.calls[0] < cutoff {
		h.calls = h.calls[1:]
	}
	l.pruneScenes(agentName, cutoff)

	if sceneID != "" {
		if _, ok := l.scenes[agentName][sceneID]; ok {
			return false, true
		}
	}
	if cooldownSet(h.cooldownUntil) && now < h.cooldownUntil {
		s.logVA("rate-limited", logger.Fields{
			{Key: "agent", Value: agentName},
			{Key: "reason", Value: "cooldown"},
			{Key: "resumesIn", Value: jsutil.NumberString(math.Ceil((h.cooldownUntil-now)/1000)) + "s"},
		})
		return true, false
	}
	if cooldownSet(h.cooldownUntil) && now >= h.cooldownUntil {
		h.cooldownUntil = 0
	}
	if float64(len(h.calls)) >= rl.Limit {
		h.cooldownUntil = now + rl.CooldownMs
		s.logVA("rate-limit-triggered", logger.Fields{
			{Key: "agent", Value: agentName},
			{Key: "calls", Value: len(h.calls)},
			{Key: "windowSeconds", Value: jsNumber(rl.WindowMs / 1000)},
			{Key: "cooldownSeconds", Value: jsNumber(rl.CooldownMs / 1000)},
		})
		return true, false
	}
	return false, false
}

// RateLimitResumeSeconds is the seconds until the agent's cooldown lifts,
// 0 when none is active.
func (s *Service) RateLimitResumeSeconds(agentName string) float64 {
	l := &s.limiter
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.history[agentName]
	if h == nil || !cooldownSet(h.cooldownUntil) {
		return 0
	}
	return math.Max(0, math.Ceil((h.cooldownUntil-s.nowMs())/1000))
}

// RecordCall is recordCall: one provider call counted toward the limit.
// With a sceneId only the first call of that scene counts. The window for
// the scene prune is the global one, as in Node.
func (s *Service) RecordCall(agentName, sceneID string) error {
	var window float64
	if sceneID != "" {
		w, err := s.configInt("virtual_agent_rate_window_seconds")
		if err != nil {
			return err
		}
		window = w * 1000
	}
	l := &s.limiter
	l.mu.Lock()
	defer l.mu.Unlock()
	s.recordLocked(agentName, sceneID, s.nowMs(), window)
	return nil
}

// recordLocked is RecordCall's count, run with l.mu held. counted is
// false when the scene was already counted, so nothing was added.
func (s *Service) recordLocked(agentName, sceneID string, now, sceneWindow float64) (counted bool) {
	l := &s.limiter
	h := l.historyFor(agentName)
	if sceneID != "" {
		l.pruneScenes(agentName, now-sceneWindow)
		if l.scenes == nil {
			l.scenes = map[string]map[string]float64{}
		}
		if l.scenes[agentName] == nil {
			l.scenes[agentName] = map[string]float64{}
		}
		if _, ok := l.scenes[agentName][sceneID]; ok {
			return false
		}
		l.scenes[agentName][sceneID] = now
	}
	h.calls = append(h.calls, now)
	return true
}

// defaultMaxInFlight is the in-flight cap when virtual_agent_max_in_flight
// is missing or unreadable.
const defaultMaxInFlight = 4

// maxInFlight is how many provider calls of one agent may run at once: the
// agent's max_in_flight override, else virtual_agent_max_in_flight, else
// defaultMaxInFlight. A value under 1 is 1, so a bad setting cannot stop
// the agent outright.
func (s *Service) maxInFlight(ctx context.Context, agentName string) float64 {
	n := math.NaN()
	if o := s.rateLimitOverrides(ctx, agentName); o != nil && o.maxInFlight != nil {
		n = *o.maxInFlight
	} else if v, err := s.configInt("virtual_agent_max_in_flight"); err == nil {
		n = v
	}
	if math.IsNaN(n) {
		return defaultMaxInFlight
	}
	return math.Max(1, n)
}

// defaultOwnerMaxInFlight is the owner limit when
// virtual_agent_owner_max_in_flight is missing or unreadable.
const defaultOwnerMaxInFlight = 8

// ownerMaxInFlight is how many provider calls the agents of one account may
// run at once, together (virtual_agent_owner_max_in_flight). It is also the
// most that one of them may set as its own max_in_flight. A value under 1 is
// 1, as for maxInFlight.
func (s *Service) ownerMaxInFlight() float64 {
	n, err := s.configInt("virtual_agent_owner_max_in_flight")
	if err != nil || math.IsNaN(n) {
		return defaultOwnerMaxInFlight
	}
	return math.Max(1, n)
}

// defaultSharedMaxInFlight is the shared limit when
// virtual_agent_shared_max_in_flight is missing or unreadable. It is under
// providers.maxCalls (32), and the difference stays free for exempt agents.
const defaultSharedMaxInFlight = 24

// sharedMaxInFlight is how many provider calls all accounts that are not
// exempt may run at once, together (virtual_agent_shared_max_in_flight). A
// value under 1 is 1, as for maxInFlight.
func (s *Service) sharedMaxInFlight() float64 {
	n, err := s.configInt("virtual_agent_shared_max_in_flight")
	if err != nil || math.IsNaN(n) {
		return defaultSharedMaxInFlight
	}
	return math.Max(1, n)
}

// noOwner is slotOwner's answer for an exempt agent, which has neither the
// owner limit nor the shared limit; actor ids start at 1.
const noOwner = 0

// slotOwner is the account whose limit an agent's calls count toward: its
// creator, or noOwner when the creator is the system actor or a superadmin
// (the *:* grant), who run the server's own agents.
//
// An account that signed up is its own creator, so it shares one limit with
// the agents it made. An agent with no creator is its own owner: only an
// agent put into the database by hand has none, and one that lost its creator
// some other way must not become exempt.
//
// It is read for each call, not cached: one lookup by unique name is nothing
// beside a model call, and a changed grant counts from the next call on.
func (s *Service) slotOwner(ctx context.Context, agentName string) (int, error) {
	var id int
	var creator *int
	var exempt bool
	err := s.DB.QueryRow(ctx,
		`SELECT a.id, a.created_by,
                EXISTS (SELECT 1 FROM actors c WHERE c.id = a.created_by AND c.name = 'system')
                OR EXISTS (SELECT 1 FROM admin_permissions p
                           WHERE p.actor_id = a.created_by AND p.resource = '*' AND p.action = '*') AS exempt
         FROM actors a WHERE a.name = $1`, agentName).Scan(&id, &creator, &exempt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return noOwner, errors.New("Agent not found: " + agentName)
	case err != nil:
		return noOwner, err
	case exempt:
		return noOwner, nil
	case creator == nil:
		return id, nil
	}
	return *creator, nil
}

// admission is one provider call let through by admit: counted in the
// rate window and holding one of the agent's in-flight slots, and one of its
// owner's and of the shared ones, until release. Every admission must be released; release is safe
// to call more than once.
type admission struct {
	s     *Service
	agent string
	// owner is whose limit the call counts toward, or noOwner; with an owner
	// the call also counts toward the shared limit.
	owner int
	// at is the time admit counted the call; counted is false for a call
	// that rode on a scene already counted (it added nothing to refund).
	at      float64
	counted bool
	// scene is the sceneId this admission counted first, "" otherwise.
	scene    string
	released bool
}

// admit is the rate check and the count under one lock (LLM-1286). The
// check used to run before the provider call and the count after it, so
// calls that started together all passed the check before any of them was
// counted. It also takes an in-flight slot of the agent, one of its owner and
// one of the shared limit (takeSlot). A call of a scene already counted passes the limit and the
// cooldown, as IsRateLimited lets it through (the next step of a tick
// already running), but not the in-flight caps: they bound cost overshoot
// and slot use, which a tick's calls add to like any other.
func (s *Service) admit(ctx context.Context, agentName, sceneID string) (*admission, error) {
	return s.admitCall(ctx, agentName, sceneID, true)
}

// takeSlot takes only an in-flight slot, counting nothing in the rate
// window: for a call that skips the rate limit but keeps the cost limit
// (enrichment, the name check), whose cost overshoot the cap must bound
// too, and for the error ping, which skips both.
func (s *Service) takeSlot(ctx context.Context, agentName string) (*admission, error) {
	return s.admitCall(ctx, agentName, "", false)
}

// admitCall makes every check before it counts anything, all under one lock,
// so a refused call has nothing to give back.
func (s *Service) admitCall(ctx context.Context, agentName, sceneID string, rateLimited bool) (*admission, error) {
	var rl RateLimit
	if rateLimited {
		var err error
		if rl, err = s.EffectiveRateLimit(ctx, agentName); err != nil {
			return nil, err
		}
	}
	maxInFlight := s.maxInFlight(ctx, agentName)
	owner, err := s.slotOwner(ctx, agentName)
	if err != nil {
		return nil, err
	}
	ownerMax, sharedMax := math.Inf(1), math.Inf(1)
	if owner != noOwner {
		ownerMax, sharedMax = s.ownerMaxInFlight(), s.sharedMaxInFlight()
		maxInFlight = math.Min(maxInFlight, ownerMax)
	}

	l := &s.limiter
	l.mu.Lock()
	defer l.mu.Unlock()
	now := s.nowMs()
	continuing := false
	if rateLimited {
		var limited bool
		if limited, continuing = s.checkLocked(agentName, sceneID, rl, now); limited {
			return nil, &RateLimitedError{Agent: agentName}
		}
	}
	if float64(l.inFlight[agentName]) >= maxInFlight {
		s.logVA("in-flight-limited", logger.Fields{
			{Key: "agent", Value: agentName}, {Key: "inFlight", Value: l.inFlight[agentName]},
			{Key: "maxInFlight", Value: jsNumber(maxInFlight)},
		})
		return nil, &RateLimitedError{Agent: agentName}
	}
	if owner != noOwner && float64(l.ownerInFlight[owner]) >= ownerMax {
		s.logVA("owner-in-flight-limited", logger.Fields{
			{Key: "agent", Value: agentName}, {Key: "ownerId", Value: owner},
			{Key: "inFlight", Value: l.ownerInFlight[owner]}, {Key: "maxInFlight", Value: jsNumber(ownerMax)},
		})
		return nil, &RateLimitedError{Agent: agentName}
	}
	if owner != noOwner && float64(l.sharedInFlight) >= sharedMax {
		s.logVA("shared-in-flight-limited", logger.Fields{
			{Key: "agent", Value: agentName}, {Key: "ownerId", Value: owner},
			{Key: "inFlight", Value: l.sharedInFlight}, {Key: "maxInFlight", Value: jsNumber(sharedMax)},
		})
		return nil, &RateLimitedError{Agent: agentName}
	}
	a := &admission{s: s, agent: agentName, owner: owner, at: now}
	if rateLimited && !continuing {
		a.counted = s.recordLocked(agentName, sceneID, now, rl.WindowMs)
		if a.counted {
			a.scene = sceneID
		}
	}
	if l.inFlight == nil {
		l.inFlight = map[string]int{}
	}
	l.inFlight[agentName]++
	if owner != noOwner {
		if l.ownerInFlight == nil {
			l.ownerInFlight = map[int]int{}
		}
		l.ownerInFlight[owner]++
		l.sharedInFlight++
	}
	return a, nil
}

// release gives the in-flight slots back. The call stays counted.
func (a *admission) release() {
	l := &a.s.limiter
	l.mu.Lock()
	defer l.mu.Unlock()
	a.releaseLocked()
}

func (a *admission) releaseLocked() {
	if a.released {
		return
	}
	a.released = true
	l := &a.s.limiter
	l.inFlight[a.agent]--
	if l.inFlight[a.agent] <= 0 {
		delete(l.inFlight, a.agent)
	}
	if a.owner != noOwner {
		l.ownerInFlight[a.owner]--
		if l.ownerInFlight[a.owner] <= 0 {
			delete(l.ownerInFlight, a.owner)
		}
		l.sharedInFlight--
	}
}

// refund takes the call back out of the window and releases the slot,
// for a call that was admitted and then not made (over its cost limit, no
// provider could be built, or providers.ErrBusy). The check used to come
// before the count, so such a call was never counted; this keeps it that way.
func (a *admission) refund() {
	l := &a.s.limiter
	l.mu.Lock()
	defer l.mu.Unlock()
	if !a.released && a.counted {
		if h := l.history[a.agent]; h != nil {
			// Remove the last entry with our timestamp; entries are in time
			// order, so it is ours or one made in the same millisecond,
			// which counts the same.
			for i := len(h.calls) - 1; i >= 0; i-- {
				if h.calls[i] == a.at {
					h.calls = append(h.calls[:i], h.calls[i+1:]...)
					break
				}
			}
		}
		if a.scene != "" {
			delete(l.scenes[a.agent], a.scene)
		}
		a.counted = false
	}
	a.releaseLocked()
}

// admitWithCost is admit followed by the cost check: an agent over its
// cost limit gets its admission refunded and an *OverCostLimitError. The
// cost check reads usage recorded after each call, so it cannot see calls
// still running; the in-flight cap is what bounds that gap.
func (s *Service) admitWithCost(ctx context.Context, agent *Agent, sceneID string) (*admission, error) {
	a, err := s.admit(ctx, agent.Name, sceneID)
	if err != nil {
		return nil, err
	}
	reason, err := s.isOverCostLimit(ctx, agent)
	if err != nil {
		a.refund()
		return nil, err
	}
	if reason != "" {
		a.refund()
		return nil, &OverCostLimitError{Agent: agent.Name, Reason: reason}
	}
	return a, nil
}

// gatedAttempts wraps a provider call for retryWithBackoff. The first
// attempt runs under first, the admission the caller already holds (nil
// when it holds none); every later attempt passes gate again, the same
// limits the first one passed. A retry runs minutes to an hour after the
// first try, so it is a new call that the limits must see; before
// LLM-1286 retries went out unchecked and uncounted. A refused retry fails
// that attempt like any other error, and the backoff goes on.
//
// A failed attempt gives its slot back at once, so the slot is not held
// through the backoff sleep (a failed call records no usage). One that got
// no model call slot was never made, so its count goes back too. The
// successful attempt keeps its slot in the returned heldSlot until the
// caller releases it after writing the call's usage: until then the cost
// check cannot see that spend, and a call let into the freed slot would
// read the old total.
func gatedAttempts[T any](s *Service, agentName string, first *admission, gate func(context.Context) (*admission, error), fn func(context.Context) (T, error)) (func(context.Context) (T, error), *heldSlot) {
	held := &heldSlot{}
	attempted := false
	return func(ctx context.Context) (T, error) {
		a := first
		if attempted {
			var err error
			if a, err = gate(ctx); err != nil {
				var zero T
				s.logVA("retry-refused", logger.Fields{{Key: "agent", Value: agentName}, {Key: "error", Value: err.Error()}})
				return zero, err
			}
		}
		attempted = true
		result, err := fn(ctx)
		if a != nil {
			switch {
			case errors.Is(err, providers.ErrBusy):
				a.refund()
			case err != nil:
				a.release()
			default:
				held.a = a
			}
		}
		return result, err
	}, held
}

// heldSlot is the admission of the attempt that succeeded, if any.
type heldSlot struct{ a *admission }

// release gives the successful attempt's slot back; safe to call more than
// once, and when no attempt succeeded.
func (h *heldSlot) release() {
	if h.a != nil {
		h.a.release()
	}
}

// costGate is the gate of the chat and mail paths: admitWithCost for the
// agent and scene.
func (s *Service) costGate(agent *Agent, sceneID string) func(context.Context) (*admission, error) {
	return func(ctx context.Context) (*admission, error) {
		return s.admitWithCost(ctx, agent, sceneID)
	}
}

// jsNumber is a number as JSON.stringify writes it: NaN and the
// infinities are null.
func jsNumber(x float64) any {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return nil
	}
	return x
}
