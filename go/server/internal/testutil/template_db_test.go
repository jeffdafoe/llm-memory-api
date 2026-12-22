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

// newSchemaFile is a schema file that no template holds yet.
func newSchemaFile() string {
	file := fmt.Sprintf("-- test_up.sql\nCREATE TABLE things (n int); -- %d", rand.Uint64())
	markSchemaFile(file)
	return file
}

// holdTheDay keeps the templates' clock still, so that midnight cannot come
// between two steps of a test.
func holdTheDay(t *testing.T) {
	now := time.Now().UTC()
	templateClock = func() time.Time { return now }
	t.Cleanup(func() { templateClock = time.Now })
}

func queryInt(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// What one test writes is not in the next one's database, and the parts of
// its own run in each.
func TestScratchDBsFromOneTemplateAreApart(t *testing.T) {
	file := newSchemaFile()
	for i := 0; i < 2; i++ {
		pool := ScratchDB(t, file, "INSERT INTO things VALUES (1)")
		if n := queryInt(t, pool, "SELECT count(*) FROM things"); n != 1 {
			t.Fatalf("database %d starts with %d rows", i, n)
		}
		if _, err := pool.Exec(context.Background(), "INSERT INTO things VALUES (2)"); err != nil {
			t.Fatal(err)
		}
	}
}

// Tests that need the same new template at the same time all get a copy, and
// the template is made once.
func TestScratchDBTemplateIsMadeOnce(t *testing.T) {
	holdTheDay(t)
	file := newSchemaFile()
	t.Run("at once", func(t *testing.T) {
		for i := 0; i < 6; i++ {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				// Parallel subtests run together once this function returns,
				// and the outer t.Run waits for all of them.
				t.Parallel()
				queryInt(t, ScratchDB(t, file), "SELECT count(*) FROM things")
			})
		}
	})
	pool := ScratchDB(t, file)
	name := templateName(templateClock(), "", []string{file})
	if n := queryInt(t, pool, "SELECT count(*) FROM pg_database WHERE starts_with(datname, $1)", name); n != 1 {
		t.Fatalf("%d databases named %s", n, name)
	}
}

// An ICU database comes from a template of its own, with its collation.
func TestScratchDBICUKeepsItsCollation(t *testing.T) {
	file := newSchemaFile()
	lower := func(pool *pgxpool.Pool) (got string) {
		if err := pool.QueryRow(context.Background(), "SELECT lower('I')").Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	// Turkish has a small i without a dot.
	if got := lower(ScratchDBICU(t, "tr-TR", file)); got != "ı" {
		t.Errorf("tr-TR: %q", got)
	}
	if got := lower(ScratchDB(t, file)); got != "i" {
		t.Errorf("default: %q", got)
	}
}

// A template from before yesterday goes when a new one is made; yesterday's
// stays. One that a stopped process left half loaded is not used.
func TestOldTemplatesAreDropped(t *testing.T) {
	holdTheDay(t)
	file := newSchemaFile()
	pool := ScratchDB(t, "SELECT 1")
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, os.Getenv(PGURLVar))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	old := templateName(templateClock().AddDate(0, 0, -3), "", []string{file})
	yesterday := templateName(templateClock().AddDate(0, 0, -1), "", []string{file})
	halfway := templateName(templateClock(), "", []string{file}) + "_loading"
	defer admin.Exec(ctx, "DROP DATABASE IF EXISTS "+yesterday)
	for _, name := range []string{old, yesterday, halfway} {
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
			t.Fatal(err)
		}
	}
	queryInt(t, ScratchDB(t, file), "SELECT count(*) FROM things")
	if n := queryInt(t, pool, "SELECT count(*) FROM pg_database WHERE datname IN ($1, $2)", old, halfway); n != 0 {
		t.Errorf("%d of the two are left", n)
	}
	if n := queryInt(t, pool, "SELECT count(*) FROM pg_database WHERE datname = $1", yesterday); n != 1 {
		t.Error("yesterday's template was dropped")
	}
}

// A file that does not load names itself in the error, and leaves neither a
// template nor the lock behind.
func TestFailedTemplateLoad(t *testing.T) {
	if os.Getenv(PGURLVar) == "" {
		ScratchDB(t) // skips, or fails in CI
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, os.Getenv(PGURLVar))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	bad := []string{fmt.Sprintf("-- bad_up.sql\nSELECT nothing_%d()", rand.Uint64())}
	name := templateName(templateClock(), "", bad)
	if err := makeTemplate(ctx, admin, os.Getenv(PGURLVar), name, "", bad); err == nil || !strings.Contains(err.Error(), "bad_up.sql") {
		t.Errorf("error %v", err)
	}
	var exists, locked bool
	if err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks
	    WHERE locktype = 'advisory' AND objid = $1 AND pid = pg_backend_pid())`, templateLock).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	if exists || locked {
		t.Errorf("left behind: template %v, lock %v", exists, locked)
	}
}

// A process that cannot get the lock gives up when its time is up.
func TestTemplateLockWaitEnds(t *testing.T) {
	pool := ScratchDB(t, "SELECT 1")
	ctx := context.Background()
	var conns [2]*pgx.Conn
	for i := range conns {
		conn, err := pgx.Connect(ctx, os.Getenv(PGURLVar))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		conns[i] = conn
	}
	if _, err := conns[0].Exec(ctx, "SELECT pg_advisory_lock($1)", templateLock); err != nil {
		t.Fatal(err)
	}
	file := []string{newSchemaFile()}
	name := templateName(time.Now(), "", file)
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := makeTemplate(short, conns[1], os.Getenv(PGURLVar), name, "", file)
	if err == nil || !strings.Contains(err.Error(), "wait for the lock") {
		t.Errorf("error %v", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("gave up only after %v", took)
	}
	if n := queryInt(t, pool, "SELECT count(*) FROM pg_database WHERE datname = $1", name); n != 0 {
		t.Error("the template was made without the lock")
	}
}
