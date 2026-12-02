package auth

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These tests run the /mcp middleware against a real Postgres with the
// production schema (LLM-1113): what they check is which account an MCP
// OAuth bearer token lands on after the account that got it is deleted and
// a new account registers the same name.

type noEvents struct{}

func (noEvents) Broadcast(string, any) {}

func dbMCPAuth(t *testing.T, pool *pgxpool.Pool) *MCPAuth {
	t.Helper()
	store := config.NewStore()
	store.Set("mcp_oauth_bearer_secret", "test-secret")
	store.Set("signup_funnel_since", "2026-10-01T00:00:00Z")
	return &MCPAuth{
		DB:      pool,
		Config:  store,
		APIKeys: &APIKeys{DB: pool},
		Events:  noEvents{},
		BaseURL: "https://memory.example.org",
	}
}

// insertActor registers an account as every insert path does since
// LLM-1113: the column default gives it a salt.
func insertActor(t *testing.T, pool *pgxpool.Pool, name string) int {
	t.Helper()
	var id int
	if err := pool.QueryRow(context.Background(), "INSERT INTO actors (name) VALUES ($1) RETURNING id", name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// insertLegacyActor is an account that existed before LLM-1113: the
// migration left its oauth_salt NULL.
func insertLegacyActor(t *testing.T, pool *pgxpool.Pool, name string) int {
	t.Helper()
	var id int
	if err := pool.QueryRow(context.Background(), "INSERT INTO actors (name, oauth_salt) VALUES ($1, NULL) RETURNING id", name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// tokenOf is the token the account got from /oauth/token: HMACToken with
// its name and salt as stored.
func tokenOf(t *testing.T, pool *pgxpool.Pool, id int) string {
	t.Helper()
	var name, salt string
	if err := pool.QueryRow(context.Background(), "SELECT name, COALESCE(oauth_salt, '') FROM actors WHERE id = $1", id).Scan(&name, &salt); err != nil {
		t.Fatal(err)
	}
	return HMACToken("test-secret", name, salt)
}

func deleteActor(t *testing.T, pool *pgxpool.Pool, id int) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), "DELETE FROM actors WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
}

// Every token format (an account from before LLM-1113 with a NULL salt, or a
// newer one with a salt) against every account state.
func TestMCPTokenAfterAccountDeleteAndNameReuse(t *testing.T) {
	type state int
	const (
		live state = iota
		deleted
		reused
	)
	cases := []struct {
		label  string
		legacy bool
		state  state
		// wantBody is the 401 body; "" means the request is accepted as A.
		wantBody string
	}{
		{"NULL salt, live", true, live, ""},
		{"NULL salt, deleted", true, deleted, `{"error":"invalid_token","error_description":"Agent not found in actors"}`},
		{"NULL salt, deleted and name reused", true, reused, `{"error":"invalid_token","error_description":"Invalid token or API key"}`},
		{"salted, live", false, live, ""},
		{"salted, deleted", false, deleted, `{"error":"invalid_token","error_description":"Invalid token or API key"}`},
		{"salted, deleted and name reused", false, reused, `{"error":"invalid_token","error_description":"Invalid token or API key"}`},
	}
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	m := dbMCPAuth(t, pool)
	for i, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			name := "nora" + string(rune('a'+i))
			var a int
			if c.legacy {
				a = insertLegacyActor(t, pool, name)
			} else {
				a = insertActor(t, pool, name)
			}
			token := tokenOf(t, pool, a)
			b := 0
			if c.state != live {
				deleteActor(t, pool, a)
			}
			if c.state == reused {
				b = insertActor(t, pool, name)
			}

			rec, st, reached := serveMCP(m, mcpRequest("Bearer "+token))
			if c.wantBody == "" {
				if !reached || st.MCPActorID != a || st.MCPAgent != name {
					t.Fatalf("want accepted as %d: reached=%v code=%d body=%s", a, reached, rec.Code, rec.Body.String())
				}
				return
			}
			if reached || rec.Code != http.StatusUnauthorized || rec.Body.String() != c.wantBody {
				t.Fatalf("want 401 %s: reached=%v code=%d body=%s", c.wantBody, reached, rec.Code, rec.Body.String())
			}
			if c.state == reused {
				// The new holder's own token works, as the new holder.
				_, st, reached := serveMCP(m, mcpRequest("Bearer "+tokenOf(t, pool, b)))
				if !reached || st.MCPActorID != b {
					t.Fatalf("B's own token: reached=%v state=%+v", reached, st)
				}
			}
		})
	}
}

// Two accounts that registered the same name one after the other get
// different tokens, so neither can stand in for the other.
func TestMCPTokenDiffersPerAccountForOneName(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	a := insertActor(t, pool, "nora")
	first := tokenOf(t, pool, a)
	deleteActor(t, pool, a)
	b := insertActor(t, pool, "nora")
	if second := tokenOf(t, pool, b); second == first {
		t.Fatalf("both accounts got %s", first)
	}
}
