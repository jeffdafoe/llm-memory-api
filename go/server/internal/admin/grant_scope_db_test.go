package admin

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// These run the routes that let a namespace grantee act beyond the flags of
// its grant (LLM-1283) on a real Postgres: a share that grants a flag the
// caller does not hold, and a note or folder move out of a namespace the
// caller may write but not read or delete in. The grantee is actor 7 of the
// fence fixture; "shared" holds notes/m-victim and notes/m-projects.

// scopeGrant gives the grantee one grant row on namespace.
func scopeGrant(t *testing.T, fx *fenceFixture, namespace string, read, write, del bool) {
	t.Helper()
	b := func(v bool) string {
		if v {
			return "true"
		}
		return "false"
	}
	seed(t, fx.pool, `INSERT INTO namespace_permissions (actor_id, namespace, can_read, can_write, can_delete)
        VALUES (7, '`+namespace+`', `+b(read)+`, `+b(write)+`, `+b(del)+`)`)
}

// forbidden fails unless a is a 403 refusal (an MCP tool error has status
// 0 and names the missing access in its text).
func forbidden(t *testing.T, what string, a routeAnswer) {
	t.Helper()
	if a.status == http.StatusForbidden {
		return
	}
	if a.status == 0 && strings.Contains(a.text, "does not have") {
		return
	}
	t.Fatalf("%s: want a 403, got %d %s", what, a.status, a.text)
}

// A share may grant only what the caller holds on the owner namespace.
func TestShareCreateNeedsEachGrantedFlag(t *testing.T) {
	ctx := context.Background()
	share := func(fx *fenceFixture, body string) routeAnswer {
		return adminAnswer(ctx, fx, fx.content.Namespaces, func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.sharesCreate }, body)
	}
	shares := `SELECT count(*) FROM note_permissions WHERE owner_namespace = $1`

	cases := []struct {
		name             string
		read, write, del bool
		body             string
		wantOK           bool
	}{
		// Write only: sharing to itself with read (the default) would let it
		// read what its grant does not.
		{"write-only shares read to itself", false, true, false,
			`{"owner_namespace":"victim","slug_pattern":"notes/","grantee_actor_id":7,` + fencePassword + `}`, false},
		// The same caller may still share what it holds.
		{"write-only shares write only", false, true, false,
			`{"owner_namespace":"victim","slug_pattern":"notes/","grantee_actor_id":7,"can_read":false,"can_write":true,` + fencePassword + `}`, true},
		// Read and write but no delete: it cannot give delete.
		{"no-delete grantee grants delete", true, true, false,
			`{"owner_namespace":"victim","slug_pattern":"notes/","grantee_actor_id":8,"can_delete":true,` + fencePassword + `}`, false},
		{"no-delete grantee grants read", true, true, false,
			`{"owner_namespace":"victim","slug_pattern":"notes/","grantee_actor_id":8,` + fencePassword + `}`, true},
		{"full grantee grants delete", true, true, true,
			`{"owner_namespace":"victim","slug_pattern":"notes/","grantee_actor_id":8,"can_delete":true,` + fencePassword + `}`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			scopeGrant(t, fx, "victim", c.read, c.write, c.del)
			a := share(fx, c.body)
			n := countFor(t, fx.pool, shares, "victim")
			if c.wantOK {
				if a.status != http.StatusOK || n != 1 {
					t.Fatalf("want the share written: %d %s, %d rows", a.status, a.text, n)
				}
				return
			}
			forbidden(t, "share", a)
			if n != 0 {
				t.Fatalf("refused share left %d rows", n)
			}
		})
	}
}

// moveRoute runs a note move from "shared" as the grantee on one path.
type moveRoute struct {
	name string
	run  func(ctx context.Context, fx *fenceFixture, body string) routeAnswer
}

var moveRoutes = []moveRoute{
	{"admin notes/move", func(ctx context.Context, fx *fenceFixture, body string) routeAnswer {
		return adminAnswer(ctx, fx, fx.content.Namespaces, func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesMove }, body)
	}},
	{"REST documents/move", func(ctx context.Context, fx *fenceFixture, body string) routeAnswer {
		return restAnswer(ctx, fx, fx.content.Namespaces, "/v1/documents/move", body)
	}},
	{"MCP move_note", func(ctx context.Context, fx *fenceFixture, body string) routeAnswer {
		return mcpAnswer(ctx, fx, fx.content.Namespaces, "move_note", body)
	}},
}

