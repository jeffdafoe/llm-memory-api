//go:build race

package auth

// Low PBKDF2 round counts for a build with Go's race detector (go test -race,
// which is how CI runs the tests). The hash is slow on purpose, the detector
// makes it several times slower again, and every request with a login costs
// one: hashing was nearly all of the time of the admin and server tests
// (LLM-1468). The counts keep the 100:210 proportion of the real ones, which
// TestRefusalTime depends on.
//
// These counts cannot reach production. Only -race sets the race build tag,
// -race needs cgo, and CI builds the released binary with CGO_ENABLED=0. CI
// also runs this package's tests without -race, on the real counts.
const (
	pbkdf2Iterations   = 1000
	passwordIterations = 2100
)
