package actors

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These tests run the LLM-1113 migration and the OAuthHolder reads against a
// real Postgres with the production schema. testutil.ScratchDB says when
// they run.

const saltMigration = "LLM-1113-actor-oauth-salt_up.sql"

// The migration leaves the accounts that exist when it runs with a NULL
// salt, so their tokens do not change and nobody reconnects; every account
// inserted after it gets a salt of its own from the column default.
func TestOAuthSaltMigrationKeepsExistingAccounts(t *testing.T) {
	parts := testutil.RealSchema(t)
	at := -1
	for i, p := range parts {
		if strings.HasPrefix(p, "-- "+saltMigration+"\n") {
			at = i
		}
	}
	if at == -1 {
		t.Fatalf("%s not in RealSchema", saltMigration)
	}
	// An account that exists before the migration runs.
	schema := append([]string{}, parts[:at]...)
	schema = append(schema, "INSERT INTO actors (name) VALUES ('before')")
	schema = append(schema, parts[at:]...)
	pool := testutil.ScratchDB(t, schema...)
	ctx := context.Background()

	if _, err := pool.Exec(ctx, "INSERT INTO actors (name) VALUES ('after1'), ('after2')"); err != nil {
		t.Fatal(err)
	}
	holders := map[string]OAuthHolder{}
	for _, name := range []string{"before", "after1", "after2"} {
		h, found, err := OAuthHolderByName(ctx, pool, name)
		if err != nil || !found {
			t.Fatalf("%s: %v %v", name, found, err)
		}
		holders[name] = h
	}
	// The stored value, not the COALESCE the reader applies.
	var beforeIsNull bool
	if err := pool.QueryRow(ctx, "SELECT oauth_salt IS NULL FROM actors WHERE name = 'before'").Scan(&beforeIsNull); err != nil {
		t.Fatal(err)
	}
	if !beforeIsNull || holders["before"].Salt != "" {
		t.Fatalf("existing account got salt %q", holders["before"].Salt)
	}
	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for _, name := range []string{"after1", "after2"} {
		if !hex32.MatchString(holders[name].Salt) {
			t.Fatalf("%s salt %q", name, holders[name].Salt)
		}
	}
	if holders["after1"].Salt == holders["after2"].Salt {
		t.Fatalf("two accounts share salt %s", holders["after1"].Salt)
	}

	// By id: the same row; a deleted id is not found.
	byID, found, err := OAuthHolderByID(ctx, pool, holders["after1"].ID)
	if err != nil || !found || byID != holders["after1"] {
		t.Fatalf("by id: %+v %v %v", byID, found, err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM actors WHERE id = $1", byID.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := OAuthHolderByID(ctx, pool, byID.ID); err != nil || found {
		t.Fatalf("deleted id: found=%v err=%v", found, err)
	}
}

// The down migration removes the column.
func TestOAuthSaltDownMigration(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	ctx := context.Background()
	down, err := os.ReadFile(filepath.Join(migrationsDir(t), strings.Replace(saltMigration, "_up.sql", "_down.sql", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM information_schema.columns WHERE table_name = 'actors' AND column_name = 'oauth_salt'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("oauth_salt still there after the down migration")
	}
}

// migrationsDir is the repository's migrations folder, found upward from the
// package directory as testutil finds it.
func migrationsDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		path := filepath.Join(dir, "migrations")
		if _, err := os.Stat(filepath.Join(path, saltMigration)); err == nil {
			return path
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("migrations folder not found")
		}
		dir = parent
	}
}
