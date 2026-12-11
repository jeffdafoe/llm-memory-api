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
// could pre-create /tmp/llm/discuss-N and swap poll.sh, which the subagent
// runs. The temp dir is only a fallback for an environment with no home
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
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	return verifyPrivateDir(dir)
}

// WritePrivateFile replaces path with a new file holding data. It removes
// whatever is there first and creates the file with O_EXCL, which fails
// on an existing name, symlinks included. So a link planted at poll.sh or
// proxy-headers can't redirect the write somewhere else, and the new file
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
