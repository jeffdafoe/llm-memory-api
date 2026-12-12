package discuss

import (
	"fmt"
	"os"
	"path/filepath"
)

// DefaultWorkDirBase is the base directory used when neither --work-dir nor
// .agent.json's work_dir is set. It is the per-user cache directory
// (~/.cache on Linux, ~/Library/Caches on macOS, %LocalAppData% on Windows),
// not the shared system temp dir: on a multi-user Unix machine another user
// could pre-create /tmp/llm/discuss-N and swap prompt.txt or plant inbox
// files the worker trusts as coming from the transport. The temp dir is only a fallback for an environment with no home
// directory, and EnsurePrivateDir still refuses it if someone else owns it.
func DefaultWorkDirBase() string {
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "llm-memory")
	}
	return filepath.Join(os.TempDir(), "llm")
}

// EnsurePrivateDir creates dir (and any missing parents) with mode 0700 and
// checks that it is safe to use: on Unix it must be a directory owned by
// the current user, not writable by anyone else, under parents nobody else
// can use to swap it out (see workdir_unix.go). It is narrowed to 0700 if
// it was only readable by others. Anything else is refused, because
// another user could replace the files the transport and subagent rely on.
// The platform-specific checks live in workdir_unix.go / workdir_other.go.
//
// It returns the path that was checked: on Unix the absolute path with
// every symlink resolved. Callers must use that path, not dir, so that a
// symlink in dir that changes after the check can't redirect later reads
// and writes.
func EnsurePrivateDir(dir string) (string, error) {
	// Check the symlinks in dir before MkdirAll too, so nothing is created
	// through a link that someone else chose, then again for links that
	// appeared in between.
	if err := checkLinks(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	if err := checkLinks(dir); err != nil {
		return "", err
	}
	return verifyPrivateDir(dir)
}

// EnsurePrivateSubdir creates name directly inside base, which must be a
// path EnsurePrivateDir returned, and checks it the same way. The child
// must be a plain directory: a symlink there (say discuss-N pointing at
// another of the user's directories) is refused, not followed, so the
// transport never chmods or writes into a directory it didn't create.
func EnsurePrivateSubdir(base, name string) (string, error) {
	path := filepath.Join(base, name)
	// Mkdir doesn't follow an existing symlink: it just reports "exists"
	if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
		return "", fmt.Errorf("create %s: %w", path, err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a plain directory (a symlink?); refusing to use it", path)
	}
	return EnsurePrivateDir(path)
}

// WritePrivateFile replaces path with a new file holding data. It removes
// whatever is there first and creates the file with O_EXCL, which fails
// on an existing name, symlinks included. So a link planted at prompt.txt
// or an agent file can't redirect the write somewhere else, and the new file
// gets perm even if an old file had a wider mode.
func WritePrivateFile(path string, data []byte, perm os.FileMode) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove old %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
