package db_test

import (
	"context"
	"net/url"
	"os"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// Every pooled connection has the session limits, and DATABASE_URL can change
// one. The domain stands in for pgvector's type, which Open looks up and the
// test server may not have.
func TestOpenSetsTheSessionLimits(t *testing.T) {
	ctx := context.Background()
	scratch := testutil.ScratchDB(t, "CREATE DOMAIN vector AS text")
	u, err := url.Parse(os.Getenv(testutil.PGURLVar))
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + scratch.Config().ConnConfig.Database

	check := func(name, want string) {
		t.Helper()
		pool, err := db.Open(ctx, u.String())
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		var got string
		if err := pool.QueryRow(ctx, "SELECT current_setting($1)", name).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s = %s, want %s", name, got, want)
		}
	}
	check("statement_timeout", "5min")
	check("idle_in_transaction_session_timeout", "2min")
	query := u.Query()
	query.Set("statement_timeout", "10min")
	u.RawQuery = query.Encode()
	check("statement_timeout", "10min")
	check("idle_in_transaction_session_timeout", "2min")
}
