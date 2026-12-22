//go:build !fewrounds

package auth

import (
	"strings"
	"testing"
)

// The round counts of the real server, which rounds_few.go lowers with -tags
// fewrounds. This test is only in a build without that tag; CI runs this
// package that way too. The stored hashes in production depend on the first count.
func TestRealRounds(t *testing.T) {
	if got, err := Hash(vectorToken, vectorSalt); err != nil || got != vectorHash {
		t.Errorf("Hash = %s, %v", got, err)
	}
	if !Verify(vectorToken, vectorSalt, vectorHash) {
		t.Error("Verify rejected the Node hash")
	}
	if got, err := HashPassword("right", vectorSalt); err != nil || !strings.HasPrefix(got, "210000:") {
		t.Errorf("HashPassword = %.20s, %v", got, err)
	}
}
