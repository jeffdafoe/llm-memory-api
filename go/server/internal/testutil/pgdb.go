package testutil

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGURLVar names the variable that points the real-Postgres tests at a
// server. Its role must be able to create databases: each test gets its own.
const PGURLVar = "TEST_PG_URL"

// ScratchDB returns a pool on a new database that is dropped when the test
// ends, with schema in it: each part ran in its own Exec, in order, so the
// statements of two parts never share a transaction. The leading parts that
// RealSchema read from files ran once, in a template database that this
// one is a copy of (template.go); the others run here. A part
// may hold many statements. Postgres runs a multi-statement part as one
// implicit transaction, unless the part has its own BEGIN/COMMIT; psql -f
// (CI and the deploy) commits each statement on its own instead. So a
// migration file that mixes CREATE INDEX CONCURRENTLY (not allowed in a
// transaction) with other statements would load in CI and fail here.
// These tests check lock behavior a mock cannot show. Without PGURLVar
// they skip, so `go test ./...` works on a box with no Postgres. In CI (GitHub Actions sets CI=true) they fail
// instead, because a skip there would hide the guarantee they exist to
// check.
func ScratchDB(t *testing.T, schema ...string) *pgxpool.Pool {
	t.Helper()
	return scratchDB(t, "", schema)
}

// ScratchDBICU is ScratchDB on a database whose default collation is the
// ICU locale given (for example "tr-TR"), for rules that depend on the
// collation, such as LOWER. The server must be built with ICU.
func ScratchDBICU(t *testing.T, icuLocale string, schema ...string) *pgxpool.Pool {
	t.Helper()
	return scratchDB(t, " TEMPLATE template0 LOCALE_PROVIDER icu ICU_LOCALE '"+icuLocale+"' LOCALE 'C.UTF-8'", schema)
}

func scratchDB(t *testing.T, createOptions string, schema []string) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv(PGURLVar)
	if url == "" {
		if os.Getenv("CI") == "true" {
			t.Fatalf("%s not set in CI", PGURLVar)
		}
		t.Skipf("%s not set", PGURLVar)
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	// Cleanups run last first, so the drop below still has the connection.
	t.Cleanup(func() { admin.Close(ctx) })
	// The name keeps parallel tests and packages apart: go test runs
	// packages as separate processes on the same server. The clock alone
	// collides on Windows, whose clock ticks far coarser than a
	// nanosecond, so a random part is added.
	name := fmt.Sprintf("scratch_%d_%d", time.Now().UnixNano(), rand.Uint32())
	files, own := splitSchema(schema)
	if len(files) > 0 {
		createFromTemplate(t, ctx, admin, url, name, createOptions, files)
	} else if _, err := admin.Exec(ctx, "CREATE DATABASE "+name+createOptions); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
	})
	for i, part := range own {
		// Exec with no arguments uses the simple query protocol, which
		// takes many statements in one string.
		if _, err := pool.Exec(ctx, part); err != nil {
			t.Fatalf("testutil: schema part %d (%s): %v", len(files)+i+1, firstLine(part), err)
		}
	}
	return pool
}

// firstLine is the first non-empty line of a schema part, which names it in
// an error. RealSchema starts each part with the file's name.
func firstLine(part string) string {
	for _, line := range strings.Split(part, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

// WaitBlocked returns once some session in the scratch database waits on a
// lock (a row lock or an advisory lock). It fails the test if done closes
// first: the statement that should have waited went through.
func WaitBlocked(t *testing.T, pool *pgxpool.Pool, done <-chan struct{}, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			t.Fatalf("%s did not wait for the lock", what)
		default:
		}
		var waiting int
		err := pool.QueryRow(context.Background(),
			"SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s neither waited nor finished", what)
}
