package oauth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/attempts"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These tests issue MCP OAuth tokens through the real token endpoint and
// check them with the real /mcp middleware, against a real Postgres with the
// production schema (LLM-1113). testutil.ScratchDB says when they run.

type dbHarness struct {
	*harness
	pool  *pgxpool.Pool
	store *config.Store
	mcp   *auth.MCPAuth
}

type noEvents struct{}

func (noEvents) Broadcast(string, any) {}

func newDBHarness(t *testing.T) *dbHarness {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	store := config.NewStore()
	store.Set("mcp_oauth_bearer_secret", testSecret)
	store.Set("signup_funnel_since", "2026-10-01T00:00:00Z")
	cache := actors.NewCache(pool)
	keys := &auth.APIKeys{DB: pool}
	rt := New(pool, store, cache, keys, logger.New(pool, cache, ""), attempts.NewLoginGuard(nil), "")
	mux := httpapi.NewRawMux("", http.HandlerFunc(httpapi.NotFound))
	rt.Register(mux)
	return &dbHarness{
		harness: &harness{t: t, rt: rt, h: httpapi.WithState(httpapi.ParseJSONBody(mux))},
		pool:    pool,
		store:   store,
		mcp:     &auth.MCPAuth{DB: pool, Config: store, APIKeys: keys, Events: noEvents{}, BaseURL: "https://memory.example.org"},
	}
}

func (d *dbHarness) insertActor(name string) int {
	d.t.Helper()
	var id int
	if err := d.pool.QueryRow(context.Background(), "INSERT INTO actors (name) VALUES ($1) RETURNING id", name).Scan(&id); err != nil {
		d.t.Fatal(err)
	}
	return id
}

// insertKey gives the actor an API key, stored as registration stores one.
func (d *dbHarness) insertKey(actorID int) string {
	d.t.Helper()
	raw := make([]byte, 32)
	rand.Read(raw)
	key := hex.EncodeToString(raw)
	salt := hex.EncodeToString(raw[:16])
	hash, err := auth.Hash(key, salt)
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.pool.Exec(context.Background(),
		"INSERT INTO agent_api_keys (actor_id, key_hash, key_salt, key_lookup_hash, label) VALUES ($1, $2, $3, $4, 'default')",
		actorID, hash, salt, auth.TokenLookupHash(key)); err != nil {
		d.t.Fatal(err)
	}
	return key
}

// deleteActor removes the actor row and its keys, which is what the admin
// delete does to the two tables these tests read.
func (d *dbHarness) deleteActor(id int) {
	d.t.Helper()
	ctx := context.Background()
	if _, err := d.pool.Exec(ctx, "DELETE FROM agent_api_keys WHERE actor_id = $1", id); err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.pool.Exec(ctx, "DELETE FROM actors WHERE id = $1", id); err != nil {
		d.t.Fatal(err)
	}
	// The admin delete clears the actor cache after it commits.
	d.rt.Actors.Clear()
}

// serveMCP runs one /mcp request through the middleware and reports the
// account it ran as, or 0 when it was refused.
func (d *dbHarness) serveMCP(token string) (int, *httptest.ResponseRecorder) {
	var actorID int
	h := httpapi.WithState(d.mcp.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actorID = httpapi.StateOf(r).MCPActorID
		w.WriteHeader(http.StatusNoContent)
	})))
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return actorID, rec
}

