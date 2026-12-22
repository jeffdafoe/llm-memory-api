package auth

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

const dbPassword = "chosen long ago"

// newHashPrefix starts every password hash made now: the round count, which
// -tags fewrounds lowers (rounds_few.go).
var newHashPrefix = strconv.Itoa(passwordIterations) + ":"

// oldAccount is an account from before passwords had their own setting.
func oldAccount(t *testing.T) (pool *pgxpool.Pool, id int, oldHash string) {
	t.Helper()
	pool = testutil.ScratchDB(t, testutil.RealSchema(t)...)
	salt := GenerateSalt()
	oldHash, err := Hash(dbPassword, salt)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO actors (name, password_hash, password_salt, token_hash, token_salt)
		 VALUES ('alice', $1, $2, $3, $4) RETURNING id`, oldHash, salt, oldHash, salt).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return pool, id, oldHash
}

func storedHashes(t *testing.T, pool *pgxpool.Pool) (password, passphrase string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(),
		"SELECT password_hash, token_hash FROM actors WHERE name = 'alice'").Scan(&password, &passphrase); err != nil {
		t.Fatal(err)
	}
	return password, passphrase
}

// A wrong password leaves the old hash; the right one replaces it, and the
// password still works with the new one. The passphrase is a separate secret.
func TestLoginUpgradesOldHash(t *testing.T) {
	pool, _, oldHash := oldAccount(t)
	ctx := context.Background()
	if got, err := VerifyPasswordLogin(ctx, pool, "alice", "wrong"); got != nil || err != nil {
		t.Fatalf("wrong password: %v %v", got, err)
	}
	if now, _ := storedHashes(t, pool); now != oldHash {
		t.Fatal("a wrong password changed the hash")
	}
	salts := map[string]bool{}
	for i := 0; i < 2; i++ {
		got, err := VerifyPasswordLogin(ctx, pool, "alice", dbPassword)
		if err != nil || got == nil || got.UpgradeErr != nil {
			t.Fatalf("login %d: %+v %v", i, got, err)
		}
		salts[got.OAuthSalt] = true
	}
	// An upgrade is not a password change: the connected apps keep their tokens.
	if len(salts) != 1 || salts[""] {
		t.Fatalf("oauth_salt changed: %v", salts)
	}
	now, passphrase := storedHashes(t, pool)
	if !strings.HasPrefix(now, newHashPrefix) || passphrase != oldHash {
		t.Fatalf("password %.12s, passphrase %.12s", now, passphrase)
	}
	if got, err := VerifyPasswordLogin(ctx, pool, "alice", "wrong"); got != nil || err != nil {
		t.Fatalf("wrong password after the upgrade: %v %v", got, err)
	}
}

func TestConcurrentLoginsUpgradeOnce(t *testing.T) {
	pool, _, _ := oldAccount(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := VerifyPasswordLogin(context.Background(), pool, "alice", dbPassword)
			if err != nil || got == nil || got.UpgradeErr != nil {
				t.Errorf("%+v %v", got, err)
			}
		}()
	}
	wg.Wait()
	if got, err := VerifyPasswordLogin(context.Background(), pool, "alice", dbPassword); got == nil || err != nil {
		t.Fatalf("after: %v %v", got, err)
	}
}

// An upgrade that comes after the secret was changed must not bring the old
// one back.
func TestUpgradeDoesNotUndoChange(t *testing.T) {
	pool, id, oldHash := oldAccount(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "UPDATE actors SET password_hash = 'changed', token_hash = 'changed'"); err != nil {
		t.Fatal(err)
	}
	if err := upgradeHash(ctx, pool, upgradePasswordSQL, id, dbPassword, oldHash); err != nil {
		t.Fatal(err)
	}
	if err := UpgradePassphrase(ctx, pool, id, dbPassword, oldHash); err != nil {
		t.Fatal(err)
	}
	if password, passphrase := storedHashes(t, pool); password != "changed" || passphrase != "changed" {
		t.Fatalf("%s %s", password, passphrase)
	}
	// With the hash that was verified still there, it is replaced.
	if _, err := pool.Exec(ctx, "UPDATE actors SET token_hash = $1", oldHash); err != nil {
		t.Fatal(err)
	}
	if err := UpgradePassphrase(ctx, pool, id, dbPassword, oldHash); err != nil {
		t.Fatal(err)
	}
	if _, passphrase := storedHashes(t, pool); !strings.HasPrefix(passphrase, newHashPrefix) {
		t.Fatalf("%.12s", passphrase)
	}
}

// A database that refuses the write does not stop the login.
func TestFailedUpgradeKeepsLogin(t *testing.T) {
	pool, _, oldHash := oldAccount(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE 'refused'; END $$;
		CREATE TRIGGER refuse BEFORE UPDATE ON actors FOR EACH ROW EXECUTE FUNCTION refuse()`); err != nil {
		t.Fatal(err)
	}
	got, err := VerifyPasswordLogin(ctx, pool, "alice", dbPassword)
	if err != nil || got == nil || got.UpgradeErr == nil {
		t.Fatalf("%+v %v", got, err)
	}
	if now, _ := storedHashes(t, pool); now != oldHash {
		t.Fatal("the hash changed")
	}
}
