package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run each write of a row keyed by a namespace name against the
// admin actor delete on a real Postgres (LLM-1083). The delete removes the
// rows keyed by the deleted actor's name (GDPR Art. 17); a write that
// commits after the delete's own DELETE of that table would leave its row
// behind. Each write reads the namespace's actor before its transaction and
// checks it again under the folder-move lock, shared, which the delete
// holds exclusive (memory.CheckNamespaceOwners).
//
// The race: the delete pauses after its last row step for the namespace
// and before its commit. The write starts in that pause, so it reads the
// actor as live. It must then wait for the namespace's lock (before the
// fix, a write with no lock finished at once). The delete commits; the
// waiting write then finds the actor gone and is refused with nothing
// written.

// fenceWriter is one write of rows keyed by a namespace name.
type fenceWriter struct {
	name string
	// write writes rows for namespace ns, whose actor (when it has one) is
	// actorID.
	write func(ctx context.Context, fx *fenceFixture, ns string, actorID int) error
	// rows count what the write left for ns ($1).
	rows []string
	// issuer marks a write whose namespace is the writing actor's own name
	// (an invite's created_by), so it has no case for a namespace that no
	// actor holds.
	issuer bool
}

// fenceFixture is the routes and services the writes run on, over one
// scratch database.
type fenceFixture struct {
	pool    *pgxpool.Pool
	rt      *Routes
	content *ContentRoutes
	notes   *notes.Service
	memory  *memory.Service
}

// fencePassword is the password of the fixture's actors 2 and 7 in a request.
const fencePassword = `"current_password":"fence"`

