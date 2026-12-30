package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/agent"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/events"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/mcp"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// These run each route that reads notes, chunks or shares of a namespace
// for its caller against the admin actor delete, on a real Postgres
// (LLM-1112, the read side of LLM-1103). Actor 5 ("victim") is deleted, and
// a new account (11) registers the name "victim" again and saves notes,
// chunks and a share, every one marked "newacct". A request that was
// authenticated or access-checked before the delete's commit then reads; it
// must not return any of the new account's rows.
//
// The route checks again after its read (permissions.CheckRead):
//
//   - own: the deleted account's own request. Access to its own namespace
//     is by name, so the route's check passes and the read finds the new
//     account's rows; the check by the session's actor id finds actor 5
//     gone: 409 NAMESPACE_DELETED.
//   - grantee, cached grant: the route's check answers from a read grant
//     cached before the delete, which removed it; the re-check from the
//     database finds it gone: 403.
//
// With no delete each route answers as before (the live tests), also for a
// caller whose only access is a note share, where the route accepts one.

// readRoute is one route that reads in "victim".
type readRoute struct {
	name string
	run  func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name string) routeAnswer
	// ownOnly marks a route that reads only the caller's own namespace
	// (instructions, memory-sync): it has no grantee case.
	ownOnly bool
	// share marks a route whose access check also accepts a note share.
	share bool
	// absent marks a read of a slug that holds no note: it has only the
	// refusal cases, which must answer as for a slug that holds one.
	absent bool
	// counts marks a route whose answer holds the namespace's name and
	// counts, not the marked rows: its live answer is checked for
	// "victim".
	counts bool
	// ownText, when set, is the refusal the deleted account's own request
	// gets in place of the 409: a route that reads the account by its id
	// first, and finds it gone.
	ownText string
}

// newAccountRows are the rows the new account saves under "victim", each
// carrying the marker "newacct" in a slug, title or text. The live tests
// seed the same rows as actor 5's.
var newAccountRows = []string{
	`INSERT INTO documents (namespace, slug, title, content) VALUES
        ('victim', 'newacct/s', 'newacct title', 'newacct body text'),
        ('victim', 'context/soul', 'Soul', 'newacct soul'),
        ('victim', 'instructions/memory/newacct.md', 'Mem', 'newacct memory')`,
	`INSERT INTO memory_chunks (namespace, source_file, chunk_text, embedding) VALUES
        ('victim', 'newacct/s', 'newacct body text', '[0.1,0.2,0.3]')`,
	`INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, granted_by)
        VALUES ('victim', 'newacct/', 8, true, 2)`,
	`INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('victim', 3, 60)`,
}

// registerAgainForRead is the new account that takes the name "victim"
// after the delete, and its rows.
func registerAgainForRead(ctx context.Context, fx *fenceFixture) error {
	stmts := append([]string{
		`INSERT INTO actors (id, name) VALUES (11, 'victim')`,
		`INSERT INTO agent_configuration (actor_id, virtual) VALUES (11, false)`,
	}, newAccountRows...)
	for _, sql := range stmts {
		if _, err := fx.pool.Exec(ctx, sql); err != nil {
			return err
		}
	}
	return nil
}

func restRead(path, body string) func(context.Context, *fenceFixture, *permissions.Namespaces, int, string) routeAnswer {
	return func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name string) routeAnswer {
		return restAnswerAs(ctx, fx, ns, id, name, path, body)
	}
}

// agentRead posts body to an /v1/agent route as the agent session of id,
// name, through the agent routes' own router.
func agentRead(path, body string) func(context.Context, *fenceFixture, *permissions.Namespaces, int, string) routeAnswer {
	return func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name string) routeAnswer {
		cfg := config.NewStore()
		cfg.Set("dream_bootstrap", "")
		rt := &agent.Routes{DB: fx.pool, Config: cfg, Router: dbRoutes(fx.pool).Router, Notes: fx.notes, Namespaces: ns}
		mux := httpapi.NewRawMux("/v1", http.NotFoundHandler())
		rt.Register(mux)
		r := httptest.NewRequest(http.MethodPost, path, nil)
		r = httpapi.WithStateValue(r, &httpapi.State{ActorID: id, AuthenticatedAgent: name, Body: json.RawMessage(body)})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r.WithContext(boundBy(ctx, r)))
		return routeAnswer{rec.Code, rec.Body.String()}
	}
}

