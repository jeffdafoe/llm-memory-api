package configdocs

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The scanner is tested on a small module written to a temporary directory:
// one package of reads it must work out, and one of reads it must report.
// A wrong key or a missed error would make TestEveryReadKeyHasASeedRow pass
// for the wrong reason, so both directions are checked.

var fixtureFiles = map[string]string{
	"go.mod": "module fixture\n\ngo 1.26\n",
	"config/config.go": `package config

type Store struct{ values map[string]string }

func (s *Store) Get(key string) (string, error)                 { return s.values[key], nil }
func (s *Store) Lookup(key string) (string, bool)               { v, ok := s.values[key]; return v, ok }
func (s *Store) WholeNumber(key string, most, fallback int) int { return fallback }
`,
	"good/good.go": `package good

import "fixture/config"

type Getter interface{ Get(key string) (string, error) }

type wrapper struct{ *config.Store }

const named = "k_const"

var kinds = []string{"a", "b"}

var pairs = []struct {
	name string
	n    int
}{{"p1", 1}, {name: "p2", n: 2}}

func helper(s *config.Store, key string) string { v, _ := s.Get(key); return v }

func generic[T any](s *config.Store, key string) { s.Get(key) }

func Use(s *config.Store, g Getter, w wrapper, mode string) {
	s.Get("k_literal")
	s.Lookup(named)
	s.WholeNumber("k_whole", 10, 1)
	g.Get("k_iface")
	w.Get("k_embedded")
	(*config.Store).Get(s, "k_method_expr")
	helper(s, "k_helper")
	generic[int](s, "k_generic")
	num := func(key string) { s.Get(key) }
	num("k_closure")
	for _, k := range kinds {
		s.Get("k_kind_" + k)
	}
	for _, p := range pairs {
		s.Get("k_pair_" + p.name)
	}
	key := "k_local_a"
	if mode == "x" {
		key = "k_local_b"
	}
	s.Get(key)
	var k string
	for _, k = range []string{"k_range_first"} {
		s.Get(k)
	}
	for _, k = range []string{"k_range_second"} {
	}
}
`,
	"bad/bad.go": `package bad

import (
	"strings"

	"fixture/config"
)

func MethodValue(s *config.Store) {
	get := s.Get
	get("k_missing")
}

func aliasHelper(s *config.Store, key string) { s.Get(key) }

func AliasUse(s *config.Store) {
	aliasHelper(s, "k_ok")
	alias := aliasHelper
	alias(s, "k_missing")
}

func reassigned(s *config.Store, key string) {
	key = strings.ToUpper(key)
	s.Get(key)
}

func ReassignedUse(s *config.Store) { reassigned(s, "k_ok") }

var mutKeys = []string{"k_ok"}

func Mutated(s *config.Store) {
	mutKeys[0] = "k_missing"
	for _, k := range mutKeys {
		s.Get(k)
	}
}

func Aliased(s *config.Store) {
	keys := []string{"k_ok"}
	alias := keys
	alias[0] = "k_missing"
	for _, k := range keys {
		s.Get(k)
	}
}

func Sparse(s *config.Store) {
	for _, k := range [2]string{"k_ok"} {
		s.Get(k)
	}
}

func NeverCalled(s *config.Store, name string) { s.Get(name) }

func FromCall(s *config.Store) { s.Get(strings.TrimSpace(" k ")) }

func SQLSplit() string { return "SELECT value FROM\n  public.config WHERE key = 'x'" }

func SQLConcat() string { return "SELECT value FROM " + "config" }
`,
}

func writeFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range fixtureFiles {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestScannerOnFixture(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list on a temporary module")
	}
	s := loadScanner(t, writeFixture(t), "fixture/config")
	keys, errs := s.scan()

	errorFns := map[string]bool{}
	for _, e := range errs {
		errorFns[e.fn] = true
		if strings.HasPrefix(e.fn, "good.") {
			t.Errorf("unexpected error in the good package: %s", e)
		}
	}

	var got []string
	for key := range keys {
		got = append(got, key)
	}
	sort.Strings(got)
	want := []string{
		"k_closure", "k_const", "k_embedded", "k_generic", "k_helper",
		"k_iface", "k_kind_a", "k_kind_b", "k_literal", "k_local_a", "k_local_b",
		"k_method_expr", "k_ok", "k_pair_p1", "k_pair_p2", "k_range_first",
		"k_range_second", "k_whole",
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("keys:\n got  %v\n want %v", got, want)
	}

	// Each bad read is reported in the function where the scan loses it.
	for _, fn := range []string{
		"bad.MethodValue", // get := s.Get
		"bad.aliasHelper", // called directly and through an alias
		"bad.reassigned",  // key changed before the read
		"bad.Mutated",     // keys[0] = ...
		"bad.Aliased",     // alias := keys; alias[0] = ...
		"bad.Sparse",      // [2]string with one element
		"bad.NeverCalled", // a parameter with no caller
		"bad.FromCall",    // a key computed by a call
	} {
		if !errorFns[fn] {
			t.Errorf("no error reported in %s; errors: %v", fn, errs)
		}
	}

	for _, fn := range []string{"bad.SQLSplit", "bad.SQLConcat"} {
		if len(s.sqlFns[fn]) != 1 {
			t.Errorf("SQL on the config table in %s: found %d, want 1", fn, len(s.sqlFns[fn]))
		}
	}
}

// TestCheckSQL: an allowed function whose query is replaced, or joined by a
// second one, fails; so does an unknown function and a stale entry.
func TestCheckSQL(t *testing.T) {
	allowed := map[string]string{"a.f": "SELECT key, value FROM config WHERE key = ANY($1)", "a.gone": "SELECT 1 FROM config"}
	found := map[string][]sqlRef{
		"a.f":     {{text: "SELECT value FROM config WHERE key = 'k_missing'"}},
		"a.other": {{text: "SELECT value FROM config"}},
	}
	problems := strings.Join(checkSQL(found, allowed), "\n")
	for _, want := range []string{"a.f's query on the config table changed", "a.other reads the config table", "sqlReads names a.gone"} {
		if !strings.Contains(problems, want) {
			t.Errorf("no problem %q in:\n%s", want, problems)
		}
	}
	found["a.f"] = []sqlRef{{text: allowed["a.f"]}, {text: allowed["a.f"]}}
	if !strings.Contains(strings.Join(checkSQL(found, allowed), "\n"), "has 2 queries") {
		t.Error("a second query in an allowed function was not reported")
	}
	found = map[string][]sqlRef{"a.f": {{text: allowed["a.f"]}}, "a.gone": {{text: allowed["a.gone"]}}}
	if p := checkSQL(found, allowed); len(p) != 0 {
		t.Errorf("unexpected problems: %v", p)
	}
}
