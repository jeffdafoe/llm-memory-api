package notes

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These run the usage writes of Save, Delete, Restore and Edit against a
// real Postgres: the defect is the order in which two writes of one note
// change the counters, and the row lock of the counters, which a mock
// cannot show. testutil.ScratchDB says when they run.
//
// Each test reads the counters right after each write returns, through a
// usageGate that holds any usage write made on the pool outside a
// transaction. A write whose usage is in its own transaction shows its
// delta at once. A write whose usage runs after its commit shows nothing
// until the gate opens, and then lands in an order the test does not
// control: a credit that comes first stops at zero and is lost.
//
// The notes are under context/, which the ingest does not index, so the
// background re-index of a save touches nothing (memory.Service{} has no
// database).

// newUsageTxService is a notes service on a gate over pool.
func newUsageTxService(t *testing.T, pool *pgxpool.Pool) (*Service, *usageGate) {
	t.Helper()
	gate := newUsageGate(pool)
	t.Cleanup(gate.Open)
	return &Service{DB: gate, Config: usageTxConfig(), Memory: &memory.Service{}}, gate
}

func usageTxConfig() *config.Store {
	cfg := config.NewStore()
	cfg.Set("note_maximum_size", "512000")
	return cfg
}

// noLateUsage fails the test when a usage write reached the pool outside a
// transaction, then lets any such write run.
func noLateUsage(t *testing.T, gate *usageGate) {
	t.Helper()
	if n := gate.entered.Load(); n != 0 {
		t.Errorf("%d usage writes ran outside a transaction, want 0", n)
	}
	gate.Open()
	gate.waitSettled(t, 0)
}

// A new note saved and then deleted, in a namespace with no usage row yet.
// The save's charge commits with the note, so the delete's credit comes
// after it and takes the counters back to 0.
func TestSaveThenDeleteCountsInOrder(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	s, gate := newUsageTxService(t, pool)

	if _, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the save", map[string][2]int64{"ns": {1, 5}})
	if _, err := s.Delete(ctx, "ns", "context/a", nil); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the delete", map[string][2]int64{"ns": {0, 0}})
	noLateUsage(t, gate)
	wantUsage(t, pool, "at the end", map[string][2]int64{"ns": {0, 0}})
}

// A deleted note restored and then deleted again, in a namespace whose
// counters are at 0.
func TestRestoreThenDeleteCountsInOrder(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content, deleted_at) VALUES ('ns', 'context/a', 'hello', now());
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 0, 0);`); err != nil {
		t.Fatal(err)
	}
	s, gate := newUsageTxService(t, pool)

	if _, err := s.Restore(ctx, "ns", "context/a"); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the restore", map[string][2]int64{"ns": {1, 5}})
	if _, err := s.Delete(ctx, "ns", "context/a", nil); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the delete", map[string][2]int64{"ns": {0, 0}})
	noLateUsage(t, gate)
	wantUsage(t, pool, "at the end", map[string][2]int64{"ns": {0, 0}})
}

// A new note saved and then made shorter by an edit. The edit's negative
// delta comes after the save's charge, so the bytes end at the new size.
func TestSaveThenShrinkingEditCountsInOrder(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	s, gate := newUsageTxService(t, pool)

	if _, err := s.Save(ctx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "hello world"}); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the save", map[string][2]int64{"ns": {1, 11}})
	empty := ""
	if _, err := s.Edit(ctx, EditInput{Namespace: "ns", Slug: "context/a", OldString: " world", NewString: &empty}); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the edit", map[string][2]int64{"ns": {1, 5}})
	noLateUsage(t, gate)
	wantUsage(t, pool, "at the end", map[string][2]int64{"ns": {1, 5}})
}

// A counted note grows by a save and then moves to another namespace. The
// move reads the size under its row lock and moves it all; the save's +4
// is already in, so the source ends at 0 and the target holds the note.
func TestSaveThenMoveCountsInOrder(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('src', 'context/a', 'hello');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('src', 1, 5), ('dst', 0, 0);`); err != nil {
		t.Fatal(err)
	}
	s, gate := newUsageTxService(t, pool)

	if _, err := s.Save(ctx, SaveInput{Namespace: "src", Slug: "context/a", Title: "A", Content: "hello you", Upsert: true}); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the save", map[string][2]int64{"src": {1, 9}, "dst": {0, 0}})
	// A new note too: its +1 must be in before it moves away.
	if _, err := s.Save(ctx, SaveInput{Namespace: "src", Slug: "context/b", Title: "B", Content: "abc"}); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the new note", map[string][2]int64{"src": {2, 12}, "dst": {0, 0}})
	for _, slug := range []string{"context/a", "context/b"} {
		if _, err := s.Move(ctx, MoveInput{Namespace: "src", Slug: slug, NewSlug: slug, NewNamespace: "dst"}); err != nil {
			t.Fatal(err)
		}
	}
	wantUsage(t, pool, "after the moves", map[string][2]int64{"src": {0, 0}, "dst": {2, 12}})
	noLateUsage(t, gate)
	wantUsage(t, pool, "at the end", map[string][2]int64{"src": {0, 0}, "dst": {2, 12}})
}

