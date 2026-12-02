package testutil

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// RealSchema is migrations/schema.sql, the production baseline, made
// loadable on any Postgres 17 for ScratchDB: the psql-only \restrict lines
// go, the search_path reset goes (it would stick to the pooled connection
// and break unqualified queries), and pgvector is replaced by a plain
// array, since no test reads an embedding through pgvector.
//
// A test that runs SQL against a hand-written fixture schema only proves
// the SQL against the fixture's column types. Postgres deduces a
// parameter's type from the column it is compared with or stored in, so a
// fixture that says text where production says character varying can pass
// a statement that production rejects (LLM-1084: 42P08 on the recount).
// A test that must hold against production's types uses this schema.
func RealSchema(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(schemaPath(t))
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, line := range strings.Split(string(raw), "\n") {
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
	return regexp.MustCompile(`public\.vector\(\d+\)`).ReplaceAllString(strings.Join(keep, "\n"), "real[]")
}

// schemaPath finds migrations/schema.sql by walking up from the working
// directory. go test runs each package's tests in that package's directory,
// so this works from a package at any depth of the checkout. It does not
// use the source path of this file (runtime.Caller), which a -trimpath
// build makes module-relative.
func schemaPath(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		path := filepath.Join(dir, "migrations", "schema.sql")
		if _, err := os.Stat(path); err == nil {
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
