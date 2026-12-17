package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These check the search's background last_accessed stamp
// (stampLastAccessed) against a real Postgres (testutil.ScratchDB says when
// they run).

// stampDoneDB keeps the result of the search's background last_accessed
// stamp and closes done. The service the tests use has no Errors recorder,
// so the stamp's callback does nothing after this Exec returns. before, when
// set, runs in the stamp's goroutine just before the stamp's statement: the
// window between the search returning and its stamp running.
type stampDoneDB struct {
	db.DB
	done   chan struct{}
	result stampDone
	before func(ctx context.Context)
}

type stampDone struct {
	rows int64
	err  error
	args []any
}

// newStampDoneDB wraps d. Its cleanup, which runs after the test's deferred
// calls (so after a lock holder is ended) and before the scratch database
// is dropped (ScratchDB registered its cleanup first), waits a bounded time
// for a stamp that started, so a test that fails early does not drop the
// database under a running stamp.
func newStampDoneDB(t *testing.T, d db.DB) *stampDoneDB {
	h := &stampDoneDB{DB: d, done: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
		}
	})
	return h
}

func (h *stampDoneDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if !strings.Contains(sql, "last_accessed") {
		return h.DB.Exec(ctx, sql, args...)
	}
	defer close(h.done)
	if h.before != nil {
		h.before(ctx)
	}
	tag, err := h.DB.Exec(ctx, sql, args...)
	h.result = stampDone{rows: tag.RowsAffected(), err: err, args: args}
	return tag, err
}

// waitStamp returns the result of the background stamp, or fails the test
// after 5 s. Closing done orders the write of result before this read.
func (h *stampDoneDB) waitStamp(t *testing.T) stampDone {
	t.Helper()
	select {
	case <-h.done:
		return h.result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the search's stamp")
		return stampDone{}
	}
}

