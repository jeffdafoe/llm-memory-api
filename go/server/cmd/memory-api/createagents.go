package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/admin"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/nslock"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
)

// The two secrets of create-agents. They come from the environment for the
// reason given at createUserPasswordEnv: any user on the server can read a
// command line.
const (
	serviceKeyEnv  = "MEMORY_API_SERVICE_KEY"
	providerKeyEnv = "MEMORY_API_PROVIDER_KEY"
)

// createAgentsLock is the advisory lock that lets one create-agents run at a
// time. The number only has to differ from the other lock keys.
const createAgentsLock = 1490001

// baseRealm is the realm the rest of the server assumes for an account that
// has none.
const baseRealm = "llm-memory"

// noChanges is the report of a run that found everything in place. Callers
// compare it to know if the server needs a restart.
const noChanges = "No changes."

// errCommit marks a failure at the commit. If the connection was lost, the
// database may have saved the changes all the same.
var errCommit = errors.New("commit")

// agentName is the shape of the names in an agent set. A name is also a
// namespace, and actors.name holds 50 characters.
var agentName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,49}$`)

// agentSet is the file create-agents reads: the accounts that one
// application, such as a game, needs on this server.
type agentSet struct {
	// Realm is the realm of every account in the set.
	Realm string `json:"realm"`
	// Service is the application's own account. It logs in with an API key
	// and calls the agents that have used_by_service.
	Service struct {
		Name string `json:"name"`
	} `json:"service"`
	Agents []agentSpec `json:"agents"`
	// Settings are config rows to change in the run that creates the service
	// account.
	Settings []settingChange `json:"settings"`
}

// agentSpec is one virtual agent.
type agentSpec struct {
	Name          string   `json:"name"`
	Provider      string   `json:"provider"`
	Model         string   `json:"model"`
	Personality   string   `json:"personality"`
	Expertise     []string `json:"expertise"`
	DreamMode     string   `json:"dream_mode"`
	Learning      bool     `json:"learning_enabled"`
	BudgetDaily   *float64 `json:"cost_budget_daily"`
	BudgetMonthly *float64 `json:"cost_budget_monthly"`
	// Configuration is agent_configuration.configuration: the provider
	// settings, max_tokens, temperature and cache_prompts among them.
	Configuration map[string]any `json:"configuration"`
	// InstructionsFile is a text file, relative to the set's file.
	InstructionsFile string `json:"instructions_file"`
	// UsedByService lets the service account call the agent, and read, write
	// and delete notes in its namespace.
	UsedByService bool `json:"used_by_service"`

	instructions string
}

// settingChange changes a config value, but only from the value named in
// From. A server whose owner chose another value keeps it.
type settingChange struct {
	Key  string `json:"key"`
	From string `json:"from"`
	To   string `json:"to"`
}

// createAgentsOptions is what a run gets besides the set.
type createAgentsOptions struct {
	owner       string
	serviceKey  string
	providerKey string
	replaceKey  bool
}

// createAgentsCommand is `memory-api create-agents [-owner <user>]
// [-replace-provider-key] <set.json>`: it creates the accounts of an agent
// set. It is a command and not an admin route because it makes the accounts
// belong to the system actor. That exempts them from the limits of an
// ordinary account, and only somebody who can already write to the database
// may give that.
//
// Everything runs in one transaction, so a run that fails leaves nothing
// behind. A second run adds what is missing and leaves an agent that exists
// as its owner set it.
func createAgentsCommand(args []string) int {
	flags := flag.NewFlagSet("create-agents", flag.ContinueOnError)
	owner := flags.String("owner", "", "web user who also gets the set's realm")
	replaceKey := flags.Bool("replace-provider-key", false, "store the provider key on agents that already have one")
	flags.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: memory-api create-agents [-owner <user>] [-replace-provider-key] <set.json>")
		flags.PrintDefaults()
		fmt.Fprintln(os.Stderr, serviceKeyEnv+" is the API key of the service account: 64 hexadecimal characters that you make.")
		fmt.Fprintln(os.Stderr, providerKeyEnv+" is the key for the agents' model provider.")
	}
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if flags.NArg() != 1 {
		flags.Usage()
		return 1
	}
	ctx := context.Background()
	err := func() error {
		set, err := readAgentSet(flags.Arg(0))
		if err != nil {
			return err
		}
		url, err := databaseURL()
		if err != nil {
			return err
		}
		pool, err := pgxpool.New(ctx, url)
		if err != nil {
			return err
		}
		defer pool.Close()
		return createAgents(ctx, pool, set, createAgentsOptions{
			owner:       *owner,
			serviceKey:  strings.TrimSpace(os.Getenv(serviceKeyEnv)),
			providerKey: strings.TrimSpace(os.Getenv(providerKeyEnv)),
			replaceKey:  *replaceKey,
		}, os.Stdout, os.Stderr)
	}()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Failed:", err.Error())
		if errors.Is(err, errCommit) {
			fmt.Fprintln(os.Stderr, "It is not known if the changes were saved. Run the command again, and then restart the server, also if it reports no changes.")
		} else {
			fmt.Fprintln(os.Stderr, "Nothing was changed.")
		}
		return 1
	}
	return 0
}

