package registration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// An auto-approved invite is issued under the "system" actor's name
// (invite_codes.created_by), which the admin actor delete clears when it
// erases that actor (LLM-1083). These run the auto-approval on a real
// Postgres. The admin delete lives in package admin and cannot run here, so
// the race test holds what the delete does to this write open in a
// transaction of its own: the namespace's folder-move lock exclusive, the
// actor's row deleted, and its name cleared from the invites.

const fenceSchema = `
CREATE TABLE actors (id integer PRIMARY KEY, name text UNIQUE NOT NULL);
CREATE TABLE access_requests (
	id serial PRIMARY KEY,
	email text NOT NULL,
	usage_description text NOT NULL,
	status text NOT NULL DEFAULT 'pending',
	reviewed_at timestamptz
);
CREATE TABLE invite_codes (
	id serial PRIMARY KEY,
	code text NOT NULL,
	created_by text,
	access_request_id integer REFERENCES access_requests (id),
	expires_at timestamptz
)`

const fenceDeadline = 20 * time.Second

// openRegistrationHandler is the routes with open registration on, over
// pool.
func openRegistrationHandler(pool *pgxpool.Pool) http.Handler {
	store := config.NewStore()
	store.Set("open_registration", "true")
	cache := actors.NewCache(pool)
	rt := &Routes{DB: pool, Config: store, Actors: cache, Log: logger.New(pool, cache, ""), Moderator: approve{}}
	mux := httpapi.NewRawMux("", http.HandlerFunc(httpapi.NotFound))
	rt.Register(mux)
	return httpapi.WithState(httpapi.ParseJSONBody(mux))
}

// requestAccess posts an access request, bounded by fenceDeadline. The
// route's writes run on their own bounded context (accessWriteTimeout).
func requestAccess(h http.Handler) *httptest.ResponseRecorder {
	ctx, cancel := context.WithTimeout(context.Background(), fenceDeadline)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/access-request", strings.NewReader(`{"email":"a@example.com","usage":"testing"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func countRows(t *testing.T, pool *pgxpool.Pool, sql string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), fenceDeadline)
	defer cancel()
	var n int
	if err := pool.QueryRow(ctx, sql).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func systemInvites(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	return countRows(t, pool, `SELECT count(*) FROM invite_codes WHERE created_by = 'system'`)
}

// rollbackBounded ends tx with a bound of its own, so a stalled rollback
// cannot hold the test.
func rollbackBounded(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx.Rollback(ctx)
}

// The request starts while the delete of the "system" actor holds the
// namespace's lock: it waits, finds the actor gone, writes nothing (no
// access request, no invite) and answers 409. Before the fix it wrote at
// once, and its invite kept the deleted name after the delete's commit.
func TestAutoApprovedInviteRacesTheSystemActorDeleteDB(t *testing.T) {
	pool := testutil.ScratchDB(t, fenceSchema)
	ctx, cancel := context.WithTimeout(context.Background(), fenceDeadline)
	defer cancel()
	if _, err := pool.Exec(ctx, `INSERT INTO actors (id, name) VALUES (1, 'system')`); err != nil {
		t.Fatal(err)
	}

	del, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Rollback after Commit is a no-op; this ends the transaction when the
	// test stops early.
	defer rollbackBounded(del)
	var deletePID int32
	if _, err := del.Exec(ctx, "SELECT pg_advisory_xact_lock($1, hashtext('system'))", memory.MoveFolderLockClass); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{
		"DELETE FROM actors WHERE id = 1",
		"UPDATE invite_codes SET created_by = NULL WHERE created_by = 'system'",
	} {
		if _, err := del.Exec(ctx, step); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}
	if err := del.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&deletePID); err != nil {
		t.Fatal(err)
	}

	h := openRegistrationHandler(pool)
	done := make(chan *httptest.ResponseRecorder, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		done <- requestAccess(h)
	}()
	// Registered after ScratchDB's cleanup, so it runs first: the request
	// ends before the database is dropped, also when the test stops early.
	t.Cleanup(func() {
		rollbackBounded(del)
		select {
		case <-exited:
		case <-time.After(fenceDeadline):
			t.Error("the request did not end before the database is dropped")
		}
	})

	// Wait until the request finishes or queues for the lock, shared,
	// behind the delete.
	var early *httptest.ResponseRecorder
	for queued := 0; queued == 0 && early == nil; {
		select {
		case early = <-done:
			continue
		default:
		}
		if err := pool.QueryRow(ctx, `
            SELECT count(*) FROM pg_locks l
             WHERE l.locktype = 'advisory' AND NOT l.granted AND l.mode = 'ShareLock'
               AND l.objsubid = 2 AND l.classid::bigint = $1
               AND l.objid::bigint = (hashtext('system')::bigint & 4294967295)
               AND $2::int = ANY(pg_blocking_pids(l.pid))`,
			memory.MoveFolderLockClass, deletePID).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if early != nil {
		t.Errorf("the request finished (%d %s) while the delete held the lock", early.Code, early.Body.String())
	}
	if err := del.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	rec := early
	if rec == nil {
		select {
		case rec = <-done:
		case <-time.After(fenceDeadline):
			t.Fatal("the request did not finish")
		}
	}
	want := `{"error":"Namespace \"system\" was deleted during this write; nothing was written."}`
	if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != want {
		t.Errorf("answer %d %s, want 409 %s", rec.Code, rec.Body.String(), want)
	}
	if n := systemInvites(t, pool); n != 0 {
		t.Errorf("%d invites left under the deleted name, want 0", n)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM invite_codes`) + countRows(t, pool, `SELECT count(*) FROM access_requests`); n != 0 {
		t.Errorf("%d invites and access requests written, want 0", n)
	}
}

// With the "system" actor live, and with none, the auto-approval works as
// before.
func TestAutoApprovedInviteWithoutADeleteDB(t *testing.T) {
	for _, withActor := range []bool{true, false} {
		pool := testutil.ScratchDB(t, fenceSchema)
		if withActor {
			if _, err := pool.Exec(context.Background(), `INSERT INTO actors (id, name) VALUES (1, 'system')`); err != nil {
				t.Fatal(err)
			}
		}
		rec := requestAccess(openRegistrationHandler(pool))
		if rec.Code != http.StatusOK {
			t.Fatalf("actor %v: %d %s", withActor, rec.Code, rec.Body.String())
		}
		if n := systemInvites(t, pool); n != 1 {
			t.Errorf("actor %v: %d invites, want 1", withActor, n)
		}
	}
}
