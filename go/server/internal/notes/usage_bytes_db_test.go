package notes

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run the usage counters against a real Postgres (LLM-1084): every
// delta is octet_length(content), read under the note's row lock, the
// quota is a hard cap checked under the usage row's lock, and
// RecountUsage repairs drifted counters while writers run. A mock cannot
// show which snapshot a statement reads or which lock it waits for.
// testutil.ScratchDB says when they run. The notes are under context/,
// which the ingest does not index.

// usageBytesSchema is the slug-case schema: it has the storage quota table
// that chargeUsage reads.
const usageBytesSchema = slugCaseSchema

// quotaConfig is usageTxConfig with a default storage quota of quota bytes.
func quotaConfig(quota string) *config.Store {
	cfg := usageTxConfig()
	cfg.Set("default_storage_quota", quota)
	return cfg
}

// freshUsage is what namespace's live notes add up to, counted now.
func freshUsage(t *testing.T, pool *pgxpool.Pool, namespace string) [2]int64 {
	t.Helper()
	var u [2]int64
	err := pool.QueryRow(testContext(t), `
        SELECT COUNT(*), COALESCE(SUM(octet_length(content)), 0)
        FROM documents WHERE namespace = $1 AND deleted_at IS NULL`, namespace).Scan(&u[0], &u[1])
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// wantFresh fails the test when namespace's counters differ from its live
// notes, or from want.
// wantContent fails the test when the live note at slug does not hold want.
func wantContent(t *testing.T, pool *pgxpool.Pool, slug, want string) {
	t.Helper()
	var got string
	if err := pool.QueryRow(testContext(t),
		"SELECT content FROM documents WHERE slug = $1 AND deleted_at IS NULL", slug).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("content of %s is %q, want %q", slug, got, want)
	}
}

func wantFresh(t *testing.T, pool *pgxpool.Pool, when, namespace string, want [2]int64) {
	t.Helper()
	if got := freshUsage(t, pool, namespace); got != want {
		t.Errorf("%s: live notes of %s add up to %v, want %v", when, namespace, got, want)
	}
	wantUsage(t, pool, when, map[string][2]int64{namespace: want})
}

// stepDB runs after once, right after the first statement whose SQL
// contains match has ended (for a QueryRow, after its Scan), on the pool or
// in a transaction. The statement's own connection is still held, so after
// can run a competing write on another connection between two statements.
type stepDB struct {
	db.DB
	match string
	after func()
	once  sync.Once
}

func (s *stepDB) hit(sql string) {
	if strings.Contains(sql, s.match) {
		s.once.Do(s.after)
	}
}

func (s *stepDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return stepRow{Row: s.DB.QueryRow(ctx, sql, args...), s: s, sql: sql}
}

func (s *stepDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := s.DB.Exec(ctx, sql, args...)
	s.hit(sql)
	return tag, err
}

func (s *stepDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return stepTx{Tx: tx, s: s}, nil
}

type stepTx struct {
	pgx.Tx
	s *stepDB
}

func (t stepTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return stepRow{Row: t.Tx.QueryRow(ctx, sql, args...), s: t.s, sql: sql}
}

func (t stepTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := t.Tx.Exec(ctx, sql, args...)
	t.s.hit(sql)
	return tag, err
}

type stepRow struct {
	pgx.Row
	s   *stepDB
	sql string
}

func (r stepRow) Scan(dest ...any) error {
	err := r.Row.Scan(dest...)
	r.s.hit(r.sql)
	return err
}

