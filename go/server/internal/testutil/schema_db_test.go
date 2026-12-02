package testutil

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// RealSchema is the schema production runs: the baseline and then every
// migration after it. The baseline alone (migrations/schema.sql) is the
// 2026-11-04 dump, so a test on it misses whatever a later migration added,
// changed or dropped. Each check below is one later migration's mark.
func TestRealSchemaAppliesMigrationsAfterBaseline(t *testing.T) {
	pool := ScratchDB(t, RealSchema(t)...)
	ctx := context.Background()

	exists := func(query string, args ...any) bool {
		t.Helper()
		var ok bool
		if err := pool.QueryRow(ctx, query, args...).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	table := func(name string) bool {
		return exists("SELECT to_regclass($1) IS NOT NULL", "public."+name)
	}
	column := func(tbl, col string) bool {
		return exists(`SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2)`, tbl, col)
	}
	uniqueIndex := func(name string) bool {
		return exists(`SELECT EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			WHERE c.relname = $1 AND i.indisunique)`, name)
	}

	// LLM-1040 added the table.
	if !table("mail_attachment") {
		t.Error("mail_attachment missing: LLM-1040 not applied")
	}
	// LLM-1035 replaced the exact-case unique index with a LOWER(slug) one.
	if !uniqueIndex("documents_namespace_lower_slug_active_key") {
		t.Error("unique documents_namespace_lower_slug_active_key missing: LLM-1035 not applied")
	}
	if table("documents_namespace_slug_active_key") {
		t.Error("documents_namespace_slug_active_key still present: LLM-1035 not applied")
	}
	// LLM-948 added a column, and LLM-948b (sorted after it) dropped one.
	if !column("virtual_agent_calls", "tool_names") {
		t.Error("virtual_agent_calls.tool_names missing: LLM-948 not applied")
	}
	if column("chat_message_texts", "tools_offered") {
		t.Error("chat_message_texts.tools_offered still present: LLM-948b not applied")
	}
	// LLM-938 dropped a CHECK constraint.
	if exists("SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'chk_discussion_participants_status')") {
		t.Error("chk_discussion_participants_status still present: LLM-938 not applied")
	}
}

// The deploy applies the migrations in the order of Ansible's sort filter,
// which compares the paths without case; RealSchema and the CI install job
// use byte order. The two agree while no two names differ in a way that
// case changes, such as "LLM-948b-..." next to "LLM-948B-...". A new
// migration name that breaks this fails here, before the deploy and the
// tests apply the files in different orders.
func TestMigrationOrderIgnoresCase(t *testing.T) {
	byBytes := migrationFiles(t, migrationsDir(t))
	ignoringCase := slices.Clone(byBytes)
	// Stable, as Python's sort under Jinja's is: equal keys keep their order.
	slices.SortStableFunc(ignoringCase, func(a, b string) int {
		return strings.Compare(strings.ToLower(a), strings.ToLower(b))
	})
	if !slices.Equal(byBytes, ignoringCase) {
		t.Errorf("byte order %v differs from the deploy's order %v", byBytes, ignoringCase)
	}
	if len(byBytes) == 0 {
		t.Error("no migrations found")
	}
}
