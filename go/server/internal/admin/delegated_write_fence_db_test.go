package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/events"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/mcp"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// These run each route that writes into another actor's namespace with the
// caller's grant on it (a delegated write) against the admin actor delete,
// on a real Postgres (LLM-1096, LLM-1098). Actor 7 ("grantee") holds a
// grant on the namespace of actor 5 ("victim"), which the delete erases
// with the grant (GDPR Art. 17).
//
// Two orders are run. In both the grantee's access check passes on the
// grant as it was before the delete's commit, and the write runs after it:
//
//   - The delete commits during the access check, right after the check
//     read the grant (grantHookDB). The route read the namespace's actor
//     before the check (LLM-1098), so the write's owner check finds that
//     actor gone and refuses: 409 NAMESPACE_DELETED. Before the fix the
//     write read the actor after the commit, saw a name no actor holds, and
//     wrote.
//   - The check answers from the grant cache it filled before the delete,
//     and the delete commits before the request, as a check answered from
//     a cache the delete has not cleared yet does (it clears it only after
//     its commit). Every other read the route makes comes after the
//     commit, so the
//     owner check sees a name no actor holds; the write's re-check of the
//     grant in its transaction (permissions.RecheckAccess, LLM-1096) finds
//     the grant gone and refuses: 403. Before the fix the write went on.
//
// Either way no row is left for the erased namespace.

// grantee is the actor the delegated writes run as.
const (
	granteeID   = 7
	granteeName = "grantee"
)

// routeAnswer is a route's answer: its HTTP status (0 when the route answers
// inside a 200, as an MCP tool error does) and its body or error text.
type routeAnswer struct {
	status int
	text   string
}

// delegatedRoute is one route that writes into "victim" as the grantee.
type delegatedRoute struct {
	name string
	// grants are the namespaces the grantee holds write on.
	grants []string
	// run runs the route as the grantee, with the grant reads through ns.
	run func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces) routeAnswer
	// rows count what the write puts in "victim" ($1).
	rows []string
}

// erasedRows are every row the delete removes for a namespace that one of
// these writes can add.
var erasedRows = []string{
	`SELECT count(*) FROM documents WHERE namespace = $1`,
	`SELECT count(*) FROM namespace_usage WHERE namespace = $1`,
	`SELECT count(*) FROM memory_chunks WHERE namespace = $1`,
	`SELECT count(*) FROM note_permissions WHERE owner_namespace = $1`,
	`SELECT count(*) FROM namespace_permissions WHERE namespace = $1`,
}

// restAnswer posts body to the /v1 route at path as the grantee's agent
// session, through the routes' own router.
func restAnswer(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, path, body string) routeAnswer {
	return restAnswerAs(ctx, fx, ns, granteeID, granteeName, path, body)
}

// restAnswerAs is restAnswer as the agent session of actor id, name.
func restAnswerAs(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name, path, body string) routeAnswer {
	rt := dbRoutes(fx.pool)
	mux := httpapi.NewRawMux("/v1", http.NotFoundHandler())
	(&notes.Routes{Service: fx.notes, Router: rt.Router, Namespaces: ns}).Register(mux)
	(&memory.Routes{Service: fx.memory, Router: rt.Router, Namespaces: ns}).Register(mux)
	r := httptest.NewRequest(http.MethodPost, path, nil)
	r = httpapi.WithStateValue(r, &httpapi.State{ActorID: id, AuthenticatedAgent: name, Body: json.RawMessage(body)})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r.WithContext(boundBy(ctx, r)))
	return routeAnswer{rec.Code, rec.Body.String()}
}

// boundBy is r's own context, which carries its state, ended when ctx ends.
func boundBy(ctx context.Context, r *http.Request) context.Context {
	rctx, cancel := context.WithCancel(r.Context())
	context.AfterFunc(ctx, cancel)
	return rctx
}

// mcpAnswer calls tool over MCP (a 2025-era request) as the grantee's agent.
// A tool error is a 200 with an error result, so the status is 0.
func mcpAnswer(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, tool, args string) routeAnswer {
	return mcpAnswerAs(ctx, fx, ns, granteeID, granteeName, tool, args)
}