// mcpRead calls a read tool over MCP as the agent of id, name, which holds
// the read tools' permissions. A tool error is a 200 with an error result,
// so its status is 0.
func mcpRead(tool, args string) func(context.Context, *fenceFixture, *permissions.Namespaces, int, string) routeAnswer {
	return func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name string) routeAnswer {
		cfg := config.NewStore()
		cfg.Set("signup_funnel_since", "2026-10-01T00:00:00.000000Z")
		cfg.Set("global_bootstrap", "")
		cfg.Set("dream_bootstrap", "")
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
			st.MCPAgent, st.MCPActorID = name, id
			st.MCPPermissions = []string{"mcp_read_note", "mcp_list_notes", "mcp_search"}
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
}

func adminRead(h func(*ContentRoutes) func(http.ResponseWriter, *http.Request) error, body string) func(context.Context, *fenceFixture, *permissions.Namespaces, int, string) routeAnswer {
	return func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name string) routeAnswer {
		// adminAnswerAs with the memory service, which the search needs.
		content := &ContentRoutes{Common: dbRoutes(fx.pool).Common, Notes: fx.notes, Memory: fx.memory, Namespaces: ns}
		r := requestAs(body, id, name)
		rec := httptest.NewRecorder()
		if err := h(content)(rec, r.WithContext(boundBy(ctx, r))); err != nil {
			status, _ := apierr.StatusAndCode(err)
			return routeAnswer{status, err.Error()}
		}
		return routeAnswer{rec.Code, rec.Body.String()}
	}
}

// actorsNamespacesRead is adminRead for a route of Routes.
func actorsNamespacesRead(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name string) routeAnswer {
	rt := dbRoutes(fx.pool)
	rt.Namespaces = ns
	return adminRead(func(*ContentRoutes) func(http.ResponseWriter, *http.Request) error { return rt.actorsNamespaces }, `{}`)(ctx, fx, ns, id, name)
}

const (
	readNoteBody = `{"namespace":"victim","slug":"newacct/s"}`
	listBody     = `{"namespace":"victim"}`
	grepBody     = `{"namespace":"victim","pattern":"newacct"}`
	grepAllBody  = `{"pattern":"newacct"}`
	searchBody   = `{"namespace":"victim","query":"newacct"}`
	searchAll    = `{"query":"newacct"}`
	absentBody   = `{"namespace":"victim","slug":"missing/x"}`
)

