package virtualagent

import (
	"context"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// slotOwner's query against a real Postgres (LLM-1436): only system and a
// holder of *:* make an agent exempt, and any other grant does not.
// testutil.ScratchDB says when this runs.
func TestSlotOwnerQuery(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO actors (id, name) VALUES (101, 'system'), (102, 'root'), (103, 'account')`)
	exec(`UPDATE actors SET created_by = id WHERE id = 103`)
	exec(`INSERT INTO admin_permissions (actor_id, resource, action) VALUES
	    (102, '*', '*'), (103, 'agents', 'write'), (103, 'notes', 'read')`)
	exec(`INSERT INTO actors (id, name, created_by) VALUES
	    (111, 'by-system', 101), (112, 'by-root', 102), (113, 'by-account', 103), (114, 'by-nobody', NULL)`)
	s := &Service{DB: pool}
	for name, want := range map[string]int{
		"by-system": noOwner, "by-root": noOwner, "by-account": 103, "account": 103, "by-nobody": 114,
	} {
		if got, err := s.slotOwner(ctx, name); err != nil || got != want {
			t.Errorf("%s: owner %d, %v; want %d", name, got, err, want)
		}
	}
	if _, err := s.slotOwner(ctx, "gone"); err == nil {
		t.Error("an agent that is gone has an owner")
	}
	// A superadmin who loses the grant loses the exemption at once.
	exec(`DELETE FROM admin_permissions WHERE actor_id = 102`)
	if got, err := s.slotOwner(ctx, "by-root"); err != nil || got != 102 {
		t.Errorf("after the grant is gone: owner %d, %v; want 102", got, err)
	}
}
