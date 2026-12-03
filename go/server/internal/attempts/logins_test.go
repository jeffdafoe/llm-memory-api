package attempts

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type testClock struct{ at time.Time }

func (c *testClock) now() time.Time          { return c.at }
func (c *testClock) advance(d time.Duration) { c.at = c.at.Add(d) }

func newTestGuard() (*LoginGuard, *testClock) {
	c := &testClock{at: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	return NewLoginGuard(c.now), c
}

// guess is one wrong guess. It returns the seconds to wait, 0 when the guess
// was allowed.
func guess(g *LoginGuard, account, address string) int {
	try, wait := g.Begin(context.Background(), Password, account, address)
	if try == nil {
		return wait
	}
	try.Failed()
	return 0
}

func login(g *LoginGuard, account, address string) bool {
	try, _ := g.Begin(context.Background(), Password, account, address)
	if try == nil {
		return false
	}
	try.Succeeded()
	return true
}

func mustGuess(t *testing.T, g *LoginGuard, n int, account, address string) {
	t.Helper()
	for i := 0; i < n; i++ {
		if wait := guess(g, account, address); wait != 0 {
			t.Fatalf("guess %d at %s from %s refused for %d s", i, account, address, wait)
		}
	}
}

func TestPairLimit(t *testing.T) {
	g, clock := newTestGuard()
	mustGuess(t, g, 2, "alice", "192.0.2.1")
	clock.advance(5 * time.Minute)
	mustGuess(t, g, 3, "alice", "192.0.2.1")
	if wait := guess(g, "alice", "192.0.2.1"); wait != 600 {
		t.Fatalf("sixth guess: wait %d, want 600", wait)
	}
	if login(g, "alice", "192.0.2.1") {
		t.Fatal("the right password got in while the address was blocked")
	}
	if !login(g, "alice", "192.0.2.2") || !login(g, "bob", "192.0.2.1") {
		t.Fatal("the block reached another address or account")
	}
	if try, _ := g.Begin(context.Background(), Passphrase, "alice", "192.0.2.1"); try == nil {
		t.Fatal("password guesses blocked the agent passphrase")
	}
	clock.advance(10 * time.Minute)
	mustGuess(t, g, 5, "alice", "192.0.2.1")
	if guess(g, "alice", "192.0.2.1") == 0 {
		t.Fatal("no limit in the second window")
	}
}

func TestCorrectLoginsNeverCount(t *testing.T) {
	g, _ := newTestGuard()
	for i := 0; i < 1000; i++ {
		if !login(g, "alice", "192.0.2.1") {
			t.Fatalf("login %d refused", i)
		}
	}
	if n := len(g.pair.byKey) + len(g.account.byKey) + len(g.address.byKey); n != 0 {
		t.Fatalf("%d counts kept for correct logins", n)
	}
	// A success does not clear wrong guesses.
	mustGuess(t, g, 4, "alice", "192.0.2.1")
	login(g, "alice", "192.0.2.1")
	mustGuess(t, g, 1, "alice", "192.0.2.1")
	if guess(g, "alice", "192.0.2.1") == 0 {
		t.Fatal("a success gave fresh guesses")
	}
}

// Guesses from many addresses end at the account limit, for every address but
// those that used the account before.
func TestAccountLimitSparesKnownAddresses(t *testing.T) {
	g, clock := newTestGuard()
	if !login(g, "alice", "198.51.100.1") {
		t.Fatal("login refused")
	}
	for i := 0; i < accountFailures; i++ {
		mustGuess(t, g, 1, "alice", fmt.Sprintf("192.0.2.%d", i))
	}
	if wait := guess(g, "alice", "203.0.113.1"); wait != 3600 {
		t.Fatalf("a new address: wait %d, want 3600", wait)
	}
	if !login(g, "alice", "198.51.100.1") {
		t.Fatal("the owner's address is blocked")
	}
	// The known address still has its own limit.
	mustGuess(t, g, 5, "alice", "198.51.100.1")
	if guess(g, "alice", "198.51.100.1") == 0 {
		t.Fatal("a known address can guess without limit")
	}
	clock.advance(time.Hour)
	if !login(g, "alice", "203.0.113.1") {
		t.Fatal("the account limit did not end")
	}
}

// One address guessing for a whole day never blocks the account elsewhere.
func TestOneAddressCannotSetOffTheAccountLimit(t *testing.T) {
	g, clock := newTestGuard()
	for i := 0; i < 24*60; i++ {
		guess(g, "alice", "192.0.2.1")
		clock.advance(time.Minute)
		if !login(g, "alice", fmt.Sprintf("198.51.%d.%d", i/250, i%250)) {
			t.Fatalf("minute %d: the owner is locked out", i)
		}
	}
}

func TestAddressLimit(t *testing.T) {
	g, _ := newTestGuard()
	if !login(g, "alice", "192.0.2.1") {
		t.Fatal("login refused")
	}
	for i := 0; i < addressFailures; i++ {
		mustGuess(t, g, 1, fmt.Sprintf("name%d", i), "192.0.2.1")
	}
	if guess(g, "bob", "192.0.2.1") == 0 {
		t.Fatal("no limit over many names")
	}
	if !login(g, "alice", "192.0.2.1") {
		t.Fatal("an account that logs in from here is blocked")
	}
}

// Parallel guesses get no more tries than guesses one after another.
func TestParallelGuesses(t *testing.T) {
	for _, c := range []struct {
		name    string
		address func(i int) string
		want    int32
	}{
		{"one address", func(int) string { return "192.0.2.1" }, pairFailures},
		{"many addresses", func(i int) string { return fmt.Sprintf("192.0.2.%d", i) }, accountFailures},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := NewLoginGuard(nil)
				var checked atomic.Int32
				var wg sync.WaitGroup
				for i := 0; i < 200; i++ {
					wg.Go(func() {
						try, wait := g.Begin(t.Context(), Password, "alice", c.address(i))
						if try == nil {
							if wait <= 0 {
								t.Error("refused with no wait")
							}
							return
						}
						checked.Add(1)
						time.Sleep(100 * time.Millisecond) // the hash
						try.Failed()
					})
				}
				wg.Wait()
				if checked.Load() != c.want {
					t.Fatalf("%d guesses checked, want %d", checked.Load(), c.want)
				}
			})
		})
	}
}

