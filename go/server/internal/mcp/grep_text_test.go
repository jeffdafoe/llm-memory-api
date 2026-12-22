package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The grep tool says first when the answer is not the whole answer
// (LLM-1437); a full answer reads as it always did.
func TestGrepToolSaysWhenItStoppedEarly(t *testing.T) {
	grep := func(contents ...string) string {
		t.Helper()
		mock := testutil.NewMock(t)
		rows := pgxmock.NewRows([]string{"id", "namespace", "slug", "title", "content", "updated_at"})
		for _, content := range contents {
			title := "Pond"
			rows.AddRow(1, "owner", "notes/pond", &title, content, nil)
		}
		mock.ExpectQuery("FROM documents").WithArgs("owner", "%heron%", pgxmock.AnyArg()).WillReturnRows(rows)
		s := &Server{DB: mock, Notes: &notes.Service{DB: mock}, Namespaces: &permissions.Namespaces{DB: mock}}
		out, err := s.grep(context.Background(), argsOf(t, `{"pattern":"heron"}`), caller{agent: "owner", namespace: "owner"})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const full = "[owner] notes/pond — Pond (1 match)\n>    1: heron"
	if got := grep("heron"); got != full {
		t.Errorf("full answer: %q", got)
	}
	got := grep("heron", strings.Repeat("x", 9<<20))
	if !strings.HasPrefix(got, "INCOMPLETE:") || !strings.HasSuffix(got, "\n\n"+full) {
		t.Errorf("cut answer: %.400q", got)
	}
}
