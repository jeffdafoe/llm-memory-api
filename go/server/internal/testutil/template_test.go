package testutil

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// Only the leading schema files go into a template. A test's own part runs in
// each copy, also when a file comes after it.
func TestSplitSchema(t *testing.T) {
	a, b, own := "-- schema.sql\nSELECT 1", "-- LLM-1-x_up.sql\nSELECT 2", "INSERT INTO t VALUES (NOW())"
	markSchemaFile(a)
	markSchemaFile(b)
	for _, c := range []struct {
		schema []string
		files  int
	}{
		{nil, 0},
		{[]string{own}, 0},
		{[]string{a, b}, 2},
		{[]string{a, b, own}, 2},
		{[]string{a, own, b}, 1},
		{[]string{"-- looks-like-a-file.sql\nSELECT NOW()"}, 0},
	} {
		files, rest := splitSchema(c.schema)
		if len(files) != c.files || !slices.Equal(append(slices.Clone(files), rest...), c.schema) {
			t.Errorf("%q: %q and %q", c.schema, files, rest)
		}
	}
	if files, own := splitSchema(TextEmbeddings(t, RealSchema(t))); len(files) < 2 || len(own) != 0 {
		t.Errorf("the real schema: %d files, %d others", len(files), len(own))
	}
}

// A copy of a database does not get what was set for the original database
// itself (ALTER DATABASE, GRANT ... ON DATABASE), so no schema file may do
// that while tests run on copies.
func TestTemplateCanHoldTheSchema(t *testing.T) {
	forDatabase := regexp.MustCompile(`(?i)\b(ALTER|ON)\s+DATABASE\b`)
	for _, part := range RealSchema(t) {
		if found := forDatabase.FindString(part); found != "" {
			t.Errorf("%s has %q: ScratchDB must run it in each copy", firstLine(part), found)
		}
	}
}

// Everything that changes what a template holds changes its name.
func TestTemplateName(t *testing.T) {
	day := time.Date(2026, 12, 22, 23, 0, 0, 0, time.UTC)
	name := templateName(day, "", []string{"a", "b"})
	if name != templateName(day.Add(30*time.Minute), "", []string{"a", "b"}) {
		t.Error("the name changes within a day")
	}
	if !strings.HasPrefix(name, "scratch_tpl_20261222_") || len(name+"_loading") > 63 {
		t.Errorf("name %s", name)
	}
	for what, other := range map[string]string{
		"a changed file": templateName(day, "", []string{"a", "c"}),
		"a new file":     templateName(day, "", []string{"a", "b", "c"}),
		"files joined":   templateName(day, "", []string{"ab"}),
		"another order":  templateName(day, "", []string{"b", "a"}),
		"another locale": templateName(day, " LOCALE 'C'", []string{"a", "b"}),
		"the day after":  templateName(day.Add(time.Hour), "", []string{"a", "b"}),
	} {
		if other == name {
			t.Errorf("%s has the same template", what)
		}
	}
}