// A credit to a namespace with no usage row gives a row at 0, not a
// negative one: the INSERT branch of the upsert clamps too. Directly, and
// through a delete of a note whose namespace has no row.
func TestCreditWithNoUsageRowGivesZero(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, usageSQL, "direct", -1, -7); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO documents (namespace, slug, content) VALUES ('norow', 'context/a', 'hello')"); err != nil {
		t.Fatal(err)
	}
	s, gate := newUsageTxService(t, pool)
	if _, err := s.Delete(ctx, "norow", "context/a", nil); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the credits", map[string][2]int64{"direct": {0, 0}, "norow": {0, 0}})
	noLateUsage(t, gate)
}

// A byte delta past the int32 range, on an existing row and on a missing
// one. The upsert casts its parameters to the column types; without the
// casts, GREATEST(0, $3) types $3 as integer and the write fails.
func TestUsageDeltaPastInt32(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, "INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('big', 1, 5000000000)"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, usageSQL, "big", 0, -3000000000); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, usageSQL, "new", 1, 3000000000); err != nil {
		t.Fatal(err)
	}
	wantUsage(t, pool, "after the deltas", map[string][2]int64{"big": {1, 2000000000}, "new": {1, 3000000000}})
}

// The usage write of a delete fails. Just before it, inside the delete's
// transaction, the note is soft-deleted and its chunk is gone, so the
// usage write comes after both. After the failure the delete is rolled
// back whole: the note is still live, its chunk is still there, and the
// counters did not change.
func TestDeleteRollsBackWhenItsUsageWriteFails(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)
	if _, err := pool.Exec(ctx, `
        INSERT INTO documents (namespace, slug, content) VALUES ('ns', 'notes/a', 'hello');
        INSERT INTO memory_chunks (namespace, source_file, chunk_text) VALUES ('ns', 'notes/a', 'hello');
        INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('ns', 1, 5);`); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected usage failure")
	var inside []string
	s := &Service{DB: &usageHookDB{DB: pool, hook: func(tx pgx.Tx, _ int, _ string) error {
		var live int
		if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM documents WHERE deleted_at IS NULL").Scan(&live); err != nil {
			return err
		}
		chunks, err := chunkKeys(ctx, tx)
		if err != nil {
			return err
		}
		inside = append([]string{fmt.Sprintf("live %d", live)}, chunks...)
		return injected
	}}}
	if _, err := s.Delete(ctx, "ns", "notes/a", nil); !errors.Is(err, injected) {
		t.Fatalf("Delete returned %v, want the injected failure", err)
	}
	if want := []string{"live 0"}; !slices.Equal(inside, want) {
		t.Errorf("inside the delete before its usage write: %v, want %v", inside, want)
	}
	if got := liveSlugs(t, pool, "ns"); len(got) != 1 || got[0] != "notes/a" {
		t.Errorf("live notes %v, want [notes/a]", got)
	}
	chunks, err := chunkKeys(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ns/notes/a"}; !slices.Equal(chunks, want) {
		t.Errorf("chunks %v, want %v", chunks, want)
	}
	wantUsage(t, pool, "after the failed delete", map[string][2]int64{"ns": {1, 5}})
}

