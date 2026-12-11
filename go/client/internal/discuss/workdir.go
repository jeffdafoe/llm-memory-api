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
// the current user, and it is narrowed to 0700 if it already existed with
// wider permissions. A directory owned by anyone else is refused, because
// its owner could replace the files the transport and subagent rely on.
// The platform-specific checks live in workdir_unix.go / workdir_other.go.
func EnsurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	return verifyPrivateDir(dir)
}
