package permissions

import (
	"context"
	"strings"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// Only a superadmin may add a dream-* expertise tag (LLM-1286); one the
// target already carries may stay, and other tags need no check.
func TestCheckExpertiseChange(t *testing.T) {
	ctx := context.Background()
	expectCurrent := func(mock pgxmock.PgxPoolIface, target int, current any) {
		mock.ExpectQuery(`SELECT expertise::text FROM actors WHERE id = \$1`).WithArgs(target).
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
	refused := func(t *testing.T, err error) {
		t.Helper()
		status, code := apierr.StatusAndCode(err)
		if status != 403 || code != "FORBIDDEN" || !strings.Contains(err.Error(), "dream-sim") {
			t.Fatalf("got %d %s %v, want a 403 naming the tag", status, code, err)
		}
	}

	t.Run("no reserved tag needs no query", func(t *testing.T) {
		mock := testutil.NewMock(t)
		if err := CheckExpertiseChange(ctx, mock, &Admin{DB: mock}, 4, 4, []string{"go", "dreams", "sim-dream"}); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("an agent claiming a tag for itself is refused", func(t *testing.T) {
		mock := testutil.NewMock(t)
		str := `["go"]`
		expectCurrent(mock, 4, &str)
		expectGrants(mock, 4, false)
		refused(t, CheckExpertiseChange(ctx, mock, &Admin{DB: mock}, 4, 4, []string{"go", "dream-sim"}))
	})
	t.Run("an owner tagging its agent is refused", func(t *testing.T) {
		mock := testutil.NewMock(t)
		expectCurrent(mock, 9, nil)
		expectGrants(mock, 4, false)
		refused(t, CheckExpertiseChange(ctx, mock, &Admin{DB: mock}, 4, 9, []string{"dream-sim"}))
	})
	t.Run("no admin wired is refused", func(t *testing.T) {
		mock := testutil.NewMock(t)
		str := `[]`
		expectCurrent(mock, 4, &str)
		refused(t, CheckExpertiseChange(ctx, mock, nil, 4, 4, []string{"dream-sim"}))
	})
	t.Run("a superadmin may set it", func(t *testing.T) {
		mock := testutil.NewMock(t)
		str := `[]`
		expectCurrent(mock, 9, &str)
		expectGrants(mock, 1, true)
		if err := CheckExpertiseChange(ctx, mock, &Admin{DB: mock}, 1, 9, []string{"dream-sim"}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a tag already held may stay", func(t *testing.T) {
		mock := testutil.NewMock(t)
		str := `["dream-sim", "go"]`
		expectCurrent(mock, 9, &str)
		if err := CheckExpertiseChange(ctx, mock, &Admin{DB: mock}, 4, 9, []string{"dream-sim", "rust"}); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}
