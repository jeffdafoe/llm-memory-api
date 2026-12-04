package main

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// These tests run the command's SQL on a real Postgres with the production
// schema. norma (1) has a password, a web session and an agent session. bob
// (2) has a password and a web session, and no test may touch them.
type userFixture struct {
	t    *testing.T
	pool *pgxpool.Pool
}

// account is what a password change replaces.
type account struct{ hash, passwordSalt, oauthSalt string }

func newUserFixture(t *testing.T) *userFixture {
	t.Helper()
	fx := &userFixture{t: t, pool: testutil.ScratchDB(t, testutil.RealSchema(t)...)}
	fx.exec("INSERT INTO actors (id, name) VALUES (1, 'norma'), (2, 'bob')")
	fx.exec("SELECT setval(pg_get_serial_sequence('actors', 'id'), 2)")
	for id := 1; id <= 2; id++ {
		salt := auth.GenerateSalt()
		hash, err := auth.HashPassword("the old password", salt)
		if err != nil {
			t.Fatal(err)
		}
		fx.exec("UPDATE actors SET password_hash = $1, password_salt = $2 WHERE id = $3", hash, salt, id)
	}
	fx.addSession(fx.pool, 1, auth.SessionKindWeb, "norma-web")
	fx.addSession(fx.pool, 1, auth.SessionKindAPI, "norma-agent")
	fx.addSession(fx.pool, 2, auth.SessionKindWeb, "bob-web")
	return fx
}

func (fx *userFixture) exec(sql string, args ...any) {
	fx.t.Helper()
	if _, err := fx.pool.Exec(context.Background(), sql, args...); err != nil {
		fx.t.Fatalf("%s: %v", sql, err)
	}
}

func (fx *userFixture) addSession(store interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}, actorID int, kind, token string) {
	fx.t.Helper()
	salt := auth.GenerateSalt()
	hash, err := auth.Hash(token, salt)
	if err != nil {
		fx.t.Fatal(err)
	}
	if _, err := store.Exec(context.Background(),
		`INSERT INTO sessions (actor_id, kind, token_hash, token_salt, token_lookup_hash, expires_at)
		 VALUES ($1, $2, $3, $4, $5, NOW() + INTERVAL '1 day')`,
		actorID, kind, hash, salt, auth.TokenLookupHash(token)); err != nil {
		fx.t.Fatal(err)
	}
}

func (fx *userFixture) account(name string) account {
	fx.t.Helper()
	var a account
	if err := fx.pool.QueryRow(context.Background(),
		"SELECT COALESCE(password_hash, ''), COALESCE(password_salt, ''), COALESCE(oauth_salt, '') FROM actors WHERE name = $1", name).
		Scan(&a.hash, &a.passwordSalt, &a.oauthSalt); err != nil {
		fx.t.Fatal(err)
	}
	return a
}

// live checks whether a token still opens a session, as the server looks it up
// when its cache does not hold the token.
func (fx *userFixture) live(token, kind string, want bool) {
	fx.t.Helper()
	row, err := (&auth.Sessions{DB: fx.pool}).Validate(context.Background(), token, kind)
	if err != nil {
		fx.t.Fatal(err)
	}
	if got := row != nil; got != want {
		fx.t.Errorf("session %s live: %v, want %v", token, got, want)
	}
}

func (fx *userFixture) run(name, password string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := createUser(ctx, fx.pool, name, password, &stdout, &stderr)
	return stdout.String(), err
}

