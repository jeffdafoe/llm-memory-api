package attempts

import (
	"cmp"
	"maps"
	"slices"
	"time"
)

// When failed logins become an alert: this many within burstWindow for one
// account or from one address, or burstTotal in all, for an attack spread over
// many of both. 10 is more than one address can reach for one account in 15
// minutes (pairFailures), so mistyping a password does not set it off.
const (
	burstFailures = 10
	burstTotal    = 50
	burstWindow   = time.Hour
)

// burstSilence is how long one alert covers: an attack that goes on gives no
// second one until then. It is also the gap a new attack can hide in.
const burstSilence = 6 * time.Hour

// MaxBurstKeys bounds the accounts and the addresses remembered for an alert.
const MaxBurstKeys = 1000

// burstNames is how many account names an alert lists.
const burstNames = 10

// Burst describes many failed logins.
type Burst struct {
	Since    time.Time
	Failures int
	// Accounts are the most tried accounts, at most burstNames of them. The
	// names come from whoever tried to log in; they may not exist.
	Accounts []string
	// AccountCount and AddressCount stop at MaxBurstKeys.
	AccountCount int
	AddressCount int
	// Broken are accounts that were tried and then logged in to from an address
	// that had not used them before.
	Broken []string
	// FollowUp: the second alert of one burst, sent when an account was logged
	// in to after the first.
	FollowUp bool
}

// failure is one wrong guess.
type failure struct {
	account, address string
	at               time.Time
}

// burst watches for many failed logins. LoginGuard's lock guards it. Its zero
// value is ready.
type burst struct {
	// recent are the failures of the last burstWindow before an alert, oldest
	// first. burstTotal bounds it.
	recent []failure

	// The rest is the alert and what came after it, until its silence ends.
	alerted   time.Time
	since     time.Time
	failures  int
	accounts  map[string]int
	addresses map[string]int
	followed  bool

	// broken are the latest logins from a new address to a tried account.
	broken []failure
}

// refresh ends an alert's silence and drops failures that are too old.
func (b *burst) refresh(now time.Time) {
	if !b.alerted.IsZero() && now.Sub(b.alerted) >= burstSilence {
		*b = burst{}
	}
	old := 0
	for old < len(b.recent) && now.Sub(b.recent[old].at) >= burstWindow {
		old++
	}
	b.recent = slices.Delete(b.recent, 0, old)
	// A login before the alert matters only with the failures before it.
	if b.alerted.IsZero() {
		b.broken = slices.DeleteFunc(b.broken, func(f failure) bool { return now.Sub(f.at) >= burstWindow })
	}
}

// failed counts a failed login and returns the alert it sets off, if any.
func (b *burst) failed(account, address string, now time.Time) *Burst {
	b.refresh(now)
	if !b.alerted.IsZero() {
		b.failures++
		count(b.accounts, account)
		count(b.addresses, address)
		return nil
	}
	b.recent = append(b.recent, failure{account, address, now})
	perAccount, perAddress := 0, 0
	for _, f := range b.recent {
		if f.account == account {
			perAccount++
		}
		if f.address == address {
			perAddress++
		}
	}
	if perAccount < burstFailures && perAddress < burstFailures && len(b.recent) < burstTotal {
		return nil
	}
	b.alerted, b.since, b.failures = now, b.recent[0].at, len(b.recent)
	b.accounts, b.addresses = map[string]int{}, map[string]int{}
	for _, f := range b.recent {
		count(b.accounts, f.account)
		count(b.addresses, f.address)
	}
	b.recent = nil
	b.broken = slices.DeleteFunc(b.broken, func(f failure) bool { return b.accounts[f.account] == 0 })
	return b.report(false)
}

// succeeded notes a login to a tried account from an address that had not used
// it before. Before the alert the name waits for it. After it, the first such
// login gives one follow-up alert.
func (b *burst) succeeded(account string, now time.Time) *Burst {
	b.refresh(now)
	tried := b.accounts[account] > 0 || slices.ContainsFunc(b.recent, func(f failure) bool { return f.account == account })
	if !tried {
		return nil
	}
	b.broken = slices.DeleteFunc(b.broken, func(f failure) bool { return f.account == account })
	b.broken = append([]failure{{account: account, at: now}}, b.broken...)
	b.broken = b.broken[:min(len(b.broken), burstNames)]
	if b.alerted.IsZero() || b.followed {
		return nil
	}
	b.followed = true
	return b.report(true)
}

func (b *burst) report(followUp bool) *Burst {
	names := slices.SortedFunc(maps.Keys(b.accounts), func(x, y string) int {
		return cmp.Or(cmp.Compare(b.accounts[y], b.accounts[x]), cmp.Compare(x, y))
	})
	return &Burst{
		Since: b.since, Failures: b.failures,
		Accounts:     names[:min(len(names), burstNames)],
		AccountCount: len(b.accounts), AddressCount: len(b.addresses),
		Broken: accountsOf(b.broken), FollowUp: followUp,
	}
}

func accountsOf(failures []failure) []string {
	names := make([]string, len(failures))
	for i, f := range failures {
		names[i] = f.account
	}
	return names
}

// count adds one for key. A full map takes no new key, so a login to an account
// first tried after that gives no follow-up.
func count(m map[string]int, key string) {
	if _, ok := m[key]; ok || len(m) < MaxBurstKeys {
		m[key]++
	}
}