// A note of one character outside the BMP is 4 bytes in UTF-8, 2 UTF-16
// code units and 1 character. Save, Edit and Delete all count bytes, so the
// counters follow the stored size and end at 0.
func TestNonBMPNoteCountsItsBytesAndEndsAtZero(t *testing.T) {
	pool := testutil.ScratchDB(t, usageBytesSchema)
	ctx := testContext(t)
	s, gate := newUsageTxService(t, pool)

	if _, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "😀"}); err != nil {
		t.Fatal(err)
	}
	wantFresh(t, pool, "after the save", "ns", [2]int64{1, 4})
	ab := "ab"
	if _, err := s.Edit(ctx, EditInput{Namespace: "ns", Slug: "context/a", OldString: "😀", NewString: &ab}); err != nil {
		t.Fatal(err)
	}
	wantFresh(t, pool, "after the edit", "ns", [2]int64{1, 2})
	if _, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "é😀", Upsert: true}); err != nil {
		t.Fatal(err)
	}
	wantFresh(t, pool, "after the upsert", "ns", [2]int64{1, 6})
	if _, err := s.Delete(ctx, "ns", "context/a", nil); err != nil {
		t.Fatal(err)
	}
	wantFresh(t, pool, "after the delete", "ns", [2]int64{0, 0})
	if _, err := s.Restore(ctx, "ns", "context/a"); err != nil {
		t.Fatal(err)
	}
	wantFresh(t, pool, "after the restore", "ns", [2]int64{1, 6})
	noLateUsage(t, gate)
}

// An edit commits between an upsert's lookup and its write. The upsert
// replaces the edited note, so its delta is from the edited size, which it
// reads under the row lock, not the size the lookup saw.
func TestUpsertCountsFromTheSizeItReplaces(t *testing.T) {
	pool := testutil.ScratchDB(t, usageBytesSchema)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'context/a', 'hello');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 1, 5);`); err != nil {
		t.Fatal(err)
	}
	editor := &Service{DB: pool, Config: usageTxConfig(), Memory: &memory.Service{}}
	var editErr error
	edited := 0
	// The upsert's lookup is the first statement that starts "SELECT id".
	step := &stepDB{DB: pool, match: "SELECT id", after: func() {
		edited++
		longer := "hello, a much longer text"
		_, editErr = editor.Edit(ctx, EditInput{Namespace: "ns", Slug: "context/a", OldString: "hello", NewString: &longer})
	}}
	s := &Service{DB: step, Config: usageTxConfig(), Memory: &memory.Service{}}

	if _, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "hi", Upsert: true}); err != nil {
		t.Fatal(err)
	}
	if edited != 1 || editErr != nil {
		t.Fatalf("the competing edit ran %d times (want 1): %v", edited, editErr)
	}
	wantFresh(t, pool, "after the upsert", "ns", [2]int64{1, 2})
}

// The retention purge empties a deleted note between Restore's read and
// its write. The restore must not bring back the empty tombstone: it is a
// 410, and the note and the counters stay as the purge left them.
func TestRestoreRefusesANotePurgedAfterItsRead(t *testing.T) {
	pool := testutil.ScratchDB(t, usageBytesSchema)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content, kind, deleted_at) VALUES ('ns', 'context/a', 'hello', 'conversation', now());
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 0, 0);`); err != nil {
		t.Fatal(err)
	}
	var purgeErr error
	purged := 0
	// Restore's read before its transaction is the first statement on
	// deleted notes; the purge statement is the retention job's.
	step := &stepDB{DB: pool, match: "deleted_at IS NOT NULL", after: func() {
		purged++
		_, purgeErr = pool.Exec(ctx, `
            UPDATE documents
            SET content = '',
                metadata = COALESCE(metadata, '{}'::jsonb) || jsonb_build_object('purged_at', NOW())
            WHERE kind = 'conversation' AND deleted_at IS NOT NULL AND metadata->>'purged_at' IS NULL`)
	}}
	s := &Service{DB: step, Config: usageTxConfig(), Memory: &memory.Service{}}

	_, err := s.Restore(ctx, "ns", "context/a")
	if purged != 1 || purgeErr != nil {
		t.Fatalf("the purge ran %d times (want 1): %v", purged, purgeErr)
	}
	wantStatus(t, err, http.StatusGone)
	var deleted bool
	if err := pool.QueryRow(ctx, "SELECT deleted_at IS NOT NULL FROM documents WHERE slug = 'context/a'").Scan(&deleted); err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Error("the purged note is live again")
	}
	wantFresh(t, pool, "after the restore", "ns", [2]int64{0, 0})
}