// A move out of "shared" (into the grantee's own namespace, or a rename in
// "shared") needs read and delete there as well as write, on every path.
func TestMoveNeedsReadAndDeleteOnTheSource(t *testing.T) {
	ctx := context.Background()
	moves := []struct {
		kind, body           string
		destination, newSlug string
	}{
		{"out", `{"namespace":"shared","slug":"notes/m-victim","new_slug":"notes/stolen","new_namespace":"grantee"}`, "grantee", "notes/stolen"},
		{"rename", `{"namespace":"shared","slug":"notes/m-victim","new_slug":"public/m-victim"}`, "shared", "public/m-victim"},
	}
	grants := []struct {
		name             string
		read, write, del bool
		wantOK           bool
	}{
		{"write only", false, true, false, false},
		{"read and write", true, true, false, false},
		{"write and delete", false, true, true, false},
		{"read, write and delete", true, true, true, true},
	}
	for _, route := range moveRoutes {
		for _, m := range moves {
			for _, g := range grants {
				t.Run(route.name+"/"+m.kind+"/"+g.name, func(t *testing.T) {
					fx := newFenceFixture(t)
					scopeGrant(t, fx, "shared", g.read, g.write, g.del)
					a := route.run(ctx, fx, m.body)
					left := countFor(t, fx.pool, `SELECT count(*) FROM documents WHERE namespace = $1 AND slug = 'notes/m-victim' AND deleted_at IS NULL`, "shared")
					landed := countFor(t, fx.pool, `SELECT count(*) FROM documents WHERE namespace = $1 AND slug = '`+m.newSlug+`'`, m.destination)
					chunks := countFor(t, fx.pool, `SELECT count(*) FROM memory_chunks WHERE namespace = $1 AND source_file = '`+m.newSlug+`'`, m.destination)
					if g.wantOK {
						if a.status != http.StatusOK || left != 0 || landed != 1 || chunks != 1 {
							t.Fatalf("want the move: %d %s, %d left at the source, %d notes and %d chunks at the destination", a.status, a.text, left, landed, chunks)
						}
						return
					}
					forbidden(t, "move", a)
					if left != 1 || landed != 0 || chunks != 0 {
						t.Fatalf("refused move changed something: %d left at the source, %d notes and %d chunks at the destination", left, landed, chunks)
					}
				})
			}
		}
	}
}

// The move checks the source again in its transaction: a route that let a
// write-only caller through would still be refused there.
func TestMoveRechecksTheSourceInItsTransaction(t *testing.T) {
	ctx := context.Background()
	for _, g := range []struct {
		name      string
		read, del bool
		missing   permissions.Operation
	}{
		{"no read", false, true, permissions.Read},
		{"no delete", true, false, permissions.Delete},
	} {
		t.Run(g.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			scopeGrant(t, fx, "shared", g.read, true, g.del)
			_, err := fx.notes.Move(ctx, notes.MoveInput{
				Namespace: "shared", Slug: "notes/m-victim", NewSlug: "notes/stolen", NewNamespace: "grantee",
				TargetActorID: granteeID,
				Writer:        &permissions.Writer{ActorID: granteeID, ActorName: granteeName},
			})
			var apiErr *apierr.Error
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || !strings.Contains(err.Error(), string(g.missing)) {
				t.Fatalf("want a 403 for %s, got %v", g.missing, err)
			}
		})
	}
}