// A token issued for account A (name N) logs in as A while A lives, and is
// refused once A is deleted and account B registers N. B's own token logs
// in as B.
func TestIssuedTokenRefusedAfterNameReuse(t *testing.T) {
	d := newDBHarness(t)
	a := d.insertActor("nora")
	keyA := d.insertKey(a)

	rec := d.do(http.MethodPost, "/oauth/token", formHeader(""), "grant_type=client_credentials&client_id=nora&client_secret="+keyA)
	if rec.Code != http.StatusOK {
		t.Fatalf("token for A: %d %s", rec.Code, rec.Body.String())
	}
	tokenA := decode(t, rec)["access_token"].(string)
	if got, rec := d.serveMCP(tokenA); got != a {
		t.Fatalf("A's token while A lives: actor %d, %d %s", got, rec.Code, rec.Body.String())
	}

	d.deleteActor(a)
	b := d.insertActor("nora")
	keyB := d.insertKey(b)

	if got, rec := d.serveMCP(tokenA); got != 0 || rec.Code != http.StatusUnauthorized {
		t.Fatalf("A's token after B took the name: actor %d, %d %s", got, rec.Code, rec.Body.String())
	}

	rec = d.do(http.MethodPost, "/oauth/token", formHeader(""), "grant_type=client_credentials&client_id=nora&client_secret="+keyB)
	if rec.Code != http.StatusOK {
		t.Fatalf("token for B: %d %s", rec.Code, rec.Body.String())
	}
	tokenB := decode(t, rec)["access_token"].(string)
	if tokenB == tokenA {
		t.Fatal("B got A's token")
	}
	if got, _ := d.serveMCP(tokenB); got != b {
		t.Fatalf("B's token: actor %d", got)
	}
}

// A public client's code is bound to the account that logged in. If that
// account is deleted and the name registered again before the code is
// spent, the exchange gives no token.
func TestPublicCodeRefusedAfterNameReuse(t *testing.T) {
	d := newDBHarness(t)
	a := d.insertActor("nora")
	d.rt.verifyPassword = func(ctx context.Context, conn db.DB, username, pw string) (*auth.PasswordAccount, error) {
		if username == "nora" && pw == password {
			return &auth.PasswordAccount{ID: a, Name: "nora", OAuthSalt: d.salt(a)}, nil
		}
		return nil, nil
	}

	// Control: with A alive the code gives A's token, which logs in as A.
	verifier, challenge := pkce()
	code, _ := codeFrom(t, d.login(authorizeParams(cimdClientID, challenge, nil), "nora", password, ""))
	tok := d.exchange(url.Values{"code": {code}, "code_verifier": {verifier}, "client_id": {cimdClientID}, "redirect_uri": {claudeCallback}})
	if tok.Code != http.StatusOK {
		t.Fatalf("control exchange: %d %s", tok.Code, tok.Body.String())
	}
	if got, _ := d.serveMCP(decode(t, tok)["access_token"].(string)); got != a {
		t.Fatalf("control token: actor %d", got)
	}

	verifier, challenge = pkce()
	code, _ = codeFrom(t, d.login(authorizeParams(cimdClientID, challenge, nil), "nora", password, ""))
	d.deleteActor(a)
	d.insertActor("nora")
	tok = d.exchange(url.Values{"code": {code}, "code_verifier": {verifier}, "client_id": {cimdClientID}, "redirect_uri": {claudeCallback}})
	if tok.Code != http.StatusBadRequest || decode(t, tok)["error"] != "invalid_grant" {
		t.Fatalf("exchange after the name was reused: %d %s", tok.Code, tok.Body.String())
	}
}

// A code from a login with the old password gives no token once the password
// is changed, so nobody can finish connecting with it.
func TestPublicCodeRefusedAfterPasswordChange(t *testing.T) {
	d := newDBHarness(t)
	a := d.insertActor("nora")
	d.rt.verifyPassword = func(ctx context.Context, conn db.DB, username, pw string) (*auth.PasswordAccount, error) {
		return &auth.PasswordAccount{ID: a, Name: "nora", OAuthSalt: d.salt(a)}, nil
	}
	verifier, challenge := pkce()
	code, _ := codeFrom(t, d.login(authorizeParams(cimdClientID, challenge, nil), "nora", password, ""))
	if _, err := d.pool.Exec(context.Background(), "UPDATE actors SET oauth_salt = 'new' WHERE id = $1", a); err != nil {
		t.Fatal(err)
	}
	tok := d.exchange(url.Values{"code": {code}, "code_verifier": {verifier}, "client_id": {cimdClientID}, "redirect_uri": {claudeCallback}})
	if tok.Code != http.StatusBadRequest || decode(t, tok)["error"] != "invalid_grant" {
		t.Fatalf("exchange after the change: %d %s", tok.Code, tok.Body.String())
	}
}

