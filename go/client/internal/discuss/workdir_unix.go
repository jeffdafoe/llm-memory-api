//go:build unix

package discuss

import (
	"fmt"
	"os"
	"syscall"
)

// verifyPrivateDir refuses a directory that the current user does not own
// and narrows its mode to 0700. Both the path itself (Lstat, so a planted
// symlink is caught by its owner) and its target (Stat) must be ours.
func verifyPrivateDir(dir string) error {
	uid := os.Getuid()

	linkInfo, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat %s: %w", dir, err)
	}
	if err := checkOwner(dir, linkInfo, uid); err != nil {
		return err
	}

	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("stat %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if err := checkOwner(dir, info, uid); err != nil {
		return err
	}

	if info.Mode().Perm()&0077 != 0 {
		if err := os.Chmod(dir, 0700); err != nil {
			return fmt.Errorf("chmod %s: %w", dir, err)
		}
	}
	return nil
}

// checkOwner compares the file's owner uid with ours. info.Sys() is the raw
// stat struct from the OS; on Unix it is a *syscall.Stat_t.
func checkOwner(path string, info os.FileInfo, uid int) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot read the owner of %s", path)
	}
	if int(st.Uid) != uid {
		return fmt.Errorf("%s is owned by uid %d, not by you (uid %d); refusing to use it", path, st.Uid, uid)
	}
	return nil
}
