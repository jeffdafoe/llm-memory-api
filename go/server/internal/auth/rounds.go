//go:build !race

package auth

// The PBKDF2 round counts of the real server. rounds_race.go has the ones of
// a race-detector build; Go compiles exactly one of the two files.
const (
	// pbkdf2Iterations is the count every stored session token and API key
	// hash was made with. Changing it breaks every existing one.
	pbkdf2Iterations = 100000

	// passwordIterations is the count for passwords and passphrases. It can
	// be raised: a stored hash carries its own count, and a login replaces
	// one made with fewer.
	passwordIterations = 210000
)