// salt is the account's oauth_salt as a password login reads it.
func (d *dbHarness) salt(id int) (salt string) {
	d.t.Helper()
	if err := d.pool.QueryRow(context.Background(), "SELECT COALESCE(oauth_salt, '') FROM actors WHERE id = $1", id).Scan(&salt); err != nil {
		d.t.Fatal(err)
	}
	return salt
}

// With no signing secret there is no token to give (LLM-1288): one made with
// an empty secret is one anyone can compute.
func TestIssueTokenWithoutSecret(t *testing.T) {
	d := newDBHarness(t)
	a := d.insertActor("nora")
	d.store.Set("mcp_oauth_bearer_secret", "")
	if _, err := d.rt.issueToken(context.Background(), a, "nora", nil); !errors.Is(err, ErrNoSigningSecret) {
		t.Fatalf("empty secret: %v", err)
	}
}

// issueToken by itself: an id that was deleted, even with its name now held
// by another account, gives errAgentGone.
func TestIssueTokenForDeletedAccount(t *testing.T) {
	d := newDBHarness(t)
	a := d.insertActor("nora")
	if _, err := d.rt.issueToken(context.Background(), a, "nora", nil); err != nil {
		t.Fatal(err)
	}
	d.deleteActor(a)
	d.insertActor("nora")
	if _, err := d.rt.issueToken(context.Background(), a, "nora", nil); !errors.Is(err, errAgentGone) {
		t.Fatalf("deleted id: %v", err)
	}
}

// replacingKeys is the real API key check; right after a key matches, the
// account is deleted and its name registered again, before the token
// endpoint reads the salt. It makes the window between proof and issue
// deterministic.
type replacingKeys struct {
	real     KeyFinder
	d        *dbHarness
	name     string
	replaced bool
}

func (k *replacingKeys) Find(ctx context.Context, token string, actorID int) (*auth.APIKeyMatch, error) {
	match, err := k.real.Find(ctx, token, actorID)
	if err == nil && match != nil && !k.replaced {
		k.replaced = true
		k.d.deleteActor(actorID)
		k.d.insertActor(k.name)
	}
	return match, err
}

