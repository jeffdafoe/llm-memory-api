package notes

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// A grep over more note text than its budget reads the newest notes, says
// that it stopped, and the greps after it still work (LLM-1437).
// testutil.ScratchDB says when this runs.
func TestGrepByteBudgetInPostgres(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO actors (name) VALUES ('owner');
        INSERT INTO documents (namespace, slug, content, updated_at)
        SELECT 'owner', 'notes/n' || i, 'heron' || chr(10) || repeat('x', 500 * 1024 - 6), NOW() - i * INTERVAL '1 minute'
        FROM generate_series(1, 40) AS i`); err != nil {
		t.Fatal(err)
	}
	s := &Service{DB: pool}
	for i := 0; i < 3; i++ {
		got, err := s.Grep(ctx, GrepInput{Pattern: "heron", Namespace: "owner", Limit: json.RawMessage("100000")})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Results) != 16 || got.Results[0].Slug != "notes/n1" || !got.Truncated {
			t.Fatalf("%d notes, truncated %v; want 16, true", len(got.Results), got.Truncated)
		}
	}
	got, err := s.Grep(ctx, GrepInput{Pattern: "heron", Namespace: "owner", Limit: json.RawMessage("5")})
	if err != nil || len(got.Results) != 5 || got.Truncated {
		t.Errorf("%d notes, truncated %v, err %v; want 5, false", len(got.Results), got.Truncated, err)
	}
}
