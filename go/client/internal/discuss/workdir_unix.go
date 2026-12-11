//go:build unix

package discuss

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// checkLinks walks dir's components from the root. A component that is a
// symlink decides where the work dir really is, so it must be owned by us
// or root, and the directory holding it must be one that nobody else can
// change (checkChain); otherwise whoever could plant or replace the link
// could steer the transport into another directory, even one of ours that
// passes every later check. Components that don't exist yet end the walk.
func checkLinks(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", dir, err)
	}
	uid := os.Getuid()
	cur := "/"
	for _, comp := range strings.Split(abs, "/") {
		if comp == "" {
			continue
		}
		cur = filepath.Join(cur, comp)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("stat %s: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("cannot read the owner of %s", cur)
		}
		if int(st.Uid) != uid && st.Uid != 0 {
			return fmt.Errorf("%s is a symlink owned by uid %d; refusing to follow it", cur, st.Uid)
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(cur))
		if err != nil {
			return fmt.Errorf("resolve %s: %w", filepath.Dir(cur), err)
		}
		if err := checkChain(parent, uid); err != nil {
			return fmt.Errorf("%s is a symlink in a directory other users could change: %w", cur, err)
		}
	}
	return nil
}

// checkChain runs checkAncestor on path and on each of its parents up to
// the root. path must have no symlinks in it.
func checkChain(path string, uid int) error {
	for p := path; ; p = filepath.Dir(p) {
		if err := checkAncestor(p, uid); err != nil {
			return err
		}
		if p == filepath.Dir(p) {
			return nil // reached "/"
		}
	}
}

// verifyPrivateDir resolves dir to its real path (absolute, no symlinks)
// and checks that nobody but the current user can change that path or
// what is in it. It returns the real path; every check and the chmod act
// on it, never on dir, so the caller uses exactly what was checked.
//
//   - the real dir must be a directory owned by us;
//   - it must not be writable by group or others. If it was, someone else
//     may already have planted files in it, so it is refused rather than
//     narrowed. A dir that was only readable by others is narrowed to 0700;
//   - every ancestor must be owned by us or root, and if it is writable by
//     group or others it needs the sticky bit (like /tmp), which stops them
//     renaming or replacing entries they don't own.
func verifyPrivateDir(dir string) (string, error) {
	uid := os.Getuid()

	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", dir, err)
	}
	real, err = filepath.Abs(real)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", dir, err)
	}

	// Lstat: real has no symlinks left, but if one appeared since
	// EvalSymlinks, report it instead of following it.
	info, err := os.Lstat(real)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", real, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", real)
	}
	if err := checkOwner(real, info, uid); err != nil {
		return "", err
	}
	if info.Mode().Perm()&0022 != 0 {
		return "", fmt.Errorf("%s is writable by other users (mode %v); remove it or run chmod 700 on it after checking its contents", real, info.Mode().Perm())
	}

	if err := checkChain(filepath.Dir(real), uid); err != nil {
		return "", err
	}

	if info.Mode().Perm()&0077 != 0 {
		if err := os.Chmod(real, 0700); err != nil {
			return "", fmt.Errorf("chmod %s: %w", real, err)
		}
	}
	return real, nil
}

// checkAncestor refuses a parent directory that another user could use to
// swap out the path below it.
func checkAncestor(path string, uid int) error {
	// Lstat: path comes from EvalSymlinks, so a symlink here is a change
	// since then and is refused below as "not a directory"
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s (a parent of the work dir) is not a directory", path)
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