// commitHoldDB calls hold before each Commit of a transaction it began,
// with that transaction. hold can block to keep the transaction open with
// every lock it took.
type commitHoldDB struct {
	db.DB
	hold func(tx pgx.Tx)
}

func (c *commitHoldDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := c.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return commitHoldTx{Tx: tx, c: c}, nil
}

type commitHoldTx struct {
	pgx.Tx
	c *commitHoldDB
}

func (t commitHoldTx) Commit(ctx context.Context) error {
	t.c.hold(t.Tx)
	return t.Tx.Commit(ctx)
}

// Two saves of new notes in one namespace, the second while the first holds
// the usage row it wrote and has not committed. The second must wait on
// that row, then both commit, with no deadlock, and the counters hold both
// notes. The namespace has no usage row: the second save's insert waits on
// the first's, then takes the update branch.
func TestConcurrentSavesInOneNamespaceQueueOnTheUsageRow(t *testing.T) {
	pool := testutil.ScratchDB(t, notesSchema(t)...)
	ctx := testContext(t)

	var firstPID, secondPID int
	var firstPIDErr, secondPIDErr error
	reached := make(chan struct{})
	secondStarted := make(chan struct{})
	release := make(chan struct{})
	releaseFirst := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	firstDone := make(chan struct{})
	secondDone := make(chan struct{})
	secondLaunched := false
	// The saves run under their own bound. On every exit: let the first
	// save commit, cancel both (a save stuck in a database call then fails
	// at once), then wait for both, so no transaction is still open when
	// ScratchDB drops the database.
	workCtx, cancelWork := context.WithTimeout(ctx, 10*time.Second)
	defer func() {
		releaseFirst()
		cancelWork()
		<-firstDone
		if secondLaunched {
			<-secondDone
		}
	}()

	first := &Service{Config: usageTxConfig(), Memory: &memory.Service{}, DB: &commitHoldDB{DB: pool, hold: func(tx pgx.Tx) {
		firstPID, firstPIDErr = backendPID(tx)
		close(reached)
		<-release
	}}}
	second := &Service{Config: usageTxConfig(), Memory: &memory.Service{}, DB: &usageHookDB{DB: pool, hook: func(tx pgx.Tx, n int, _ string) error {
		if n == 1 {
			secondPID, secondPIDErr = backendPID(tx)
			close(secondStarted)
		}
		return nil
	}}}

	var firstErr, secondErr error
	go func() {
		defer close(firstDone)
		_, firstErr = first.Save(workCtx, SaveInput{Namespace: "ns", Slug: "context/a", Title: "A", Content: "aaa"})
	}()
	select {
	case <-reached:
	case <-firstDone:
		t.Fatalf("the first save ended before its commit: %v", firstErr)
	case <-time.After(5 * time.Second):
		t.Fatal("the first save did not reach its commit")
	}
	if firstPIDErr != nil {
		t.Fatal(firstPIDErr)
	}

	secondLaunched = true
	go func() {
		defer close(secondDone)
		_, secondErr = second.Save(workCtx, SaveInput{Namespace: "ns", Slug: "context/b", Title: "B", Content: "bbbbb"})
	}()
	select {
	case <-secondStarted:
	case <-secondDone:
		t.Fatalf("the second save ended before its usage write: %v", secondErr)
	case <-time.After(5 * time.Second):
		t.Fatal("the second save did not reach its usage write")
	}
	if secondPIDErr != nil {
		t.Fatal(secondPIDErr)
	}
	waitBlockedBy(t, pool, secondPID, firstPID, secondDone)
	releaseFirst()
	waitClosed(t, firstDone, "the first save")
	waitClosed(t, secondDone, "the second save")

	if firstErr != nil {
		t.Errorf("first save: %v", firstErr)
	}
	if secondErr != nil {
		t.Errorf("second save: %v", secondErr)
	}
	wantUsage(t, pool, "after both saves", map[string][2]int64{"ns": {2, 8}})
}
