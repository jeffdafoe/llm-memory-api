package testutil

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// template.go — the databases that ScratchDB copies. Loading the production
// schema took more time than any other step of a scratch database, some 800
// times in one run of the tests (LLM-1468). So the schema files are loaded
// once, into a template database, and each test gets a copy, which Postgres
// makes about as fast as an empty database.
//
// A template is shared by all test processes on the server. Its name holds a
// hash of what was loaded, so a new or changed migration gets a new template,
// and the day (UTC), so a template is never used for more than a day. What a
// file sets for the database itself, not for something in it (ALTER DATABASE),
// would not be in a copy; TestTemplateCanHoldTheSchema refuses it. Nothing
// connects to a template once it has its name: Postgres copies only a
// database that has no connections.

const (
	templatePrefix = "scratch_tpl_"
	templateDay    = "20060102" // year, month, day, in Go's form of a date layout

	// templateLock is the advisory lock a process holds while it makes a
	// template, so that two do not make the same one. Any fixed number does.
	templateLock = 1468

	// templateTimeout is the longest that making a template may take, with
	// the wait for another process that makes one. It is a few seconds of
	// work on a slow PC.
	templateTimeout = 2 * time.Minute
)

// templateClock gives the day for a template's name. A variable so that a
// test can hold it still.
var templateClock = time.Now

// schemaFiles holds the text of each part that RealSchema read from a file and
// TextEmbeddings changed: the parts a template may hold. A sync.Map is a map
// that parallel tests can use at the same time.
var schemaFiles sync.Map

func markSchemaFile(part string) { schemaFiles.Store(part, true) }

func isSchemaFile(part string) bool {
	_, marked := schemaFiles.Load(part)
	return marked
}

// splitSchema cuts schema into the leading parts that are schema files, which
// a template holds, and the rest: a test's own parts, which ScratchDB runs in
// each copy. So a time that a test's own part takes from NOW() is always new.
func splitSchema(schema []string) (files, own []string) {
	n := 0
	for n < len(schema) && isSchemaFile(schema[n]) {
		n++
	}
	return schema[:n], schema[n:]
}

// templateName is the name of the template with these files, made with these
// options of CREATE DATABASE, on the day of now.
func templateName(now time.Time, createOptions string, files []string) string {
	h := sha256.New()
	// %q quotes each text, so two different lists never read the same.
	fmt.Fprintf(h, "%q %q", createOptions, files)
	return fmt.Sprintf("%s%s_%x", templatePrefix, now.UTC().Format(templateDay), h.Sum(nil)[:8])
}

// createFromTemplate creates the database name as a copy of the template with
// these files, and makes the template first when the server does not have it.
// admin is a connection to the server's own database, url its address.
func createFromTemplate(t *testing.T, ctx context.Context, admin *pgx.Conn, url, name, createOptions string, files []string) {
	t.Helper()
	// More than one try, because at midnight another process can drop the
	// template between makeTemplate and the copy.
	for try := 0; ; try++ {
		template := templateName(templateClock(), createOptions, files)
		_, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE "+template)
		if err == nil {
			return
		}
		// 3D000, invalid_catalog_name: there is no such template.
		var pgErr *pgconn.PgError
		if try == 3 || !errors.As(err, &pgErr) || pgErr.Code != "3D000" {
			t.Fatalf("testutil: copy the template database: %v", err)
		}
		// When the time is up, pgx closes the connection, which also gives
		// up the wait for the lock.
		makeCtx, cancel := context.WithTimeout(ctx, templateTimeout)
		err = makeTemplate(makeCtx, admin, url, template, createOptions, files)
		cancel()
		if err != nil {
			t.Fatalf("testutil: make the template database %s: %v", template, err)
		}
	}
}

// makeTemplate creates the database template and loads files into it, unless
// another process just did. It works under another name until the load is
// done, so a template that exists is complete, also after a process was
// stopped halfway.
func makeTemplate(ctx context.Context, admin *pgx.Conn, url, template, createOptions string, files []string) (err error) {
	exec := func(conn *pgx.Conn, sql string) {
		// After a first error the later steps do nothing.
		if err == nil {
			_, err = conn.Exec(ctx, sql)
		}
	}
	exec(admin, fmt.Sprintf("SELECT pg_advisory_lock(%d)", templateLock))
	if err != nil {
		return fmt.Errorf("wait for the lock: %w", err)
	}
	// The lock belongs to the connection, and every other process waits for
	// it, so it is given back on every way out.
	defer admin.Exec(ctx, fmt.Sprintf("SELECT pg_advisory_unlock(%d)", templateLock))

	var exists bool
	if err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", template).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	dropOldTemplates(ctx, admin, templateClock())

	loading := template + "_loading"
	exec(admin, "DROP DATABASE IF EXISTS "+loading+" WITH (FORCE)")
	exec(admin, "CREATE DATABASE "+loading+createOptions)
	if err != nil {
		return err
	}
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return err
	}
	cfg.Database = loading
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	for i, file := range files {
		if _, err := conn.Exec(ctx, file); err != nil {
			conn.Close(ctx)
			return fmt.Errorf("schema part %d (%s): %w", i+1, firstLine(file), err)
		}
	}
	// Postgres renames only a database that has no connections.
	conn.Close(ctx)
	exec(admin, "ALTER DATABASE "+loading+" RENAME TO "+template)
	return err
}

// dropOldTemplates drops the templates from before yesterday, which nothing
// else would do on a server that stays up. Those of yesterday stay, because
// just after midnight another process may still copy one.
func dropOldTemplates(ctx context.Context, admin *pgx.Conn, now time.Time) {
	yesterday := templatePrefix + now.UTC().AddDate(0, 0, -1).Format(templateDay)
	// The pattern is the whole form of a name, also of one half loaded, so
	// that nothing else is ever dropped. COLLATE "C" compares by byte.
	rows, err := admin.Query(ctx, `SELECT datname::text FROM pg_database
	    WHERE datname ~ ('^' || $1 || '[0-9]{8}_[0-9a-f]{16}(_loading)?$') AND datname::text < $2 COLLATE "C"`, templatePrefix, yesterday)
	if err != nil {
		return
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return
	}
	for _, name := range names {
		admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize())
	}
}
