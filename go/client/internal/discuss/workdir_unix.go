//go:build unix

package discuss

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// verifyPrivateDir checks that nobody but the current user can change dir
// or what is in it:
//
//   - dir itself (Lstat, so a planted symlink is caught by its owner) and
//     its target (Stat) must be owned by us;
//   - dir must not be writable by group or others. If it was, someone else
//     may already have planted files in it, so it is refused rather than
//     narrowed. A dir that was only readable by others is narrowed to 0700;
//   - every ancestor of dir's real path must be owned by us or root, and
//     if it is writable by group or others it needs the sticky bit (like
//     /tmp), which stops them renaming or replacing entries they don't own.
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
	if info.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("%s is writable by other users (mode %v); remove it or run chmod 700 on it after checking its contents", dir, info.Mode().Perm())
	}

	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", dir, err)
	}
	real, err = filepath.Abs(real)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", dir, err)
	}
	for parent := filepath.Dir(real); ; parent = filepath.Dir(parent) {
		if err := checkAncestor(parent, uid); err != nil {
			return err
		}
		if parent == filepath.Dir(parent) {
			break // reached "/"
		}
	}

	if info.Mode().Perm()&0077 != 0 {
		if err := os.Chmod(dir, 0700); err != nil {
			return fmt.Errorf("chmod %s: %w", dir, err)
		}
	}
	return nil
}

// checkAncestor refuses a parent directory that another user could use to
// swap out the path below it.
func checkAncestor(path string, uid int) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot read the owner of %s", path)
	}
	if int(st.Uid) != uid && st.Uid != 0 {
		return fmt.Errorf("%s (a parent of the work dir) is owned by uid %d; refusing to use a work dir under it", path, st.Uid)
	}
	if info.Mode().Perm()&0022 != 0 && info.Mode()&os.ModeSticky == 0 {
		return fmt.Errorf("%s (a parent of the work dir) is writable by other users and has no sticky bit; refusing to use a work dir under it", path)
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
