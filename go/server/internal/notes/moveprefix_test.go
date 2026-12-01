package notes

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// expectPrefixSources answers the move's read of the notes under the
// prefix, which must lock them (FOR UPDATE), and the read of their
// destinations. sources are (slug, destination) pairs; the notes get ids
// 1, 2, ...
func expectPrefixSources(mock pgxmock.PgxPoolIface, ns, oldPrefix, newPrefix, oldLike string, sources ...[2]string) {
	ids, slugs := []int{}, []string{}
	found := pgxmock.NewRows([]string{"id", "slug"})
	dests := pgxmock.NewRows([]string{"id", "slug", "dest"})
	for i, s := range sources {
		ids = append(ids, i+1)
		slugs = append(slugs, s[0])
		found.AddRow(i+1, s[0])
		dests.AddRow(i+1, s[0], s[1])
	}
	mock.ExpectQuery(`SELECT id, slug FROM documents[\s\S]*FOR UPDATE`).WithArgs(ns, oldLike).WillReturnRows(found)
	if len(sources) > 0 {
		mock.ExpectQuery(`WITH ORDINALITY`).WithArgs(ids, slugs, newPrefix, oldPrefix).WillReturnRows(dests)
	}
}

// expectMoveLock is the move's advisory lock on the namespace.
func expectMoveLock(mock pgxmock.PgxPoolIface, ns string) {
	mock.ExpectExec(`pg_advisory_xact_lock`).WithArgs(moveFolderLockClass, ns).WillReturnResult(pgxmock.NewResult("SELECT", 1))
}

// expectRawChunks answers the read of the raw chunk files under the prefix.
// files are (file, destination) pairs.
func expectRawChunks(mock pgxmock.PgxPoolIface, ns, oldLike, newPrefix, oldPrefix string, files ...[2]string) {
	rows := pgxmock.NewRows([]string{"source_file", "dest"})
	for _, f := range files {
		rows.AddRow(f[0], f[1])
	}
	mock.ExpectQuery(`SELECT DISTINCT c.source_file`).WithArgs(ns, oldLike, newPrefix, oldPrefix).WillReturnRows(rows)
}

// expectNoIncoming answers the read of sources with one destination key
// with none.
func expectNoIncoming(mock pgxmock.PgxPoolIface, ids []int, newSlugs []string) {
	mock.ExpectQuery(`AS o\(id, new_slug\)`).WithArgs(ids, newSlugs).
		WillReturnRows(pgxmock.NewRows([]string{"id", "new_slug", "title", "source_id"}))
}

// expectNoStationaryRaw answers the check of the landing notes (old and new
// slugs) and the moving raw files (old and new names) against the raw files
// that do not move with no collision.
func expectNoStationaryRaw(mock pgxmock.PgxPoolIface, ns string, landingOld, landingNew, rawOld, rawNew []string) {
	mock.ExpectQuery(`SELECT m.kind`).WithArgs(ns, landingOld, landingNew, rawOld, rawNew).
		WillReturnRows(pgxmock.NewRows([]string{"kind", "old_name", "new_name", "source_file"}))
}