// stampTestContext is a context for one test, ended when the test ends.
func stampTestContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// lastAccessedOf is document id's last_accessed; nil when it is NULL.
func lastAccessedOf(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id int) *time.Time {
	t.Helper()
	var at *time.Time
	if err := pool.QueryRow(ctx, "SELECT last_accessed FROM documents WHERE id = $1", id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// The stamp sets last_accessed on the note a result's id names, where it was
// NULL, and not on a soft-deleted copy at the same slug.
func TestSearchStampSetsANullStamp(t *testing.T) {
	pool := testutil.ScratchDB(t, fallbackSchema(t)...)
	ctx := stampTestContext(t)
	var copyID, id int
	if err := pool.QueryRow(ctx,
		"INSERT INTO documents (namespace, slug, content, deleted_at) VALUES ('ns', 'context/a', 'old', NOW() - INTERVAL '1 day') RETURNING id").Scan(&copyID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		"INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'context/a', 'alpha') RETURNING id").Scan(&id); err != nil {
		t.Fatal(err)
	}

	h := newStampDoneDB(t, pool)
	s := &Service{DB: h}
	s.stampLastAccessed([]SearchResult{{Namespace: "ns", SourceFile: "context/a", docID: id}})
	r := h.waitStamp(t)
	if r.err != nil {
		t.Fatalf("the stamp: %v", r.err)
	}
	if r.rows != 1 {
		t.Errorf("the stamp changed %d rows, want 1", r.rows)
	}
	if at := lastAccessedOf(ctx, t, pool, id); at == nil {
		t.Error("the live note has last_accessed NULL, want a stamp")
	}
	if at := lastAccessedOf(ctx, t, pool, copyID); at != nil {
		t.Errorf("the deleted copy has last_accessed %v, want it unchanged (NULL)", *at)
	}
}

// Another transaction holds a returned note's row when the search's stamp
// runs. The stamp's statement begins (its NOW()), then waits for the row.
// The other transaction stamps the row with a later time and commits. The
// search's stamp then keeps that later time and does not write its own
// earlier one.
func TestSearchStampDoesNotMoveANewerStampBack(t *testing.T) {
	pool := testutil.ScratchDB(t, fallbackSchema(t)...)
	ctx := stampTestContext(t)
	var id int
	if err := pool.QueryRow(ctx,
		"INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'context/a', 'alpha') RETURNING id").Scan(&id); err != nil {
		t.Fatal(err)
	}

	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Every path below ends the holder, so the stamp always gets past its
	// wait; a rollback after the commit does nothing.
	defer func() {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rbCancel()
		holder.Rollback(rbCtx)
	}()
	var holderPID int
	if err := holder.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, "UPDATE documents SET content = content WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}

	h := newStampDoneDB(t, pool)
	s := &Service{DB: h}
	s.stampLastAccessed([]SearchResult{{Namespace: "ns", SourceFile: "context/a", docID: id}})
	if err := waitStampBlocked(pool, holderPID); err != nil {
		t.Fatal(err)
	}
	// clock_timestamp() is the time of this statement, after the stamp's
	// statement began, as a stamp by a later read, edit or search would be.
	var newer time.Time
	if err := holder.QueryRow(ctx,
		"UPDATE documents SET last_accessed = clock_timestamp() WHERE id = $1 RETURNING last_accessed", id).Scan(&newer); err != nil {
		t.Fatal(err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	r := h.waitStamp(t)
	if r.err != nil {
		t.Fatalf("the stamp: %v", r.err)
	}
	if r.rows != 1 {
		t.Errorf("the stamp changed %d rows, want 1", r.rows)
	}
	at := lastAccessedOf(ctx, t, pool, id)
	if at == nil || !at.Equal(newer) {
		t.Errorf("last_accessed %v, want the newer stamp %v", at, newer)
	}
}

// stampModes are the two searches: the vector search, and the keyword search
// a failed query embedding falls back to.
var stampModes = []struct {
	name     string
	embedder Embedder
	mode     string
}{
	{"vector", fixedEmbedder{}, SearchModeVector},
	{"keyword", failingEmbedder{outage}, SearchModeKeyword},
}

// A search stamps the notes it returned, by the ids the search read. A
// raw-ingest result (a chunk with no document row) is returned but has no id
// to stamp, and a note the search did not return is not stamped.
func TestSearchStampsTheReturnedNotes(t *testing.T) {
	// The vector search returns every chunk (the fake <=> scores them all
	// the same); the keyword search returns only the chunks with "heron".
	want := map[string][]string{
		SearchModeVector:  {"agent-a:notes/barn", "agent-a:notes/pond", "agent-a:raw/heron-log"},
		SearchModeKeyword: {"agent-a:notes/pond", "agent-a:raw/heron-log"},
	}
	for _, c := range stampModes {
		t.Run(c.name, func(t *testing.T) {
			s, pool, _ := fallbackService(t, c.embedder)
			ctx := stampTestContext(t)
			seedChunk(t, pool, "agent-a", "notes/pond", "The heron fished the pond at dawn.", someVector)
			seedChunk(t, pool, "agent-a", "notes/barn", "The roof needs new shingles.", someVector)
			exec(t, pool, "INSERT INTO memory_chunks (namespace, source_file, chunk_text, embedding) VALUES ('agent-a', 'raw/heron-log', 'A heron again today.', $1)", someVector)
			ids := map[string]int{}
			for _, slug := range []string{"notes/pond", "notes/barn"} {
				var id int
				if err := pool.QueryRow(ctx, "SELECT id FROM documents WHERE slug = $1", slug).Scan(&id); err != nil {
					t.Fatal(err)
				}
				ids["agent-a:"+slug] = id
			}
			h := newStampDoneDB(t, pool)
			s.DB = h

			res, err := s.Search(ctx, SearchInput{Query: "heron", Namespace: "agent-a", Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			if res.Mode != c.mode {
				t.Errorf("mode %q, want %q", res.Mode, c.mode)
			}
			got := hits(res)
			sort.Strings(got)
			if !sameList(got, want[c.mode]) {
				t.Fatalf("results %v, want %v", got, want[c.mode])
			}

			r := h.waitStamp(t)
			if r.err != nil {
				t.Fatalf("the stamp: %v", r.err)
			}
			// The stamp's one argument is the id list: the returned notes'
			// ids, without the raw-ingest result.
			var wantIDs []int
			for _, hit := range want[c.mode] {
				if id, ok := ids[hit]; ok {
					wantIDs = append(wantIDs, id)
				}
			}
			sort.Ints(wantIDs)
			if len(r.args) != 1 {
				t.Fatalf("the stamp had %d arguments, want 1", len(r.args))
			}
			gotIDs, ok := r.args[0].([]int)
			if !ok {
				t.Fatalf("the stamp's argument is %T, want []int", r.args[0])
			}
			gotIDs = append([]int(nil), gotIDs...)
			sort.Ints(gotIDs)
			if fmt.Sprint(gotIDs) != fmt.Sprint(wantIDs) {
				t.Errorf("the stamp got ids %v, want %v", gotIDs, wantIDs)
			}
			if r.rows != int64(len(wantIDs)) {
				t.Errorf("the stamp changed %d rows, want %d", r.rows, len(wantIDs))
			}
			for hit, id := range ids {
				returned := false
				for _, g := range got {
					if g == hit {
						returned = true
					}
				}
				at := lastAccessedOf(ctx, t, pool, id)
				if returned && at == nil {
					t.Errorf("%s was returned and has last_accessed NULL, want a stamp", hit)
				}
				if !returned && at != nil {
					t.Errorf("%s was not returned and has last_accessed %v, want NULL", hit, *at)
				}
			}
		})
	}
}

// A search with NoAccessStamp returns the same notes and starts no stamp, in
// both modes; the notes keep the last_accessed they had. LLM-1374.
func TestSearchWithNoAccessStampLeavesLastAccessed(t *testing.T) {
	for _, c := range stampModes {
		t.Run(c.name, func(t *testing.T) {
			s, pool, _ := fallbackService(t, c.embedder)
			ctx := stampTestContext(t)
			seedChunk(t, pool, "agent-a", "notes/pond", "The heron fished the pond at dawn.", someVector)
			var id int
			if err := pool.QueryRow(ctx,
				"UPDATE documents SET last_accessed = '2026-01-02 03:04:05+00' WHERE slug = 'notes/pond' RETURNING id").Scan(&id); err != nil {
				t.Fatal(err)
			}
			before := lastAccessedOf(ctx, t, pool, id)
			stamps := &stampCountDB{DB: pool}
			s.DB = stamps

			res, err := s.Search(ctx, SearchInput{Query: "heron", Namespace: "agent-a", Limit: 10, NoAccessStamp: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := hits(res); !sameList(got, []string{"agent-a:notes/pond"}) {
				t.Fatalf("results %v, want the pond note", got)
			}
			// A stamp would run in the background after the search returned, so
			// the test gives a wrong one time to start.
			time.Sleep(200 * time.Millisecond)
			if n := stamps.n.Load(); n != 0 {
				t.Errorf("the search ran %d stamps, want none", n)
			}
			if at := lastAccessedOf(ctx, t, pool, id); at == nil || before == nil || !at.Equal(*before) {
				t.Errorf("last_accessed %v, want it unchanged (%v)", at, before)
			}
		})
	}
}

// stampCountDB counts the statements that write last_accessed.
type stampCountDB struct {
	db.DB
	n atomic.Int32
}

func (d *stampCountDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "last_accessed") {
		d.n.Add(1)
	}
	return d.DB.Exec(ctx, sql, args...)
}

// A search returns a note. Before its background stamp runs, the note is
// deleted and a new note is saved at the same slug. The stamp changes no
// row: the new note was not returned and keeps last_accessed NULL, and the
// deleted note is not stamped either. Both searches are checked.
func TestSearchStampSkipsANoteSavedAgainAtTheSlug(t *testing.T) {
	for _, c := range stampModes {
		t.Run(c.name, func(t *testing.T) {
			s, pool, _ := fallbackService(t, c.embedder)
			ctx := stampTestContext(t)
			seedChunk(t, pool, "agent-a", "notes/pond", "The heron fished the pond at dawn.", someVector)
			var oldID int
			if err := pool.QueryRow(ctx,
				"SELECT id FROM documents WHERE namespace = 'agent-a' AND slug = 'notes/pond'").Scan(&oldID); err != nil {
				t.Fatal(err)
			}

			h := newStampDoneDB(t, pool)
			// The hook runs in the stamp's goroutine, where t.Fatal must not be
			// called; it keeps its error and the new note's id, which the test
			// reads after waitStamp (closing done orders the writes first).
			var newID int
			var hookErr error
			h.before = func(ctx context.Context) {
				if _, err := pool.Exec(ctx, "UPDATE documents SET deleted_at = NOW() WHERE id = $1", oldID); err != nil {
					hookErr = err
					return
				}
				hookErr = pool.QueryRow(ctx,
					"INSERT INTO documents (namespace, slug, content) VALUES ('agent-a', 'notes/pond', 'saved again') RETURNING id").Scan(&newID)
			}
			s.DB = h

			res, err := s.Search(ctx, SearchInput{Query: "heron", Namespace: "agent-a", Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			if res.Mode != c.mode {
				t.Errorf("mode %q, want %q", res.Mode, c.mode)
			}
			if got := hits(res); !sameList(got, []string{"agent-a:notes/pond"}) {
				t.Fatalf("results %v, want agent-a:notes/pond", got)
			}

			r := h.waitStamp(t)
			if hookErr != nil {
				t.Fatalf("the hook: %v", hookErr)
			}
			if r.err != nil {
				t.Fatalf("the stamp: %v", r.err)
			}
			if r.rows != 0 {
				t.Errorf("the stamp changed %d rows, want 0", r.rows)
			}
			if at := lastAccessedOf(ctx, t, pool, newID); at != nil {
				t.Errorf("the note saved again at the slug has last_accessed %v, want it unchanged (NULL)", *at)
			}
			if at := lastAccessedOf(ctx, t, pool, oldID); at != nil {
				t.Errorf("the deleted note has last_accessed %v, want it unchanged (NULL)", *at)
			}
		})
	}
}

// waitStampBlocked returns once some backend waits on a lock that backend
// holder holds (pg_blocking_pids), or an error after 5 s. Each poll has its
// own bound.
func waitStampBlocked(pool *pgxpool.Pool, holder int) error {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		var n int
		err := pool.QueryRow(ctx,
			"SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))", holder).Scan(&n)
		cancel()
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return context.DeadlineExceeded
}

// The search route passes no_access_stamp on only when it is a JSON true.
// Without the field, or with a value of another type, the search stamps.
func TestSearchRouteNoAccessStamp(t *testing.T) {
	for _, c := range []struct {
		name  string
		field string
		stamp bool
	}{
		{"true", `,"no_access_stamp":true`, false},
		{"absent", ``, true},
		{"false", `,"no_access_stamp":false`, true},
		{"a string", `,"no_access_stamp":"true"`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, pool, _ := fallbackService(t, fixedEmbedder{})
			ctx := stampTestContext(t)
			exec(t, pool, "INSERT INTO actors (id, name) VALUES (7, 'agent-a')")
			seedChunk(t, pool, "agent-a", "notes/pond", "The heron fished the pond at dawn.", someVector)
			stamps := &stampCountDB{DB: pool}
			s.DB = stamps
			rt := &Routes{Service: s, Namespaces: &permissions.Namespaces{DB: pool}}
			body := `{"query":"heron","namespace":"agent-a"` + c.field + `}`
			r := httptest.NewRequest("POST", "/v1/memory/search", nil).WithContext(ctx)
			r = httpapi.WithStateValue(r, &httpapi.State{AuthenticatedAgent: "agent-a", ActorID: 7, Body: json.RawMessage(body)})
			rec := httptest.NewRecorder()
			if err := rt.search(rec, r); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(rec.Body.String(), "notes/pond") {
				t.Fatalf("answer %s, want the pond note", rec.Body.String())
			}
			deadline := time.Now().Add(200 * time.Millisecond)
			if c.stamp {
				deadline = time.Now().Add(5 * time.Second)
			}
			for stamps.n.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if got := stamps.n.Load() > 0; got != c.stamp {
				t.Errorf("stamped %v, want %v", got, c.stamp)
			}
		})
	}
}
