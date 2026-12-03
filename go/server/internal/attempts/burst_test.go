package attempts

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// alerts collects what a guard reports.
func alerts(g *LoginGuard) *[]Burst {
	got := &[]Burst{}
	g.OnBurst = func(b Burst) { *got = append(*got, b) }
	return got
}

// One address guessing at one account is limited to 5 guesses in 15 minutes.
// The tenth guess within the hour is the alert, and the guesses after it give
// no other.
func TestBurstForOneAccount(t *testing.T) {
	g, clock := newTestGuard()
	got := alerts(g)
	for i := 0; i < burstFailures-1; i++ {
		if i == pairFailures {
			clock.advance(pairWindow)
		}
		if guess(g, "alice", "192.0.2.1") != 0 {
			t.Fatalf("guess %d refused", i)
		}
	}
	if len(*got) != 0 {
		t.Fatalf("alert after %d guesses: %+v", burstFailures-1, *got)
	}
	guess(g, "alice", "192.0.2.1")
	if len(*got) != 1 || (*got)[0].Failures != burstFailures || !slices.Equal((*got)[0].Accounts, []string{"alice"}) ||
		(*got)[0].AddressCount != 1 || len((*got)[0].Broken) != 0 || (*got)[0].FollowUp {
		t.Fatalf("%+v", *got)
	}
	for i := 0; i < 4; i++ {
		clock.advance(pairWindow)
		for j := 0; j < pairFailures; j++ {
			guess(g, "alice", "192.0.2.1")
		}
	}
	if len(*got) != 1 {
		t.Fatalf("%d alerts for one attack", len(*got))
	}
	// After the silence a new burst is a new alert.
	clock.advance(burstSilence)
	for i := 0; i < burstFailures; i++ {
		if i == pairFailures {
			clock.advance(pairWindow)
		}
		guess(g, "alice", "192.0.2.1")
	}
	if len(*got) != 2 {
		t.Fatalf("%d alerts after the silence", len(*got))
	}
}

// An attack with many names and many addresses is one burst and one alert, and
// what is kept about it has a fixed size.
func TestBurstSpreadOut(t *testing.T) {
	g, _ := newTestGuard()
	got := alerts(g)
	for i := 0; i < 5000; i++ {
		guess(g, fmt.Sprintf("name%d", i), fmt.Sprintf("198.51.%d.%d", i/200, i%200))
	}
	if len(*got) != 1 {
		t.Fatalf("%d alerts", len(*got))
	}
	if b := (*got)[0]; b.Failures != burstTotal || b.AccountCount != burstTotal || b.AddressCount != burstTotal || len(b.Accounts) != burstNames {
		t.Fatalf("%+v", b)
	}
	if len(g.burst.accounts) > MaxBurstKeys || len(g.burst.addresses) > MaxBurstKeys {
		t.Fatalf("%d accounts, %d addresses kept", len(g.burst.accounts), len(g.burst.addresses))
	}
}

// Correct logins and a few wrong ones are no burst.
func TestNoBurstForNormalUse(t *testing.T) {
	g, clock := newTestGuard()
	got := alerts(g)
	for hour := 0; hour < 24; hour++ {
		for i := 0; i < 4; i++ {
			guess(g, "alice", "192.0.2.1")
			login(g, "alice", "192.0.2.1")
		}
		clock.advance(time.Hour)
	}
	if len(*got) != 0 {
		t.Fatalf("%+v", *got)
	}
}

// A login during a burst: from a new address it is named, from one the account
// used before it is not. After the alert it gives one more, and only one.
func TestBurstAccountLoggedInTo(t *testing.T) {
	g, clock := newTestGuard()
	got := alerts(g)
	login(g, "alice", "192.0.2.1")
	login(g, "bob", "192.0.2.2")
	attack := func(account string) {
		for i := 0; i < burstFailures; i++ {
			guess(g, account, fmt.Sprintf("198.51.100.%d", i))
		}
	}
	attack("alice")
	if len(*got) != 1 {
		t.Fatalf("%d alerts", len(*got))
	}
	clock.advance(time.Minute)
	login(g, "alice", "192.0.2.1")
	if len(*got) != 1 {
		t.Fatal("the owner's own login gave an alert")
	}
	login(g, "alice", "203.0.113.9")
	if len(*got) != 2 || !(*got)[1].FollowUp || !slices.Equal((*got)[1].Broken, []string{"alice"}) {
		t.Fatalf("%+v", *got)
	}
	attack("bob")
	login(g, "bob", "203.0.113.10")
	login(g, "alice", "203.0.113.11")
	if len(*got) != 2 {
		t.Fatalf("%d alerts for one burst", len(*got))
	}
}