// readAgentSet reads and checks a set and its instruction files.
func readAgentSet(path string) (*agentSet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var set agentSet
	decoder := json.NewDecoder(bytes.NewReader(data))
	// A misspelled field is an error, not a setting that is silently lost.
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&set); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// Decode reads one JSON value. Anything after it is a damaged file.
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s: there is text after the end of the JSON", path)
	}
	if !agentName.MatchString(set.Realm) {
		return nil, fmt.Errorf("%s: realm %q is not a valid name", path, set.Realm)
	}
	if len(set.Agents) == 0 {
		return nil, fmt.Errorf("%s: no agents", path)
	}
	seen := map[string]bool{}
	for _, name := range append([]string{set.Service.Name}, set.agentNames()...) {
		if !agentName.MatchString(name) {
			return nil, fmt.Errorf("%s: %q is not a valid account name", path, name)
		}
		if seen[name] {
			return nil, fmt.Errorf("%s: %s is there twice", path, name)
		}
		seen[name] = true
	}
	for i := range set.Agents {
		// By index: a range value would be a copy of the agent, and the
		// changes below would be lost.
		if err := set.Agents[i].complete(filepath.Dir(path)); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", path, set.Agents[i].Name, err)
		}
		// One key is stored on every agent. With two providers it would go to
		// a company it does not belong to.
		if set.Agents[i].Provider != set.Agents[0].Provider {
			return nil, fmt.Errorf("%s: the agents use more than one provider (%s and %s)",
				path, set.Agents[0].Provider, set.Agents[i].Provider)
		}
	}
	return &set, nil
}

func (s *agentSet) agentNames() []string {
	names := make([]string, len(s.Agents))
	for i, a := range s.Agents {
		names[i] = a.Name
	}
	return names
}

// complete checks an agent, fills its defaults and reads its instructions.
func (a *agentSpec) complete(dir string) error {
	if a.Model == "" {
		return errors.New("no model")
	}
	if a.DreamMode == "" {
		a.DreamMode = "none"
	}
	if !slices.Contains(admin.DreamModes, a.DreamMode) {
		return fmt.Errorf("unknown dream_mode %q", a.DreamMode)
	}
	if a.Expertise == nil {
		a.Expertise = []string{}
	}
	if a.Configuration == nil {
		a.Configuration = map[string]any{}
	}
	// This makes no call. It fails for a provider the server does not have.
	if _, err := (&providers.Providers{}).CreateProvider(a.Provider, a.Model, "", nil); err != nil {
		return err
	}
	// The server refuses to run a model of its registry when the stored
	// version differs from its own, so the version is not the file's to give.
	delete(a.Configuration, "_configVersion")
	version, err := providers.GetModelConfigVersion(a.Provider, a.Model)
	if err != nil {
		return err
	}
	if version != 0 {
		a.Configuration["_configVersion"] = version
	}
	if a.InstructionsFile == "" {
		return nil
	}
	text, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(a.InstructionsFile)))
	if err != nil {
		return err
	}
	// A checkout on Windows can have CRLF line ends.
	a.instructions = strings.TrimSpace(strings.ReplaceAll(string(text), "\r\n", "\n"))
	if a.instructions == "" {
		return fmt.Errorf("%s is empty", a.InstructionsFile)
	}
	return nil
}

// agentCreator is one run of createAgents. Its methods work in one
// transaction and write what they changed to the report.
type agentCreator struct {
	tx       pgx.Tx
	set      *agentSet
	opts     createAgentsOptions
	keys     *providers.Providers
	systemID int
	report   []string
	// skipped is what the run was asked to do and did not. It is not a
	// change, so it is printed apart from the report.
	skipped []string
}