// A folder move is a move of every note under the prefix: the real move
// needs read and delete too, and the dry run, which lists slugs and
// titles, needs read.
func TestMovePrefixNeedsReadAndDelete(t *testing.T) {
	ctx := context.Background()
	admin := func(fx *fenceFixture, body string) routeAnswer {
		return adminAnswer(ctx, fx, fx.content.Namespaces, func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesMovePrefix }, body)
	}
	mcpMove := func(fx *fenceFixture, args string) routeAnswer {
		return mcpAnswer(ctx, fx, fx.content.Namespaces, "move_folder", args)
	}
	const (
		adminDry  = `{"namespace":"shared","old_prefix":"notes/","new_prefix":"public/","dry_run":true}`
		adminReal = `{"namespace":"shared","old_prefix":"notes/","new_prefix":"public/"}`
		mcpDry    = `{"namespace":"shared","from_prefix":"notes/","to_prefix":"public/","dry_run":true}`
		mcpReal   = `{"namespace":"shared","from_prefix":"notes/","to_prefix":"public/"}`
	)
	underOld := `SELECT count(*) FROM documents WHERE namespace = $1 AND slug LIKE 'notes/%' AND deleted_at IS NULL`
	underNew := `SELECT count(*) FROM documents WHERE namespace = $1 AND slug LIKE 'public/%' AND deleted_at IS NULL`
	cases := []struct {
		name             string
		read, write, del bool
		run              func(fx *fenceFixture) routeAnswer
		wantOK           bool
	}{
		{"admin dry run, write only", false, true, false, func(fx *fenceFixture) routeAnswer { return admin(fx, adminDry) }, false},
		{"admin dry run, read and write", true, true, false, func(fx *fenceFixture) routeAnswer { return admin(fx, adminDry) }, true},
		{"admin move, read and write", true, true, false, func(fx *fenceFixture) routeAnswer { return admin(fx, adminReal) }, false},
		{"admin move, write and delete", false, true, true, func(fx *fenceFixture) routeAnswer { return admin(fx, adminReal) }, false},
		{"admin move, full", true, true, true, func(fx *fenceFixture) routeAnswer { return admin(fx, adminReal) }, true},
		{"MCP dry run, write only", false, true, false, func(fx *fenceFixture) routeAnswer { return mcpMove(fx, mcpDry) }, false},
		{"MCP dry run, read and write", true, true, false, func(fx *fenceFixture) routeAnswer { return mcpMove(fx, mcpDry) }, true},
		{"MCP move, read and write", true, true, false, func(fx *fenceFixture) routeAnswer { return mcpMove(fx, mcpReal) }, false},
		{"MCP move, full", true, true, true, func(fx *fenceFixture) routeAnswer { return mcpMove(fx, mcpReal) }, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			scopeGrant(t, fx, "shared", c.read, c.write, c.del)
			a := c.run(fx)
			left := countFor(t, fx.pool, underOld, "shared")
			if c.wantOK {
				if a.status != http.StatusOK {
					t.Fatalf("want it allowed: %d %s", a.status, a.text)
				}
				return
			}
			forbidden(t, "folder move", a)
			if strings.Contains(a.text, "m-victim") {
				t.Fatalf("refusal names a slug: %s", a.text)
			}
			if landed := countFor(t, fx.pool, underNew, "shared"); left != 2 || landed != 0 {
				t.Fatalf("refused folder move moved notes: %d left under the old prefix, %d under the new", left, landed)
			}
		})
	}
}

// A folder move that would overwrite a note at its destination needs
// delete: without it the move is refused and the destination stays live.
func TestMovePrefixOverwriteNeedsDelete(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		del    bool
		wantOK bool
	}{
		{"no delete", false, false},
		{"delete", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			seed(t, fx.pool, `INSERT INTO documents (namespace, slug, title, content) VALUES ('shared', 'public/m-victim', 'Old', 'old text')`)
			scopeGrant(t, fx, "shared", true, true, c.del)
			a := adminAnswer(ctx, fx, fx.content.Namespaces, func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesMovePrefix },
				`{"namespace":"shared","old_prefix":"notes/","new_prefix":"public/","overwrite_slugs":["public/m-victim"]}`)
			old := countFor(t, fx.pool, `SELECT count(*) FROM documents WHERE namespace = $1 AND slug = 'public/m-victim' AND content = 'old text' AND deleted_at IS NULL`, "shared")
			if c.wantOK {
				if a.status != http.StatusOK || old != 0 {
					t.Fatalf("want the overwrite: %d %s, old note live %d", a.status, a.text, old)
				}
				return
			}
			forbidden(t, "overwrite", a)
			if old != 1 {
				t.Fatalf("refused overwrite took the destination: %d live", old)
			}
		})
	}
}

// The folder move checks the same three flags again in its transaction
// (its Fence), for a caller that came in some other way than its routes.
func TestMovePrefixRechecksInItsTransaction(t *testing.T) {
	fx := newFenceFixture(t)
	scopeGrant(t, fx, "shared", true, true, false)
	_, err := fx.notes.MovePrefix(context.Background(), notes.MovePrefixInput{
		Namespace: "shared", OldPrefix: "notes/", NewPrefix: "public/",
		Fence: notes.Fence{Writer: &permissions.Writer{ActorID: granteeID, ActorName: granteeName}},
	})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || !strings.Contains(err.Error(), "delete") {
		t.Fatalf("want a 403 for delete, got %v", err)
	}
}

