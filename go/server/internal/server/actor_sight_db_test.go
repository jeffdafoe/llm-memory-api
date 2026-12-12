package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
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
func TestGrantSavesOfOneActorQueueDB(t *testing.T) {
	fx := newSightFixture(t)
	// norma's save keeps the grant to bob she cannot see and adds herself;
	// root's takes every grant away.
	gatedSaves(t, fx, "actor_visibility_configuration",
		[3]string{"norma-token", "/admin/actors/visibility/save", `{"actor_id":5,"wildcard":false,"grants":[2]}`},
		[3]string{"root-token", "/admin/actors/visibility/save", `{"actor_id":5,"wildcard":false,"grants":[]}`})
	if n := fx.count(`SELECT count(*) FROM actor_visibility_configuration WHERE actor_id = 5`); n != 0 {
		t.Errorf("%d grants left after the revoke, want 0", n)
	}
}

// The same for admin permissions: a save that takes every permission away,
// waiting on one that adds a permission, leaves none.
func TestAdminPermissionSavesOfOneActorQueueDB(t *testing.T) {
	fx := newProofFixture(t)
	fx.exec(`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (3, 'notes', 'read')`)
	gatedSaves(t, fx, "admin_permissions",
		[3]string{"root-token", "/admin/actors/admin-permissions/save",
			`{"actor_id":3,"permissions":[{"resource":"notes","action":"read"},{"resource":"comms","action":"read"}],"current_password":"` + rootPassword + `"}`},
		[3]string{"root-token", "/admin/actors/admin-permissions/save", `{"actor_id":3,"permissions":[]}`})
	if n := fx.count(`SELECT count(*) FROM admin_permissions WHERE actor_id = 3`); n != 0 {
		t.Errorf("%d permissions left after the removal, want 0", n)
	}
}

