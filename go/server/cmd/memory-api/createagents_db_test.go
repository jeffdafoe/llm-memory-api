package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

const (
	setEncryptionKey = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	firstServiceKey  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	secondServiceKey = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

const testSet = `{
    "realm": "farm",
    "service": {"name": "farm-engine"},
    "agents": [
        {"name": "farm-cow", "provider": "openrouter", "model": "some/model", "personality": "A cow.",
         "dream_mode": "sim", "learning_enabled": true, "cost_budget_daily": 1.5,
         "configuration": {"max_tokens": 100}, "instructions_file": "cow.md", "used_by_service": true},
        {"name": "farm-dreamer", "provider": "openrouter", "model": "some/model", "expertise": ["dream-sim"]}
    ],
    "settings": [
        {"key": "dream_processing_enabled", "from": "false", "to": "true"},
        {"key": "dream_cron_schedule", "from": "", "to": "0 4 * * *"}
    ]
}`

// These tests run the command on a real Postgres with the production schema.
// The server has the system actor, the web user owner, and the settings the
// command reads.
type setFixture struct {
	t    *testing.T
	pool *pgxpool.Pool
	set  *agentSet
	opts createAgentsOptions
	// errOut is what the runs wrote to stderr.
	errOut bytes.Buffer
}

func newSetFixture(t *testing.T) *setFixture {
	t.Helper()
	fx := &setFixture{
		t: t, pool: testutil.ScratchDB(t, testutil.RealSchema(t)...), set: writeSet(t, testSet),
		opts: createAgentsOptions{owner: "owner", serviceKey: firstServiceKey, providerKey: "provider-key"},
	}
	fx.exec("INSERT INTO actors (name) VALUES ('system')")
	fx.exec("INSERT INTO actors (name, password_hash) VALUES ('owner', 'x')")
	for key, value := range map[string]string{
		"virtual_agent_encryption_key": setEncryptionKey, "hosted_realms": "llm-memory",
		"dream_processing_enabled": "false", "dream_cron_schedule": "",
	} {
		// The migrations insert some of these.
		fx.exec("INSERT INTO config (key, value) VALUES ($1, $2) ON CONFLICT (key) DO UPDATE SET value = $2", key, value)
	}
	return fx
}

func writeSet(t *testing.T, text string) *agentSet {
	t.Helper()
	set, err := readAgentSet(setFile(t, text))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func setFile(t *testing.T, text string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{"set.json": text, "cow.md": "You are a cow.\r\nMoo.\r\n", "empty.md": " \n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "set.json")
}

func (fx *setFixture) exec(sql string, args ...any) {
	fx.t.Helper()
	if _, err := fx.pool.Exec(context.Background(), sql, args...); err != nil {
		fx.t.Fatalf("%s: %v", sql, err)
	}
}

func (fx *setFixture) text(sql string, args ...any) string {
	fx.t.Helper()
	var s string
	if err := fx.pool.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		fx.t.Fatalf("%s: %v", sql, err)
	}
	return s
}

func (fx *setFixture) expect(want, sql string, args ...any) {
	fx.t.Helper()
	if got := fx.text(sql, args...); got != want {
		fx.t.Errorf("%s %v = %q, want %q", sql, args, got, want)
	}
}

func (fx *setFixture) run() string {
	fx.t.Helper()
	var out bytes.Buffer
	if err := createAgents(context.Background(), fx.pool, fx.set, fx.opts, &out, &fx.errOut); err != nil {
		fx.t.Fatal(err)
	}
	return out.String()
}

// refused runs the command and wants an error that holds text, and a database
// that is as it was.
func (fx *setFixture) refused(text string) {
	fx.t.Helper()
	before := fx.state()
	var out bytes.Buffer
	err := createAgents(context.Background(), fx.pool, fx.set, fx.opts, &out, &fx.errOut)
	if err == nil || !strings.Contains(err.Error(), text) {
		fx.t.Fatalf("error = %v, want one with %q", err, text)
	}
	if out.Len() != 0 {
		fx.t.Errorf("a refused run printed %q", out.String())
	}
	if after := fx.state(); after != before {
		fx.t.Errorf("a refused run changed the database:\nbefore %s\nafter  %s", before, after)
	}
}

// state is every row the command can write.
func (fx *setFixture) state() string {
	fx.t.Helper()
	var all []string
	for _, table := range []string{"actors", "agent_configuration", "agent_api_keys", "virtual_agent_access", "namespace_permissions", "config"} {
		all = append(all, fx.text("SELECT COALESCE(string_agg(t::text, E'\n' ORDER BY t::text), '') FROM "+table+" t"))
	}
	return strings.Join(all, "\n--\n")
}

func (fx *setFixture) providerKey(agent string) string {
	fx.t.Helper()
	store := config.NewStore()
	if err := store.Load(context.Background(), fx.pool); err != nil {
		fx.t.Fatal(err)
	}
	plain, err := (&providers.Providers{Config: store}).DecryptAPIKey(
		fx.text("SELECT ac.api_key FROM agent_configuration ac JOIN actors a ON a.id = ac.actor_id WHERE a.name = $1", agent))
	if err != nil {
		fx.t.Fatal(err)
	}
	return plain
}

// keyHolder is the account a key logs in, as the server looks it up.
func (fx *setFixture) keyHolder(key string) string {
	fx.t.Helper()
	match, err := (&auth.APIKeys{DB: fx.pool}).Find(context.Background(), key, 0)
	if err != nil {
		fx.t.Fatal(err)
	}
	if match == nil {
		return ""
	}
	return match.Agent
}

func (fx *setFixture) actorID(name string) int {
	fx.t.Helper()
	var id int
	if err := fx.pool.QueryRow(context.Background(), "SELECT id FROM actors WHERE name = $1", name).Scan(&id); err != nil {
		fx.t.Fatal(err)
	}
	return id
}

const agentColumn = " FROM agent_configuration ac JOIN actors a ON a.id = ac.actor_id WHERE a.name = $1"

func TestCreateAgentsOnANewServer(t *testing.T) {
	fx := newSetFixture(t)
	out := fx.run()
	if strings.Contains(out, "provider-key") || strings.Contains(out, firstServiceKey) {
		t.Errorf("the report holds a secret: %s", out)
	}

	for _, name := range []string{"farm-engine", "farm-cow", "farm-dreamer"} {
		fx.expect("system", "SELECT c.name FROM actors a JOIN actors c ON c.id = a.created_by WHERE a.name = $1", name)
		fx.expect("{farm}", "SELECT realms::text FROM actors WHERE name = $1", name)
	}
	fx.expect("some/model A cow. sim t 1.50", "SELECT concat_ws(' ', model, personality, dream_mode, learning_enabled, cost_budget_daily)"+
		agentColumn, "farm-cow")
	fx.expect("You are a cow.\nMoo.", "SELECT startup_instructions"+agentColumn, "farm-cow")
	fx.expect(`{"max_tokens":100}`, "SELECT configuration"+agentColumn, "farm-cow")
	fx.expect(`["dream-sim"]`, "SELECT expertise::text FROM actors WHERE name = 'farm-dreamer'")
	fx.expect("false", "SELECT virtual::text"+agentColumn, "farm-engine")
	for _, name := range []string{"farm-cow", "farm-dreamer"} {
		if got := fx.providerKey(name); got != "provider-key" {
			t.Errorf("%s has provider key %q", name, got)
		}
	}
	if got := fx.keyHolder(firstServiceKey); got != "farm-engine" {
		t.Errorf("the service key logs in %q", got)
	}

	// The service account reaches the agent it uses, and nothing else.
	ctx := context.Background()
	service := fx.actorID("farm-engine")
	for name, want := range map[string]bool{"farm-cow": true, "farm-dreamer": false} {
		call, err := actors.CanAccessVirtualAgent(ctx, fx.pool, service, fx.actorID(name))
		if err != nil || call != want {
			t.Errorf("the service may call %s: %v, %v", name, call, err)
		}
	}
	spaces := &permissions.Namespaces{DB: fx.pool}
	for name, want := range map[string]bool{"farm-cow": true, "farm-engine": true, "farm-dreamer": false, "owner": false} {
		for _, op := range []permissions.Operation{permissions.Read, permissions.Write, permissions.Delete} {
			ok, err := spaces.HasAccess(ctx, service, "farm-engine", name, op)
			if err != nil || ok != want {
				t.Errorf("the service may %s %s: %v, %v", op, name, ok, err)
			}
		}
	}

	fx.expect("{llm-memory,farm}", "SELECT realms::text FROM actors WHERE name = 'owner'")
	fx.expect("llm-memory,farm", "SELECT value FROM config WHERE key = 'hosted_realms'")
	fx.expect("true", "SELECT value FROM config WHERE key = 'dream_processing_enabled'")
	fx.expect("0 4 * * *", "SELECT value FROM config WHERE key = 'dream_cron_schedule'")
}

func TestCreateAgentsSecondRunChangesNothing(t *testing.T) {
	fx := newSetFixture(t)
	fx.run()
	// What the owner sets later stays.
	fx.exec("UPDATE agent_configuration SET model = 'other/model', startup_instructions = 'Mine.' WHERE model = 'some/model'")
	fx.exec("UPDATE config SET value = 'false' WHERE key = 'dream_processing_enabled'")
	before := fx.state()
	fx.opts.providerKey = "another-key"
	if out := fx.run(); out != noChanges+"\n" {
		t.Errorf("the second run printed %q", out)
	}
	// The provider key is needed only for an agent that has none.
	fx.opts.providerKey = ""
	fx.run()
	if after := fx.state(); after != before {
		t.Errorf("a later run changed the database:\nbefore %s\nafter  %s", before, after)
	}
}

func TestCreateAgentsAddsWhatIsMissing(t *testing.T) {
	fx := newSetFixture(t)
	fx.run()
	before := fx.actorID("farm-cow")
	fx.exec("DELETE FROM agent_configuration WHERE actor_id = (SELECT id FROM actors WHERE name = 'farm-dreamer')")
	fx.exec("DELETE FROM actors WHERE name = 'farm-dreamer'")
	fx.exec("DELETE FROM virtual_agent_access")
	fx.exec("UPDATE agent_configuration SET api_key = NULL WHERE actor_id = $1", before)
	fx.opts.providerKey = "new-key"
	want := "farm-cow: provider key stored\nfarm-cow: access given to farm-engine\nfarm-dreamer: created\n"
	if out := fx.run(); !strings.HasPrefix(out, want) {
		t.Errorf("printed %q, want %q first", out, want)
	}
	if fx.actorID("farm-cow") != before {
		t.Error("the agent that was there was made again")
	}
}

func TestCreateAgentsReplacesTheKeys(t *testing.T) {
	fx := newSetFixture(t)
	fx.run()
	fx.opts.serviceKey, fx.opts.providerKey, fx.opts.replaceKey = secondServiceKey, "right-key", true
	fx.run()
	if got := fx.providerKey("farm-cow"); got != "right-key" {
		t.Errorf("provider key = %q", got)
	}
	if got := fx.keyHolder(firstServiceKey); got != "" {
		t.Errorf("the old service key still logs in %q", got)
	}
	if got := fx.keyHolder(secondServiceKey); got != "farm-engine" {
		t.Errorf("the new service key logs in %q", got)
	}
}

// The key is for the provider in the set. An agent that the owner moved to
// another provider does not get it.
func TestCreateAgentsKeepsTheKeyFromAnotherProvider(t *testing.T) {
	for name, key := range map[string]any{"it has a key": "owner's", "it has none": nil} {
		t.Run(name, func(t *testing.T) {
			fx := newSetFixture(t)
			fx.run()
			fx.exec("UPDATE agent_configuration SET provider = 'anthropic', api_key = $1 WHERE actor_id = $2", key, fx.actorID("farm-cow"))
			if fx.run(); fx.errOut.Len() != 0 {
				t.Errorf("a plain run warned: %s", fx.errOut.String())
			}
			fx.opts.replaceKey = true
			fx.run()
			if got := fx.errOut.String(); got != "farm-cow: provider key not stored, its provider is now anthropic\n" {
				t.Errorf("stderr = %q", got)
			}
			var stored any
			if err := fx.pool.QueryRow(context.Background(), "SELECT api_key"+agentColumn, "farm-cow").Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != key {
				t.Errorf("api_key = %v, want %v", stored, key)
			}
		})
	}
}

func TestCreateAgentsRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(fx *setFixture)
		want    string
	}{
		"an agent name is taken": {func(fx *setFixture) {
			fx.exec("INSERT INTO actors (name, realms) VALUES ('farm-dreamer', '{farm}')")
		}, "farm-dreamer exists"},
		"the service name is taken by a sign-up": {func(fx *setFixture) {
			fx.exec("INSERT INTO actors (name, realms) VALUES ('farm-engine', '{farm}')")
			fx.exec("UPDATE actors SET created_by = id WHERE name = 'farm-engine'")
			fx.exec("INSERT INTO agent_configuration (actor_id) SELECT id FROM actors WHERE name = 'farm-engine'")
		}, "farm-engine exists"},
		"notes are in an agent's namespace": {func(fx *setFixture) {
			fx.exec("INSERT INTO namespace_permissions (actor_id, namespace, can_read) SELECT id, 'farm-cow', true FROM actors WHERE name = 'owner'")
		}, "conflicts with an existing namespace"},
		"no web user with the owner's name": {func(fx *setFixture) { fx.opts.owner = "nobody" }, "no web user named nobody"},
		"no provider key":                   {func(fx *setFixture) { fx.opts.providerKey = "" }, providerKeyEnv + " is not set"},
		"replace with no provider key": {func(fx *setFixture) {
			fx.opts.providerKey, fx.opts.replaceKey = "", true
		}, "needs " + providerKeyEnv},
		"no service key": {func(fx *setFixture) { fx.opts.serviceKey = "" }, "64 hexadecimal"},
		"no encryption key": {func(fx *setFixture) {
			fx.exec("UPDATE config SET value = '' WHERE key = 'virtual_agent_encryption_key'")
		}, "not configured"},
		"the service key of another account": {func(fx *setFixture) {
			fx.exec("INSERT INTO agent_api_keys (actor_id, key_hash, key_salt, key_lookup_hash) SELECT id, 'h', 's', $1 FROM actors WHERE name = 'owner'",
				auth.TokenLookupHash(firstServiceKey))
		}, "another account"},
		"a setting the server does not have": {func(fx *setFixture) {
			fx.set.Settings = append(fx.set.Settings, settingChange{Key: "no_such_setting"})
		}, "no_such_setting"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newSetFixture(t)
			c.prepare(fx)
			fx.refused(c.want)
		})
	}
}