// Correct logins at the same moment wait for each other; none is refused.
func TestParallelCorrectLogins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewLoginGuard(nil)
		var wg sync.WaitGroup
		for i := 0; i < 200; i++ {
			wg.Go(func() {
				try, _ := g.Begin(t.Context(), Passphrase, "work", "192.0.2.1")
				if try == nil {
					t.Error("a correct login was refused")
					return
				}
				defer try.Release()
				time.Sleep(100 * time.Millisecond)
				try.Succeeded()
			})
		}
		wg.Wait()
	})
}

// A client that hangs up stops waiting, and a try with no answer gives its
// place back.
func TestWaitEndsWithTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewLoginGuard(nil)
		var held []*LoginTry
		for i := 0; i < pairFailures; i++ {
			try, _ := g.Begin(t.Context(), Password, "alice", "192.0.2.1")
			held = append(held, try)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if try, _ := g.Begin(ctx, Password, "alice", "192.0.2.1"); try != nil {
			t.Fatal("no place was free")
		}
		for _, try := range held {
			try.Release()
			try.Failed() // too late to count
		}
		mustGuess(t, g, pairFailures, "alice", "192.0.2.1")
	})
}

// A try that outlives its window counts in the new one.
func TestFailureAfterTheWindow(t *testing.T) {
	g, clock := newTestGuard()
	mustGuess(t, g, 4, "alice", "192.0.2.1")
	try, _ := g.Begin(context.Background(), Password, "alice", "192.0.2.1")
	clock.advance(pairWindow)
	try.Failed()
	mustGuess(t, g, 4, "alice", "192.0.2.1")
	if wait := guess(g, "alice", "192.0.2.1"); wait != 900 {
		t.Fatalf("wait %d, want 900", wait)
	}
}

// A flood of names and addresses stays within the tables and does not stop a
// new login.
func TestMemoryIsBounded(t *testing.T) {
	g, clock := newTestGuard()
	for i := 0; i < maxTallies+5000; i++ {
		guess(g, fmt.Sprintf("name%d", i), fmt.Sprintf("10.%d.%d.%d", i>>16, i>>8&255, i&255))
	}
	for name, ts := range map[string]*tallies{"pair": g.pair, "account": g.account, "address": g.address} {
		if len(ts.byKey) != maxTallies || ts.order.Len() != maxTallies {
			t.Errorf("%s: %d keys, %d in order", name, len(ts.byKey), ts.order.Len())
		}
	}
	if !login(g, "alice", "192.0.2.1") {
		t.Fatal("a full table refused a new login")
	}
	// The next addition clears what expired.
	clock.advance(time.Hour)
	mustGuess(t, g, 1, "bob", "192.0.2.1")
	if n := len(g.account.byKey); n != 1 {
		t.Errorf("%d expired tallies kept", n)
	}
	for i := 0; i < maxKnown+20; i++ {
		login(g, "alice", fmt.Sprintf("198.51.100.%d", i))
	}
	if n := len(g.known["alice"]); n != maxKnown {
		t.Errorf("%d known addresses", n)
	}
}

func TestNetwork(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.1":            "192.0.2.1",
		"::ffff:192.0.2.1":     "192.0.2.1",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64",
		"2001:db8:1:2::9":      "2001:db8:1:2::/64",
		"fe80::1%eth0":         "fe80::/64",
		"not an address":       "not an address",
	} {
		if got := network(in); got != want {
			t.Errorf("network(%q) = %q, want %q", in, got, want)
		}
	}
}