func (c *agentCreator) changed(format string, args ...any) {
	c.report = append(c.report, fmt.Sprintf(format, args...))
}

// createAgents creates what is missing of set and prints what it changed. On
// an error the database is as it was.
func createAgents(ctx context.Context, pool db.DB, set *agentSet, opts createAgentsOptions, out, errOut io.Writer) error {
	if !auth.LooksLikeAPIKey(opts.serviceKey) {
		return fmt.Errorf("%s must be 64 hexadecimal characters", serviceKeyEnv)
	}
	if opts.replaceKey && opts.providerKey == "" {
		return fmt.Errorf("-replace-provider-key needs %s", providerKeyEnv)
	}
	// Loaded for the key that encrypts the agents' provider keys.
	store := config.NewStore()
	if err := store.Load(ctx, pool); err != nil {
		return err
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	// Does nothing after a commit.
	defer tx.Rollback(ctx)
	c := &agentCreator{tx: tx, set: set, opts: opts, keys: &providers.Providers{Config: store}}
	if err := c.run(ctx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%w: %w", errCommit, err)
	}

	for _, line := range c.skipped {
		fmt.Fprintln(errOut, line)
	}
	if len(c.report) == 0 {
		fmt.Fprintln(out, noChanges)
		return nil
	}
	for _, line := range c.report {
		fmt.Fprintln(out, line)
	}
	fmt.Fprintln(out, "Restart the server (systemctl restart memory-api-go), so that it reads the changes.")
	return nil
}

func (c *agentCreator) run(ctx context.Context) error {
	// A wait for a lock that somebody else holds ends with an error.
	if _, err := c.tx.Exec(ctx, "SET LOCAL lock_timeout = '10s'"); err != nil {
		return err
	}
	if _, err := c.tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", createAgentsLock); err != nil {
		return err
	}
	if err := c.tx.QueryRow(ctx, "SELECT id FROM actors WHERE name = 'system'").Scan(&c.systemID); err != nil {
		return fmt.Errorf("the system actor: %w", err)
	}
	// All the namespaces at once, before ClaimNamespace locks the documents
	// table for the first new name: it takes the two in that order.
	names := append(c.set.agentNames(), c.set.Service.Name)
	if err := nslock.LockNamespacesExclusive(ctx, c.tx, names...); err != nil {
		return err
	}
	serviceID, created, err := c.service(ctx)
	if err != nil {
		return err
	}
	for i := range c.set.Agents {
		if err := c.agent(ctx, &c.set.Agents[i], serviceID); err != nil {
			return fmt.Errorf("%s: %w", c.set.Agents[i].Name, err)
		}
	}
	if err := c.serviceKey(ctx, serviceID); err != nil {
		return err
	}
	if err := c.hostRealm(ctx); err != nil {
		return err
	}
	if c.opts.owner != "" {
		if err := c.ownerRealm(ctx); err != nil {
			return err
		}
	}
	// Later runs leave the settings alone: the owner may have changed one
	// back.
	if created {
		return c.settings(ctx)
	}
	return nil
}

// existing is an account of the set that is already there.
type existing struct {
	id     int
	hasKey bool
	// provider is "" for the service account.
	provider string
}

// find returns the account with that name, or nil. An account that does not
// belong to the system actor, or is of another kind or realm, is an error: on a server where people can sign up,
// anybody could have taken the name, and would get the set's access with it.
func (c *agentCreator) find(ctx context.Context, name string, virtual bool) (*existing, error) {
	var e existing
	var ours bool
	err := c.tx.QueryRow(ctx,
		`SELECT a.id, ac.api_key IS NOT NULL, COALESCE(ac.provider, ''),
                COALESCE(a.created_by = $2 AND ac.virtual = $3 AND $4 = ANY(a.realms), false)
         FROM actors a LEFT JOIN agent_configuration ac ON ac.actor_id = a.id
         WHERE a.name = $1`, name, c.systemID, virtual, c.set.Realm).Scan(&e.id, &e.hasKey, &e.provider, &ours)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !ours {
		return nil, fmt.Errorf("an account named %s exists, and it is not one that this command makes", name)
	}
	return &e, nil
}