// gatedSaves sends first and, while first is held inside its transaction
// after its delete, second; then lets both finish, and wants 200 from each.
// Each request is {token, path, body}. A trigger on table holds first at its
// first insert until the test lets it go: it waits on an advisory lock the
// test holds. second inserts nothing, so the trigger does not hold it.
func gatedSaves(t *testing.T, fx *accountFixture, table string, first, second [3]string) {
	t.Helper()
	const gate = 1288
	fx.exec(`CREATE FUNCTION test_gate() RETURNS trigger LANGUAGE plpgsql AS
	    $$ BEGIN PERFORM pg_advisory_xact_lock(1288); RETURN NEW; END $$`)
	fx.exec(`CREATE TRIGGER test_gate AFTER INSERT ON ` + table + ` FOR EACH ROW EXECUTE FUNCTION test_gate()`)
	holder, err := fx.pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	if _, err := holder.Exec(context.Background(), "SELECT pg_advisory_lock($1)", gate); err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			holder.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", gate)
		}
	}

	// Each request has a context the test can cancel, and a channel for its
	// answer, so that no handler outlives the test and the fixture.
	type answer struct {
		code int
		body string
		err  error
	}
	ctx, cancel := context.WithCancel(context.Background())
	var started []chan answer
	send := func(r [3]string) chan answer {
		done := make(chan answer, 1)
		started = append(started, done)
		go func() {
			req, err := http.NewRequestWithContext(ctx, "POST", fx.srv.URL+"/v1"+r[1], strings.NewReader(r[2]))
			if err != nil {
				done <- answer{err: err}
				return
			}
			req.Header.Set("Authorization", "Bearer "+r[0])
			req.Header.Set("Content-Type", "application/json")
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				done <- answer{err: err}
				return
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			done <- answer{res.StatusCode, string(body), err}
		}()
		return done
	}
	// stop ends the test: the gate opens, what is still running is cancelled
	// and waited for, a bounded time, before the fixture's teardown.
	stop := func(format string, args ...any) {
		t.Helper()
		release()
		cancel()
		for _, done := range started {
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Error("a request did not end after its cancel")
			}
		}
		t.Fatalf(format, args...)
	}
	defer cancel()

	// waitFor waits until n requests of this database wait on a lock.
	waitFor := func(n int) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for fx.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) != n {
			if time.Now().After(deadline) {
				stop("not %d waiting", n)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	firstDone := send(first)
	waitFor(1)
	secondDone := send(second)
	waitFor(2)
	release()
	for i, done := range []chan answer{firstDone, secondDone} {
		select {
		case a := <-done:
			if a.err != nil || a.code != 200 {
				t.Errorf("request %d: %d %s %v", i+1, a.code, a.body, a.err)
			}
		case <-time.After(60 * time.Second):
			stop("request %d did not answer", i+1)
		}
	}
}

// A wildcard grant gives sight over the actor's realms, so a caller below
// superadmin may give it only when the actor's realms are all among the
// caller's own (LLM-1308). norma holds the wildcard; her agent (5) is in
// "llm-memory".
func TestWildcardGrantStaysInTheCallersRealmsDB(t *testing.T) {
	const outside = `{"error":{"code":"FORBIDDEN","message":"Granting wildcard visibility requires every realm of the actor to be one of yours"}}`
	wildcard := `{"actor_id":5,"wildcard":true,"grants":[]}`
	wildcards := `SELECT count(*) FROM actor_visibility_configuration WHERE actor_id = 5 AND target_actor_id IS NULL`
	for _, c := range []struct {
		name         string
		normasRealms string
		wantOK       bool
	}{
		// No realms: the agent got the default realm at creation.
		{"caller has no realms", `{}`, false},
		// norma's realms were narrowed after she created the agent.
		{"caller's realms narrowed", `{other}`, false},
		{"caller in the agent's realm", `{llm-memory}`, true},
		{"caller in more realms", `{llm-memory,other}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newSightFixture(t)
			fx.exec(`INSERT INTO actor_visibility_configuration (actor_id, target_actor_id) VALUES (2, NULL)`)
			fx.exec(`UPDATE actors SET realms = $1 WHERE id = 2`, c.normasRealms)
			fx.exec(`UPDATE actors SET realms = '{llm-memory}' WHERE id = 5`)
			if c.wantOK {
				fx.want("norma-token", "/admin/actors/visibility/save", wildcard, 200)
				if n := fx.count(wildcards); n != 1 {
					t.Fatalf("the agent has %d wildcards, want 1", n)
				}
				return
			}
			code, body := fx.post("norma-token", "/admin/actors/visibility/save", wildcard)
			if code != 403 || body != outside {
				t.Fatalf("%d %s, want 403 %s", code, body, outside)
			}
			if n := fx.count(wildcards); n != 0 {
				t.Fatalf("the refused save left %d wildcards", n)
			}
		})
	}
	// A superadmin is not bound by realms.
	fx := newSightFixture(t)
	fx.exec(`UPDATE actors SET realms = '{llm-memory}' WHERE id = 5`)
	fx.want("root-token", "/admin/actors/visibility/save", wildcard, 200)
}

// The wildcard bound is checked again under row locks in the save's
// transaction (LLM-1308): a realm change that a superadmin has made but not
// committed when the save's first check passes makes the save wait for it,
// and the save then refuses on what was committed. One case narrows norma's
// realms, the other widens her agent's.
func TestWildcardGrantWaitsForARealmChangeDB(t *testing.T) {
	const outside = `{"error":{"code":"FORBIDDEN","message":"Granting wildcard visibility requires every realm of the actor to be one of yours"}}`
	for _, c := range []struct{ name, change string }{
		{"caller narrowed", `UPDATE actors SET realms = '{other}' WHERE id = 2`},
		{"agent widened", `UPDATE actors SET realms = '{llm-memory,other}' WHERE id = 5`},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newSightFixture(t)
			fx.exec(`INSERT INTO actor_visibility_configuration (actor_id, target_actor_id) VALUES (2, NULL)`)
			fx.exec(`UPDATE actors SET realms = '{llm-memory}' WHERE id IN (2, 5)`)

			// The realm change, held open in its own transaction.
			bg := context.Background()
			holder, err := fx.pool.Begin(bg)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Rollback(bg)
			if _, err := holder.Exec(bg, c.change); err != nil {
				t.Fatal(err)
			}

			type answer struct {
				code int
				body string
			}
			done := make(chan answer, 1)
			go func() {
				code, body := fx.post("norma-token", "/admin/actors/visibility/save", `{"actor_id":5,"wildcard":true,"grants":[]}`)
				done <- answer{code, body}
			}()
			// The save passed its first check (the change is not committed)
			// and waits on the row the change holds: its row lock, not the
			// request's background last_seen write, which waits on norma's
			// row too.
			deadline := time.Now().Add(30 * time.Second)
			for fx.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'
			    AND query LIKE 'SELECT id FROM actors WHERE id = $1 FOR %'`) != 1 {
				if time.Now().After(deadline) {
					holder.Rollback(bg)
					// Bounded: a save stuck for another reason must not hang
					// the test.
					select {
					case <-done:
					case <-time.After(30 * time.Second):
					}
					t.Fatal("the save did not wait for the realm change")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err := holder.Commit(bg); err != nil {
				t.Fatal(err)
			}
			select {
			case a := <-done:
				if a.code != 403 || a.body != outside {
					t.Fatalf("%d %s, want 403 %s", a.code, a.body, outside)
				}
			case <-time.After(60 * time.Second):
				t.Fatal("the save did not answer")
			}
			if n := fx.count(`SELECT count(*) FROM actor_visibility_configuration WHERE actor_id = 5 AND target_actor_id IS NULL`); n != 0 {
				t.Fatalf("the refused save left %d wildcards", n)
			}
		})
	}
}
