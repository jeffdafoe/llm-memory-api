package attempts

import (
	"container/list"
	"context"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
)

// The login limits. Only wrong guesses count, so an agent that logs in all
// day with the right passphrase is never limited.
//
//   - pair: one address guessing at one account. It blocks that address for
//     that account and nobody else.
//   - account: one account guessed at from many addresses. Longer, and far
//     above what one address can reach under the pair limit (at most 5 in
//     each 15 minutes, so 25 in an hour), so one address cannot set it off.
//   - address: one address guessing at many accounts.
//
// The last two do not apply to an address that has used the account before:
// the owner can still log in from there, whatever others do.
const (
	pairFailures    = 5
	pairWindow      = 15 * time.Minute
	accountFailures = 50
	accountWindow   = time.Hour
	addressFailures = 20
	addressWindow   = 15 * time.Minute
)

// maxTallies bounds each of the three tables. When one is full the oldest
// tally goes, not the new one: refusing new keys would let a flood of made-up
// names lock everyone out. A flood can end a block early instead, but the
// address limit makes that take 1000 addresses.
const maxTallies = 20000

// maxKnown is how many addresses are remembered per account.
const maxKnown = 50

// Secret says which credential is guessed at. The dashboard login and the
// connector login check the same password, so they share their counts; the
// agent passphrase has its own, so a mistyped password does not stop the
// agents on the same computer.
type Secret string

const (
	Password   Secret = "password"
	Passphrase Secret = "passphrase"
)

// LoginGuard limits wrong guesses at account credentials. One guard serves
// every login, so a guess counts whichever way it came in.
//
// The counts are in memory on purpose (see the package comment): a restart
// clears them, which gives a guesser one fresh window. What an owner needs,
// the addresses that have used the account, survives a restart: LoadKnown
// reads them back from request_log, as far back as that keeps its rows.
type LoginGuard struct {
	// OnBurst is told once about many failed logins (Burst). It must not block.
	// Nil means nobody is told.
	OnBurst func(Burst)

	now func() time.Time

	mu      sync.Mutex
	pair    *tallies
	account *tallies
	address *tallies
	known   map[string][]string // account to addresses, the latest last
	burst   burst
}

// NewLoginGuard returns a guard. now is the clock; nil is time.Now.
func NewLoginGuard(now func() time.Time) *LoginGuard {
	if now == nil {
		now = time.Now
	}
	return &LoginGuard{
		now:     now,
		pair:    newTallies(pairFailures, pairWindow),
		account: newTallies(accountFailures, accountWindow),
		address: newTallies(addressFailures, addressWindow),
		known:   map[string][]string{},
	}
}

// LoginTry is one login being checked. Exactly one outcome counts; Release
// after Failed or Succeeded does nothing, so callers defer it.
type LoginTry struct {
	guard   *LoginGuard
	account string
	address string
	tallies []*tally
	done    bool
}

// Begin asks to check one credential. A nil try means refused, with the
// seconds until the caller may try again. The caller checks the credential
// only with a try, and reports the outcome on it.
//
// A try holds a place until its outcome is known, so parallel guesses cannot
// all pass before the first failure counts. A login that finds the remaining
// places taken waits for one instead of being refused, because the others
// may be right: many correct logins at once all succeed.
//
// account is the normalized name (sanitize.AgentName), whether or not such an
// account exists, so the answer does not tell which names do. address is
// httpapi.ClientAddress.
func (g *LoginGuard) Begin(ctx context.Context, secret Secret, account, address string) (try *LoginTry, retryAfterSeconds int) {
	account = bounded(account)
	address = network(address)
	for {
		try, wait, busy := g.begin(secret, account, address)
		if busy == nil {
			if try != nil {
				return try, 0
			}
			return nil, retryAfter(wait)
		}
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, 1
		}
	}
}

// begin is one pass of Begin: a try, a wait, or a channel that closes when a
// place may be free.
func (g *LoginGuard) begin(secret Secret, account, address string) (try *LoginTry, wait time.Duration, busy <-chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()

	type count struct {
		in  *tallies
		key string
	}
	// The separators cannot occur in an account name.
	counts := []count{{g.pair, string(secret) + " " + account + " " + address}}
	if !slices.Contains(g.known[account], address) {
		counts = append(counts, count{g.account, string(secret) + " " + account}, count{g.address, address})
	}

	for _, c := range counts {
		t := c.in.find(c.key, now)
		if t == nil {
			continue
		}
		if t.failures >= c.in.limit {
			wait = max(wait, c.in.window-now.Sub(t.since))
		} else if t.failures+t.pending >= c.in.limit {
			if t.freed == nil {
				t.freed = make(chan struct{})
			}
			busy = t.freed
		}
	}
	if wait > 0 {
		return nil, wait, nil
	}
	if busy != nil {
		return nil, 0, busy
	}

	try = &LoginTry{guard: g, account: account, address: address}
	for _, c := range counts {
		t := c.in.findOrAdd(c.key, now)
		t.pending++
		try.tallies = append(try.tallies, t)
	}
	return try, 0, nil
}

// Failed counts a wrong guess.
func (t *LoginTry) Failed() {
	t.finish(true, false)
}

// Succeeded counts nothing and remembers the address for the account. It does
// not clear earlier wrong guesses: someone guessing from behind the same
// address as the owner would get a fresh start with each of the owner's logins.
func (t *LoginTry) Succeeded() {
	t.finish(false, true)
}