// mcpAnswerAs is mcpAnswer as the agent of actor id, name, which holds the
// note tools' permissions.
func mcpAnswerAs(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name, tool, args string) routeAnswer {
	cfg := config.NewStore()
	cfg.Set("signup_funnel_since", "2026-10-01T00:00:00.000000Z")
	s := &mcp.Server{
		DB: fx.pool, Config: cfg, Log: logger.New(fx.pool, actors.NewCache(fx.pool), ""), Events: events.Nop{},
		Namespaces: ns, Shares: &permissions.NoteShares{DB: fx.pool}, Notes: fx.notes, Memory: fx.memory, Stdout: io.Discard,
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := httpapi.StateOf(r)
		st.MCPAgent, st.MCPActorID, st.MCPPermissions = name, id, []string{"mcp_save_note", "mcp_delete_note"}
		s.ServeHTTP(w, r)
	})
	rec := httptest.NewRecorder()
	httpapi.WithState(httpapi.ParseJSONBody(inner)).ServeHTTP(rec, r)
	text := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(text, `"isError":true`) {
		return routeAnswer{0, text}
	}
	return routeAnswer{http.StatusOK, text}
}

// adminAnswer runs an admin content route as the grantee's web session.
func adminAnswer(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, h func(*ContentRoutes) func(http.ResponseWriter, *http.Request) error, body string) routeAnswer {
	return adminAnswerAs(ctx, fx, ns, granteeID, granteeName, h, body)
}

// adminAnswerAs is adminAnswer as the web session of user id, name.
func adminAnswerAs(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name string, h func(*ContentRoutes) func(http.ResponseWriter, *http.Request) error, body string) routeAnswer {
	content := &ContentRoutes{Common: dbRoutes(fx.pool).Common, Notes: fx.notes, Namespaces: ns}
	r := requestAs(body, id, name)
	rec := httptest.NewRecorder()
	if err := h(content)(rec, r.WithContext(boundBy(ctx, r))); err != nil {
		status, _ := apierr.StatusAndCode(err)
		return routeAnswer{status, err.Error()}
	}
	return routeAnswer{rec.Code, rec.Body.String()}
}

const (
	moveBody   = `{"namespace":"shared","slug":"notes/m-victim","new_slug":"notes/m","new_namespace":"victim"}`
	saveBody   = `{"namespace":"victim","title":"New","content":"text","slug":"notes/new"}`
	ingestBody = `{"namespace":"victim","source_file":"raw/file.md","content":"# Heading\n\ntext"}`
)

var noteRows = []string{
	`SELECT count(*) FROM documents WHERE namespace = $1`,
	`SELECT count(*) FROM namespace_usage WHERE namespace = $1`,
}

var moveRows = []string{
	`SELECT count(*) FROM documents WHERE namespace = $1`,
	`SELECT count(*) FROM memory_chunks WHERE namespace = $1`,
	`SELECT count(*) FROM namespace_usage WHERE namespace = $1`,
}

var delegatedRoutes = []delegatedRoute{
	{
		name: "REST documents/save", grants: []string{"victim"}, rows: noteRows,
		run: func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces) routeAnswer {
			return restAnswer(ctx, fx, ns, "/v1/documents/save", saveBody)
		},
	},
	{
		name: "REST documents/move", grants: []string{"shared", "victim"}, rows: moveRows,
		run: func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces) routeAnswer {
			return restAnswer(ctx, fx, ns, "/v1/documents/move", moveBody)
		},
	},
	{
		name: "REST memory/ingest", grants: []string{"victim"},
		rows: []string{`SELECT count(*) FROM memory_chunks WHERE namespace = $1`},
		run: func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces) routeAnswer {
			return restAnswer(ctx, fx, ns, "/v1/memory/ingest", ingestBody)
		},
	},
	{
		name: "MCP save_note", grants: []string{"victim"}, rows: noteRows,
		run: func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces) routeAnswer {
			return mcpAnswer(ctx, fx, ns, "save_note", saveBody)
		},
	},
	{
		name: "MCP move_note", grants: []string{"shared", "victim"}, rows: moveRows,
		run: func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces) routeAnswer {
			return mcpAnswer(ctx, fx, ns, "move_note", moveBody)
		},
	},
	{
		name: "admin notes save", grants: []string{"victim"}, rows: noteRows,
		run: func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces) routeAnswer {
			return adminAnswer(ctx, fx, ns, func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesSave }, saveBody)
		},
	},
	{
		name: "admin notes move", grants: []string{"shared", "victim"}, rows: moveRows,
		run: func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces) routeAnswer {
			return adminAnswer(ctx, fx, ns, func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesMove }, moveBody)
		},
	},
	{
		name: "admin share create", grants: []string{"victim"},
		rows: []string{`SELECT count(*) FROM note_permissions WHERE owner_namespace = $1`},
		run: func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces) routeAnswer {
			return adminAnswer(ctx, fx, ns, func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.sharesCreate },
				`{"owner_namespace":"victim","slug_pattern":"notes/","grantee_actor_id":8,`+fencePassword+`}`)
		},
	},
}

