package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
)

// GenerateSalt is a new random salt: 32 bytes as hex, as Node's generateSalt.
func GenerateSalt() string {
	return randomHex(32)
}

// GenerateKey is a new random API key: 32 bytes as hex (64 characters).
func GenerateKey() string {
	return randomHex(32)
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ErrNullSalt is the TypeError Node's crypto.pbkdf2 threw for a NULL salt
// column, which a few call sites hand it.
var ErrNullSalt = errors.New(`The "salt" argument must be of type string or an instance of ArrayBuffer, Buffer, TypedArray, or DataView. Received null`)

// passwordIterations is the PBKDF2 count for passwords and passphrases. It can
// be raised: a stored hash carries its own count, and a login replaces one
// made with fewer.
const passwordIterations = 210000

// HashPassword is the stored form of a password or a passphrase:
// "<iterations>:<base64>". Base64 because actors.token_hash holds 128
// characters, which hex alone fills. A hash from before that form is hex with
// no count, made with pbkdf2Iterations.
func HashPassword(plaintext, salt string) (string, error) {
	derived, err := derive(plaintext, salt, passwordIterations)
	if err != nil {
		return "", err
	}
	return strconv.Itoa(passwordIterations) + ":" + base64.RawStdEncoding.EncodeToString(derived), nil
}

// splitPasswordHash reads a stored hash. One that cannot be decoded comes back
// empty and matches nothing. Hex is read as Node's Buffer.from(hex) read it,
// up to the first pair that is not hex.
func splitPasswordHash(stored string) (iterations int, hash []byte) {
	count, encoded, found := strings.Cut(stored, ":")
	if n, err := strconv.Atoi(count); found && err == nil && n > 0 {
		hash, err := base64.RawStdEncoding.DecodeString(encoded)
		if err != nil {
			return n, nil
		}
		return n, hash
	}
	return pbkdf2Iterations, nodeHexPrefix(stored)
}

// VerifyPassword checks a password or a passphrase against its stored hash.
// Every answer takes as long as one HashPassword, also for a hash made with
// fewer iterations, so the time does not tell old hashes, new ones and
// unknown names (SpendPasswordTime) apart.
func VerifyPassword(plaintext, salt, stored string) bool {
	iterations, expected := splitPasswordHash(stored)
	computed, err := derive(plaintext, salt, iterations)
	if iterations < passwordIterations {
		derive(plaintext, salt, passwordIterations-iterations)
	}
	if err != nil {
		return false
	}
	return len(expected) == len(computed) && subtle.ConstantTimeCompare(computed, expected) == 1
}

var dummySalt = GenerateSalt()

// SpendPasswordTime takes as long as VerifyPassword. A login calls it when the
// name is unknown, so the response time does not tell which names exist.
func SpendPasswordTime(plaintext string) {
	derive(plaintext, dummySalt, passwordIterations)
}

const (
	upgradePasswordSQL   = "UPDATE actors SET password_hash = $1, password_salt = $2 WHERE id = $3 AND password_hash = $4"
	upgradePassphraseSQL = "UPDATE actors SET token_hash = $1, token_salt = $2 WHERE id = $3 AND token_hash = $4"
)

// UpgradePassphrase replaces an agent's stored passphrase hash when it was
// made with an older setting. The caller has just verified the passphrase
// against stored, and the login goes on whatever this returns.
func UpgradePassphrase(ctx context.Context, conn db.DB, actorID int, passphrase, stored string) error {
	return upgradeHash(ctx, conn, upgradePassphraseSQL, actorID, passphrase, stored)
}

// upgradeHash writes only over the hash that was verified, so it cannot undo a
// password change, and the slower of two logins at once changes nothing.
func upgradeHash(ctx context.Context, conn db.DB, sql string, actorID int, plaintext, stored string) error {
	if iterations, _ := splitPasswordHash(stored); iterations >= passwordIterations {
		return nil
	}
	salt := GenerateSalt()
	hash, err := HashPassword(plaintext, salt)
	if err != nil {
		return err
	}
	_, err = conn.Exec(ctx, sql, hash, salt, actorID, stored)
	return err
}

// PasswordAccount is the account a password login matched.
type PasswordAccount struct {
	ID   int
	Name string
	// OAuthSalt is the account's oauth_salt when the password was checked, ""
	// for NULL. A password change replaces it, so whoever opens something on
	// the strength of this login first checks that it is still the same.
	OAuthSalt string
	// UpgradeErr is why an old hash could not be replaced, for the log. The
	// login is good all the same, and the next one tries again.
	UpgradeErr error
}

// VerifyPasswordLogin checks an agent name and password (Node's
// services/password-login.js), shared by the connector login on /authorize
// and the dashboard login. username must already be normalized
// (sanitize.AgentName). The password is the one chosen at signup; accounts
// without one (virtual agents, sim NPCs) never match. Returns nil on no match.
func VerifyPasswordLogin(ctx context.Context, conn db.DB, username, password string) (*PasswordAccount, error) {
	var (
		id         int
		name       string
		storedHash *string
		salt       *string
		oauthSalt  string
	)
	err := conn.QueryRow(ctx,
		"SELECT id, name, password_hash, password_salt, COALESCE(oauth_salt, '') FROM actors WHERE name = $1 AND password_hash IS NOT NULL",
		username).Scan(&id, &name, &storedHash, &salt, &oauthSalt)
	if errors.Is(err, pgx.ErrNoRows) {
		SpendPasswordTime(password)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Node handed a NULL salt to crypto.pbkdf2, which threw.
	if salt == nil {
		return nil, ErrNullSalt
	}
	hashText := ""
	if storedHash != nil {
		hashText = *storedHash
	}
	if !VerifyPassword(password, *salt, hashText) {
		return nil, nil
	}
	upgradeErr := upgradeHash(ctx, conn, upgradePasswordSQL, id, password, hashText)
	return &PasswordAccount{ID: id, Name: name, OAuthSalt: oauthSalt, UpgradeErr: upgradeErr}, nil
}

// nodeHexPrefix decodes hex the way Buffer.from(s, 'hex') does: pairs from
// the start until the first pair that is not two hex digits.
func nodeHexPrefix(s string) []byte {
	out := make([]byte, 0, len(s)/2)
	for i := 0; i+1 < len(s); i += 2 {
		b, err := hex.DecodeString(s[i : i+2])
		if err != nil {
			break
		}
		out = append(out, b[0])
	}
	return out
}
