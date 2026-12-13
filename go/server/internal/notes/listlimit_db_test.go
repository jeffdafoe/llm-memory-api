package notes

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// manyNotes is a scratch database whose namespace "owner" holds 600 notes,
// more than ListMaxLimit.
func manyNotes(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	if _, err := pool.Exec(context.Background(), `INSERT INTO actors (name) VALUES ('owner');
        INSERT INTO documents (namespace, slug, content)
        SELECT 'owner', 'notes/n' || i, 'body ' || i FROM generate_series(1, 600) AS i`); err != nil {
		t.Fatal(err)
	}
	return pool
}

// REST documents/list caps the client's limit at ListMaxLimit (LLM-1313).
func TestListRouteCapsTheLimit(t *testing.T) {
	pool := manyNotes(t)
	rt := &Routes{Service: &Service{DB: pool}, Namespaces: &permissions.Namespaces{DB: pool}}
	list := func(body string) int {
		t.Helper()
		r := httpapi.WithStateValue(httptest.NewRequest("POST", "/v1/documents/list", nil),
			&httpapi.State{AuthenticatedAgent: "owner", Body: json.RawMessage(body)})
		rec := httptest.NewRecorder()
		if err := rt.list(rec, r); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		var res struct {
			Notes []json.RawMessage `json:"notes"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return len(res.Notes)
	}
	cases := map[string]int{
		`{"namespace":"owner"}`:                                       50,
		`{"namespace":"owner","limit":10}`:                            10,
		`{"namespace":"owner","limit":500}`:                           500,
		`{"namespace":"owner","limit":100000}`:                        ListMaxLimit,
		`{"namespace":"owner","limit":"100000"}`:                      ListMaxLimit,
		`{"namespace":"owner","limit":100000,"include_deleted":true}`: ListMaxLimit,
		// The offset still pages past the cap.
		`{"namespace":"owner","limit":100000,"offset":500}`: 100,
	}
	for body, want := range cases {
		if got := list(body); got != want {
			t.Errorf("%s: %d notes, want %d", body, got, want)
		}
	}
}
