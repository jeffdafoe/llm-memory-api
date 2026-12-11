package notes

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// A substring grep binds the pattern with LIKE's wildcards escaped, and the
// limit capped at grepMaxLimit (LLM-1284).
func TestGrepEscapesAndCapsTheLimit(t *testing.T) {
	for limit, want := range map[string]jsutil.Number{"": jsutil.Num(20), "5": jsutil.Num(5), "100": jsutil.Num(100), "100000": jsutil.Num(100)} {
		mock := testutil.NewMock(t)
		s := &Service{DB: mock}
		mock.ExpectQuery("FROM documents").WithArgs("ns", `%50\% off a\_b c\\d%`, want).
			WillReturnRows(pgxmock.NewRows([]string{"id", "namespace", "slug", "title", "content", "updated_at"}))
		var raw json.RawMessage
		if limit != "" {
			raw = json.RawMessage(limit)
		}
		if _, err := s.Grep(context.Background(), GrepInput{Pattern: `50% off a_b c\d`, Namespace: "ns", Limit: raw}); err != nil {
			t.Fatalf("limit %q: %v", limit, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("limit %q: %v", limit, err)
		}
	}
}
