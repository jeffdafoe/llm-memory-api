package actors

import (
	"context"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These tests run ClaimNamespace against a real Postgres, because what they
// check is lock behavior a mock cannot show (LLM-931). testutil.ScratchDB
// says when they run.

// A note save still in flight when the claim starts: the claim waits for it
// to commit and then sees the note.
func TestClaimNamespaceWaitsForASaveInFlight(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	ctx := context.Background()

	save, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer save.Rollback(ctx)
	if _, err := save.Exec(ctx, "INSERT INTO documents (namespace, slug, content) VALUES ('newcomer', 'notes/a', '')"); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var claim Availability
	var claimErr error
	go func() {
		defer close(done)
		tx, err := pool.Begin(ctx)
		if err != nil {
			claimErr = err
			return
		}
		defer tx.Rollback(ctx)
		claim, claimErr = ClaimNamespace(ctx, tx, "newcomer")
	}()

	testutil.WaitBlocked(t, pool, done, "the claim")
	if err := save.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if claimErr != nil {
		t.Fatal(claimErr)
	}
	if claim.Available || claim.Reason != namespaceConflict {
		t.Fatalf("claim after the save committed: %+v", claim)
	}
}

// A note save that starts after the claim: it waits until the actor's
// transaction ends, so it cannot land in the namespace before the actor
// exists.
func TestClaimNamespaceHoldsOffALaterSave(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	ctx := context.Background()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	claim, err := ClaimNamespace(ctx, tx, "newcomer")
	if err != nil {
		t.Fatal(err)
	}
	if !claim.Available {
		t.Fatalf("claim on an empty namespace: %+v", claim)
	}

	done := make(chan struct{})
	var saveErr error
	go func() {
		defer close(done)
		_, saveErr = pool.Exec(ctx, "INSERT INTO documents (namespace, slug, content) VALUES ('newcomer', 'notes/a', '')")
	}()

	testutil.WaitBlocked(t, pool, done, "the save")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if saveErr != nil {
		t.Fatal(saveErr)
	}
}

// A name with no notes but a grant or a live share on it is in use
// (LLM-1283): those rows are keyed by the name and would apply to whoever
// registers it. Both the first check and the claim refuse it; a revoked
// share does not count.
func TestNamespaceWithGrantsOrSharesIsTaken(t *testing.T) {
	cases := []struct {
		name  string
		seed  string
		taken bool
	}{
		{"nothing", ``, false},
		{"namespace grant", `INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (1, 'newcomer', true)`, true},
		{"live share", `INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, granted_by) VALUES ('newcomer', 'notes/', NULL, true, 1)`, true},
		{"revoked share", `INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, granted_by, revoked_at) VALUES ('newcomer', 'notes/', NULL, true, 1, NOW())`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
			ctx := context.Background()
			if _, err := pool.Exec(ctx, `INSERT INTO actors (id, name) VALUES (1, 'granter')`); err != nil {
				t.Fatal(err)
			}
			if c.seed != "" {
				if _, err := pool.Exec(ctx, c.seed); err != nil {
					t.Fatal(err)
				}
			}
			check, err := NewCache(pool).CheckNameAvailability(ctx, pool, "newcomer")
			if err != nil {
				t.Fatal(err)
			}
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			claim, err := ClaimNamespace(ctx, tx, "newcomer")
			if err != nil {
				t.Fatal(err)
			}
			for what, a := range map[string]Availability{"check": check, "claim": claim} {
				if c.taken && (a.Available || a.Reason != namespaceConflict) || !c.taken && !a.Available {
					t.Fatalf("%s: want taken=%v, got %+v", what, c.taken, a)
				}
			}
		})
	}
}