// grantTo gives the grantee read, write and delete on each namespace: a
// move needs all three on its source (permissions.MoveSourceOps).
func grantTo(t *testing.T, fx *fenceFixture, namespaces []string) {
	t.Helper()
	for _, ns := range namespaces {
		seed(t, fx.pool, `INSERT INTO namespace_permissions (actor_id, namespace, can_read, can_write, can_delete) VALUES (7, '`+ns+`', true, true, true)`)
	}
}

// grantHookDB is the pool a route's namespace-grant reads go through. The
// first read of namespace_permissions runs hook once all its rows are read:
// after the access check read the grant and before it answers.
type grantHookDB struct {
	db.DB
	once sync.Once
	hook func()
}

func (d *grantHookDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := d.DB.Query(ctx, sql, args...)
	if err != nil || !strings.Contains(sql, "FROM namespace_permissions") {
		return rows, err
	}
	return &hookRows{Rows: rows, end: func() { d.once.Do(d.hook) }}, nil
}

// hookRows runs end when Next finds no more rows (the rows are closed then).
type hookRows struct {
	pgx.Rows
	end func()
}

func (r *hookRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	r.end()
	return false
}

// deleteToCommit runs the admin delete of actorID to its commit and returns
// its failure. It does not fail the test itself: an MCP tool runs it on a
// worker goroutine, where t.Fatal must not be called.
func deleteToCommit(fx *fenceFixture, actorID string) error {
	done, result := startDelete(dbRoutes(fx.pool), actorID)
	select {
	case r := <-result:
		<-done
		if r.err != nil || r.code != http.StatusOK {
			return fmt.Errorf("delete: %d %s %v", r.code, r.body, r.err)
		}
		return nil
	case <-time.After(testDeadline):
		// startDelete ends the handler at its own deadline (testDeadline
		// from its start), so this join is bounded too: the delete does
		// not outlive the test and its database.
		select {
		case <-done:
			return errors.New("the delete did not finish in time")
		case <-time.After(testDeadline):
			return errors.New("the delete did not finish, and its handler did not exit at its own deadline")
		}
	}
}

// wantRefused fails the test unless the answer is the refusal named by
// status (409 the owner check, 403 the grant re-check) and nothing is left
// for the erased namespace.
func wantRefused(t *testing.T, fx *fenceFixture, a routeAnswer, status int) {
	t.Helper()
	text := "no longer has write access"
	if status == http.StatusConflict {
		text = "was deleted during this write"
	}
	if !strings.Contains(a.text, text) || (a.status != 0 && a.status != status) {
		t.Errorf("answer %d %s, want %d %q", a.status, a.text, status, text)
	}
	for _, sql := range erasedRows {
		if n := countFor(t, fx.pool, sql, "victim"); n != 0 {
			t.Errorf("%s: %d rows left for the erased namespace, want 0", sql, n)
		}
	}
}

// The delete commits during the route's access check, after the check read
// the grant: the route read the namespace's actor first, so the write is
// refused by the owner check (409).
func TestDelegatedWriteDeleteDuringAccessCheckDB(t *testing.T) {
	for _, route := range delegatedRoutes {
		t.Run(route.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			grantTo(t, fx, route.grants)
			var mu sync.Mutex
			ran := false
			var deleteErr error
			hook := &grantHookDB{DB: fx.pool, hook: func() {
				err := deleteToCommit(fx, "5")
				mu.Lock()
				ran, deleteErr = true, err
				mu.Unlock()
			}}
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			a := route.run(ctx, fx, &permissions.Namespaces{DB: hook})
			mu.Lock()
			defer mu.Unlock()
			if !ran {
				t.Fatalf("the route never read the grantee's grants; answer %d %s", a.status, a.text)
			}
			if deleteErr != nil {
				t.Fatal(deleteErr)
			}
			wantRefused(t, fx, a, http.StatusConflict)
		})
	}
}

