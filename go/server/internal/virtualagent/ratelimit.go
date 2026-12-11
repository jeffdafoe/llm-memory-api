package virtualagent

import (
	"context"
	"errors"
	"math"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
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

type overrideEntry struct {
	at        float64
	overrides *rateOverrides
}

const overrideCacheTTL = 60 * 1000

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

// rateLimitOverrides reads the agent's overrides from its configuration
// JSON, cached for 60 seconds. A failure is logged and caches no overrides.
func (s *Service) rateLimitOverrides(ctx context.Context, agentName string) *rateOverrides {
	now := s.nowMs()
	s.overrideMu.Lock()
	if e, ok := s.overrideCache[agentName]; ok && now-e.at < overrideCacheTTL {
		s.overrideMu.Unlock()
		return e.overrides
	}
	s.overrideMu.Unlock()

	overrides, err := s.readRateLimitOverrides(ctx, agentName)
	if err != nil {
		s.logVA("rate-limit-override-read-failed", logger.Fields{{Key: "agent", Value: agentName}, {Key: "error", Value: err.Error()}})
		overrides = nil
	}
	s.overrideMu.Lock()
	if s.overrideCache == nil {
		s.overrideCache = map[string]overrideEntry{}
	}
	s.overrideCache[agentName] = overrideEntry{at: s.nowMs(), overrides: overrides}
	s.overrideMu.Unlock()
	return overrides
}

func (s *Service) readRateLimitOverrides(ctx context.Context, agentName string) (*rateOverrides, error) {
	var raw *string
	err := s.DB.QueryRow(ctx,
		`SELECT ac.configuration FROM agent_configuration ac
             JOIN actors a ON a.id = ac.actor_id
             WHERE a.name = $1`, agentName).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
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
// agent's overrides applied. The /agent/rate-limit route reports these same
// numbers, so the engine paces against what is enforced.
func (s *Service) EffectiveRateLimit(ctx context.Context, agentName string) (RateLimit, error) {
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
	globals := RateLimit{Limit: limit, WindowMs: window * 1000, CooldownMs: cooldown * 1000}
	return mergeRateLimit(globals, s.rateLimitOverrides(ctx, agentName)), nil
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

// admission is one provider call let through by admit: counted in the
// rate window and holding one of the agent's in-flight slots until
// release. Every admission must be released; release is safe to call
// more than once.
type admission struct {
	s     *Service
	agent string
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
// counted. It also takes an in-flight slot (takeSlot). A call of a scene
// already counted passes the limit and the cooldown, as IsRateLimited lets
// it through (the next step of a tick already running), but not the
// in-flight cap: that bounds cost overshoot, which a tick's calls add to
// like any other.
func (s *Service) admit(ctx context.Context, agentName, sceneID string) (*admission, error) {
	return s.admitCall(ctx, agentName, sceneID, true)
}

// takeSlot takes only an in-flight slot, counting nothing in the rate
// window: for a call that skips the rate limit but keeps the cost limit
// (enrichment, the name check), whose cost overshoot the cap must bound
// too.
func (s *Service) takeSlot(ctx context.Context, agentName string) (*admission, error) {
	return s.admitCall(ctx, agentName, "", false)
}

func (s *Service) admitCall(ctx context.Context, agentName, sceneID string, rateLimited bool) (*admission, error) {
	var rl RateLimit
	if rateLimited {
		var err error
		if rl, err = s.EffectiveRateLimit(ctx, agentName); err != nil {
			return nil, err
		}
	}
	maxInFlight := s.maxInFlight(ctx, agentName)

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
	a := &admission{s: s, agent: agentName, at: now}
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
	return a, nil
}

// release gives the in-flight slot back. The call stays counted.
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
}

// refund takes the call back out of the window and releases the slot,
// for a call that was admitted and then not made (over its cost limit, or
// no provider could be built). The check used to come before the count, so
// such a call was never counted; this keeps it that way.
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
// through the backoff sleep (a failed call records no usage). The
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
			if err != nil {
				a.release()
			} else {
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
