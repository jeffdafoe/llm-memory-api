package configdocs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// repoRoot is the repository root, seen from this package's directory
// (go/server/internal/configdocs), where go test runs the tests.
const repoRoot = "../../../.."

func readSeedRows(t *testing.T) []Row {
	t.Helper()
	seed, err := os.ReadFile(filepath.Join(repoRoot, "migrations", "seed.sql"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := ParseSeed(string(seed))
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestPageIsCurrent fails while docs/configuration.md is not what the
// generator writes from seed.sql.
func TestPageIsCurrent(t *testing.T) {
	want := Render(readSeedRows(t))
	got, err := os.ReadFile(filepath.Join(repoRoot, "docs", "configuration.md"))
	if err != nil {
		t.Fatalf("%v\nRun \"go run ./cmd/docgen\" in go/server to write the page.", err)
	}
	// A Windows checkout can turn LF into CRLF; the page is the same page.
	if strings.ReplaceAll(string(got), "\r\n", "\n") != string(want) {
		t.Fatal("docs/configuration.md is out of date with migrations/seed.sql.\nRun \"go run ./cmd/docgen\" in go/server and commit the page.")
	}
}

func TestSeedKeysAreUniqueAndDescribed(t *testing.T) {
	seen := map[string]bool{}
	for _, row := range readSeedRows(t) {
		if seen[row.Key] {
			t.Errorf("seed.sql has config key %q twice", row.Key)
		}
		seen[row.Key] = true
		if strings.TrimSpace(row.Description) == "" {
			t.Errorf("seed.sql config key %q has no description", row.Key)
		}
	}
}

func TestParseSeed(t *testing.T) {
	sql := "-- header\nINSERT INTO actors VALUES (1);\n" +
		"INSERT INTO config (key, value, description) VALUES\r\n" +
		"    ('a_key', '10', 'It''s a number, (in parens).'),\n" +
		"    ('b_key', '', ''),\n" +
		"    ('c_key', to_char(NOW(), 'YYYY, MM'), 'Set at install.');\n" +
		"SELECT 1;\n"
	rows, err := ParseSeed(sql)
	if err != nil {
		t.Fatal(err)
	}
	want := []Row{
		{Key: "a_key", Default: "10", Description: "It's a number, (in parens)."},
		{Key: "b_key"},
		{Key: "c_key", Default: "to_char(NOW(), 'YYYY, MM')", DefaultIsExpression: true, Description: "Set at install."},
	}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d: %+v", len(rows), len(want), rows)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Errorf("row %d: got %+v, want %+v", i, rows[i], want[i])
		}
	}
}

func TestParseSeedRefusesWhatItDoesNotUnderstand(t *testing.T) {
	head := "INSERT INTO config (key, value, description) VALUES\n"
	cases := map[string]string{
		"no statement":       "INSERT INTO actors VALUES (1);",
		"four fields":        head + "('a', '1', 'x', 'y');",
		"two fields":         head + "('a', '1');",
		"expression key":     head + "(lower('A'), '1', 'x');",
		"E string":           head + "('a', E'1\\n', 'x');",
		"unterminated":       head + "('a', '1, 'x');",
		"no end":             head + "('a', '1', 'x')",
		"two config inserts": head + "('a', '1', 'x');\n" + head + "('b', '1', 'x');",
	}
	for name, sql := range cases {
		if _, err := ParseSeed(sql); err == nil {
			t.Errorf("%s: parsed without an error", name)
		}
	}
}

func TestRender(t *testing.T) {
	page := string(Render([]Row{
		{Key: "zzz_unknown", Default: "1", Description: "New key."},
		{Key: "search_pool_multiplier", Default: "3", Description: "Use * with care <b>."},
		{Key: "global_bootstrap", Default: strings.Repeat("word ", 20), Description: "Long default."},
		{Key: "x_multi", Default: "line one\nline two", Description: "Multi-line default."},
		{Key: "x_tick", Default: "a`b", Description: "Backtick default."},
	}))
	for _, want := range []string{
		"## Search\n\n### `search_pool_multiplier`\n\nDefault: `3`\n\nUse \\* with care \\<b\\>.\n",
		"## Other settings\n\n### `zzz_unknown`",
		"Default:\n\n> word word",
		"Default:\n\n```text\nline one\nline two\n```\n",
		"Default: ``a`b``\n",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page does not contain %q:\n%s", want, page)
		}
	}
	// Groups come in their fixed order, with Other last.
	if strings.Index(page, "## Agent instructions") > strings.Index(page, "## Search") ||
		strings.Index(page, "## Search") > strings.Index(page, "## Other settings") {
		t.Errorf("groups are out of order:\n%s", page)
	}
}
