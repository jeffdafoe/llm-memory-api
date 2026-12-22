package testutil

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// RealSchema is the schema production runs, made loadable for ScratchDB:
// migrations/schema.sql (the baseline) and then every migrations/*_up.sql
// after it, in byte order of the file name, one part per file. The CI
// install job (LC_ALL=C sort) applies them in that order, and the deploy
// (infrastructure/tasks/run-migrations.yml) in the order of Ansible's sort
// filter, which ignores case; TestMigrationOrderIgnoresCase checks that the
// two orders agree. CI and the deploy run each file with its own psql -f
// (see ScratchDB for how a part runs). seed.sql, the config rows a fresh
// install gets, is not loaded: a test sets the config it needs. In each
// file the psql-only \restrict lines go, the
// search_path reset goes (it would stick to the pooled connection and
// break unqualified queries), and pgvector is replaced by a plain array,
// since no test reads an embedding through pgvector. pg_stat_statements
// (LLM-947) is created as production creates it, so the server needs its
// extension files and a role that may create it: the CI image and the
// embedded Postgres of a local run have both.
//
// A test that runs SQL against a hand-written fixture schema only proves
// the SQL against the fixture's column types. Postgres deduces a
// parameter's type from the column it is compared with or stored in, so a
// fixture that says text where production says character varying can pass
// a statement that production rejects (LLM-1084: 42P08 on the recount). A
// fixture can also miss a constraint, a unique index, a default, a trigger
// or a foreign key that production has. A DB test uses this schema.
//
// A test adds parts of its own with append; ScratchDB runs them after.
func RealSchema(t *testing.T) []string {
	t.Helper()
	dir := migrationsDir(t)
	files := append([]string{filepath.Join(dir, "schema.sql")}, migrationFiles(t, dir)...)
	parts := make([]string, 0, len(files))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		// The first line names the file in a ScratchDB error.
		part := "-- " + filepath.Base(f) + "\n" + loadable(string(raw))
		markSchemaFile(part)
		parts = append(parts, part)
	}
	return parts
}

// migrationFiles is every *_up.sql in dir, in byte order of the name.
func migrationFiles(t *testing.T, dir string) []string {
	t.Helper()
	ups, err := filepath.Glob(filepath.Join(dir, "*_up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	// Glob already sorts; the explicit sort makes the order a stated rule,
	// not a side effect.
	sort.Strings(ups)
	return ups
}

var pgvectorType = regexp.MustCompile(`public\.vector\(\d+\)`)

// loadable drops or rewrites the lines of one schema or migration file that
// a scratch database cannot run (see RealSchema).
func loadable(sql string) string {
	var keep []string
	for _, line := range strings.Split(sql, "\n") {
		switch {
		case strings.HasPrefix(line, `\`),
			strings.Contains(line, "set_config('search_path'"),
			strings.Contains(line, "EXTENSION IF NOT EXISTS vector"),
			strings.Contains(line, "COMMENT ON EXTENSION vector"),
			strings.Contains(line, "USING ivfflat"):
			continue
		}
		keep = append(keep, line)
	}
	return pgvectorType.ReplaceAllString(strings.Join(keep, "\n"), "real[]")
}

// migrationsDir finds the repository's migrations folder by walking up from
// the working directory to the first folder that holds
// migrations/schema.sql. go test runs each package's tests in that
// package's directory, so this works from a package at any depth of the
// checkout. It does not use the source path of this file (runtime.Caller),
// which a -trimpath build makes module-relative.
func migrationsDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		path := filepath.Join(dir, "migrations")
		if _, err := os.Stat(filepath.Join(path, "schema.sql")); err == nil {
			return path
		}
		parent := filepath.Dir(dir)
		// filepath.Dir of a root is the root itself: the walk is at the top.
		if parent == dir {
			t.Fatal("testutil: migrations/schema.sql not found above the working directory")
		}
		dir = parent
	}
}

// TextEmbeddings is schema (RealSchema) with memory_chunks.embedding stored
// as text, for a test that runs ingest or search on a Postgres without
// pgvector. The code writes an embedding in pgvector's text form
// ("[0.1,0.2,...]", memory.VectorLiteral): a real[] column rejects that, and
// a text column stores it as is. A search also needs pgvector's <=>
// operator; the test adds one on text that gives the distance it wants.
func TextEmbeddings(t *testing.T, schema []string) []string {
	t.Helper()
	const from = "embedding real[]"
	out := make([]string, len(schema))
	found := false
	for i, part := range schema {
		if !found && strings.Contains(part, from) {
			part = strings.Replace(part, from, "embedding text", 1)
			markSchemaFile(part)
			found = true
		}
		out[i] = part
	}
	if !found {
		t.Fatalf("testutil: %q not in the schema", from)
	}
	return out
}
