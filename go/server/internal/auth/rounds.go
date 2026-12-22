//go:build !fewrounds

package auth

// The PBKDF2 round counts of the real server. rounds_few.go has the ones of
// a test run with -tags fewrounds; Go compiles exactly one of the two files.
const (
	// pbkdf2Iterations is the count every stored session token and API key
	// hash was made with. Changing it breaks every existing one.
	pbkdf2Iterations = 100000

	// passwordIterations is the count for passwords and passphrases. It can
	// be raised: a stored hash carries its own count, and a login replaces
	// one made with fewer.
	passwordIterations = 210000
)
