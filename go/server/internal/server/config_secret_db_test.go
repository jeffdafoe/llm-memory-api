package server

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// The configuration page gets dots in place of a secret. Neither they nor an
// empty value may replace it.
func TestConfigSecretKeepsItsValueDB(t *testing.T) {
	for _, key := range []string{"mcp_oauth_bearer_secret", "virtual_agent_encryption_key"} {
		t.Run(key, func(t *testing.T) {
			fx := newProofFixture(t)
			fx.exec(`INSERT INTO config (key, value) VALUES ($1, 'old secret') ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key)
			fx.s.Config.Set(key, "old secret")
			// wantValue checks the table and the copy that the server reads.
			wantValue := func(want string) {
				t.Helper()
				var stored string
				if err := fx.pool.QueryRow(context.Background(), "SELECT value FROM config WHERE key = $1", key).Scan(&stored); err != nil {
					t.Fatal(err)
				}
				inMemory, err := fx.s.Config.Get(key)
				if err != nil {
					t.Fatal(err)
				}
				if stored != want || inMemory != want {
					t.Errorf("stored %q, in memory %q, want %q", stored, inMemory, want)
				}
			}
			body := func(value string) string {
				return fmt.Sprintf(`{"key":%q,"current_password":%q%s}`, key, rootPassword, value)
			}
			for _, value := range []string{
				``, `,"value":null`, `,"value":""`, `,"value":"  "`,
				`,"value":"••••••••"`, `,"value":" •••••••• "`, `,"value":"••••••••new"`, `,"value":"•••"`,
			} {
				fx.want("root-token", "/admin/config/update", body(value), 400, "Enter a new value for this secret")
				wantValue("old secret")
			}
			newSecret := strings.Repeat("0123456789abcdef", 4) // the encryption key must be 32 bytes in hex
			fx.want("root-token", "/admin/config/update", body(`,"value":"`+newSecret+`"`), 200)
			wantValue(newSecret)
		})
	}
}