// A login before the alert is in the alert.
func TestBurstReportsEarlierLogin(t *testing.T) {
	g, _ := newTestGuard()
	got := alerts(g)
	for i := 0; i < burstFailures-1; i++ {
		guess(g, "alice", fmt.Sprintf("198.51.100.%d", i))
	}
	login(g, "alice", "198.51.100.50")
	guess(g, "alice", "198.51.100.60")
	if len(*got) != 1 || !slices.Equal((*got)[0].Broken, []string{"alice"}) || (*got)[0].FollowUp {
		t.Fatalf("%+v", *got)
	}
}

// The hour rolls: guesses before and after a full hour from an old failure
// still add up, for each of the three thresholds.
func TestBurstWindowRolls(t *testing.T) {
	for name, guesses := range map[string]func(i int) (string, string){
		"account":   func(i int) (string, string) { return "alice", fmt.Sprintf("198.51.100.%d", i) },
		"address":   func(i int) (string, string) { return fmt.Sprintf("name%d", i), "198.51.100.7" },
		"everybody": func(i int) (string, string) { return fmt.Sprintf("name%d", i), fmt.Sprintf("198.51.100.%d", i) },
	} {
		t.Run(name, func(t *testing.T) {
			g, clock := newTestGuard()
			got := alerts(g)
			guess(g, "unrelated", "203.0.113.1")
			clock.advance(59 * time.Minute)
			n := 0
			half := func(upTo int) {
				for ; n < upTo; n++ {
					account, address := guesses(n)
					guess(g, account, address)
				}
			}
			total := burstFailures
			if name == "everybody" {
				total = burstTotal
			}
			half(total / 2)
			clock.advance(2 * time.Minute)
			half(total - 1)
			if len(*got) != 0 {
				t.Fatalf("early alert after %d: %+v", n, *got)
			}
			half(total)
			if len(*got) != 1 {
				t.Fatalf("%d alerts after %d guesses", len(*got), n)
			}
		})
	}
}

// When ten accounts were logged in to before the alert, a login to another one
// after it is still reported.
func TestBurstFollowUpAfterFullList(t *testing.T) {
	g, _ := newTestGuard()
	got := alerts(g)
	for i := 0; i < burstTotal-1; i++ {
		guess(g, fmt.Sprintf("name%d", i), fmt.Sprintf("198.51.100.%d", i))
		if i < burstNames {
			login(g, fmt.Sprintf("name%d", i), fmt.Sprintf("203.0.113.%d", i))
		}
	}
	guess(g, "name49", "198.51.100.99")
	if len(*got) != 1 || len((*got)[0].Broken) != burstNames {
		t.Fatalf("%+v", *got)
	}
	login(g, "name30", "203.0.113.99")
	if len(*got) != 2 || !slices.Contains((*got)[1].Broken, "name30") {
		t.Fatalf("%+v", *got)
	}
}

// A login that followed a failure long ago is not in a later alert.
func TestBurstForgetsOldLogin(t *testing.T) {
	g, clock := newTestGuard()
	got := alerts(g)
	guess(g, "alice", "198.51.100.1")
	login(g, "alice", "203.0.113.1")
	clock.advance(2 * time.Hour)
	for i := 0; i < burstFailures; i++ {
		guess(g, "alice", fmt.Sprintf("198.51.100.%d", i+10))
	}
	if len(*got) != 1 || len((*got)[0].Broken) != 0 {
		t.Fatalf("%+v", *got)
	}
}
