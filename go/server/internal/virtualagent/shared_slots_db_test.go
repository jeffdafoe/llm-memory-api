package virtualagent

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// LLM-1443's migration makes every agent of the village, and the one that
// classifies notes, exempt from the call limits, whoever created it before,
// and changes no other agent. testutil.ScratchDB says when this runs.
func TestReservedSlotsMigration(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	run := func(name string) {
		t.Helper()
		sql, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		exec(string(sql))
	}
	creators := func() map[string]int {
		t.Helper()
		rows, err := pool.Query(ctx, "SELECT name, COALESCE(created_by, 0) FROM actors")
		if err != nil {
			t.Fatal(err)
		}
		list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
			Name    string
			Creator int
		}])
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int{}
		for _, r := range list {
			out[r.Name] = r.Creator
		}
		return out
	}

	const system, jeff, home, account = 1, 11, 10, 40
	exec(`INSERT INTO actors (id, name) VALUES (1, 'system'), (11, 'jeff'), (10, 'home'), (40, 'account')`)
	exec(`UPDATE actors SET created_by = 11 WHERE id IN (1, 10, 11)`)
	exec(`UPDATE actors SET created_by = 40 WHERE id = 40`)
	exec(`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (11, '*', '*'), (10, '*', '*'), (40, 'agents', 'write')`)
	// The creators production had on 2026-12-22; 0 is none.
	before := map[string]int{
		"memory-enrichment": 0, "salem-vendor": 0, "salem-visitor": 0, "zbbs-john-ellis": 0,
		"zbbs-ezekiel-crane": 36, "zbbs-prudence-ward": 37, "zbbs-josiah-thorne": 38,
		"salem-generic": jeff, "salem-magistrate": home, "salem-news": home,
		"zbbs-gideon-marsh": home, "zbbs-hannah-boggs": home, "zbbs-malcolm-reid": home,
	}
	ids := map[string]int{"zbbs-ezekiel-crane": 36, "zbbs-prudence-ward": 37, "zbbs-josiah-thorne": 38}
	next := 200
	add := func(name string, creator int, virtual bool) {
		t.Helper()
		id := ids[name]
		if id == 0 {
			next++
			id = next
		}
		if _, err := pool.Exec(ctx, "INSERT INTO actors (id, name) VALUES ($1, $2)", id, name); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, "UPDATE actors SET created_by = NULLIF($2, 0) WHERE id = $1", id, creator); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, "INSERT INTO agent_configuration (actor_id, virtual) VALUES ($1, $2)", id, virtual); err != nil {
			t.Fatal(err)
		}
	}
	for name, creator := range before {
		add(name, creator, true)
	}
	// Agents the migration does not name keep their creators.
	add("salem-engine", 0, false)
	add("someones-agent", account, true)
	original := creators()

	// Without a system actor there is nobody to make the creator.
	exec(`UPDATE actors SET name = 'other' WHERE id = 1`)
	run("LLM-1443-reserved-call-slots_up.sql")
	exec(`UPDATE actors SET name = 'system' WHERE id = 1`)
	if got := creators(); !maps.Equal(got, original) {
		t.Errorf("with no system actor:\n got %v\nwant %v", got, original)
	}

	// A value that is there already stays: a new install has it from seed.sql.
	exec(`UPDATE config SET value = '12' WHERE key = 'virtual_agent_shared_max_in_flight'`)
	run("LLM-1443-reserved-call-slots_up.sql")
	var setting string
	if err := pool.QueryRow(ctx, "SELECT value FROM config WHERE key = 'virtual_agent_shared_max_in_flight'").Scan(&setting); err != nil || setting != "12" {
		t.Errorf("setting %q, %v; want the 12 it had", setting, err)
	}
	after := maps.Clone(original)
	s := &Service{DB: pool}
	for name := range before {
		after[name] = system
		if owner, err := s.slotOwner(ctx, name); err != nil || owner != noOwner {
			t.Errorf("%s: owner %d, %v; want exempt", name, owner, err)
		}
	}
	if got := creators(); !maps.Equal(got, after) {
		t.Errorf("after up:\n got %v\nwant %v", got, after)
	}
	if owner, err := s.slotOwner(ctx, "someones-agent"); err != nil || owner != account {
		t.Errorf("an ordinary agent: owner %d, %v; want %d", owner, err, account)
	}

	// The down file and a second up leave the creators as they are.
	for _, name := range []string{"LLM-1443-reserved-call-slots_down.sql", "LLM-1443-reserved-call-slots_up.sql"} {
		run(name)
		if got := creators(); !maps.Equal(got, after) {
			t.Errorf("after %s:\n got %v\nwant %v", name, got, after)
		}
	}

	// An ordinary account's agent that has one of the names is not made
	// exempt.
	exec(`UPDATE actors SET created_by = 40 WHERE name = 'salem-vendor'`)
	run("LLM-1443-reserved-call-slots_up.sql")
	if got := creators()["salem-vendor"]; got != account {
		t.Errorf("an ordinary account's salem-vendor got creator %d, want %d", got, account)
	}
}
