package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// These run each route that changes a note that already exists (delete,
// edit, restore, move out of the namespace, folder move), and the memory
// routes that remove indexed files (delete, cleanup), against the admin
// actor delete, on a real Postgres (LLM-1103). Actor 5 ("victim") is
// deleted, and a new account (11) registers the name "victim" again and
// writes notes at the same slugs. A request that was authenticated or
// access-checked before the delete's commit then runs; it must not act on
// the new account's notes.
//
// The route reads the namespace's actor before its access check (in the
// caller's own namespace it takes the session's actor id), and the write
// checks it again, and the caller's grant, under the namespace's
// folder-move lock (notes.Fence, memory.CheckNamespaceOwners,
// permissions.RecheckAccess). The cases:
//
//   - own: the request is the deleted account's own. Access to its own
//     namespace is by name, so the route's check passes; the owner check
//     finds actor 5 gone: 409 NAMESPACE_DELETED.
//   - grantee, delete during the check: the grantee's route read actor 5
//     before its access check, and the delete (and the new registration)
//     commit during the check: 409.
//   - grantee, cached grant: the route's check answers from a grant cached
//     before the delete, and the route's owner read comes after the new
//     registration, so the owner check passes (account 11 holds the name);
//     the re-check of the grant finds it gone: 403.
//
// In each the new account's notes and chunks are left as they were.

// reusedID is the new account that registers the deleted name again.
const reusedID = 11

// existingNoteRoute is one route that changes an existing note in "victim".
type existingNoteRoute struct {
	name string
	run  func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name string) routeAnswer
	// done counts, after a run that went through, the change the route made
	// (1 when it made it).
	done string
}

// readFirst marks a route that reads the namespace before it writes: MCP
// move_folder previews the move, and its conflict refusal names slugs, so
// that preview runs inside the read fence (LLM-1308). The read fence
// refuses first, in its own words: 409 "was deleted during this read", and
// 403 for a grantee whose grant the delete took, before the write's owner
// check is reached. Nothing changes either way.
func (r existingNoteRoute) readFirst() bool { return r.name == "MCP move_folder" }

const (
	existingDeleteBody  = `{"namespace":"victim","slug":"notes/a"}`
	existingEditBody    = `{"namespace":"victim","slug":"notes/a","old_string":"account text","new_string":"changed text"}`
	existingRestoreBody = `{"namespace":"victim","slug":"notes/r"}`
	existingMoveBody    = `{"namespace":"victim","slug":"notes/a","new_slug":"notes/from-victim","new_namespace":"shared"}`
	existingRenameBody  = `{"namespace":"victim","slug":"notes/a","new_slug":"notes/renamed"}`
	existingFolderMCP   = `{"namespace":"victim","from_prefix":"folder/","to_prefix":"moved/"}`
	existingFolderAdmin = `{"namespace":"victim","old_prefix":"folder/","new_prefix":"moved/"}`
)

const (
	deletedDone  = `SELECT count(*) FROM documents WHERE namespace = 'victim' AND slug = 'notes/a' AND deleted_at IS NOT NULL`
	editedDone   = `SELECT count(*) FROM documents WHERE namespace = 'victim' AND slug = 'notes/a' AND content = 'changed text'`
	restoredDone = `SELECT count(*) FROM documents WHERE namespace = 'victim' AND slug = 'notes/r' AND deleted_at IS NULL`
	movedDone    = `SELECT count(*) FROM documents WHERE namespace = 'shared' AND slug = 'notes/from-victim'`
	renamedDone  = `SELECT count(*) FROM documents WHERE namespace = 'victim' AND slug = 'notes/renamed'`
	folderDone   = `SELECT count(*) FROM documents WHERE namespace = 'victim' AND slug = 'moved/x'`
	// The raw file's chunks are gone: 1.
	rawGoneDone = `SELECT (count(*) = 0)::int FROM memory_chunks WHERE namespace = 'victim' AND source_file = 'raw/r.md'`
)

func restExisting(path, body string) func(context.Context, *fenceFixture, *permissions.Namespaces, int, string) routeAnswer {
	return func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name string) routeAnswer {
		return restAnswerAs(ctx, fx, ns, id, name, path, body)
	}
}

func mcpExisting(tool, args string) func(context.Context, *fenceFixture, *permissions.Namespaces, int, string) routeAnswer {
	return func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name string) routeAnswer {
		return mcpAnswerAs(ctx, fx, ns, id, name, tool, args)
	}
}

func adminExisting(h func(*ContentRoutes) func(http.ResponseWriter, *http.Request) error, body string) func(context.Context, *fenceFixture, *permissions.Namespaces, int, string) routeAnswer {
	return func(ctx context.Context, fx *fenceFixture, ns *permissions.Namespaces, id int, name string) routeAnswer {
		return adminAnswerAs(ctx, fx, ns, id, name, h, body)
	}
}

