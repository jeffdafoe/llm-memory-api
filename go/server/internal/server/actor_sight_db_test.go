package server

import (
	"context"
	"fmt"
	"testing"
	"time"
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
// norma holds the wildcard, so a wildcard save reaches the grant check.
func TestHiddenActorReadsAsMissingDB(t *testing.T) {
	fx := newSightFixture(t)
	fx.exec(`INSERT INTO actor_visibility_configuration (actor_id, target_actor_id) VALUES (2, NULL)`)
	const (
		notFound = `{"error":{"code":"NOT_FOUND","message":"Actor not found"}}`
		notYours = `{"error":{"code":"FORBIDDEN","message":"You can only grant visibility of actors you can see yourself"}}`
	)
	for _, c := range []struct {
		path, body string
		status     int
		want       string
	}{
		{"/admin/actors/visibility/save", `{"actor_id":%d,"wildcard":false,"grants":[]}`, 404, notFound},
		{"/admin/actors/password", `{"actor_id":%d,"password":"a brand new password"}`, 404, notFound},
		{"/admin/actors/delete", `{"actor_id":%d}`, 404, notFound},
		// A grant target: the one 403 for both, before the existence check,
		// also when the wildcard makes the list redundant.
		{"/admin/actors/visibility/save", `{"actor_id":5,"wildcard":false,"grants":[%d]}`, 403, notYours},
		{"/admin/actors/visibility/save", `{"actor_id":5,"wildcard":true,"grants":[%d]}`, 403, notYours},
	} {
		for _, id := range []int{3, 99} {
			code, body := fx.post("norma-token", c.path, fmt.Sprintf(c.body, id))
			if code != c.status || body != c.want {
				t.Errorf("%s %d: %d %s, want %d %s", c.path, id, code, body, c.status, c.want)
			}
		}
	}
	if n := fx.count(`SELECT count(*) FROM actors WHERE id = 3 AND password_hash IS NULL`); n != 1 {
		t.Error("bob changed")
	}
	if n := fx.count(`SELECT count(*) FROM actor_visibility_configuration WHERE actor_id = 5`); n != 1 {
		t.Errorf("the agent has %d grants, want its one", n)
	}
}

// A superadmin's revoke-all that waits on an owner's save of the same actor
// removes the grants that save writes back (LLM-1288). Without the actor row
// lock, the waiting DELETE re-checks only the rows it first saw, which the
// owner's save had deleted, and the grant it wrote again survives a 200.
//
// A trigger holds the owner's save inside its transaction, after its delete
// and at its first insert, until the test lets it go.
func TestGrantSavesOfOneActorQueueDB(t *testing.T) {
	fx := newSightFixture(t)
	const gate = 1288
	fx.exec(`CREATE FUNCTION test_gate() RETURNS trigger LANGUAGE plpgsql AS
	    $$ BEGIN PERFORM pg_advisory_xact_lock(1288); RETURN NEW; END $$`)
	fx.exec(`CREATE TRIGGER test_gate AFTER INSERT ON actor_visibility_configuration FOR EACH ROW EXECUTE FUNCTION test_gate()`)
	ctx := context.Background()
	holder, err := fx.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	if _, err := holder.Exec(ctx, "SELECT pg_advisory_lock($1)", gate); err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			holder.Exec(ctx, "SELECT pg_advisory_unlock($1)", gate)
		}
	}
	defer release()

	// waitFor waits until n requests of this database wait on a lock.
	waitFor := func(n int) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for fx.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) != n {
			if time.Now().After(deadline) {
				t.Fatalf("not %d waiting", n)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	type answer struct {
		code int
		body string
	}
	save := func(token, body string) chan answer {
		done := make(chan answer, 1)
		go func() {
			code, got := fx.post(token, "/admin/actors/visibility/save", body)
			done <- answer{code, got}
		}()
		return done
	}
	// norma's save keeps the grant to bob she cannot see and adds herself;
	// it stops at its first insert.
	owner := save("norma-token", `{"actor_id":5,"wildcard":false,"grants":[2]}`)
	waitFor(1)
	// root takes every grant away, and waits on norma's save.
	revoke := save("root-token", `{"actor_id":5,"wildcard":false,"grants":[]}`)
	waitFor(2)
	release()
	for name, done := range map[string]chan answer{"owner": owner, "revoke": revoke} {
		if a := <-done; a.code != 200 {
			t.Errorf("%s: %d %s", name, a.code, a.body)
		}
	}
	if n := fx.count(`SELECT count(*) FROM actor_visibility_configuration WHERE actor_id = 5`); n != 0 {
		t.Errorf("%d grants left after the revoke, want 0", n)
	}
}