var readRoutes = []readRoute{
	{name: "REST documents/read", run: restRead("/v1/documents/read", readNoteBody)},
	{name: "REST documents/list", run: restRead("/v1/documents/list", listBody)},
	{name: "REST documents/grep", run: restRead("/v1/documents/grep", grepBody)},
	{name: "REST documents/grep all", run: restRead("/v1/documents/grep", grepAllBody)},
	{name: "REST memory/search", run: restRead("/v1/memory/search", searchBody)},
	{name: "REST memory/search all", run: restRead("/v1/memory/search", searchAll), share: true},
	{name: "REST memory/ingest/status", run: restRead("/v1/memory/ingest/status", listBody)},
	{name: "REST memory/ingest/status all", run: restRead("/v1/memory/ingest/status", `{"all":true}`)},
	{name: "REST agent/instructions/read", run: agentRead("/v1/agent/instructions/read", `{}`), ownOnly: true},
	{name: "REST agent/memory/sync", run: agentRead("/v1/agent/memory/sync", `{"memory":{"files":[]}}`), ownOnly: true},
	{name: "MCP read_note", run: mcpRead("read_note", readNoteBody), share: true},
	{name: "MCP list_notes", run: mcpRead("list_notes", listBody)},
	{name: "MCP grep", run: mcpRead("grep", grepBody)},
	{name: "MCP grep all", run: mcpRead("grep", `{"namespace":"*","pattern":"newacct"}`)},
	{name: "MCP search", run: mcpRead("search", searchBody)},
	{name: "MCP search all", run: mcpRead("search", `{"namespace":"*","query":"newacct"}`), share: true},
	// read_instructions reads the account's configuration by the session's
	// id first: after the delete it answers "Agent not found" before the
	// soul read.
	{name: "MCP read_instructions", run: mcpRead("read_instructions", `{}`), ownOnly: true, ownText: "Agent not found"},
	{name: "admin notes read", run: adminRead(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesRead }, readNoteBody), share: true},
	{name: "admin notes list", run: adminRead(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesList }, listBody)},
	{name: "admin notes list namespaces", run: adminRead(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesList }, `{"namespaces":["shared","victim"]}`)},
	{name: "admin notes tree", run: adminRead(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesTree }, `{"namespaces":["shared","victim"]}`)},
	{name: "admin notes search", run: adminRead(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesSearch }, searchBody)},
	{name: "admin notes search all", run: adminRead(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesSearch }, searchAll), share: true},
	{name: "admin shares list", run: adminRead(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.sharesList }, `{"owner_namespace":"victim"}`)},
	{name: "REST documents/read absent slug", run: restRead("/v1/documents/read", absentBody), absent: true},
	// A grep across namespaces that matches nothing: the refusal must not
	// depend on whether the new account's notes match.
	{name: "REST documents/grep all no match", run: restRead("/v1/documents/grep", `{"pattern":"zzz-no-match"}`), absent: true},
	{name: "MCP grep all no match", run: mcpRead("grep", `{"namespace":"*","pattern":"zzz-no-match"}`), absent: true},
	{name: "MCP read_note absent slug", run: mcpRead("read_note", absentBody), absent: true},
	{name: "admin notes read absent slug", run: adminRead(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesRead }, absentBody), absent: true},
	{name: "admin notes namespaces", run: adminRead(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesNamespaces }, `{}`), counts: true},
	{name: "admin notes usage", run: adminRead(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesUsage }, `{}`), counts: true},
	{name: "admin actors namespaces", run: actorsNamespacesRead, counts: true},
	{name: "admin shares for slug", run: adminRead(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.sharesForSlug }, `{"owner_namespace":"victim","slug_pattern":"newacct/"}`)},
}

// newReadFixture is newFenceFixture with the search's config, so the
// searches run.
func newReadFixture(t *testing.T) *fenceFixture {
	t.Helper()
	fx := newFenceFixture(t)
	fx.memory.Config = searchStore()
	return fx
}

// wantReadRefused fails the test unless the answer is the refusal named by
// status (409 the owner check, 403 the grant re-check) and holds nothing of
// the new account's rows.
func wantReadRefused(t *testing.T, a routeAnswer, status int) {
	t.Helper()
	text := "no longer has read access"
	if status == http.StatusConflict {
		text = "was deleted during this read"
	}
	// Status 0 is an MCP tool error, so a successful payload cannot pass on
	// its text.
	if !strings.Contains(a.text, text) || (a.status != 0 && a.status != status) {
		t.Errorf("answer %d %s, want %d %q", a.status, a.text, status, text)
	}
	if status == http.StatusConflict && strings.HasPrefix(a.text, "{") && !strings.Contains(a.text, `"code":"NAMESPACE_DELETED"`) {
		t.Errorf("answer %s, want code NAMESPACE_DELETED", a.text)
	}
	if strings.Contains(a.text, "newacct") {
		t.Errorf("the answer holds the new account's rows: %s", a.text)
	}
	// The two-namespace list reads "shared" before "victim"; the refusal
	// returns neither.
	if strings.Contains(a.text, "moved text") {
		t.Errorf("the answer holds rows read before the refused namespace: %s", a.text)
	}
}

// readGrants are the read grants the callers of a test hold besides their
// own namespace: on "shared" (the two-namespace list) for actor 5 and the
// grantee, and on "victim" for the grantee.
const readGrants = `INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (5, 'shared', true), (7, 'shared', true), (7, 'victim', true)`