var existingNoteRoutes = []existingNoteRoute{
	{"REST documents/delete", restExisting("/v1/documents/delete", existingDeleteBody), deletedDone},
	{"REST documents/edit", restExisting("/v1/documents/edit", existingEditBody), editedDone},
	{"REST documents/restore", restExisting("/v1/documents/restore", existingRestoreBody), restoredDone},
	{"REST documents/move", restExisting("/v1/documents/move", existingMoveBody), movedDone},
	{"REST documents/move rename", restExisting("/v1/documents/move", existingRenameBody), renamedDone},
	{"MCP delete_note", mcpExisting("delete_note", existingDeleteBody), deletedDone},
	{"MCP edit_note", mcpExisting("edit_note", existingEditBody), editedDone},
	{"MCP restore_note", mcpExisting("restore_note", existingRestoreBody), restoredDone},
	{"MCP move_note", mcpExisting("move_note", existingMoveBody), movedDone},
	{"MCP move_note rename", mcpExisting("move_note", existingRenameBody), renamedDone},
	{"MCP move_folder", mcpExisting("move_folder", existingFolderMCP), folderDone},
	{"admin notes delete", adminExisting(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesDelete }, existingDeleteBody), deletedDone},
	{"admin notes move", adminExisting(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesMove }, existingMoveBody), movedDone},
	{"admin notes move rename", adminExisting(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesMove }, existingRenameBody), renamedDone},
	{"REST memory/delete", restExisting("/v1/memory/delete", `{"namespace":"victim","source_file":"raw/r.md"}`), rawGoneDone},
	{"REST memory/cleanup", restExisting("/v1/memory/cleanup", `{"namespace":"victim","valid_source_files":["notes/a","folder/x"]}`), rawGoneDone},
	{"admin notes move-prefix", adminExisting(func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesMovePrefix }, existingFolderAdmin), folderDone},
}

// victimNotes are the notes the routes act on: a live note with a chunk, a
// deleted note to restore, a note with a chunk under a folder, and the
// chunk of a raw file (no note) for the memory routes.
var victimNotes = []string{
	`INSERT INTO documents (namespace, slug, title, content) VALUES ('victim', 'notes/a', 'A', 'account text'), ('victim', 'folder/x', 'X', 'folder text')`,
	`INSERT INTO documents (namespace, slug, title, content, deleted_at) VALUES ('victim', 'notes/r', 'R', 'restorable text', now())`,
	`INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('victim', 'notes/a', 'account text'), ('victim', 'folder/x', 'folder text'), ('victim', 'raw/r.md', 'raw text')`,
}

// registerAgain is the new account that takes the name "victim" after the
// delete, and its notes at the same slugs. It returns its failure instead of
// failing the test: the hook runs it on the route's goroutine, which for an
// MCP tool is not the test's.
func registerAgain(ctx context.Context, pool *pgxpool.Pool) error {
	stmts := append([]string{`INSERT INTO actors (id, name) VALUES (11, 'victim')`}, victimNotes...)
	for _, sql := range stmts {
		if _, err := pool.Exec(ctx, sql); err != nil {
			return err
		}
	}
	return nil
}

