package auth

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pashagolub/pgxmock/v6"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// Ported from node/api/src/services/password-login.test.js: the database is
// mocked, the hashing is real.

const loginSQL = `SELECT id, name, password_hash, password_salt, COALESCE\(oauth_salt, ''\) FROM actors WHERE name = \$1 AND password_hash IS NOT NULL`

func expectAlice(t *testing.T, mock pgxmock.PgxPoolIface) {
	salt := GenerateSalt()
	hash, err := HashPassword("right password", salt)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(loginSQL).WithArgs("alice").
		WillReturnRows(pgxmock.NewRows([]string{"id", "name", "password_hash", "password_salt", "oauth_salt"}).AddRow(7, "alice", &hash, &salt, "s"))
}

func TestPasswordLoginRightPassword(t *testing.T) {
	mock := testutil.NewMock(t)
	expectAlice(t, mock)
	got, err := VerifyPasswordLogin(context.Background(), mock, "alice", "right password")
	if err != nil || got == nil || got.ID != 7 || got.Name != "alice" {
		t.Fatalf("%v %v", got, err)
	}
}

func TestPasswordLoginWrongPassword(t *testing.T) {
	mock := testutil.NewMock(t)
	expectAlice(t, mock)
	got, err := VerifyPasswordLogin(context.Background(), mock, "alice", "wrong password")
	if err != nil || got != nil {
		t.Fatalf("%v %v", got, err)
	}
}

func TestPasswordLoginUnknownName(t *testing.T) {
	mock := testutil.NewMock(t)
	mock.ExpectQuery(loginSQL).WithArgs("nobody").
		WillReturnRows(pgxmock.NewRows([]string{"id", "name", "password_hash", "password_salt", "oauth_salt"}))
	got, err := VerifyPasswordLogin(context.Background(), mock, "nobody", "right password")
	if err != nil || got != nil {
		t.Fatalf("%v %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestNodeHexPrefix(t *testing.T) {
	if got := nodeHexPrefix("0aFfzz12"); len(got) != 2 || got[0] != 0x0a || got[1] != 0xff {
		t.Fatalf("%x", got)
	}
	if got := nodeHexPrefix("abc"); len(got) != 1 {
		t.Fatalf("%x", got)
	}
}

// Old hashes keep working, and a hash says which setting made it.
func TestVerifyPassword(t *testing.T) {
	salt := GenerateSalt()
	old, _ := Hash("right", salt)
	current, _ := HashPassword("right", salt)
	// 128 is the size of actors.token_hash.
	if !strings.HasPrefix(current, newHashPrefix) || len(current) > 128 {
		t.Fatalf("new hash %.20s", current)
	}
	for name, stored := range map[string]string{"old": old, "new": current} {
		if !VerifyPassword("right", salt, stored) || VerifyPassword("wrong", salt, stored) {
			t.Errorf("%s hash", name)
		}
	}
	oldPrefix := strconv.Itoa(pbkdf2Iterations) + ":"
	_, digest, _ := strings.Cut(current, ":")
	for _, stored := range []string{"", newHashPrefix, "x:" + old, oldPrefix + digest, newHashPrefix + old, current[:len(current)-2]} {
		if VerifyPassword("right", salt, stored) {
			t.Errorf("%.12q verifies", stored)
		}
	}
}

// The time of a refusal does not tell an old hash, a new one and an unknown
// name apart. An old hash costs less than half the rounds by itself.
func TestRefusalTime(t *testing.T) {
	salt := GenerateSalt()
	old, _ := Hash("right", salt)
	current, _ := HashPassword("right", salt)
	checks := map[string]func(){
		"old":     func() { VerifyPassword("wrong", salt, old) },
		"new":     func() { VerifyPassword("wrong", salt, current) },
		"unknown": func() { SpendPasswordTime("wrong") },
	}
	// The fastest of several runs, so a busy machine does not matter.
	fastest := map[string]time.Duration{}
	for i := 0; i < 8; i++ {
		for name, check := range checks {
			start := time.Now()
			check()
			if took := time.Since(start); i == 0 || took < fastest[name] {
				fastest[name] = took
			}
		}
	}
	times := []time.Duration{fastest["old"], fastest["new"], fastest["unknown"]}
	if slices.Max(times) > slices.Min(times)*17/10 {
		t.Errorf("%v", fastest)
	}
}

func TestIsCommonPassword(t *testing.T) {
	if len(commonPasswords) < 20000 {
		t.Fatalf("%d entries", len(commonPasswords))
	}
	for _, p := range []string{"password123", "PassWord123", "1234567890", "qwertyuiop"} {
		if !IsCommonPassword(p) {
			t.Errorf("%s is allowed", p)
		}
	}
	for _, p := range []string{"", "correct horse battery staple", "password123-and-more"} {
		if IsCommonPassword(p) {
			t.Errorf("%q is refused", p)
		}
	}
}
