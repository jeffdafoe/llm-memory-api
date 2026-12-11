package permissions

import (
	"context"
	"strings"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

func TestHasReservedExpertise(t *testing.T) {
	if HasReservedExpertise([]string{"go", "dreams", "sim-dream"}) {
		t.Error("no reserved tag reported as reserved")
	}
	if !HasReservedExpertise([]string{"go", "dream-sim"}) {
		t.Error("dream-sim not reserved")
	}
}

// Only a superadmin may add a dream-* expertise tag (LLM-1286); one the
// target already holds may stay. The check reads the list under the row
// lock, in the transaction that writes it.
func TestSaveReservedExpertise(t *testing.T) {
	ctx := context.Background()
	lockCurrent := func(mock pgxmock.PgxPoolIface, target int, current any) {
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT expertise::text FROM actors WHERE id = \$1 FOR UPDATE`).WithArgs(target).
			WillReturnRows(pgxmock.NewRows([]string{"expertise"}).AddRow(current))
	}
	expectGrants := func(mock pgxmock.PgxPoolIface, caller int, superadmin bool) {
		rows := pgxmock.NewRows([]string{"resource", "action"})
		if superadmin {
			rows.AddRow("*", "*")
		} else {
			rows.AddRow("agents", "write")
		}
		mock.ExpectQuery("FROM admin_permissions").WithArgs(caller).WillReturnRows(rows)
	}
	expectWrite := func(mock pgxmock.PgxPoolIface, stored string, target int) {
		mock.ExpectExec(`UPDATE actors SET expertise = \$1 WHERE id = \$2`).WithArgs(stored, target).
			WillReturnResult(pgxmock.NewResult("UPDATE", 1))
		mock.ExpectCommit()
	}
	refused := func(t *testing.T, mock pgxmock.PgxPoolIface, err error) {
		t.Helper()
		status, code := apierr.StatusAndCode(err)
		if status != 403 || code != "FORBIDDEN" || !strings.Contains(err.Error(), "dream-sim") {
			t.Fatalf("got %d %s %v, want a 403 naming the tag", status, code, err)
		}
		// Nothing written: the transaction was rolled back.
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("an agent claiming a tag for itself is refused", func(t *testing.T) {
		mock := testutil.NewMock(t)
		str := `["go"]`
		expectGrants(mock, 4, false)
		lockCurrent(mock, 4, &str)
		mock.ExpectRollback()
		_, err := SaveReservedExpertise(ctx, mock, &Admin{DB: mock}, 4, 4, []string{"go", "dream-sim"}, `["go","dream-sim"]`)
		refused(t, mock, err)
	})
	t.Run("an owner tagging its agent is refused", func(t *testing.T) {
		mock := testutil.NewMock(t)
		expectGrants(mock, 4, false)
		lockCurrent(mock, 9, nil)
		mock.ExpectRollback()
		_, err := SaveReservedExpertise(ctx, mock, &Admin{DB: mock}, 4, 9, []string{"dream-sim"}, `["dream-sim"]`)
		refused(t, mock, err)
	})
	t.Run("no admin wired is refused", func(t *testing.T) {
		mock := testutil.NewMock(t)
		str := `[]`
		lockCurrent(mock, 4, &str)
		mock.ExpectRollback()
		_, err := SaveReservedExpertise(ctx, mock, nil, 4, 4, []string{"dream-sim"}, `["dream-sim"]`)
		refused(t, mock, err)
	})
	t.Run("a superadmin may set it", func(t *testing.T) {
		mock := testutil.NewMock(t)
		str := `[]`
		expectGrants(mock, 1, true)
		lockCurrent(mock, 9, &str)
		expectWrite(mock, `["dream-sim"]`, 9)
		found, err := SaveReservedExpertise(ctx, mock, &Admin{DB: mock}, 1, 9, []string{"dream-sim"}, `["dream-sim"]`)
		if err != nil || !found {
			t.Fatalf("found %v, err %v", found, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a tag already held may stay", func(t *testing.T) {
		mock := testutil.NewMock(t)
		str := `["dream-sim", "go"]`
		expectGrants(mock, 4, false)
		lockCurrent(mock, 9, &str)
		expectWrite(mock, `["dream-sim","rust"]`, 9)
		if _, err := SaveReservedExpertise(ctx, mock, &Admin{DB: mock}, 4, 9, []string{"dream-sim", "rust"}, `["dream-sim","rust"]`); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("no such actor", func(t *testing.T) {
		mock := testutil.NewMock(t)
		expectGrants(mock, 1, true)
		mock.ExpectBegin()
		mock.ExpectQuery(`FOR UPDATE`).WithArgs(77).WillReturnRows(pgxmock.NewRows([]string{"expertise"}))
		mock.ExpectRollback()
		found, err := SaveReservedExpertise(ctx, mock, &Admin{DB: mock}, 1, 77, []string{"dream-sim"}, `["dream-sim"]`)
		if err != nil || found {
			t.Fatalf("found %v, err %v; want not found", found, err)
		}
	})
}