// wantReadLive fails the test unless the read went through and returned
// the seeded rows.
func wantReadLive(t *testing.T, route readRoute, a routeAnswer) {
	t.Helper()
	if a.status != http.StatusOK {
		t.Fatalf("read: %d %s", a.status, a.text)
	}
	want := "newacct"
	if route.counts {
		want = `"victim"`
	}
	if !strings.Contains(a.text, want) {
		t.Errorf("the answer holds none of the notes: %s", a.text)
	}
}

// cacheReadGrant fills ns's grant cache for the grantee with its grants as
// they are now, as the route's check would have before the delete.
func cacheReadGrant(t *testing.T, ns *permissions.Namespaces) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	if ok, err := ns.HasAccess(ctx, granteeID, granteeName, "victim", permissions.Read); err != nil || !ok {
		t.Fatalf("read grant on victim before the delete: %v %v", ok, err)
	}
}

// cacheOwnGrants fills ns's grant cache for actor 5 with its grant on
// "shared", which the delete removes with the actor.
func cacheOwnGrants(t *testing.T, ns *permissions.Namespaces) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	if ok, err := ns.HasAccess(ctx, 5, "victim", "shared", permissions.Read); err != nil || !ok {
		t.Fatalf("read grant on shared before the delete: %v %v", ok, err)
	}
}