// insertActor creates the actors row. It sets no passphrase, so nobody can
// log in as the account with one.
func (c *agentCreator) insertActor(ctx context.Context, name, status string, expertise []string) (int, error) {
	claim, err := actors.ClaimNamespace(ctx, c.tx, name)
	if err != nil {
		return 0, err
	}
	if !claim.Available {
		return 0, fmt.Errorf("%s: %s", name, claim.Reason)
	}
	tags, err := json.Marshal(expertise)
	if err != nil {
		return 0, err
	}
	var id int
	err = c.tx.QueryRow(ctx,
		`INSERT INTO actors (name, status, created_by, realms, expertise)
         VALUES ($1, $2, $3, $4, $5::jsonb) RETURNING id`,
		name, status, c.systemID, []string{c.set.Realm}, string(tags)).Scan(&id)
	return id, err
}

// service creates the service account if it is not there.
func (c *agentCreator) service(ctx context.Context) (id int, created bool, err error) {
	name := c.set.Service.Name
	found, err := c.find(ctx, name, false)
	if err != nil {
		return 0, false, err
	}
	if found != nil {
		return found.id, false, nil
	}
	id, err = c.insertActor(ctx, name, "active", []string{})
	if err != nil {
		return 0, false, err
	}
	if _, err := c.tx.Exec(ctx, "INSERT INTO agent_configuration (actor_id, virtual) VALUES ($1, false)", id); err != nil {
		return 0, false, err
	}
	c.changed("%s: service account created", name)
	return id, true, nil
}

// agent creates one virtual agent if it is not there, and gives it what it
// lacks: a provider key, and the service account's access.
func (c *agentCreator) agent(ctx context.Context, a *agentSpec, serviceID int) error {
	found, err := c.find(ctx, a.Name, true)
	if err != nil {
		return err
	}
	created := found == nil
	if created {
		id, err := c.insertAgent(ctx, a)
		if err != nil {
			return err
		}
		found = &existing{id: id, provider: a.Provider}
		c.changed("%s: created", a.Name)
	}
	// An agent that the owner moved to another provider keeps its key, or has
	// none: this key must not go to that provider.
	if found.provider == a.Provider && (!found.hasKey || c.opts.replaceKey) {
		if c.opts.providerKey == "" {
			return fmt.Errorf("it has no provider key, and %s is not set", providerKeyEnv)
		}
		encrypted, err := c.keys.EncryptAPIKey(c.opts.providerKey)
		if err != nil {
			return err
		}
		// The provider is in the WHERE too, because the dashboard can change it
		// after find read it.
		stored, err := c.tx.Exec(ctx, "UPDATE agent_configuration SET api_key = $1 WHERE actor_id = $2 AND provider = $3",
			encrypted, found.id, a.Provider)
		if err != nil {
			return err
		}
		if stored.RowsAffected() == 0 {
			return errors.New("its provider changed during this run")
		}
		if !created {
			c.changed("%s: provider key stored", a.Name)
		}
	}
	if found.provider != a.Provider && c.opts.replaceKey {
		c.skipped = append(c.skipped, fmt.Sprintf("%s: provider key not stored, its provider is now %s", a.Name, found.provider))
	}
	if !a.UsedByService {
		return nil
	}
	call, err := c.tx.Exec(ctx,
		"INSERT INTO virtual_agent_access (virtual_agent_id, grantee_actor_id) VALUES ($1, $2) ON CONFLICT DO NOTHING",
		found.id, serviceID)
	if err != nil {
		return err
	}
	notes, err := c.tx.Exec(ctx,
		`INSERT INTO namespace_permissions (actor_id, namespace, can_read, can_write, can_delete)
         VALUES ($1, $2, true, true, true) ON CONFLICT DO NOTHING`, serviceID, a.Name)
	if err != nil {
		return err
	}
	if !created && call.RowsAffected()+notes.RowsAffected() > 0 {
		c.changed("%s: access given to %s", a.Name, c.set.Service.Name)
	}
	return nil
}

func (c *agentCreator) insertAgent(ctx context.Context, a *agentSpec) (int, error) {
	configuration, err := json.Marshal(a.Configuration)
	if err != nil {
		return 0, err
	}
	id, err := c.insertActor(ctx, a.Name, "available", a.Expertise)
	if err != nil {
		return 0, err
	}
	_, err = c.tx.Exec(ctx,
		`INSERT INTO agent_configuration (actor_id, virtual, provider, model, personality, startup_instructions,
                                          configuration, dream_mode, learning_enabled, cost_budget_daily, cost_budget_monthly)
         VALUES ($1, true, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6, $7, $8, $9, $10)`,
		id, a.Provider, a.Model, a.Personality, a.instructions,
		string(configuration), a.DreamMode, a.Learning, a.BudgetDaily, a.BudgetMonthly)
	return id, err
}

