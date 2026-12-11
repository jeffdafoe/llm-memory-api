//go:build !unix

package discuss

import (
	"fmt"
	"os"
	"path/filepath"
)

// checkLinks does nothing on Windows; see verifyPrivateDir.
func checkLinks(dir string) error {
	return nil
}

// verifyPrivateDir only checks that the path is a directory and returns
// it as an absolute path. On Windows the default per-user cache dir
// (%LocalAppData%) is already private through its ACL, and Unix owner and
// mode bits do not apply. A work_dir override elsewhere is trusted as is.
func verifyPrivateDir(dir string) (string, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	return filepath.Abs(dir)
}