// The deleted account's own request, run after the delete and after a new
// account took the name: 409, none of the new account's rows.
func TestReadOwnAfterNameReusedDB(t *testing.T) {
	for _, route := range readRoutes {
		t.Run(route.name, func(t *testing.T) {
			fx := newReadFixture(t)
			seed(t, fx.pool, readGrants)
			ns := &permissions.Namespaces{DB: fx.pool}
			cacheOwnGrants(t, ns)
			if err := deleteToCommit(fx, "5"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			if err := registerAgainForRead(ctx, fx); err != nil {
				t.Fatal(err)
			}
			a := route.run(ctx, fx, ns, 5, "victim")
			if route.ownText != "" {
				if !strings.Contains(a.text, route.ownText) || strings.Contains(a.text, "newacct") {
					t.Errorf("answer %d %s, want %q", a.status, a.text, route.ownText)
				}
				return
			}
			wantReadRefused(t, a, http.StatusConflict)
		})
	}
}

// A grantee's request whose access check answers from a read grant cached
// before the delete: the re-check after the read refuses (403).
func TestReadGranteeCachedGrantDB(t *testing.T) {
	for _, route := range readRoutes {
		if route.ownOnly {
			continue
		}
		t.Run(route.name, func(t *testing.T) {
			fx := newReadFixture(t)
			seed(t, fx.pool, readGrants)
			ns := &permissions.Namespaces{DB: fx.pool}
			cacheReadGrant(t, ns)
			if err := deleteToCommit(fx, "5"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			if err := registerAgainForRead(ctx, fx); err != nil {
				t.Fatal(err)
			}
			wantReadRefused(t, route.run(ctx, fx, ns, granteeID, granteeName), http.StatusForbidden)
		})
	}
}

// With no delete each route reads, for the namespace's own account and for
// a grantee.
func TestReadLiveDB(t *testing.T) {
	callers := []struct {
		name  string
		id    int
		actor string
	}{
		{"own", 5, "victim"},
		{"grantee", granteeID, granteeName},
	}
	for _, c := range callers {
		for _, route := range readRoutes {
			if (route.ownOnly && c.id != 5) || route.absent {
				continue
			}
			t.Run(c.name+" "+route.name, func(t *testing.T) {
				fx := newReadFixture(t)
				seed(t, fx.pool, readGrants)
				seed(t, fx.pool, newAccountRows...)
				ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
				defer cancel()
				wantReadLive(t, route, route.run(ctx, fx, &permissions.Namespaces{DB: fx.pool}, c.id, c.actor))
			})
		}
	}
}

// A wildcard reader ("/", which the delete does not remove) whose request
// starts after the delete and the new registration reads the new account's
// rows: that is real access. (permissions.ReadFence refuses a wildcard
// reader's read only when a namespace it pinned, one the route named,
// changes hands during the read, or when the "/" grant is gone.)
func TestReadWildcardReaderAfterReuseDB(t *testing.T) {
	for _, route := range readRoutes {
		if route.ownOnly || route.absent {
			continue
		}
		t.Run(route.name, func(t *testing.T) {
			fx := newReadFixture(t)
			if err := deleteToCommit(fx, "5"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			if err := registerAgainForRead(ctx, fx); err != nil {
				t.Fatal(err)
			}
			wantReadLive(t, route, route.run(ctx, fx, &permissions.Namespaces{DB: fx.pool}, 2, "admin"))
		})
	}
}

// A caller whose only access is a note share, no namespace grant: the
// routes that accept a share still read, so the re-check after the read
// must take the share of each slug it returned.
func TestReadShareOnlyLiveDB(t *testing.T) {
	share := `INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, granted_by)
              VALUES ('victim', 'newacct/', 7, true, 5)`
	for _, route := range readRoutes {
		if !route.share {
			continue
		}
		t.Run(route.name, func(t *testing.T) {
			fx := newReadFixture(t)
			seed(t, fx.pool, newAccountRows...)
			seed(t, fx.pool, share)
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			wantReadLive(t, route, route.run(ctx, fx, &permissions.Namespaces{DB: fx.pool}, granteeID, granteeName))
		})
	}
}

// docHookDB is the pool a route's note reads go through. The first read of
// documents runs hook once its rows are read: after the route's data read
// and before its fence check.
type docHookDB struct {
	db.DB
	once sync.Once
	hook func()
}

func (d *docHookDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := d.DB.Query(ctx, sql, args...)
	if err != nil || !strings.Contains(sql, "FROM documents") {
		return rows, err
	}
	return &hookRows{Rows: rows, end: func() { d.once.Do(d.hook) }}, nil
}

func (d *docHookDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	row := d.DB.QueryRow(ctx, sql, args...)
	if !strings.Contains(sql, "FROM documents") {
		return row
	}
	return &hookRow{Row: row, end: func() { d.once.Do(d.hook) }}
}

// hookRow runs end after Scan.
type hookRow struct {
	pgx.Row
	end func()
}

func (r *hookRow) Scan(dest ...any) error {
	err := r.Row.Scan(dest...)
	r.end()
	return err
}

// The namespace changes hands between a route's data read and its fence
// check: the grantee reads account 11's notes, on 11's own grant; then 11
// is deleted, account 12 registers "victim" and grants the grantee read.
// The answer is refused (409): the rows are 11's, and 12's grant does not
// cover them.
func TestReadHolderChangesDuringTheReadDB(t *testing.T) {
	routes := []struct{ name, path, body string }{
		{"REST documents/read", "/v1/documents/read", readNoteBody},
		{"REST documents/list", "/v1/documents/list", listBody},
		{"REST documents/grep", "/v1/documents/grep", grepBody},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			fx := newReadFixture(t)
			if err := deleteToCommit(fx, "5"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			if err := registerAgainForRead(ctx, fx); err != nil {
				t.Fatal(err)
			}
			seed(t, fx.pool, `INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (7, 'victim', true)`)
			var hookErr error
			hook := &docHookDB{DB: fx.pool, hook: func() {
				hookErr = deleteToCommit(fx, "11")
				if hookErr == nil {
					_, hookErr = fx.pool.Exec(ctx, `INSERT INTO actors (id, name) VALUES (12, 'victim');
                        INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (7, 'victim', true)`)
				}
			}}
			svc := &notes.Service{DB: hook, Config: fx.notes.Config, Actors: fx.notes.Actors, Memory: fx.notes.Memory}
			mux := httpapi.NewRawMux("/v1", http.NotFoundHandler())
			(&notes.Routes{Service: svc, Router: dbRoutes(fx.pool).Router, Namespaces: &permissions.Namespaces{DB: fx.pool}}).Register(mux)
			r := httptest.NewRequest(http.MethodPost, route.path, nil)
			r = httpapi.WithStateValue(r, &httpapi.State{ActorID: granteeID, AuthenticatedAgent: granteeName, Body: json.RawMessage(route.body)})
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, r.WithContext(boundBy(ctx, r)))
			if hookErr != nil {
				t.Fatal(hookErr)
			}
			wantReadRefused(t, routeAnswer{rec.Code, rec.Body.String()}, http.StatusConflict)
		})
	}
}