// The route's access check answers from grants it read before the delete,
// and every other read of the route comes after the delete's commit: the
// write's re-check of the grant refuses it (403).
func TestDelegatedWriteGrantReadBeforeDeleteDB(t *testing.T) {
	for _, route := range delegatedRoutes {
		t.Run(route.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			grantTo(t, fx, route.grants)
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			ns := &permissions.Namespaces{DB: fx.pool}
			// Fills ns's cache with the grants as they are before the
			// delete. The delete runs on routes with their own
			// Namespaces, so this cache keeps them.
			for _, g := range route.grants {
				if ok, err := ns.HasAccess(ctx, granteeID, granteeName, g, permissions.Write); err != nil || !ok {
					t.Fatalf("grant on %s before the delete: %v %v", g, ok, err)
				}
			}
			if err := deleteToCommit(fx, "5"); err != nil {
				t.Fatal(err)
			}
			wantRefused(t, fx, route.run(ctx, fx, ns), http.StatusForbidden)
		})
	}
}

// With no delete each delegated write works, and the same write with no
// grant is refused by the route's own check as before.
func TestDelegatedWriteLiveDB(t *testing.T) {
	for _, route := range delegatedRoutes {
		t.Run(route.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			grantTo(t, fx, route.grants)
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			a := route.run(ctx, fx, &permissions.Namespaces{DB: fx.pool})
			if a.status != http.StatusOK {
				t.Fatalf("delegated write: %d %s", a.status, a.text)
			}
			for _, sql := range route.rows {
				if n := countFor(t, fx.pool, sql, "victim"); n == 0 {
					t.Errorf("%s: no row for the live namespace", sql)
				}
			}
		})
	}
}

// A move whose access check answers from a stale grant on the source (the
// grant was revoked after the cache was filled) and a live grant on the
// target: the move re-checks both namespaces and is refused (403), and the
// note and its chunks stay in the source.
func TestDelegatedMoveStaleSourceGrantDB(t *testing.T) {
	for _, route := range delegatedRoutes {
		if !strings.Contains(route.name, "move") {
			continue
		}
		t.Run(route.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			grantTo(t, fx, route.grants)
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			ns := &permissions.Namespaces{DB: fx.pool}
			if ok, err := ns.HasAccess(ctx, granteeID, granteeName, "shared", permissions.Write); err != nil || !ok {
				t.Fatalf("grant on shared: %v %v", ok, err)
			}
			seed(t, fx.pool, `DELETE FROM namespace_permissions WHERE actor_id = 7 AND namespace = 'shared'`)
			a := route.run(ctx, fx, ns)
			if !strings.Contains(a.text, `no longer has write access to namespace \"shared\"`) &&
				!strings.Contains(a.text, `no longer has write access to namespace "shared"`) {
				t.Errorf("answer %d %s, want 403 on shared", a.status, a.text)
			}
			if a.status != 0 && a.status != http.StatusForbidden {
				t.Errorf("status %d, want 403", a.status)
			}
			for _, sql := range []string{
				`SELECT count(*) FROM documents WHERE namespace = $1 AND slug = 'notes/m-victim'`,
				`SELECT count(*) FROM memory_chunks WHERE namespace = $1 AND source_file = 'notes/m-victim'`,
			} {
				if n := countFor(t, fx.pool, sql, "shared"); n != 1 {
					t.Errorf("%s: %d, want 1 (the note stays)", sql, n)
				}
			}
		})
	}
}

// An admin user's write into its own namespace is held to its session's
// actor id, not to a read by name: a request whose account is deleted
// before the route runs is refused (409), also when the name was registered
// again since, and leaves nothing for the erased name.
func TestAdminSelfWriteAfterOwnDeleteDB(t *testing.T) {
	writes := []struct {
		name string
		h    func(*ContentRoutes) func(http.ResponseWriter, *http.Request) error
		body string
	}{
		{"notes save", func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesSave }, saveBody},
		{"share create", func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.sharesCreate },
			`{"owner_namespace":"victim","slug_pattern":"notes/","grantee_actor_id":8}`},
	}
	for _, w := range writes {
		for _, reused := range []bool{false, true} {
			name := w.name
			if reused {
				name += ", name registered again"
			}
			t.Run(name, func(t *testing.T) {
				fx := newFenceFixture(t)
				ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
				defer cancel()
				// The request was authenticated as the victim before the
				// delete committed; the route runs after it.
				if err := deleteToCommit(fx, "5"); err != nil {
					t.Fatal(err)
				}
				if reused {
					seed(t, fx.pool, `INSERT INTO actors (id, name) VALUES (11, 'victim')`)
				}
				content := &ContentRoutes{Common: dbRoutes(fx.pool).Common, Notes: fx.notes, Namespaces: &permissions.Namespaces{DB: fx.pool}}
				r := requestAs(w.body, 5, "victim")
				rec := httptest.NewRecorder()
				err := w.h(content)(rec, r.WithContext(boundBy(ctx, r)))
				status, code := apierr.StatusAndCode(err)
				if err == nil || status != http.StatusConflict || code != "NAMESPACE_DELETED" {
					t.Errorf("write: %v (%d %s) %d %s, want 409 NAMESPACE_DELETED", err, status, code, rec.Code, rec.Body.String())
				}
				for _, sql := range erasedRows {
					if n := countFor(t, fx.pool, sql, "victim"); n != 0 {
						t.Errorf("%s: %d rows left for the erased name, want 0", sql, n)
					}
				}
			})
		}
	}
}