// Two saves that each fit the quota but together do not. The second runs
// while the first holds its usage row, uncommitted, so a check before the
// write would read 0 and let both through. Under the hard cap the second
// waits for the row, sees the first one's total and gets a 413, and
// nothing of it lands.
func TestTwoGrowingSavesOnlyTheOneThatFitsLands(t *testing.T) {
	pool := testutil.ScratchDB(t, usageBytesSchema)
	ctx := testContext(t)
	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	firstDone := make(chan struct{})
	secondDone := make(chan struct{})
	secondLaunched := false
	workCtx, cancelWork := context.WithTimeout(ctx, 10*time.Second)
	defer func() {
		releaseFirst()
		cancelWork()
		<-firstDone
		if secondLaunched {
			<-secondDone
		}
	}()

	var firstPID int
	var firstPIDErr error
	first := &Service{Config: quotaConfig("10"), Memory: &memory.Service{}, DB: &commitHoldDB{DB: pool, hold: func(tx pgx.Tx) {
		firstPID, firstPIDErr = backendPID(tx)
		close(reached)
		<-release
	}}}
	secondPIDs := make(chan int, 1)
	second := &Service{Config: quotaConfig("10"), Memory: &memory.Service{}, DB: &pidDB{DB: pool, pids: secondPIDs}}
	var firstErr, secondErr error
	go func() {
		defer close(firstDone)
		_, firstErr = first.Save(workCtx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "aaaaaa"})
	}()
	waitClosed(t, reached, "the first save reaching its commit")
	secondLaunched = true
	go func() {
		defer close(secondDone)
		_, secondErr = second.Save(workCtx, SaveInput{Namespace: "ns", Slug: "context/b", Title: "B", Content: "bbbbbb"})
	}()
	if firstPIDErr != nil {
		t.Fatal(firstPIDErr)
	}
	var secondPID int
	select {
	case secondPID = <-secondPIDs:
	case <-time.After(5 * time.Second):
		t.Fatal("the second save did not begin its transaction")
	}
	// The second save must wait for the first one's usage row, and only
	// then be refused: a 413 without the wait would not have seen the
	// first save's total.
	waitBlockedBy(t, pool, secondPID, firstPID, secondDone)
	releaseFirst()
	waitClosed(t, firstDone, "the first save")
	waitClosed(t, secondDone, "the second save")

	if firstErr != nil {
		t.Fatalf("first save: %v", firstErr)
	}
	wantStatus(t, secondErr, http.StatusRequestEntityTooLarge)
	if got := liveSlugs(t, pool, "ns"); len(got) != 1 || got[0] != "context/a" {
		t.Errorf("live notes %v, want [context/a]", got)
	}
	wantFresh(t, pool, "at the end", "ns", [2]int64{1, 6})
}

