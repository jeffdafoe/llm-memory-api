package attempts

import (
	"context"
	"slices"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// After a restart the guard knows the addresses from request_log, the latest
// last, after those it knew; /mcp requests and requests with no account do not count.
func TestLoadKnown(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `WITH a AS (INSERT INTO actors (name) VALUES ('alice') RETURNING id)
		INSERT INTO request_log (method, path, status, ip, actor_id, timestamp)
		SELECT 'POST', v.path, 200, v.ip, CASE WHEN v.known THEN a.id END, now() - v.age::interval
		FROM a, (VALUES
			('/v1/agent/heartbeat', '192.0.2.1', true, '3 days'),
			('/v1/agent/heartbeat', '192.0.2.1', true, '1 hour'),
			('/authorize', '2001:db8::1', true, '2 days'),
			('/mcp → save_note', '192.0.2.3', true, '1 hour'),
			('/v1/admin/login', '192.0.2.4', false, '1 hour')
		) AS v (path, ip, known, age)`); err != nil {
		t.Fatal(err)
	}

	g, _ := newTestGuard()
	if !login(g, "alice", "192.0.2.9") {
		t.Fatal("login refused")
	}
	if err := g.LoadKnown(ctx, pool); err != nil {
		t.Fatal(err)
	}
	want := []string{"192.0.2.9", "2001:db8::/64", "192.0.2.1"}
	if got := g.known["alice"]; !slices.Equal(got, want) || len(g.known) != 1 {
		t.Fatalf("known %v, want %v", g.known, want)
	}
}