// A save whose access comes from a note share, not a namespace grant: the
// admin and MCP saves accept one, and so must the re-check under the lock.
// It works while the share is live.
func TestDelegatedSaveByNoteShareDB(t *testing.T) {
	share := `INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, can_write, granted_by)
	          VALUES ('victim', 'notes/', 7, true, true, 5)`
	cases := []struct {
		name string
		run  func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces) routeAnswer
	}{
		{"admin notes save", func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces) routeAnswer {
			return adminAnswer(ctx, fx, ns, func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesSave }, saveBody)
		}},
		{"MCP save_note", func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces) routeAnswer {
			return mcpAnswer(ctx, fx, ns, "save_note", saveBody)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			seed(t, fx.pool, share)
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			a := c.run(ctx, fx, &permissions.Namespaces{DB: fx.pool})
			if a.status != http.StatusOK {
				t.Fatalf("save by share: %d %s", a.status, a.text)
			}
			if n := countFor(t, fx.pool, `SELECT count(*) FROM documents WHERE namespace = $1`, "victim"); n != 1 {
				t.Errorf("%d notes in the shared namespace, want 1", n)
			}
		})
	}
}

// RecheckAccess against the database, in a transaction as the writes call
// it: the same rule as the route's check.
func TestRecheckAccessDB(t *testing.T) {
	fx := newFenceFixture(t)
	seed(t, fx.pool,
		`INSERT INTO namespace_permissions (actor_id, namespace, can_read, can_write) VALUES (7, 'victim', true, true), (7, 'readonly', true, false)`,
		`INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, can_write, granted_by)
		    VALUES ('readonly', 'notes/', 7, true, true, 5), ('readonly', 'old/', 7, true, true, 5)`,
		`UPDATE note_permissions SET revoked_at = now() WHERE slug_pattern = 'old/'`)
	slug := func(s string) *string { return &s }
	cases := []struct {
		name      string
		writer    *permissions.Writer
		namespace string
		ok        bool
	}{
		{"no writer", nil, "anything", true},
		{"own namespace", &permissions.Writer{ActorID: 7, ActorName: "grantee"}, "grantee", true},
		{"namespace grant", &permissions.Writer{ActorID: 7, ActorName: "grantee"}, "victim", true},
		{"wildcard grant", &permissions.Writer{ActorID: 2, ActorName: "admin"}, "victim", true},
		{"read-only grant", &permissions.Writer{ActorID: 7, ActorName: "grantee"}, "readonly", false},
		{"no grant", &permissions.Writer{ActorID: 7, ActorName: "grantee"}, "projects", false},
		{"share of the slug", &permissions.Writer{ActorID: 7, ActorName: "grantee", ShareSlug: slug("Notes/a")}, "readonly", true},
		{"share of another slug", &permissions.Writer{ActorID: 7, ActorName: "grantee", ShareSlug: slug("other/a")}, "readonly", false},
		{"revoked share", &permissions.Writer{ActorID: 7, ActorName: "grantee", ShareSlug: slug("old/a")}, "readonly", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			tx, err := fx.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.WithoutCancel(ctx))
			err = permissions.RecheckAccess(ctx, tx, c.writer, c.namespace, permissions.Write)
			status, _ := apierr.StatusAndCode(err)
			if c.ok && err != nil {
				t.Errorf("refused: %v", err)
			}
			if !c.ok && (err == nil || status != http.StatusForbidden) {
				t.Errorf("got %v (%d), want 403", err, status)
			}
		})
	}
}