// A write that does not grow is allowed when the namespace is over its
// quota already, and stays over it: an upsert that shrinks a note, and one
// of the same size. A write that grows is refused.
func TestShrinkingWriteIsAllowedOverQuota(t *testing.T) {
	pool := testutil.ScratchDB(t, usageBytesSchema)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'context/a', 'hello world');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 1, 11);`); err != nil {
		t.Fatal(err)
	}
	s := &Service{DB: pool, Config: quotaConfig("5"), Memory: &memory.Service{}}
	if _, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "hello wo", Upsert: true}); err != nil {
		t.Fatal(err)
	}
	wantFresh(t, pool, "after the shrink", "ns", [2]int64{1, 8})
	if _, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "HELLO WO", Upsert: true}); err != nil {
		t.Fatal(err)
	}
	wantFresh(t, pool, "after the same-size write", "ns", [2]int64{1, 8})
	wantContent(t, pool, "context/a", "HELLO WO")
	_, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "hello wor", Upsert: true})
	wantStatus(t, err, http.StatusRequestEntityTooLarge)
	wantFresh(t, pool, "after the refused growth", "ns", [2]int64{1, 8})
	wantContent(t, pool, "context/a", "HELLO WO")
}

// A Move into a namespace whose quota the note does not fit is a 413, and
// rolls back whole: the note, its chunks and both namespaces' counters stay
// as they were. The source ("a-src") comes before the target ("z-dst") in
// namespace order, so its credit is already written in the transaction when
// the target's charge is refused; the rollback takes it back.
func TestMoveRefusedAtItsTargetChangesNothing(t *testing.T) {
	pool := testutil.ScratchDB(t, usageBytesSchema)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO actors (name) VALUES ('z-dst');
        INSERT INTO agent_configuration (actor_id, storage_quota) SELECT id, 4 FROM actors WHERE name = 'z-dst';
        INSERT INTO documents (namespace, slug, content) VALUES ('a-src', 'notes/a', 'hello');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('a-src', 'notes/a', 'hello');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('a-src', 1, 5), ('z-dst', 0, 0);`); err != nil {
		t.Fatal(err)
	}
	// At the target's usage write, the source's counters as the move's own
	// transaction sees them.
	var order []string
	sourceInTx := [2]int64{-1, -1}
	var hookErr error
	s := &Service{Config: config.NewStore(), DB: &usageHookDB{DB: pool, hook: func(tx pgx.Tx, _ int, namespace string) error {
		order = append(order, namespace)
		if namespace == "z-dst" {
			hookErr = tx.QueryRow(ctx, "SELECT note_count, total_bytes FROM namespace_usage WHERE namespace = 'a-src'").Scan(&sourceInTx[0], &sourceInTx[1])
		}
		return nil
	}}}
	_, err := s.Move(ctx, MoveInput{Namespace: "a-src", Slug: "notes/a", NewSlug: "notes/a", NewNamespace: "z-dst"})
	wantStatus(t, err, http.StatusRequestEntityTooLarge)
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if len(order) != 2 || order[0] != "a-src" || order[1] != "z-dst" {
		t.Fatalf("usage writes %v, want [a-src z-dst]", order)
	}
	if sourceInTx != [2]int64{0, 0} {
		t.Errorf("source in the move's transaction at the target's charge %v, want [0 0]", sourceInTx)
	}
	if got := liveSlugs(t, pool, "a-src"); len(got) != 1 || got[0] != "notes/a" {
		t.Errorf("live notes in a-src %v, want [notes/a]", got)
	}
	if got := chunkFiles(t, pool, "a-src"); len(got) != 1 || got[0] != "notes/a" {
		t.Errorf("chunk files in a-src %v, want [notes/a]", got)
	}
	if got := chunkFiles(t, pool, "z-dst"); len(got) != 0 {
		t.Errorf("chunk files in z-dst %v, want none", got)
	}
	wantFresh(t, pool, "after the refused move", "a-src", [2]int64{1, 5})
	wantFresh(t, pool, "after the refused move", "z-dst", [2]int64{0, 0})
}

// A Move of multibyte text to another namespace moves its bytes.
func TestMoveMovesBytes(t *testing.T) {
	pool := testutil.ScratchDB(t, usageBytesSchema)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('src', 'notes/a', '😀é'), ('src', 'notes/b', 'b');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('src', 2, 7);`); err != nil {
		t.Fatal(err)
	}
	s := &Service{DB: pool, Config: config.NewStore()}
	if _, err := s.Move(ctx, MoveInput{Namespace: "src", Slug: "notes/a", NewSlug: "notes/a", NewNamespace: "dst"}); err != nil {
		t.Fatal(err)
	}
	wantFresh(t, pool, "after the move", "src", [2]int64{1, 1})
	wantFresh(t, pool, "after the move", "dst", [2]int64{1, 6})
}

// An Edit that grows a multibyte note past the quota, and a Restore that
// does not fit, are 413 and leave the notes and the counters as they were.
func TestGrowingEditAndRestoreAreRefusedOverQuota(t *testing.T) {
	pool := testutil.ScratchDB(t, usageBytesSchema)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'context/a', '😀');
        INSERT INTO documents (namespace, slug, content, deleted_at) VALUES ('ns', 'context/b', 'abc', now());
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 1, 4);`); err != nil {
		t.Fatal(err)
	}
	s := &Service{DB: pool, Config: quotaConfig("6"), Memory: &memory.Service{}}
	two := "😀😀"
	_, err := s.Edit(ctx, EditInput{Namespace: "ns", Slug: "context/a", OldString: "😀", NewString: &two})
	wantStatus(t, err, http.StatusRequestEntityTooLarge)
	var content string
	if err := pool.QueryRow(ctx, "SELECT content FROM documents WHERE slug = 'context/a'").Scan(&content); err != nil {
		t.Fatal(err)
	}
	if content != "😀" {
		t.Errorf("content %q after the refused edit, want the old one", content)
	}
	_, err = s.Restore(ctx, "ns", "context/b")
	wantStatus(t, err, http.StatusRequestEntityTooLarge)
	if got := liveSlugs(t, pool, "ns"); len(got) != 1 || got[0] != "context/a" {
		t.Errorf("live notes %v, want [context/a]", got)
	}
	wantFresh(t, pool, "after the refused writes", "ns", [2]int64{1, 4})
}

