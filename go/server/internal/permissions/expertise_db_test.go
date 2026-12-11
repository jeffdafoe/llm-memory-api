package permissions

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// SaveReservedExpertise on a real Postgres with a one-connection pool
// (LLM-1286): the superadmin lookup must not wait for a second connection
// while the transaction holds the only one. A superadmin's save succeeds,
// anyone else's is a 403, and neither times out.
func TestSaveReservedExpertiseOneConnection(t *testing.T) {
	scratch := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	ctx := context.Background()
	if _, err := scratch.Exec(ctx, `
INSERT INTO actors (id, name, expertise) VALUES (1, 'root', '[]'), (4, 'owner', '[]'), (9, 'writer', '["go"]');
INSERT INTO admin_permissions (actor_id, resource, action) VALUES (1, '*', '*'), (4, 'agents', 'write');`); err != nil {
		t.Fatal(err)
	}
	cfg := scratch.Config().Copy()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	admin := &Admin{DB: pool}

	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err = SaveReservedExpertise(bounded, pool, admin, 4, 9, []string{"go", "dream-sim"}, `["go","dream-sim"]`)
	if status, _ := apierr.StatusAndCode(err); status != 403 {
		t.Fatalf("owner: got %v, want a 403", err)
	}
	found, err := SaveReservedExpertise(bounded, pool, admin, 1, 9, []string{"go", "dream-sim"}, `["go","dream-sim"]`)
	if err != nil || !found {
		t.Fatalf("superadmin: found %v, err %v", found, err)
	}
	var stored string
	if err := pool.QueryRow(ctx, "SELECT expertise::text FROM actors WHERE id = 9").Scan(&stored); err != nil || stored != `["go", "dream-sim"]` {
		t.Fatalf("stored %q, err %v", stored, err)
	}
}
