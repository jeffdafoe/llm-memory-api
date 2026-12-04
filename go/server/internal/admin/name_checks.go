package admin

import (
	"context"
	"maps"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
)

// The limit on the names a normal account can have reviewed in a day. Each
// review is a model call, and a refused name creates no agent, so the agent
// limit does not bound them. nameCheckLimitKey is its config key.
const (
	nameCheckWindow       = 24 * time.Hour
	nameCheckLimitKey     = "name_checks_per_account_per_day"
	defaultNameCheckLimit = 30
	maxNameCheckLimit     = 100000
)

// actorsCreatePath is actors/create as request_log has it.
const actorsCreatePath = "/v1/admin/actors/create"

// NameChecks counts each account's name reviews of the last 24 hours. The
// counts are in memory, as the signup limits are (registration.Limits), and
// Load reads them back from request_log after a restart.
type NameChecks struct {
	now func() time.Time

	mu        sync.Mutex
	byAccount map[int][]time.Time // the oldest first, never empty
}

// NewNameChecks returns the counts. now is the clock; nil is time.Now.
func NewNameChecks(now func() time.Time) *NameChecks {
	if now == nil {
		now = time.Now
	}
	return &NameChecks{now: now, byAccount: map[int][]time.Time{}}
}

// take counts one review, or returns how long the account waits for one. It
// counts before the review, so that parallel requests cannot all pass on the
// last one.
func (c *NameChecks) take(actorID, limit int) (wait time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	old := func(at time.Time) bool { return now.Sub(at) >= nameCheckWindow }
	maps.DeleteFunc(c.byAccount, func(_ int, checks []time.Time) bool { return old(checks[len(checks)-1]) })
	checks := c.byAccount[actorID]
	for len(checks) > 0 && old(checks[0]) {
		checks = checks[1:]
	}
	if len(checks) >= limit {
		return checks[len(checks)-limit].Add(nameCheckWindow).Sub(now)
	}
	c.byAccount[actorID] = append(checks, now)
	return 0
}

// Load reads the last 24 hours from request_log. Call it once, before the
// server takes requests. The log does not say which requests reached the
// review, so the count is approximate: every one but those refused for the
// name being taken or for a limit.
func (c *NameChecks) Load(ctx context.Context, conn db.DB) error {
	rows, err := conn.Query(ctx, `SELECT actor_id, timestamp FROM request_log
         WHERE timestamp > NOW() - INTERVAL '24 hours' AND method = 'POST' AND path = $1
           AND actor_id IS NOT NULL AND status NOT IN ($2, $3, $4)
         ORDER BY timestamp`, actorsCreatePath, http.StatusForbidden, http.StatusConflict, http.StatusTooManyRequests)
	if err != nil {
		return err
	}
	defer rows.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	for rows.Next() {
		var (
			actorID int
			at      time.Time
		)
		if err := rows.Scan(&actorID, &at); err != nil {
			return err
		}
		c.byAccount[actorID] = append(c.byAccount[actorID], at)
	}
	return rows.Err()
}

// belowNameCheckLimit counts one name review for the caller, or answers 429.
func (rt *Routes) belowNameCheckLimit(w http.ResponseWriter, r *http.Request) bool {
	limit := rt.Config.WholeNumber(nameCheckLimitKey, maxNameCheckLimit, defaultNameCheckLimit)
	wait := rt.NameChecks.take(User(r).ID, limit)
	if wait == 0 {
		return true
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	httpapi.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many new agent names today. Please try again later.")
	return false
}