// Both API-key grants carry the id the key proved into the token: when that
// account is replaced after the key check, the endpoint gives no token
// rather than one for the new holder of the name.
func TestAPIKeyGrantsRefusedWhenAccountReplacedBeforeIssue(t *testing.T) {
	for _, grant := range []string{"client_credentials", "connector code"} {
		t.Run(grant, func(t *testing.T) {
			d := newDBHarness(t)
			a := d.insertActor("nora")
			key := d.insertKey(a)
			keys := &replacingKeys{real: d.rt.APIKeys, d: d, name: "nora"}
			d.rt.APIKeys = keys

			var rec *httptest.ResponseRecorder
			if grant == "client_credentials" {
				rec = d.do(http.MethodPost, "/oauth/token", formHeader(""), "grant_type=client_credentials&client_id=nora&client_secret="+key)
			} else {
				verifier, challenge := pkce()
				first := d.do(http.MethodGet, "/authorize?"+authorizeParams("nora", challenge, nil).Encode(), nil, "")
				second := d.do(http.MethodGet, hrefOf(t, first.Body.String()), nil, "")
				code, _ := codeFrom(t, second)
				if code == "" {
					t.Fatalf("no code: %d %s", second.Code, second.Body.String())
				}
				rec = d.exchange(url.Values{"code": {code}, "code_verifier": {verifier}, "client_id": {"nora"}, "client_secret": {key}, "redirect_uri": {claudeCallback}})
			}
			if !keys.replaced {
				t.Fatal("the key check never matched, so nothing was replaced")
			}
			body := decode(t, rec)
			if _, has := body["access_token"]; has || rec.Code != http.StatusUnauthorized || body["error"] != "invalid_client" {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// revokeKeySQL is the emergency revoke for a leaked API key, as the auth
// codebase note gives it: the key and the account's oauth_salt in one
// statement. No route revokes a key.
const revokeKeySQL = `WITH k AS (UPDATE agent_api_keys SET revoked_at = NOW() WHERE id = $1 RETURNING actor_id)
UPDATE actors SET oauth_salt = replace(gen_random_uuid()::text, '-', '') WHERE id IN (SELECT actor_id FROM k)`

// A token minted from an API key depends on the account's name and salt, not
// on the key (LLM-1289). Revoking the key alone leaves the token working;
// the runbook's statement, which also gives the account a new salt, refuses
// both at once, and the revoked key mints no new token.
func TestRevokedKeysTokenRefused(t *testing.T) {
	d := newDBHarness(t)
	a := d.insertActor("nora")
	key := d.insertKey(a)
	var keyID int
	if err := d.pool.QueryRow(context.Background(), "SELECT id FROM agent_api_keys WHERE actor_id = $1", a).Scan(&keyID); err != nil {
		t.Fatal(err)
	}
	rec := d.do(http.MethodPost, "/oauth/token", formHeader(""), "grant_type=client_credentials&client_id=nora&client_secret="+key)
	if rec.Code != http.StatusOK {
		t.Fatalf("token: %d %s", rec.Code, rec.Body.String())
	}
	token := decode(t, rec)["access_token"].(string)
	if got, rec := d.serveMCP(token); got != a {
		t.Fatalf("token before: actor %d, %d %s", got, rec.Code, rec.Body.String())
	}

	if _, err := d.pool.Exec(context.Background(), "UPDATE agent_api_keys SET revoked_at = NOW() WHERE id = $1", keyID); err != nil {
		t.Fatal(err)
	}
	if got, rec := d.serveMCP(key); got != 0 || rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key: actor %d, %d %s", got, rec.Code, rec.Body.String())
	}
	if got, _ := d.serveMCP(token); got != a {
		t.Fatalf("the key alone should not revoke the token: actor %d", got)
	}

	if _, err := d.pool.Exec(context.Background(), revokeKeySQL, keyID); err != nil {
		t.Fatal(err)
	}
	if got, rec := d.serveMCP(token); got != 0 || rec.Code != http.StatusUnauthorized {
		t.Fatalf("token after the runbook: actor %d, %d %s", got, rec.Code, rec.Body.String())
	}
	rec = d.do(http.MethodPost, "/oauth/token", formHeader(""), "grant_type=client_credentials&client_id=nora&client_secret="+key)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("new token from the revoked key: %d %s", rec.Code, rec.Body.String())
	}
}

// revokeAfterFind is the API key check with the emergency revoke landing
// right after it passes: the exchange has checked the key, and the revoke
// commits before the token is issued.
type revokeAfterFind struct {
	inner  KeyFinder
	revoke func()
}

func (k revokeAfterFind) Find(ctx context.Context, token string, actorID int) (*auth.APIKeyMatch, error) {
	match, err := k.inner.Find(ctx, token, actorID)
	if match != nil {
		k.revoke()
	}
	return match, err
}

// An exchange that passed the key check just before the emergency revoke
// committed gets no token (LLM-1289). If it read the salt only after the
// check, it would sign with the new salt and get a token that works.
func TestRevokeDuringExchangeGivesNoToken(t *testing.T) {
	d := newDBHarness(t)
	a := d.insertActor("nora")
	key := d.insertKey(a)
	var keyID int
	if err := d.pool.QueryRow(context.Background(), "SELECT id FROM agent_api_keys WHERE actor_id = $1", a).Scan(&keyID); err != nil {
		t.Fatal(err)
	}
	d.rt.APIKeys = revokeAfterFind{inner: d.rt.APIKeys, revoke: func() {
		if _, err := d.pool.Exec(context.Background(), revokeKeySQL, keyID); err != nil {
			t.Error(err)
		}
	}}
	rec := d.do(http.MethodPost, "/oauth/token", formHeader(""), "grant_type=client_credentials&client_id=nora&client_secret="+key)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("token after a revoke mid-exchange: %d %s", rec.Code, rec.Body.String())
	}
}
