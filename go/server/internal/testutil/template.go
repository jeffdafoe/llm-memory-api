package testutil

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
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
// and the day, so a template is never more than a day old. Nothing connects
// to a template once it has its name: Postgres copies only a database that
// has no connections.

const (
	templatePrefix = "scratch_tpl_"

	// templateLock is the advisory lock a process holds while it makes a
	// template, so that two do not make the same one. Any fixed number does.
	templateLock = 1468
)

// schemaFile matches the first line of a part that RealSchema read from a
// file. TextEmbeddings keeps that line.
var schemaFile = regexp.MustCompile(`^-- \S+\.sql\n`)

// splitSchema cuts schema into the leading parts that are schema files, which
// a template holds, and the rest: a test's own parts, which ScratchDB runs in
// each copy. So a time that a test's own part takes from NOW() is always new.
func splitSchema(schema []string) (files, own []string) {
	n := 0
	for n < len(schema) && schemaFile.MatchString(schema[n]) {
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
	return fmt.Sprintf("%s%s_%x", templatePrefix, now.UTC().Format("20060102"), h.Sum(nil)[:8])
}

// createFromTemplate creates the database name as a copy of the template with
// these files, and makes the template first when the server does not have it.
// admin is a connection to the server's own database, url its address.
func createFromTemplate(t *testing.T, ctx context.Context, admin *pgx.Conn, url, name, createOptions string, files []string) {
	t.Helper()
	// More than one try, because at midnight another process can drop the
	// template between makeTemplate and the copy.
	for try := 0; ; try++ {
		template := templateName(time.Now(), createOptions, files)
		_, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE "+template)
		if err == nil {
			return
		}
		// 3D000, invalid_catalog_name: there is no such template.
		var pgErr *pgconn.PgError
		if try == 3 || !errors.As(err, &pgErr) || pgErr.Code != "3D000" {
			t.Fatalf("testutil: copy the template database: %v", err)
		}
		if err := makeTemplate(ctx, admin, url, template, createOptions, files); err != nil {
			t.Fatalf("testutil: make the template database: %v", err)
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
		return err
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
	dropOldTemplates(ctx, admin, template)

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

// dropOldTemplates drops the templates of other days, which nothing else
// would do on a server that stays up. One that is being copied right now
// refuses the drop, and goes another day. template is a name of this day.
func dropOldTemplates(ctx context.Context, admin *pgx.Conn, template string) {
	today := template[:len(templatePrefix)+len("20060102")]
	rows, err := admin.Query(ctx,
		"SELECT datname FROM pg_database WHERE starts_with(datname, $1) AND NOT starts_with(datname, $2)", templatePrefix, today)
	if err != nil {
		return
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return
	}
	for _, name := range names {
		admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name)
	}
}
