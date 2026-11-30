package notes

import (
	"context"
	"errors"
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

func TestMovePrefixMovesEverythingInOneTransaction(t *testing.T) {
	mock := testutil.NewMock(t)
	mock.MatchExpectationsInOrder(true)
	mock.ExpectQuery(`SELECT LOWER\(\$1\) = LOWER\(\$2\)`).WithArgs("a_b/", "c/").
		WillReturnRows(pgxmock.NewRows([]string{"same", "nested"}).AddRow(false, false))
	mock.ExpectBegin()
	expectPrefixSources(mock, "ns", "a_b/", "c/", `a\_b/`, [2]string{"a_b/x", "c/x"}, [2]string{"A_B/Y", "c/Y"})
	mock.ExpectQuery(`SELECT d.id, d.slug, d.title, m.source_id`).WithArgs("ns", []int{1, 2}, []string{"c/x", "c/Y"}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "slug", "title", "source_id"}))
	mock.ExpectExec(`SET source_file = x.dest`).WithArgs("ns", "a_b/", "c/", `a\_b/`, []string{"a_b/x", "A_B/Y"}, []string{"c/x", "c/Y"}).WillReturnResult(pgxmock.NewResult("UPDATE", 5))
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
// soft-deleted by id.
func TestMovePrefixOverwritesListedConflictsAndSkipsTheRest(t *testing.T) {
	mock := testutil.NewMock(t)
	mock.MatchExpectationsInOrder(true)
	mock.ExpectQuery(`SELECT LOWER\(\$1\) = LOWER\(\$2\)`).WithArgs("a/", "b/").
		WillReturnRows(pgxmock.NewRows([]string{"same", "nested"}).AddRow(false, false))
	mock.ExpectBegin()
	expectPrefixSources(mock, "ns", "a/", "b/", "a/", [2]string{"a/keep", "b/keep"}, [2]string{"a/over", "b/over"}, [2]string{"a/z", "b/z"})
	mock.ExpectQuery(`SELECT id FROM documents[\s\S]*FOR UPDATE`).WithArgs("ns", []string{"B/Over"}, []string{"b/keep", "b/over", "b/z"}).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(20))
	keepTitle, overTitle := "T keep", "T over"
	mock.ExpectQuery(`SELECT d.id, d.slug, d.title, m.source_id`).WithArgs("ns", []int{1, 2, 3}, []string{"b/keep", "b/over", "b/z"}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "slug", "title", "source_id"}).AddRow(10, "b/keep", &keepTitle, 1).AddRow(20, "b/over", &overTitle, 2))
	mock.ExpectExec(`UPDATE documents SET deleted_at = NOW\(\)\s+WHERE id = ANY\(\$1\)`).WithArgs([]int{20}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectExec(`DELETE FROM memory_chunks`).WithArgs("ns", []string{"b/over"}).WillReturnResult(pgxmock.NewResult("DELETE", 1))
	mock.ExpectExec(`SET source_file = x.dest`).WithArgs("ns", "a/", "b/", "a/", []string{"a/over", "a/z"}, []string{"b/over", "b/z"}).WillReturnResult(pgxmock.NewResult("UPDATE", 2))
	mock.ExpectExec(`SET slug = m.new_slug, updated_at`).WithArgs([]int{2, 3}, []string{"b/over", "b/z"}).WillReturnResult(pgxmock.NewResult("UPDATE", 2))
	mock.ExpectExec(`UPDATE note_synchronization src`).WithArgs("ns", []string{"a/over", "a/z"}, []string{"b/over", "b/z"}).WillReturnResult(pgxmock.NewResult("UPDATE", 1))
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
	expectPrefixSources(mock, "ns", "a/", "", "a/", [2]string{"a/x", "x"})
	mock.ExpectQuery(`SELECT d.id, d.slug, d.title, m.source_id`).WithArgs("ns", []int{1}, []string{"x"}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "slug", "title", "source_id"}))
	mock.ExpectExec(`SET source_file = x.dest`).WithArgs("ns", "a/", "", "a/", []string{"a/x"}, []string{"x"}).WillReturnError(errors.New("connection reset"))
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
