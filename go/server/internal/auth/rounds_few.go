//go:build fewrounds

package auth

import "testing"

// Low PBKDF2 round counts for a test run with -tags fewrounds, which is how
// CI runs the tests with Go's race detector (go test -race). The hash is slow
// on purpose, the detector makes it several times slower again, and every
// request with a login costs one: hashing was nearly all of the time of the
// admin and server tests (LLM-1468). The counts keep the 100:210 proportion
// of the real ones, which TestRefusalTime depends on.
//
// A server must never run with these counts, so init below stops any program
// that has them and is not a test. CI also runs this package's tests on the
// real counts.
const (
	pbkdf2Iterations   = 1000
	passwordIterations = 2100
)

// Go runs init before main. testing.Testing is true only in a program that
// go test built.
func init() {
	if !testing.Testing() {
		panic("auth: this program was built with -tags fewrounds, which hashes passwords with too few rounds; that tag is only for go test")
	}
}