// The actors: 2 "admin" (superadmin, write access to every namespace),
// 5 "victim" (the one deleted), 7 "grantee" (the target of grants and
// shares), 8 "123" (a name a JSON number in a request matches).
// A pending access request serves the invite approval, and a note with a
// chunk in "shared" per target namespace the move.
func newFenceFixture(t *testing.T) *fenceFixture {
	t.Helper()
	pool := testutil.ScratchDB(t, reindexSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (5, 'victim'), (7, 'grantee'), (8, '123')`,
		// Anyone may share with 8 (canShareWith).
		`UPDATE actors SET visible_to_others = true WHERE id = 8`,
		`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, '*', '*')`,
		`INSERT INTO agent_configuration (actor_id, virtual) VALUES (5, false), (8, false)`,
		`INSERT INTO namespace_permissions (actor_id, namespace, can_read, can_write, can_delete) VALUES (2, '/', true, true, true)`,
		`INSERT INTO access_requests (id, email, usage_description, status) VALUES (9, 'a@example.com', 'x', 'pending')`,
		`INSERT INTO documents (namespace, slug, title, content) VALUES ('shared', 'notes/m-victim', 'M', 'moved text'), ('shared', 'notes/m-projects', 'M', 'moved text')`,
		`INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('shared', 'notes/m-victim', 'moved text'), ('shared', 'notes/m-projects', 'moved text')`)
	salt := auth.GenerateSalt()
	hash, err := auth.HashPassword("fence", salt)
	if err != nil {
		t.Fatal(err)
	}
	seed(t, pool, `UPDATE actors SET password_hash = '`+hash+`', password_salt = '`+salt+`' WHERE id IN (2, 7)`)
	cfg := config.NewStore()
	cfg.Set("note_maximum_size", "512000")
	mem := &memory.Service{DB: pool, Embedder: embedHook{hook: func([]string) {}}}
	rt := dbRoutes(pool)
	rt.Namespaces = &permissions.Namespaces{DB: pool}
	return &fenceFixture{
		pool:    pool,
		rt:      rt,
		content: &ContentRoutes{Common: rt.Common, Namespaces: &permissions.Namespaces{DB: pool}},
		notes:   &notes.Service{DB: pool, Config: cfg, Actors: actors.NewCache(pool), Memory: mem},
		memory:  mem,
	}
}

// requestAs is request from another user.
func requestAs(body string, actorID int, name string) *http.Request {
	r := request(body)
	st := httpapi.StateOf(r)
	st.ActorID = actorID
	st.AuthenticatedUser = &httpapi.User{ID: actorID, Username: name}
	return r
}

// runHandler runs a route handler on r, ended when ctx ends: its error, or
// an error for a written answer other than 200.
func runHandler(ctx context.Context, h func(http.ResponseWriter, *http.Request) error, r *http.Request) error {
	// The request's own context carries its state, so the handler's context
	// is derived from it and cancelled when ctx ends.
	rctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	rec := httptest.NewRecorder()
	if err := h(rec, r.WithContext(rctx)); err != nil {
		return err
	}
	if rec.Code != http.StatusOK {
		return fmt.Errorf("answer %d %s", rec.Code, rec.Body.String())
	}
	return nil
}

var fenceWriters = []fenceWriter{
	{
		name: "namespace permission save",
		write: func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
			r := request(`{"actor_id":7,"permissions":[{"namespace":"` + ns + `","can_read":true}],` + fencePassword + `}`)
			return runHandler(ctx, fx.rt.actorsPermissionsSave, r)
		},
		rows: []string{`SELECT count(*) FROM namespace_permissions WHERE namespace = $1`},
	},
	{
		name: "note share",
		write: func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
			r := request(`{"owner_namespace":"` + ns + `","slug_pattern":"notes/","grantee_actor_id":7,` + fencePassword + `}`)
			return runHandler(ctx, fx.content.sharesCreate, r)
		},
		rows: []string{`SELECT count(*) FROM note_permissions WHERE owner_namespace = $1`},
	},
	{
		name: "sync mapping",
		write: func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
			r := request(`{"actor_id":2,"namespace":"` + ns + `","local_path":"C:/sync"}`)
			return runHandler(ctx, fx.content.syncSave, r)
		},
		rows: []string{`SELECT count(*) FROM note_synchronization WHERE namespace = $1`},
	},
	{
		name:   "invite approval",
		issuer: true,
		write: func(ctx context.Context, fx *fenceFixture, ns string, actorID int) error {
			return runHandler(ctx, fx.rt.accessRequestsApprove, requestAs(`{"id":9}`, actorID, ns))
		},
		rows: []string{`SELECT count(*) FROM invite_codes WHERE created_by = $1`},
	},
	{
		name:   "invite generation",
		issuer: true,
		write: func(ctx context.Context, fx *fenceFixture, ns string, actorID int) error {
			return runHandler(ctx, fx.rt.inviteCodesGenerate, requestAs(`{"count":2}`, actorID, ns))
		},
		rows: []string{`SELECT count(*) FROM invite_codes WHERE created_by = $1`},
	},
	{
		// The usage row comes with a note: a note write charges its
		// namespace in the transaction that writes the note.
		name: "note save and its usage",
		write: func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
			_, err := fx.notes.Save(ctx, notes.SaveInput{
				Namespace: ns, Slug: "notes/new", Title: "New", Content: "text", CreatedBy: "admin",
			})
			return err
		},
		rows: []string{
			`SELECT count(*) FROM documents WHERE namespace = $1`,
			`SELECT count(*) FROM namespace_usage WHERE namespace = $1`,
		},
	},
	{
		name: "note move into the namespace, its chunks and its usage",
		write: func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
			_, err := fx.notes.Move(ctx, notes.MoveInput{
				Namespace: "shared", Slug: "notes/m-" + ns, NewSlug: "notes/m", NewNamespace: ns,
			})
			return err
		},
		rows: []string{
			`SELECT count(*) FROM documents WHERE namespace = $1`,
			`SELECT count(*) FROM memory_chunks WHERE namespace = $1`,
			`SELECT count(*) FROM namespace_usage WHERE namespace = $1`,
		},
	},
	{
		name: "memory ingest",
		write: func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
			_, err := fx.memory.Ingest(ctx, ns, "raw/file.md", "# Heading\n\ntext")
			return err
		},
		rows: []string{`SELECT count(*) FROM memory_chunks WHERE namespace = $1`},
	},
}

// numericSyncWriter is the sync mapping save with the namespace sent as a
// JSON number. The value is bound as sent, and Postgres stores its text;
// the owner read and the lock must use that same text ("123").
var numericSyncWriter = fenceWriter{
	name: "sync mapping with a numeric namespace",
	write: func(ctx context.Context, fx *fenceFixture, _ string, _ int) error {
		r := request(`{"actor_id":2,"namespace":123,"local_path":"C:/sync"}`)
		return runHandler(ctx, fx.content.syncSave, r)
	},
	rows: []string{`SELECT count(*) FROM note_synchronization WHERE namespace = $1`},
}

func countFor(t *testing.T, pool *pgxpool.Pool, sql, ns string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	var n int
	if err := pool.QueryRow(ctx, sql, ns).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// waitWriterSettled returns once the write has finished (finished true, err
// its error) or a session waits for the folder-move lock of namespace ns in
// shared mode, blocked by the delete's backend deletePID.
func waitWriterSettled(t *testing.T, pool *pgxpool.Pool, deletePID int32, ns string, writeDone <-chan error) (err error, finished bool) {
	t.Helper()
	if deletePID == 0 {
		t.Fatal("the delete's backend id was not recorded")
	}
	deadline := time.Now().Add(testDeadline)
	for time.Now().Before(deadline) {
		select {
		case err := <-writeDone:
			return err, true
		default:
		}
		// An advisory lock on two int4 keys shows its first key in classid
		// and its second in objid (both oid, so unsigned), with objsubid 2.
		var queued int
		ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
		qerr := pool.QueryRow(ctx, `
            SELECT count(*) FROM pg_locks l
             WHERE l.locktype = 'advisory' AND NOT l.granted AND l.mode = 'ShareLock'
               AND l.objsubid = 2 AND l.classid::bigint = $1
               AND l.objid::bigint = (hashtext($3)::bigint & 4294967295)
               AND $2::int = ANY(pg_blocking_pids(l.pid))`,
			memory.MoveFolderLockClass, deletePID, ns).Scan(&queued)
		cancel()
		if qerr != nil {
			t.Fatal(qerr)
		}
		if queued > 0 {
			return nil, false
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the write neither finished nor queued for the namespace's lock behind the delete")
	return nil, false
}

// raceWithDelete runs w for namespace ns while the admin delete of actor
// deleteID (whose namespace is ns) is paused before its commit, and checks
// that the write waited for the delete, was refused (409
// NAMESPACE_DELETED), and left no row for ns.
func raceWithDelete(t *testing.T, fx *fenceFixture, deleteID, ns string, w fenceWriter) {
	t.Helper()
	// The delete's last statement before the commit, after every step of
	// the namespace and the signup records.
	paused := newPausingDB(fx.pool, "UPDATE actors SET created_by = NULL WHERE created_by = ANY")
	deleter := dbRoutes(fx.pool)
	deleter.DB = paused
	deleteDone, result := startDelete(deleter, deleteID)
	writeDone := make(chan error, 1)
	writeExited := make(chan struct{})
	writeStarted := false
	// Registered after ScratchDB's cleanup, so it runs first: both workers
	// end before the database is dropped, also when the test stops early.
	t.Cleanup(func() {
		paused.Release()
		waits := []<-chan struct{}{deleteDone}
		if writeStarted {
			waits = append(waits, writeExited)
		}
		for _, ch := range waits {
			select {
			case <-ch:
			case <-time.After(testDeadline):
				t.Error("a worker did not end before the database is dropped")
			}
		}
	})
	waitReached(t, paused.reached, "the delete reaching its last step")

	writeStarted = true
	go func() {
		defer close(writeExited)
		ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
		defer cancel()
		writeDone <- w.write(ctx, fx, ns, 0)
	}()
	writeErr, finished := waitWriterSettled(t, fx.pool, paused.pid, ns, writeDone)
	if finished {
		t.Errorf("the write finished (%v) while the delete held the namespace's lock", writeErr)
	}
	paused.Release()

	r := receive(t, result, "the delete")
	if r.err != nil || r.code != 200 {
		t.Fatalf("delete: %d %s %v", r.code, r.body, r.err)
	}
	if !finished {
		writeErr = receive(t, writeDone, "the write")
	}
	status, code := apierr.StatusAndCode(writeErr)
	if writeErr == nil || status != http.StatusConflict || code != "NAMESPACE_DELETED" {
		t.Errorf("write: %v (%d %s), want 409 NAMESPACE_DELETED", writeErr, status, code)
	}
	for _, sql := range w.rows {
		if n := countFor(t, fx.pool, sql, ns); n != 0 {
			t.Errorf("%s: %d rows left for the deleted namespace, want 0", sql, n)
		}
	}
}

// A write that starts while the delete runs leaves no row for the deleted
// namespace: it waits for the delete and is then refused.
func TestNamespaceWritesRaceTheActorDeleteDB(t *testing.T) {
	for _, w := range fenceWriters {
		t.Run(w.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			// The issuer writes run as the victim, by its session.
			issuerWrite := w.write
			w.write = func(ctx context.Context, fx *fenceFixture, ns string, _ int) error {
				return issuerWrite(ctx, fx, ns, 5)
			}
			raceWithDelete(t, fx, "5", "victim", w)
		})
	}
	t.Run(numericSyncWriter.name, func(t *testing.T) {
		raceWithDelete(t, newFenceFixture(t), "8", "123", numericSyncWriter)
	})
}

// With no delete, each write works as before: for a live actor's namespace,
// and for a namespace no actor holds, which is not checked.
func TestNamespaceWritesForALiveNamespaceDB(t *testing.T) {
	for _, w := range fenceWriters {
		t.Run(w.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			if err := w.write(ctx, fx, "victim", 5); err != nil {
				t.Fatalf("write to the live namespace: %v", err)
			}
			for _, sql := range w.rows {
				if n := countFor(t, fx.pool, sql, "victim"); n == 0 {
					t.Errorf("%s: no row for the live namespace", sql)
				}
			}
			if w.issuer {
				return
			}
			if err := w.write(ctx, fx, "projects", 0); err != nil {
				t.Fatalf("write to a namespace no actor holds: %v", err)
			}
			for _, sql := range w.rows {
				if n := countFor(t, fx.pool, sql, "projects"); n == 0 {
					t.Errorf("%s: no row for the namespace no actor holds", sql)
				}
			}
		})
	}
	t.Run(numericSyncWriter.name, func(t *testing.T) {
		fx := newFenceFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
		defer cancel()
		if err := numericSyncWriter.write(ctx, fx, "123", 8); err != nil {
			t.Fatalf("write: %v", err)
		}
		if n := countFor(t, fx.pool, numericSyncWriter.rows[0], "123"); n != 1 {
			t.Errorf("%d mappings for namespace 123, want 1", n)
		}
	})
}