// A realm change moves the actor in or out of other viewers' visible sets
// at once, not when their cached set expires.
func TestRealmChangeClearsOtherViewersVisibility(t *testing.T) {
	fx := newFenceFixture(t)
	ctx := context.Background()
	// The grantee may see every realm peer (a wildcard row); the victim is
	// in another realm until the update.
	seed(t, fx.pool, `UPDATE actors SET realms = '{x}' WHERE id = 5`, `UPDATE actors SET realms = '{y}' WHERE id = 7`,
		`INSERT INTO actor_visibility_configuration (actor_id, target_actor_id) VALUES (7, NULL)`)
	if ok, err := fx.rt.Visibility.CanSee(ctx, granteeID, 5); err != nil || ok {
		t.Fatalf("before: grantee sees victim = %v, %v", ok, err)
	}
	r := requestAs(`{"agent":"victim","realms":["y"]}`, 2, "admin")
	if err := runHandler(ctx, fx.rt.agentsUpdate, r); err != nil {
		t.Fatal(err)
	}
	if ok, err := fx.rt.Visibility.CanSee(ctx, granteeID, 5); err != nil || !ok {
		t.Fatalf("after: grantee sees victim = %v, %v (stale cache)", ok, err)
	}
	// And back: the grantee's set, cached with the victim in it, loses the
	// victim at once when the overlap goes.
	r = requestAs(`{"agent":"victim","realms":["x"]}`, 2, "admin")
	if err := runHandler(ctx, fx.rt.agentsUpdate, r); err != nil {
		t.Fatal(err)
	}
	if ok, err := fx.rt.Visibility.CanSee(ctx, granteeID, 5); err != nil || ok {
		t.Fatalf("back: grantee sees victim = %v, %v (stale cache)", ok, err)
	}
}

// countingQuerier counts the statements RecheckAll runs.
type countingQuerier struct {
	pgx.Tx
	n int
}

func (q *countingQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	q.n++
	return q.Tx.QueryRow(ctx, sql, args...)
}

// RecheckAll decides every flag in one statement, so from one snapshot of
// the grants, and names the first one missing.
func TestRecheckAllIsOneStatement(t *testing.T) {
	fx := newFenceFixture(t)
	ctx := context.Background()
	scopeGrant(t, fx, "shared", true, true, false)
	tx, err := fx.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	q := &countingQuerier{Tx: tx}
	w := &permissions.Writer{ActorID: granteeID, ActorName: granteeName}
	err = permissions.RecheckAll(ctx, q, w, "shared", permissions.MoveSourceOps...)
	if err == nil || !strings.Contains(err.Error(), "no longer has delete access") || q.n != 1 {
		t.Fatalf("want one statement and a refusal for delete: %d statements, %v", q.n, err)
	}
	q.n = 0
	if err := permissions.RecheckAll(ctx, q, w, "shared", permissions.Write, permissions.Read); err != nil || q.n != 1 {
		t.Fatalf("want one statement and no refusal: %d statements, %v", q.n, err)
	}
}

// statementTracer records the SQL of every statement run through a pool.
type statementTracer struct {
	mu  sync.Mutex
	sql []string
}

func (s *statementTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	s.mu.Lock()
	s.sql = append(s.sql, data.SQL)
	s.mu.Unlock()
	return ctx
}

func (s *statementTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// The share create rechecks write and every flag it grants in one
// statement (permissions.RecheckAll), so a share's flags come from one
// state of the caller's grants.
func TestShareCreateRechecksItsFlagsInOneStatement(t *testing.T) {
	fx := newFenceFixture(t)
	ctx := context.Background()
	scopeGrant(t, fx, "victim", true, true, true)
	cfg := fx.pool.Config()
	tracer := &statementTracer{}
	cfg.ConnConfig.Tracer = tracer
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	// Only the handler's own statements go through the traced pool; the
	// route's grant checks read through fx.pool.
	content := &ContentRoutes{Common: dbRoutes(traced).Common, Namespaces: &permissions.Namespaces{DB: fx.pool}}
	r := requestAs(`{"owner_namespace":"victim","slug_pattern":"notes/","grantee_actor_id":8,"can_delete":true,`+fencePassword+`}`, granteeID, granteeName)
	if err := runHandler(ctx, content.sharesCreate, r); err != nil {
		t.Fatal(err)
	}
	var rechecks []string
	for _, sql := range tracer.sql {
		if strings.Contains(sql, "FROM namespace_permissions") && strings.Contains(sql, "= true") {
			rechecks = append(rechecks, sql)
		}
	}
	if len(rechecks) != 1 {
		t.Fatalf("want one recheck statement, got %d: %q", len(rechecks), rechecks)
	}
	for _, column := range []string{"can_write", "can_read", "can_delete"} {
		if !strings.Contains(rechecks[0], column) {
			t.Fatalf("the recheck does not check %s: %s", column, rechecks[0])
		}
	}
}