// serviceKey makes the given key the only one of the service account.
func (c *agentCreator) serviceKey(ctx context.Context, serviceID int) error {
	lookup := auth.TokenLookupHash(c.opts.serviceKey)
	var holder int
	err := c.tx.QueryRow(ctx,
		"SELECT actor_id FROM agent_api_keys WHERE key_lookup_hash = $1 AND revoked_at IS NULL", lookup).Scan(&holder)
	switch {
	case err == nil && holder == serviceID:
		return nil
	case err == nil:
		return fmt.Errorf("%s is the key of another account", serviceKeyEnv)
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	salt := auth.GenerateSalt()
	hash, err := auth.Hash(c.opts.serviceKey, salt)
	if err != nil {
		return err
	}
	revoked, err := c.tx.Exec(ctx, "UPDATE agent_api_keys SET revoked_at = NOW() WHERE actor_id = $1 AND revoked_at IS NULL", serviceID)
	if err != nil {
		return err
	}
	if _, err := c.tx.Exec(ctx,
		"INSERT INTO agent_api_keys (actor_id, key_hash, key_salt, key_lookup_hash, label) VALUES ($1, $2, $3, $4, 'create-agents')",
		serviceID, hash, salt, lookup); err != nil {
		return err
	}
	if revoked.RowsAffected() > 0 {
		c.changed("%s: API key replaced, the old one no longer works", c.set.Service.Name)
	} else {
		c.changed("%s: API key stored", c.set.Service.Name)
	}
	return nil
}

// hostRealm adds the set's realm to hosted_realms, the realms that the
// dashboard offers.
func (c *agentCreator) hostRealm(ctx context.Context) error {
	var value string
	if err := c.tx.QueryRow(ctx, "SELECT value FROM config WHERE key = 'hosted_realms' FOR UPDATE").Scan(&value); err != nil {
		return fmt.Errorf("the hosted_realms setting: %w", err)
	}
	hosted := []string{}
	for _, realm := range strings.Split(value, ",") {
		if realm = strings.TrimSpace(realm); realm != "" {
			hosted = append(hosted, realm)
		}
	}
	if slices.Contains(hosted, c.set.Realm) {
		return nil
	}
	return c.setConfig(ctx, "hosted_realms", strings.Join(append(hosted, c.set.Realm), ","))
}

func (c *agentCreator) setConfig(ctx context.Context, key, value string) error {
	if _, err := c.tx.Exec(ctx, "UPDATE config SET value = $1, updated_at = NOW() WHERE key = $2", value, key); err != nil {
		return err
	}
	c.changed("setting %s changed", key)
	return nil
}

// ownerRealm adds the set's realm to the owner's web account, which the
// application asks for at login.
func (c *agentCreator) ownerRealm(ctx context.Context) error {
	var id int
	var realms []string
	err := c.tx.QueryRow(ctx,
		"SELECT id, realms FROM actors WHERE name = $1 AND password_hash IS NOT NULL FOR UPDATE", c.opts.owner).Scan(&id, &realms)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("there is no web user named %s", c.opts.owner)
	}
	if err != nil {
		return err
	}
	if slices.Contains(realms, c.set.Realm) {
		return nil
	}
	if len(realms) == 0 {
		realms = []string{baseRealm}
	}
	if _, err := c.tx.Exec(ctx, "UPDATE actors SET realms = $1 WHERE id = $2", append(realms, c.set.Realm), id); err != nil {
		return err
	}
	c.changed("%s: realm %s added", c.opts.owner, c.set.Realm)
	return nil
}

func (c *agentCreator) settings(ctx context.Context) error {
	for _, s := range c.set.Settings {
		var value string
		err := c.tx.QueryRow(ctx, "SELECT value FROM config WHERE key = $1 FOR UPDATE", s.Key).Scan(&value)
		if err != nil {
			return fmt.Errorf("the %s setting: %w", s.Key, err)
		}
		if value != s.From {
			continue
		}
		if err := c.setConfig(ctx, s.Key, s.To); err != nil {
			return err
		}
	}
	return nil
}
