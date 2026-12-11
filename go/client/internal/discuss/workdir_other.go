//go:build !unix

package discuss

import (
	"fmt"
	"os"
)

// verifyPrivateDir only checks that the path is a directory. On Windows
// the per-user cache dir (%LocalAppData%) is already private through its
// ACL, and Unix owner/mode bits do not apply.
func verifyPrivateDir(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("stat %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return nil
}
