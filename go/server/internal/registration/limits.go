package registration

import (
	"context"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
)

// The paths a client address can use a limited number of times a day.
const (
	registerPath      = "/api/register"
	accessRequestPath = "/api/access-request"
)

const (
	limitWindow = 24 * time.Hour
	// limitKey is the config key of the limit; defaultLimit is for a missing
	// value or one that is not a whole number from 1 to maxLimit.
	limitKey     = "signups_per_address_per_day"
	defaultLimit = 5
	maxLimit     = 100000
	// triesPerSignup is how many failed tries the limit allows for each
	// signup. A failed try (a name that is taken) does not use up a signup,
	// but it can cost a model call, so it has a limit of its own.
	triesPerSignup = 6
	// busyWait is the Retry-After while requests in progress hold the places
	// that are left. Any of them may still fail and free its place.
	busyWait = 10 * time.Second
	// maxUses bounds the table of addresses.
	maxUses = 20000
)

// Limits counts each client address's signups and access requests of the last
// 24 hours. The counts are in memory, as the login limits are (package
// attempts), and Load reads them back from request_log after a restart.
type Limits struct {
	now func() time.Time

	mu   sync.Mutex
	uses map[string]*use // by path and network
}

// use is what one network did on one path.
type use struct {
	done, failed []time.Time // the oldest first
	pending      int         // requests in progress
}

// NewLimits returns the limits. now is the clock; nil is time.Now.
func NewLimits(now func() time.Time) *Limits {
	if now == nil {
		now = time.Now
	}
	return &Limits{now: now, uses: map[string]*use{}}
}

// begin takes a place for one request, or returns how long to wait for one. A
// place held by a request in progress counts as used, so that parallel
// requests cannot all pass on the last one. finish ends the request.
func (l *Limits) begin(path, address string, limit int) (wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	u := l.find(useKey(path, address), now)
	wait = max(blockedFor(u.done, limit, now), blockedFor(u.failed, limit*triesPerSignup, now))
	if wait == 0 && len(u.done)+u.pending >= limit {
		wait = busyWait
	}
	if wait == 0 {
		u.pending++
	}
	return wait
}

func (l *Limits) finish(path, address string, done bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	u := l.find(useKey(path, address), now)
	u.pending--
	u.add(done, now)
}

func (u *use) add(done bool, at time.Time) {
	if done {
		u.done = append(u.done, at)
	} else {
		u.failed = append(u.failed, at)
	}
}

// blockedFor is the time until fewer than limit of times are in the window.
func blockedFor(times []time.Time, limit int, now time.Time) time.Duration {
	if len(times) < limit {
		return 0
	}
	return times[len(times)-limit].Add(limitWindow).Sub(now)
}

// find returns the key's use without what is older than the window, adding it
// when there is none. The caller holds the lock.
func (l *Limits) find(key string, now time.Time) *use {
	u := l.uses[key]
	if u == nil {
		if len(l.uses) >= maxUses {
			l.makeRoom(now)
		}
		u = &use{}
		l.uses[key] = u
	}
	u.expire(now)
	return u
}

func (u *use) expire(now time.Time) {
	for len(u.done) > 0 && now.Sub(u.done[0]) >= limitWindow {
		u.done = u.done[1:]
	}
	for len(u.failed) > 0 && now.Sub(u.failed[0]) >= limitWindow {
		u.failed = u.failed[1:]
	}
}

// makeRoom drops the uses that are over and, when the table is still full,
// any other one: refusing new addresses would let a flood of them stop every
// signup.
func (l *Limits) makeRoom(now time.Time) {
	for key, u := range l.uses {
		u.expire(now)
		if u.pending == 0 && len(u.done) == 0 && len(u.failed) == 0 {
			delete(l.uses, key)
		}
	}
	for key, u := range l.uses {
		if len(l.uses) < maxUses {
			return
		}
		if u.pending == 0 {
			delete(l.uses, key)
		}
	}
}

// Load reads the last 24 hours from request_log. Call it once, before the
// server takes requests.
func (l *Limits) Load(ctx context.Context, conn db.DB) error {
	rows, err := conn.Query(ctx, `SELECT path, ip, status, timestamp FROM request_log
         WHERE timestamp > NOW() - INTERVAL '24 hours' AND method = 'POST' AND path IN ($1, $2)
           AND ip IS NOT NULL AND status <> $3
         ORDER BY timestamp`, registerPath, accessRequestPath, http.StatusTooManyRequests)
	if err != nil {
		return err
	}
	defer rows.Close()
	l.mu.Lock()
	defer l.mu.Unlock()
	for rows.Next() {
		var (
			path, address string
			status        int
			at            time.Time
		)
		if err := rows.Scan(&path, &address, &status, &at); err != nil {
			return err
		}
		l.find(useKey(path, address), l.now()).add(status == http.StatusOK, at)
	}
	return rows.Err()
}

// useKey names an address's network on a path. An IPv6 customer gets a whole
// /64, so that counts as one address, as it does for the login limits.
func useKey(path, address string) string {
	if ip, err := netip.ParseAddr(address); err == nil {
		ip = ip.Unmap().WithZone("")
		address = ip.String()
		if ip.Is6() {
			// Prefix fails only for a bad length.
			prefix, _ := ip.Prefix(64)
			address = prefix.String()
		}
	}
	return path + " " + address
}

// limited runs h, the route of path, for a client address that has a signup
// left today. A 200 uses one up.
func (rt *Routes) limited(path string, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		address := httpapi.ClientAddress(r)
		if wait := rt.Limits.begin(path, address, rt.dailyLimit()); wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
			writeError(w, http.StatusTooManyRequests, "Too many signups from your network. Please try again later.")
			return
		}
		answer := &statusWriter{ResponseWriter: w}
		// Deferred, so that a panic frees the place too.
		defer func() { rt.Limits.finish(path, address, answer.status == http.StatusOK) }()
		h(answer, r)
	})
}

func (rt *Routes) dailyLimit() int {
	return rt.Config.WholeNumber(limitKey, maxLimit, defaultLimit)
}

// statusWriter keeps the status of the answer.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}