func TestMovePrefixMovesEverythingInOneTransaction(t *testing.T) {
	mock := testutil.NewMock(t)
	mock.MatchExpectationsInOrder(true)
	mock.ExpectQuery(`SELECT LOWER\(\$1\) = LOWER\(\$2\)`).WithArgs("a_b/", "c/").
		WillReturnRows(pgxmock.NewRows([]string{"same", "nested"}).AddRow(false, false))
	mock.ExpectBegin()
	expectMoveLock(mock, "ns")
	expectPrefixSources(mock, "ns", "a_b/", "c/", `a\_b/`, [2]string{"a_b/x", "c/x"}, [2]string{"A_B/Y", "c/Y"})
	expectRawChunks(mock, "ns", `a\_b/`, "c/", "a_b/", [2]string{"a_b/raw", "c/raw"})
	mock.ExpectQuery(`SELECT d.id, d.slug, d.title, m.source_id`).WithArgs("ns", []int{1, 2}, []string{"c/x", "c/Y"}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "slug", "title", "source_id"}))
	expectNoIncoming(mock, []int{1, 2}, []string{"c/x", "c/Y"})
	// The raw file is checked against the notes after the move: the two
	// moving sources are gone from their slugs and live at their new ones.
	mock.ExpectQuery(`AS r\(old_file, new_file\)`).WithArgs("ns", []string{"a_b/raw"}, []string{"c/raw"}, []int{1, 2}, []string{"c/x", "c/Y"}).
		WillReturnRows(pgxmock.NewRows([]string{"old_file", "new_file", "slug"}))
	expectNoStationaryRaw(mock, "ns", []string{"a_b/x", "A_B/Y"}, []string{"c/x", "c/Y"}, []string{"a_b/raw"}, []string{"c/raw"})
	mock.ExpectExec(`SET source_file = x.dest`).WithArgs("ns", []string{"a_b/x", "A_B/Y"}, []string{"c/x", "c/Y"}, []string{"a_b/raw"}, []string{"c/raw"}).WillReturnResult(pgxmock.NewResult("UPDATE", 5))
	mock.ExpectExec(`SET slug = m.new_slug, updated_at`).WithArgs([]int{1, 2}, []string{"c/x", "c/Y"}).WillReturnResult(pgxmock.NewResult("UPDATE", 2))
	mock.ExpectExec(`UPDATE note_synchronization src`).WithArgs("ns", []string{"a_b/x", "A_B/Y"}, []string{"c/x", "c/Y"}).WillReturnResult(pgxmock.NewResult("UPDATE", 0))
	mock.ExpectCommit()

	s := &Service{DB: mock}
	got, err := s.MovePrefix(context.Background(), MovePrefixInput{Namespace: "ns", OldPrefix: "a_b/", NewPrefix: "c/"})
	if err != nil {
		t.Fatal(err)
	}
	if got != (PrefixMoved{Moved: 2}) {
		t.Fatalf("got %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The notes named for overwrite are locked after the sources, and a
// conflict is an overwrite only at a locked note. The overwritten note is
// soft-deleted by id, and credited to the usage counters after the move's
// other statements.
func TestMovePrefixOverwritesListedConflictsAndSkipsTheRest(t *testing.T) {
	mock := testutil.NewMock(t)
	mock.MatchExpectationsInOrder(true)
	mock.ExpectQuery(`SELECT LOWER\(\$1\) = LOWER\(\$2\)`).WithArgs("a/", "b/").
		WillReturnRows(pgxmock.NewRows([]string{"same", "nested"}).AddRow(false, false))
	mock.ExpectBegin()
	expectMoveLock(mock, "ns")
	expectPrefixSources(mock, "ns", "a/", "b/", "a/", [2]string{"a/keep", "b/keep"}, [2]string{"a/over", "b/over"}, [2]string{"a/z", "b/z"})
	expectRawChunks(mock, "ns", "a/", "b/", "a/")
	mock.ExpectQuery(`SELECT id FROM documents[\s\S]*FOR UPDATE`).WithArgs("ns", []string{"B/Over"}, []string{"b/keep", "b/over", "b/z"}).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(20))
	keepTitle, overTitle := "T keep", "T over"
	mock.ExpectQuery(`SELECT d.id, d.slug, d.title, m.source_id`).WithArgs("ns", []int{1, 2, 3}, []string{"b/keep", "b/over", "b/z"}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "slug", "title", "source_id"}).AddRow(10, "b/keep", &keepTitle, 1).AddRow(20, "b/over", &overTitle, 2))
	expectNoIncoming(mock, []int{1, 2, 3}, []string{"b/keep", "b/over", "b/z"})
	expectNoStationaryRaw(mock, "ns", []string{"a/over", "a/z"}, []string{"b/over", "b/z"}, []string{}, []string{})
	mock.ExpectQuery(`UPDATE documents SET deleted_at = NOW\(\)\s+WHERE id = ANY\(\$1\) AND deleted_at IS NULL\s+RETURNING octet_length\(content\)`).WithArgs([]int{20}).
		WillReturnRows(pgxmock.NewRows([]string{"octet_length"}).AddRow(6))
	mock.ExpectExec(`DELETE FROM memory_chunks`).WithArgs("ns", []string{"b/over"}).WillReturnResult(pgxmock.NewResult("DELETE", 1))
	mock.ExpectExec(`SET source_file = x.dest`).WithArgs("ns", []string{"a/over", "a/z"}, []string{"b/over", "b/z"}, []string{}, []string{}).WillReturnResult(pgxmock.NewResult("UPDATE", 2))
	mock.ExpectExec(`SET slug = m.new_slug, updated_at`).WithArgs([]int{2, 3}, []string{"b/over", "b/z"}).WillReturnResult(pgxmock.NewResult("UPDATE", 2))
	mock.ExpectExec(`UPDATE note_synchronization src`).WithArgs("ns", []string{"a/over", "a/z"}, []string{"b/over", "b/z"}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	// The overwritten note leaves the counters, last (LLM-1084).
	mock.ExpectExec(`INSERT INTO namespace_usage`).WithArgs("ns", -1, -6).WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectCommit()

	s := &Service{DB: mock}
	// Named in another case: slugs match without case.
	got, err := s.MovePrefix(context.Background(), MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "b/", OverwriteSlugs: []string{"B/Over"}})
	if err != nil {
		t.Fatal(err)
	}
	if got != (PrefixMoved{Moved: 2, Skipped: 1, Overwritten: 1}) {
		t.Fatalf("got %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMovePrefixFailedWriteRollsBack(t *testing.T) {
	mock := testutil.NewMock(t)
	mock.MatchExpectationsInOrder(true)
	mock.ExpectBegin()
	expectMoveLock(mock, "ns")
	expectPrefixSources(mock, "ns", "a/", "", "a/", [2]string{"a/x", "x"})
	expectRawChunks(mock, "ns", "a/", "", "a/")
	mock.ExpectQuery(`SELECT d.id, d.slug, d.title, m.source_id`).WithArgs("ns", []int{1}, []string{"x"}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "slug", "title", "source_id"}))
	expectNoStationaryRaw(mock, "ns", []string{"a/x"}, []string{"x"}, []string{}, []string{})
	mock.ExpectExec(`SET source_file = x.dest`).WithArgs("ns", []string{"a/x"}, []string{"x"}, []string{}, []string{}).WillReturnError(errors.New("connection reset"))
	mock.ExpectRollback()

	s := &Service{DB: mock}
	if _, err := s.MovePrefix(context.Background(), MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: ""}); err == nil || err.Error() != "connection reset" {
		t.Fatalf("err %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewMovePrefixRefusesANestedDestination(t *testing.T) {
	mock := testutil.NewMock(t)
	mock.ExpectQuery(`SELECT LOWER\(\$1\) = LOWER\(\$2\)`).WithArgs("a/", "a/sub/").
		WillReturnRows(pgxmock.NewRows([]string{"same", "nested"}).AddRow(false, true))
	s := &Service{DB: mock}
	_, err := s.PreviewMovePrefix(context.Background(), MovePrefixInput{Namespace: "ns", OldPrefix: "a/", NewPrefix: "a/sub/"})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 400 ||
		apiErr.Message != `Cannot move prefix "a/" to "a/sub/": the destination is the same as, or nested under, the source.` {
		t.Fatalf("err %v", err)
	}
	if _, err := s.PreviewMovePrefix(context.Background(), MovePrefixInput{Namespace: "ns", OldPrefix: "/a", NewPrefix: "b/"}); err == nil {
		t.Fatal("a leading slash passed")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Two sources with one destination key (an ICU collation) never move, and
// an overwrite cannot clear that: not one named at their shared key, where
// a live note sits. A third source may still land on one of them when the
// caller named it for overwrite; that note is then overwritten, as any
// approved note at a moving source's destination is.
func TestPlanPrefixMoveIncomingConflicts(t *testing.T) {
	incoming := func(id, sourceID int) PrefixConflict {
		return PrefixConflict{id: id, sourceID: sourceID, incoming: true}
	}
	at := func(id, sourceID int) PrefixConflict {
		return PrefixConflict{id: id, sourceID: sourceID}
	}
	for _, c := range []struct {
		name           string
		sources        []int
		conflicts      []PrefixConflict
		locked         map[int]bool
		wantMoving     []int
		wantOverwrites []int
		wantSkipped    int
	}{
		{"one key, both stay", []int{1, 2, 3},
			[]PrefixConflict{incoming(2, 1), incoming(1, 2)}, map[int]bool{},
			[]int{3}, nil, 2},
		{"approved live note at the shared key stays", []int{1, 2, 3},
			[]PrefixConflict{incoming(2, 1), incoming(1, 2), at(10, 1), at(10, 2)}, map[int]bool{10: true},
			[]int{3}, nil, 2},
		{"approved source under a third source's destination", []int{1, 2, 3},
			[]PrefixConflict{incoming(2, 1), incoming(1, 2), at(1, 3)}, map[int]bool{1: true},
			[]int{3}, []int{1}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			moving, overwrites, skipped := planPrefixMove(c.sources, c.conflicts, c.locked)
			var gotMoving, gotOverwrites []int
			for id, m := range moving {
				if m {
					gotMoving = append(gotMoving, id)
				}
			}
			sort.Ints(gotMoving)
			for _, o := range overwrites {
				gotOverwrites = append(gotOverwrites, o.id)
			}
			if !reflect.DeepEqual(gotMoving, c.wantMoving) || !reflect.DeepEqual(gotOverwrites, c.wantOverwrites) || skipped != c.wantSkipped {
				t.Fatalf("moving %v, overwrites %v, skipped %d; want %v, %v, %d",
					gotMoving, gotOverwrites, skipped, c.wantMoving, c.wantOverwrites, c.wantSkipped)
			}
		})
	}
}