func TestReadAgentSetRefusals(t *testing.T) {
	for name, c := range map[string]struct{ old, new, want string }{
		"unknown field":      {`"personality"`, `"personalty"`, "personalty"},
		"bad name":           {`"farm-cow"`, `"Farm Cow"`, "not a valid account name"},
		"no service name":    {`"farm-engine"`, `""`, "not a valid account name"},
		"no realm":           {`"realm": "farm"`, `"realm": ""`, "realm"},
		"name twice":         {`"farm-dreamer"`, `"farm-cow"`, "twice"},
		"unknown provider":   {`"farm-cow", "provider": "openrouter"`, `"farm-cow", "provider": "openruter"`, "Unsupported provider"},
		"two providers":      {`"farm-dreamer", "provider": "openrouter"`, `"farm-dreamer", "provider": "openai"`, "more than one provider"},
		"unknown dream mode": {`"sim"`, `"simm"`, "dream_mode"},
		"no model":           {`"model": "some/model", "personality"`, `"model": "", "personality"`, "no model"},
		"no file":            {`"cow.md"`, `"bull.md"`, "bull.md"},
		"text after the end": {"\n    ]\n}", "\n    ]\n}}", "after the end"},
		"empty file":         {`"cow.md"`, `"empty.md"`, "is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			if strings.Count(testSet, c.old) != 1 {
				t.Fatalf("%q is not in the set once", c.old)
			}
			_, err := readAgentSet(setFile(t, strings.Replace(testSet, c.old, c.new, 1)))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want one with %q", err, c.want)
			}
		})
	}
}