// noteState is every note and chunk, to compare before and after a refused
// write.
func noteState(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	state, err := readNoteState(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// readNoteState is noteState returning its failure, for a hook.
func readNoteState(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var docs, chunks string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(string_agg(format('%s %s/%s %s %s', id, namespace, slug, content, deleted_at IS NULL), '; ' ORDER BY id), '') FROM documents`).Scan(&docs); err != nil {
		return "", err
	}
	if err := pool.QueryRow(ctx, `SELECT COALESCE(string_agg(namespace || '/' || source_file || ' ' || chunk_text, '; ' ORDER BY namespace, source_file), '') FROM memory_chunks`).Scan(&chunks); err != nil {
		return "", err
	}
	return docs + " | " + chunks, nil
}

// countDone runs a route's done query.
func countDone(t *testing.T, pool *pgxpool.Pool, sql string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	var n int
	if err := pool.QueryRow(ctx, sql).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// wantExistingRefused fails the test unless the answer is the refusal named
// by status (409 the owner check, 403 the grant re-check) and the notes are
// as they were before the route ran.
func wantExistingRefused(t *testing.T, fx *fenceFixture, route existingNoteRoute, a routeAnswer, status int, before string) {
	t.Helper()
	text := "no longer has"
	if status == http.StatusConflict {
		text = "was deleted during this write"
		if route.readFirst() {
			text = "was deleted during this read"
		}
	}
	// Status 0 is an MCP tool error (mcpAnswerAs gives 0 only for an error
	// result or a non-200), so a successful payload cannot pass on its text.
	if !strings.Contains(a.text, text) || (a.status != 0 && a.status != status) {
		t.Errorf("answer %d %s, want %d %q", a.status, a.text, status, text)
	}
	// The REST routes answer with the error code in a JSON body.
	if status == http.StatusConflict && strings.HasPrefix(a.text, "{") && !strings.Contains(a.text, `"code":"NAMESPACE_DELETED"`) {
		t.Errorf("answer %s, want code NAMESPACE_DELETED", a.text)
	}
	if after := noteState(t, fx.pool); after != before {
		t.Errorf("the new account's notes changed:\n before %s\n after  %s", before, after)
	}
}

// grantGrantee gives the grantee read, write and delete on "victim" and
// write on "shared" (a move's target).
func grantGrantee(t *testing.T, fx *fenceFixture) {
	t.Helper()
	seed(t, fx.pool,
		`INSERT INTO namespace_permissions (actor_id, namespace, can_read, can_write, can_delete) VALUES (7, 'victim', true, true, true), (7, 'shared', true, true, false)`)
}

// cacheGrants fills ns's grant cache for the actor with its grants as they
// are now. The delete runs on routes with their own Namespaces, so this
// cache keeps them after its commit.
func cacheGrants(t *testing.T, ns *permissions.Namespaces, id int, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	if ok, err := ns.HasAccess(ctx, id, name, "shared", permissions.Write); err != nil || !ok {
		t.Fatalf("grant on shared before the delete: %v %v", ok, err)
	}
}

// The deleted account's own request, run after the delete and after a new
// account took the name: 409, the new account's notes untouched.
func TestExistingNoteOwnWriteAfterNameReusedDB(t *testing.T) {
	for _, route := range existingNoteRoutes {
		t.Run(route.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			// A grant on the move's target, which the route's check answers
			// from its cache (filled before the delete).
			seed(t, fx.pool, `INSERT INTO namespace_permissions (actor_id, namespace, can_read, can_write) VALUES (5, 'shared', true, true)`)
			ns := &permissions.Namespaces{DB: fx.pool}
			cacheGrants(t, ns, 5, "victim")
			if err := deleteToCommit(fx, "5"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			if err := registerAgain(ctx, fx.pool); err != nil {
				t.Fatal(err)
			}
			before := noteState(t, fx.pool)
			wantExistingRefused(t, fx, route, route.run(ctx, fx, ns, 5, "victim"), http.StatusConflict, before)
		})
	}
}

// A grantee's request that read the namespace's actor before its access
// check; the delete and the new registration commit during the check: 409.
func TestExistingNoteGranteeDeleteDuringAccessCheckDB(t *testing.T) {
	for _, route := range existingNoteRoutes {
		t.Run(route.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			grantGrantee(t, fx)
			seed(t, fx.pool, victimNotes...)
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			var mu sync.Mutex
			ran := false
			var hookErr error
			// before is the notes as the hook leaves them: the new
			// account's, which the route then must not change.
			before := ""
			hook := &grantHookDB{DB: fx.pool, hook: func() {
				err := deleteToCommit(fx, "5")
				if err == nil {
					err = registerAgain(ctx, fx.pool)
				}
				state := ""
				if err == nil {
					state, err = readNoteState(ctx, fx.pool)
				}
				mu.Lock()
				ran, hookErr, before = true, err, state
				mu.Unlock()
			}}
			a := route.run(ctx, fx, &permissions.Namespaces{DB: hook}, granteeID, granteeName)
			mu.Lock()
			defer mu.Unlock()
			if !ran {
				t.Fatalf("the route never read the grantee's grants; answer %d %s", a.status, a.text)
			}
			if hookErr != nil {
				t.Fatal(hookErr)
			}
			status := http.StatusConflict
			if route.readFirst() {
				// The delete took the grantee's grant, and the read fence
				// re-checks it before the write's owner check.
				status = http.StatusForbidden
			}
			wantExistingRefused(t, fx, route, a, status, before)
		})
	}
}

// A grantee's request whose access check answers from a grant cached before
// the delete; its owner read sees the new account: the grant re-check
// refuses (403).
func TestExistingNoteGranteeCachedGrantDB(t *testing.T) {
	for _, route := range existingNoteRoutes {
		t.Run(route.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			grantGrantee(t, fx)
			ns := &permissions.Namespaces{DB: fx.pool}
			cacheGrants(t, ns, granteeID, granteeName)
			if err := deleteToCommit(fx, "5"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			if err := registerAgain(ctx, fx.pool); err != nil {
				t.Fatal(err)
			}
			before := noteState(t, fx.pool)
			wantExistingRefused(t, fx, route, route.run(ctx, fx, ns, granteeID, granteeName), http.StatusForbidden, before)
		})
	}
}

// With no delete each route works, for the namespace's own account and for
// a grantee.
func TestExistingNoteWritesLiveDB(t *testing.T) {
	callers := []struct {
		name  string
		id    int
		actor string
	}{
		{"own", 5, "victim"},
		{"grantee", granteeID, granteeName},
	}
	for _, c := range callers {
		for _, route := range existingNoteRoutes {
			t.Run(c.name+" "+route.name, func(t *testing.T) {
				fx := newFenceFixture(t)
				grantGrantee(t, fx)
				seed(t, fx.pool, `INSERT INTO namespace_permissions (actor_id, namespace, can_read, can_write) VALUES (5, 'shared', true, true)`)
				seed(t, fx.pool, victimNotes...)
				ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
				defer cancel()
				a := route.run(ctx, fx, &permissions.Namespaces{DB: fx.pool}, c.id, c.actor)
				if a.status != http.StatusOK {
					t.Fatalf("write: %d %s", a.status, a.text)
				}
				if n := countDone(t, fx.pool, route.done); n != 1 {
					t.Errorf("%s = %d, want 1", route.done, n)
				}
			})
		}
	}
}

// A caller whose access to the note is a note share only, no namespace
// grant: the MCP edit and delete and the admin delete accept a share, and
// so must the re-check under the lock (the fence's writer carries the slug
// the share check used).
func TestExistingNoteShareOnlyLiveDB(t *testing.T) {
	share := `INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, can_write, can_delete, granted_by)
	          VALUES ('victim', 'notes/', 7, true, true, true, 5)`
	for _, route := range existingNoteRoutes {
		switch route.name {
		case "MCP edit_note", "MCP delete_note", "admin notes delete":
		default:
			continue
		}
		t.Run(route.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			seed(t, fx.pool, share)
			seed(t, fx.pool, victimNotes...)
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			a := route.run(ctx, fx, &permissions.Namespaces{DB: fx.pool}, granteeID, granteeName)
			if a.status != http.StatusOK {
				t.Fatalf("write by share: %d %s", a.status, a.text)
			}
			if n := countDone(t, fx.pool, route.done); n != 1 {
				t.Errorf("%s = %d, want 1", route.done, n)
			}
		})
	}
}

// The fenced writes on existing notes and chunks, each started while the
// admin delete of "victim" holds the namespace's lock exclusive, paused
// before its commit (raceWithDelete): each must queue for the lock behind
// the delete, and after the commit be refused with 409 NAMESPACE_DELETED,
// leaving no row for the erased name. Each is held to actor 5, as a route
// in the caller's own namespace holds it to the session's id.
func TestExistingNoteWritesRaceTheActorDeleteDB(t *testing.T) {
	fence := notes.Fence{NamespaceActorID: 5}
	chunkFence := memory.IngestFence{NamespaceActorID: 5}
	changed := "changed text"
	writers := []fenceWriter{
		{name: "note delete", write: func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
			_, err := fx.notes.DeleteFor(ctx, ns, "notes/a", nil, fence)
			return err
		}},
		{name: "note edit", write: func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
			_, err := fx.notes.Edit(ctx, notes.EditInput{Namespace: ns, Slug: "notes/a", OldString: "account text", NewString: &changed, Fence: fence})
			return err
		}},
		{name: "note restore", write: func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
			_, err := fx.notes.RestoreFor(ctx, ns, "notes/r", fence)
			return err
		}},
		{name: "note move out", write: func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
			_, err := fx.notes.Move(ctx, notes.MoveInput{Namespace: ns, Slug: "notes/a", NewSlug: "notes/from-victim", NewNamespace: "shared", SourceActorID: 5})
			return err
		}},
		{name: "chunk delete", write: func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
			_, err := fx.memory.DeleteFor(ctx, ns, "raw/r.md", chunkFence)
			return err
		}},
		{name: "chunk cleanup", write: func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
			_, err := fx.memory.CleanupFor(ctx, ns, []json.RawMessage{}, chunkFence)
			return err
		}},
	}
	for _, w := range writers {
		w.rows = erasedRows
		t.Run(w.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			seed(t, fx.pool, victimNotes...)
			raceWithDelete(t, fx, "5", "victim", w)
			// The move's target keeps only what it had.
			if n := countFor(t, fx.pool, `SELECT count(*) FROM documents WHERE namespace = $1 AND slug = 'notes/from-victim'`, "shared"); n != 0 {
				t.Errorf("the note moved out of the erased namespace")
			}
		})
	}
}