// Release ends a try that reached no answer, such as a database error.
func (t *LoginTry) Release() {
	t.finish(false, false)
}

func (t *LoginTry) finish(failed, succeeded bool) {
	g := t.guard
	if alert := g.finish(t, failed, succeeded); alert != nil && g.OnBurst != nil {
		g.OnBurst(*alert)
	}
}

// finish counts the try's outcome and returns the alert it sets off.
func (g *LoginGuard) finish(t *LoginTry, failed, succeeded bool) *Burst {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t.done {
		return nil
	}
	t.done = true
	now := g.now()
	for _, tl := range t.tallies {
		tl.finish(failed, now)
	}
	if failed {
		return g.burst.failed(t.account, t.address, now)
	}
	if !succeeded {
		return nil
	}
	newAddress := !slices.Contains(g.known[t.account], t.address)
	g.remember(t.account, t.address)
	if newAddress {
		return g.burst.succeeded(t.account, now)
	}
	return nil
}

// remember makes address the account's latest known one. The caller holds the
// lock.
func (g *LoginGuard) remember(account, address string) {
	addresses := g.known[account]
	if i := slices.Index(addresses, address); i >= 0 {
		addresses = slices.Delete(addresses, i, i+1)
	}
	addresses = append(addresses, address)
	if len(addresses) > maxKnown {
		addresses = slices.Delete(addresses, 0, len(addresses)-maxKnown)
	}
	g.known[account] = addresses
}

// LoadKnown reads the addresses that used each account lately from
// request_log, where only a login that succeeded and an authenticated request
// carry an actor. /mcp is left out: those requests come from the AI provider's
// servers, not from where the owner logs in. Called again, it adds the
// addresses that a session moved to without a new login.
func (g *LoginGuard) LoadKnown(ctx context.Context, conn db.DB) error {
	rows, err := conn.Query(ctx, `SELECT a.name, l.ip
         FROM request_log l
         JOIN actors a ON a.id = l.actor_id
         WHERE l.ip IS NOT NULL AND l.path NOT LIKE '/mcp%'
         GROUP BY a.name, l.ip
         ORDER BY MAX(l.timestamp)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var account, address string
		if err := rows.Scan(&account, &address); err != nil {
			return err
		}
		g.mu.Lock()
		g.remember(bounded(account), network(address))
		g.mu.Unlock()
	}
	return rows.Err()
}

// bounded cuts a key to a fixed size. Account names are at most 50 ASCII
// characters, so only names that cannot exist are cut. The copy matters: a
// part of a string keeps the whole string in memory.
func bounded(s string) string {
	return strings.Clone(s[:min(len(s), 64)])
}

// network is the key of a client address. An IPv6 customer gets a whole /64
// and can use any address in it, so the /64 counts as one.
func network(address string) string {
	ip, err := netip.ParseAddr(address)
	if err != nil {
		return bounded(address)
	}
	ip = ip.Unmap()
	if ip.Is6() {
		// Prefix fails only for a bad length.
		prefix, _ := ip.WithZone("").Prefix(64)
		return prefix.String()
	}
	return ip.String()
}

// tally counts the wrong guesses for one key since the window began, and the
// tries that have no outcome yet.
type tally struct {
	in       *tallies
	place    *list.Element
	key      string
	since    time.Time
	failures int
	pending  int
	freed    chan struct{} // closed when a pending try ends; nil with nobody waiting
}

// tallies is one limit and its counts. order holds the tallies by since, the
// oldest first, so expired ones are always at the front.
type tallies struct {
	limit  int
	window time.Duration
	byKey  map[string]*tally
	order  *list.List
}

func newTallies(limit int, window time.Duration) *tallies {
	return &tallies{limit: limit, window: window, byKey: map[string]*tally{}, order: list.New()}
}

// find returns the key's tally, starting a new window when the old one is
// over.
func (ts *tallies) find(key string, now time.Time) *tally {
	t := ts.byKey[key]
	if t != nil && now.Sub(t.since) >= ts.window {
		t.restart(now)
	}
	return t
}

func (ts *tallies) findOrAdd(key string, now time.Time) *tally {
	if t := ts.find(key, now); t != nil {
		return t
	}
	ts.makeRoom(now)
	t := &tally{in: ts, key: key, since: now}
	t.place = ts.order.PushBack(t)
	ts.byKey[key] = t
	return t
}

// makeRoom drops the expired tallies and, when the table is still full, the
// oldest. A tally with a try in progress stays; there are only as many as
// requests being served.
func (ts *tallies) makeRoom(now time.Time) {
	for e := ts.order.Front(); e != nil; {
		next := e.Next()
		t := e.Value.(*tally)
		if now.Sub(t.since) < ts.window && len(ts.byKey) < maxTallies {
			return
		}
		if t.pending == 0 {
			ts.drop(t)
		}
		e = next
	}
}

func (ts *tallies) drop(t *tally) {
	ts.order.Remove(t.place)
	delete(ts.byKey, t.key)
}

func (t *tally) restart(now time.Time) {
	t.failures = 0
	t.since = now
	t.in.order.MoveToBack(t.place)
}

func (t *tally) finish(failed bool, now time.Time) {
	t.pending--
	if failed {
		// The window runs from the first wrong guess.
		if t.failures == 0 || now.Sub(t.since) >= t.in.window {
			t.restart(now)
		}
		t.failures++
	}
	if t.freed != nil {
		close(t.freed)
		t.freed = nil
	}
	if t.pending == 0 && t.failures == 0 {
		t.in.drop(t)
	}
}
