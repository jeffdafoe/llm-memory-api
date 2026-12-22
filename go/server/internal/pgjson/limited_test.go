package pgjson

import (
	"context"
	"errors"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// An error that Postgres sends after the last row QueryLimited keeps, while
// Close reads the rest off the connection, is still an error.
func TestQueryLimitedReportsAnErrorAfterTheCut(t *testing.T) {
	mock := testutil.NewMock(t)
	lost := errors.New("connection lost")
	mock.ExpectQuery("SELECT").WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow("1").AddRow("2").CloseError(lost))
	if rows, cut, err := QueryLimited(context.Background(), mock, Limits{Rows: 1}, "SELECT id"); !errors.Is(err, lost) {
		t.Errorf("%d rows, cut %v, err %v", len(rows), cut, err)
	}
}