// A new password ends the user's web sessions and changes the salt that the
// connected apps' tokens depend on, also when the password is the same one
// again, when the user has no oauth_salt yet, and when the stored hash is the
// unusable one that create-admin.yml repairs. The agent session and other
// users keep working.
func TestCreateUserPasswordEndsSessionsDB(t *testing.T) {
	for _, c := range []struct{ name, setup, password string }{
		{"new password", "", "a brand new password"},
		{"same password", "", "the old password"},
		{"no oauth_salt", "UPDATE actors SET oauth_salt = NULL WHERE id = 1", "a brand new password"},
		{"unusable hash", "UPDATE actors SET password_hash = '[object Promise]' WHERE id = 1", "a brand new password"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newUserFixture(t)
			if c.setup != "" {
				fx.exec(c.setup)
			}
			before, bob := fx.account("norma"), fx.account("bob")
			fx.live("norma-web", auth.SessionKindWeb, true)

			if _, err := fx.run("norma", c.password); err != nil {
				t.Fatal(err)
			}
			after := fx.account("norma")
			if !auth.VerifyPassword(c.password, after.passwordSalt, after.hash) {
				t.Error("the new password does not verify")
			}
			if len(after.oauthSalt) != 32 || after.oauthSalt == before.oauthSalt {
				t.Errorf("oauth_salt %q, was %q: want a new one", after.oauthSalt, before.oauthSalt)
			}
			fx.live("norma-web", auth.SessionKindWeb, false)
			fx.live("norma-agent", auth.SessionKindAPI, true)
			fx.live("bob-web", auth.SessionKindWeb, true)
			if fx.account("bob") != bob {
				t.Error("another user's account changed")
			}
		})
	}
}

func TestCreateUserNewDB(t *testing.T) {
	fx := newUserFixture(t)
	stdout, err := fx.run("carol", "carols password")
	if err != nil {
		t.Fatal(err)
	}
	if want := "User \"carol\" created.\n"; stdout != want {
		t.Errorf("stdout %q, want %q", stdout, want)
	}
	carol := fx.account("carol")
	if !auth.VerifyPassword("carols password", carol.passwordSalt, carol.hash) {
		t.Error("the password does not verify")
	}
	if len(carol.oauthSalt) != 32 {
		t.Errorf("oauth_salt %q: want the column default", carol.oauthSalt)
	}
	fx.live("norma-web", auth.SessionKindWeb, true)
}

// When the sessions cannot be deleted or the commit fails, the old password
// stays too, and nothing says that it changed.
func TestCreateUserFailureChangesNothingDB(t *testing.T) {
	for _, c := range []struct{ name, trigger string }{
		{"delete", "CREATE TRIGGER refuse BEFORE DELETE ON sessions FOR EACH ROW EXECUTE FUNCTION refuse()"},
		// A deferred trigger runs when the transaction commits.
		{"commit", "CREATE CONSTRAINT TRIGGER refuse AFTER DELETE ON sessions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION refuse()"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newUserFixture(t)
			fx.exec("CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$")
			fx.exec(c.trigger)
			before := fx.account("norma")

			stdout, err := fx.run("norma", "a brand new password")
			if err == nil || stdout != "" {
				t.Errorf("err %v, stdout %q: want an error and no output", err, stdout)
			}
			if fx.account("norma") != before {
				t.Error("the account changed")
			}
			fx.live("norma-web", auth.SessionKindWeb, true)
		})
	}
}

// A login that is saving its session when the command runs is ended too.
func TestCreateUserEndsOverlappingLoginDB(t *testing.T) {
	fx := newUserFixture(t)
	ctx := context.Background()
	login, err := fx.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer login.Rollback(ctx)
	if _, err := login.Exec(ctx, "SELECT id FROM actors WHERE id = 1 FOR SHARE"); err != nil {
		t.Fatal(err)
	}
	fx.addSession(login, 1, auth.SessionKindWeb, "norma-late")

	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		_, runErr = fx.run("norma", "a brand new password")
	}()
	testutil.WaitBlocked(t, fx.pool, done, "create-user")
	if err := login.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if runErr != nil {
		t.Fatal(runErr)
	}
	fx.live("norma-late", auth.SessionKindWeb, false)
}

// An account whose password is being removed in the dashboard does not get a
// new one.
func TestCreateUserOverlappingRemovalDB(t *testing.T) {
	fx := newUserFixture(t)
	ctx := context.Background()
	removal, err := fx.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer removal.Rollback(ctx)
	if _, err := removal.Exec(ctx, "UPDATE actors SET password_hash = NULL, password_salt = NULL WHERE id = 1"); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		_, runErr = fx.run("norma", "a brand new password")
	}()
	testutil.WaitBlocked(t, fx.pool, done, "create-user")
	if err := removal.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if !errors.Is(runErr, errAgentOnly) {
		t.Errorf("err %v, want errAgentOnly", runErr)
	}
	if got := fx.account("norma"); got.hash != "" {
		t.Error("the account has a password again")
	}
}