// A folder move that overwrites notes takes them out of the counters, by
// their stored bytes.
func TestMovePrefixOverwriteCreditsTheOverwrittenNotes(t *testing.T) {
	pool := testutil.ScratchDB(t, usageBytesSchema)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES
            ('ns', 'a/x', 'é'), ('ns', 'b/x', '😀😀'), ('ns', 'b/y', 'yy');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 3, 12);`); err != nil {
		t.Fatal(err)
	}
	s := newDeletedCopiesService(pool)
	got, err := s.MovePrefix(ctx, MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/", OverwriteSlugs: []string{"b/x"}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Overwritten != 1 || got.Moved != 1 {
		t.Fatalf("got %+v", got)
	}
	wantFresh(t, pool, "after the folder move", "ns", [2]int64{2, 4})
}

// RecountUsage sets drifted counters to the live notes, creates a missing
// row, takes a namespace with no live note to 0, and a second run changes
// nothing. It runs on the fixture schema and on the production schema
// (migrations/schema.sql): there namespace is character varying(64), not
// text, and Postgres deduces a parameter's type from it. A statement whose
// parameter gets two different types fails with 42P08 only there
// (LLM-1084: the first production recount failed on every namespace).
func TestRecountRepairsDriftedCounters(t *testing.T) {
	t.Run("fixture", func(t *testing.T) {
		recountRepairsDriftedCounters(t, testutil.ScratchDB(t, usageBytesSchema))
	})
	t.Run("production", func(t *testing.T) {
		recountRepairsDriftedCounters(t, testutil.ScratchDB(t, testutil.RealSchema(t)))
	})
}

func recountRepairsDriftedCounters(t *testing.T, pool *pgxpool.Pool) {
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('drift', 'a', 'abc'), ('drift', 'b', '😀');
        INSERT INTO documents (namespace, slug, content) VALUES ('norow', 'a', 'é');
        INSERT INTO documents (namespace, slug, content, deleted_at) VALUES ('gone', 'a', 'old text', now());
        INSERT INTO documents (namespace, slug, content) VALUES ('right', 'a', 'ok');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES
            ('drift', 5, 3), ('gone', 2, 9), ('right', 1, 2);`); err != nil {
		t.Fatal(err)
	}
	report, err := RecountUsage(ctx, pool, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if report.Checked != 4 || len(report.Failed) != 0 {
		t.Fatalf("report %+v", report)
	}
	want := map[string]RecountChange{
		"drift": {Namespace: "drift", OldCount: 5, OldBytes: 3, NewCount: 2, NewBytes: 7},
		"gone":  {Namespace: "gone", OldCount: 2, OldBytes: 9, NewCount: 0, NewBytes: 0},
		"norow": {Namespace: "norow", Created: true, NewCount: 1, NewBytes: 2},
	}
	if len(report.Changed) != len(want) {
		t.Fatalf("changed %+v, want %+v", report.Changed, want)
	}
	for _, c := range report.Changed {
		if c != want[c.Namespace] {
			t.Errorf("change %+v, want %+v", c, want[c.Namespace])
		}
	}
	for _, ns := range []string{"drift", "norow", "gone", "right"} {
		wantFresh(t, pool, "after the recount", ns, freshUsage(t, pool, ns))
	}
	again, err := RecountUsage(ctx, pool, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if again.Checked != 4 || len(again.Changed) != 0 || len(again.Failed) != 0 {
		t.Errorf("second run %+v, want 4 checked and nothing changed", again)
	}
}

// The recount finds no usage row to lock (the namespace had no row and no
// note). Then a save creates the row and commits, and a second save charges
// it and holds it, uncommitted. The recount must leave the namespace alone:
// counting now would see only the first note, wait for the second save's
// row lock, and then overwrite the total that includes the second note.
// The second save is released only once the recount has ended, or once the
// recount's own backend is seen waiting on the second save's backend.
func TestRecountSkipsANamespaceWhoseRowItCouldNotLock(t *testing.T) {
	pool := testutil.ScratchDB(t, usageBytesSchema)
	ctx := testContext(t)
	workCtx, cancelWork := context.WithTimeout(ctx, 10*time.Second)
	// A row for m, so the recount lists m. The first step removes it again
	// before the recount's step 2, so m then has no row and no note.
	if _, err := pool.Exec(ctx, `INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('m', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	saver := &Service{DB: pool, Config: usageTxConfig(), Memory: &memory.Service{}}
	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseSecond := func() { releaseOnce.Do(func() { close(release) }) }
	var secondPID int
	var secondPIDErr error
	holder := &Service{Config: usageTxConfig(), Memory: &memory.Service{}, DB: &commitHoldDB{DB: pool, hold: func(tx pgx.Tx) {
		secondPID, secondPIDErr = backendPID(tx)
		close(reached)
		<-release
	}}}
	secondDone := make(chan struct{})
	recountDone := make(chan struct{})
	observerDone := make(chan struct{})
	secondLaunched, observerLaunched := false, false
	var firstErr, secondErr, stepErr, observerErr error
	// On every exit: let the second save commit, cancel what still waits,
	// then join the save and the observer, so no transaction or query is
	// open when ScratchDB drops the database.
	defer func() {
		releaseSecond()
		cancelWork()
		if secondLaunched {
			<-secondDone
		}
		if observerLaunched {
			<-observerDone
		}
	}()

	recountPIDs := make(chan int, 4)
	steps := 0
	// Two steps: when m's transaction starts (its lock_timeout), drop m's
	// row; after the recount's lock statement on m found no row, run the
	// two saves.
	recountDB := &multiStepDB{DB: &pidDB{DB: pool, pids: recountPIDs}, steps: []stepFn{
		{match: "set_config", after: func() {
			steps++
			_, stepErr = pool.Exec(ctx, "DELETE FROM namespace_usage WHERE namespace = 'm'")
		}},
		{match: "FOR UPDATE", after: func() {
			steps++
			if _, err := saver.Save(workCtx, SaveInput{Namespace: "m", Slug: "context/a", Title: "A", Content: "aaa"}); err != nil {
				firstErr = err
				return
			}
			secondLaunched = true
			go func() {
				defer close(secondDone)
				_, secondErr = holder.Save(workCtx, SaveInput{Namespace: "m", Slug: "context/b", Title: "B", Content: "bbbbb"})
			}()
			select {
			case <-reached:
			case <-secondDone:
				stepErr = errors.New("the second save ended before its commit hold")
				return
			}
			if secondPIDErr != nil {
				stepErr = secondPIDErr
				return
			}
			var recountPID int
			select {
			case recountPID = <-recountPIDs:
			default:
				stepErr = errors.New("no recount backend recorded")
				return
			}
			observerLaunched = true
			go func() {
				defer close(observerDone)
				observerErr = releaseWhenDoneOrBlocked(pool, recountPID, secondPID, recountDone, releaseSecond)
			}()
		}},
	}}

	report, err := RecountUsage(workCtx, recountDB, 5*time.Second)
	close(recountDone)
	if err != nil {
		t.Fatal(err)
	}
	if stepErr != nil || firstErr != nil {
		t.Fatalf("setup: %v, first save: %v", stepErr, firstErr)
	}
	if steps != 2 {
		t.Fatalf("%d steps ran, want 2", steps)
	}
	waitClosed(t, observerDone, "the observer")
	if observerErr != nil {
		t.Fatal(observerErr)
	}
	waitClosed(t, secondDone, "the second save")
	if secondErr != nil {
		t.Fatalf("second save: %v", secondErr)
	}
	if len(report.Changed) != 0 || len(report.Failed) != 0 {
		t.Errorf("report %+v, want m skipped", report)
	}
	wantFresh(t, pool, "at the end", "m", [2]int64{2, 8})
}

// releaseWhenDoneOrBlocked calls release once done closes or backend waiter
// is blocked by backend holder (pg_blocking_pids), and returns nil; it
// returns an error, after release, when a query fails or neither happens
// within 5 s. It runs outside the test's goroutine, so it reports instead
// of failing the test.
func releaseWhenDoneOrBlocked(pool *pgxpool.Pool, waiter, holder int, done <-chan struct{}, release func()) error {
	defer release()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			return nil
		default:
		}
		var blocked bool
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := pool.QueryRow(ctx, "SELECT $2::int = ANY(pg_blocking_pids($1))", waiter, holder).Scan(&blocked)
		cancel()
		if err != nil {
			return err
		}
		if blocked {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("the recount neither ended nor waited for the second save")
}

// A save waits behind the recount on the usage row (checked by both
// backends): its note is not in the recount's count, and its charge lands
// after the recount, on the right total.
func TestRecountWithASaveWaitingBehindIt(t *testing.T) {
	pool := testutil.ScratchDB(t, usageBytesSchema)
	ctx := testContext(t)
	workCtx, cancelWork := context.WithTimeout(ctx, 10*time.Second)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('w', 'context/a', 'abc');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('w', 7, 7);`); err != nil {
		t.Fatal(err)
	}
	savePIDs := make(chan int, 1)
	saver := &Service{DB: &pidDB{DB: pool, pids: savePIDs}, Config: usageTxConfig(), Memory: &memory.Service{}}
	saveDone := make(chan struct{})
	saveLaunched := false
	var saveErr error
	defer func() {
		cancelWork()
		if saveLaunched {
			<-saveDone
		}
	}()
	recountPIDs := make(chan int, 1)
	waited := false
	recountDB := &multiStepDB{DB: &pidDB{DB: pool, pids: recountPIDs}, steps: []stepFn{
		{match: "FOR UPDATE", after: func() {
			recountPID := <-recountPIDs
			saveLaunched = true
			go func() {
				defer close(saveDone)
				_, saveErr = saver.Save(workCtx, SaveInput{Namespace: "w", Slug: "context/b", Title: "B", Content: "zz"})
			}()
			var savePID int
			select {
			case savePID = <-savePIDs:
			case <-saveDone:
				t.Fatalf("the save ended before its transaction: %v", saveErr)
			case <-time.After(5 * time.Second):
				t.Fatal("the save did not begin its transaction")
			}
			// The save must wait on the usage row the recount holds;
			// finishing first fails the test.
			waitBlockedBy(t, pool, savePID, recountPID, saveDone)
			waited = true
		}},
	}}
	report, err := RecountUsage(workCtx, recountDB, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !waited {
		t.Fatal("the recount's lock step did not run")
	}
	waitClosed(t, saveDone, "the save")
	if saveErr != nil {
		t.Fatalf("save: %v", saveErr)
	}
	want := RecountChange{Namespace: "w", OldCount: 7, OldBytes: 7, NewCount: 1, NewBytes: 3}
	if len(report.Changed) != 1 || report.Changed[0] != want {
		t.Errorf("changed %+v, want [%+v]", report.Changed, want)
	}
	wantFresh(t, pool, "at the end", "w", [2]int64{2, 5})
}

// multiStepDB is stepDB with several steps, each run once after the first
// statement (after its earlier steps ran) whose SQL contains its match.
type multiStepDB struct {
	db.DB
	steps []stepFn
	next  int
}

type stepFn struct {
	match string
	after func()
}

func (m *multiStepDB) hit(sql string) {
	if m.next < len(m.steps) && strings.Contains(sql, m.steps[m.next].match) {
		step := m.steps[m.next]
		m.next++
		step.after()
	}
}

func (m *multiStepDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := m.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return multiStepTx{Tx: tx, m: m}, nil
}

type multiStepTx struct {
	pgx.Tx
	m *multiStepDB
}

func (t multiStepTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return multiStepRow{Row: t.Tx.QueryRow(ctx, sql, args...), m: t.m, sql: sql}
}

func (t multiStepTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := t.Tx.Exec(ctx, sql, args...)
	t.m.hit(sql)
	return tag, err
}

type multiStepRow struct {
	pgx.Row
	m   *multiStepDB
	sql string
}

func (r multiStepRow) Scan(dest ...any) error {
	err := r.Row.Scan(dest...)
	r.m.hit(r.sql)
	return err
}

// pidDB sends the backend pid of each transaction it begins on pids, so a
// test can name the session that waits.
type pidDB struct {
	db.DB
	pids chan int
}

func (p *pidDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := p.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	pid, err := backendPID(tx)
	if err != nil {
		tx.Rollback(context.WithoutCancel(ctx))
		return nil, err
	}
	select {
	case p.pids <- pid:
	default:
	}
	return tx, nil
}

// The recount reaches a namespace while a save holds its usage row,
// uncommitted. The recount waits for that save (checked by both backends),
// and its count, a new statement after the wait, includes the saved note.
func TestRecountWaitsForASaveAndCountsIt(t *testing.T) {
	pool := testutil.ScratchDB(t, usageBytesSchema)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('r', 'context/a', 'abc');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('r', 5, 5);`); err != nil {
		t.Fatal(err)
	}
	workCtx, cancelWork := context.WithTimeout(ctx, 10*time.Second)
	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseSave := func() { releaseOnce.Do(func() { close(release) }) }
	saveDone := make(chan struct{})
	recountDone := make(chan struct{})
	recountLaunched := false
	var savePID int
	var savePIDErr, saveErr error
	// On every exit: let the save commit, cancel what still waits, then
	// wait for both, so no transaction is open when ScratchDB drops the
	// database.
	defer func() {
		releaseSave()
		cancelWork()
		<-saveDone
		if recountLaunched {
			<-recountDone
		}
	}()

	saver := &Service{Config: usageTxConfig(), Memory: &memory.Service{}, DB: &commitHoldDB{DB: pool, hold: func(tx pgx.Tx) {
		savePID, savePIDErr = backendPID(tx)
		close(reached)
		<-release
	}}}
	go func() {
		defer close(saveDone)
		_, saveErr = saver.Save(workCtx, SaveInput{Namespace: "r", Slug: "context/b", Title: "B", Content: "zz"})
	}()
	waitClosed(t, reached, "the save reaching its commit")
	if savePIDErr != nil {
		t.Fatal(savePIDErr)
	}

	pids := make(chan int, 1)
	var report RecountReport
	var recountErr error
	recountLaunched = true
	go func() {
		defer close(recountDone)
		report, recountErr = RecountUsage(workCtx, &pidDB{DB: pool, pids: pids}, 5*time.Second)
	}()
	var recountPID int
	select {
	case recountPID = <-pids:
	case <-time.After(5 * time.Second):
		t.Fatal("the recount did not begin its transaction")
	}
	waitBlockedBy(t, pool, recountPID, savePID, recountDone)
	releaseSave()
	waitClosed(t, saveDone, "the save")
	waitClosed(t, recountDone, "the recount")

	if saveErr != nil {
		t.Fatalf("save: %v", saveErr)
	}
	if recountErr != nil {
		t.Fatal(recountErr)
	}
	want := RecountChange{Namespace: "r", OldCount: 6, OldBytes: 7, NewCount: 2, NewBytes: 5}
	if len(report.Changed) != 1 || report.Changed[0] != want || len(report.Failed) != 0 {
		t.Errorf("report %+v, want changed [%+v]", report, want)
	}
	wantFresh(t, pool, "at the end", "r", [2]int64{2, 5})
}
