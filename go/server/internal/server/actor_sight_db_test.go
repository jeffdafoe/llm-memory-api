package server

import (
	"testing"
)

// newSightFixture adds to newAccountFixture norma's agent (5), which a
// superadmin let see bob (3). norma (2) may manage agents, sees herself and
// her agent, and cannot see bob or root: no account here has realms.
func newSightFixture(t *testing.T) *accountFixture {
	t.Helper()
	fx := newAccountFixture(t)
	fx.exec(`INSERT INTO actors (id, name, created_by) VALUES (5, 'normas-agent', 2)`)
	fx.exec(`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, 'agents', 'write')`)
	fx.exec(`INSERT INTO actor_visibility_configuration (actor_id, target_actor_id) VALUES (5, 3)`)
	return fx
}

// The grants of an actor the caller sees name only actors the caller sees too
// (LLM-1288), and a save keeps the ones it left out.
func TestVisibilityGrantsOfHiddenActorsDB(t *testing.T) {
	fx := newSightFixture(t)
	fx.want("norma-token", "/admin/actors/visibility/read", `{"actor_id":5}`, 200, `"grants":[]`, "!bob")
	fx.want("root-token", "/admin/actors/visibility/read", `{"actor_id":5}`, 200, `"target_name":"bob"`)

	// norma saves back what she read, and then her agent sees norma as well.
	fx.want("norma-token", "/admin/actors/visibility/save", `{"actor_id":5,"wildcard":false,"grants":[]}`, 200)
	fx.want("norma-token", "/admin/actors/visibility/save", `{"actor_id":5,"wildcard":false,"grants":[2]}`, 200)
	if n := fx.count(`SELECT count(*) FROM actor_visibility_configuration WHERE actor_id = 5 AND target_actor_id IN (2, 3)`); n != 2 {
		t.Fatalf("grants of the agent: %d, want 2", n)
	}
}

// A hidden actor gets the same answer as one that does not exist, so its id
// says nothing (LLM-1288). 3 is bob, hidden from norma; 99 does not exist.
func TestHiddenActorReadsAsMissingDB(t *testing.T) {
	fx := newSightFixture(t)
	for _, c := range []struct{ path, hidden, missing string }{
		{"/admin/actors/visibility/save", `{"actor_id":3,"wildcard":false,"grants":[]}`, `{"actor_id":99,"wildcard":false,"grants":[]}`},
		{"/admin/actors/password", `{"actor_id":3,"password":"a brand new password"}`, `{"actor_id":99,"password":"a brand new password"}`},
		{"/admin/actors/delete", `{"actor_id":3}`, `{"actor_id":99}`},
		// A grant target: the one 403 for both, before the existence check.
		{"/admin/actors/visibility/save", `{"actor_id":5,"wildcard":false,"grants":[3]}`, `{"actor_id":5,"wildcard":false,"grants":[99]}`},
	} {
		hiddenCode, hiddenBody := fx.post("norma-token", c.path, c.hidden)
		missingCode, missingBody := fx.post("norma-token", c.path, c.missing)
		if hiddenCode != missingCode || hiddenBody != missingBody || hiddenCode == 200 {
			t.Errorf("%s: hidden %d %s, missing %d %s", c.path, hiddenCode, hiddenBody, missingCode, missingBody)
		}
	}
	if n := fx.count(`SELECT count(*) FROM actors WHERE id = 3 AND password_hash IS NULL`); n != 1 {
		t.Error("bob changed")
	}
}
