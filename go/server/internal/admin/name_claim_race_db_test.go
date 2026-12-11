package admin

import (
	"context"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// A grant or a share written on a name no actor holds, while that name is
// being registered, must not become a grant on the new account (LLM-1283).
// The registration holds the name's folder-move lock exclusive from its
// claim (actors.ClaimNamespace) to its commit. Here the claim and the new
// actor's insert run in an open transaction; the write (the namespace
// permission save and the share create, as admin 2, who holds "/") starts
// after the claim, must queue on the lock, and once the registration
// commits must refuse with nothing written. The other order, a grant or
// share committed before the claim, is actors.TestNamespaceWithGrantsOrSharesIsTaken:
// the claim sees it and refuses the name.
func TestGrantOrShareWaitingOnANameClaimIsRefusedDB(t *testing.T) {
	for _, w := range fenceWriters[:2] {
		t.Run(w.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			ctx := context.Background()
			tx, err := fx.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			claim, err := actors.ClaimNamespace(ctx, tx, "newcomer")
			if err != nil || !claim.Available {
				t.Fatalf("claim: %+v %v", claim, err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO actors (id, name) VALUES (20, 'newcomer')`); err != nil {
				t.Fatal(err)
			}

			done := make(chan struct{})
			var writeErr error
			go func() {
				defer close(done)
				writeErr = w.write(ctx, fx, "newcomer", 0)
			}()
			testutil.WaitBlocked(t, fx.pool, done, "the "+w.name)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			<-done
			if writeErr == nil || !strings.Contains(writeErr.Error(), `Namespace "newcomer" was registered during this write`) {
				t.Fatalf("want the write refused, got %v", writeErr)
			}
			for _, sql := range w.rows {
				if n := countFor(t, fx.pool, sql, "newcomer"); n != 0 {
					t.Fatalf("%s: %d rows for the new account", sql, n)
				}
			}
		})
	}
}
