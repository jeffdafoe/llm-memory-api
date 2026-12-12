package discuss

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Results of Next, printed as its first output line.
const (
	NextNewMessages = "NEW_MESSAGES" // inbox files follow
	NextDone        = "DONE"         // the discussion is over: write result.md
	NextIdleTimeout = "IDLE_TIMEOUT" // nothing arrived for IdleLimit: write result.md
	NextWaiting     = "WAITING"      // nothing yet: run discuss next again
)

// NextOptions tunes Next. The zero value is not useful; use DefaultNextOptions.
type NextOptions struct {
	// MaxWait is how long one call waits. It stays under the agent's
	// two-minute default command timeout; the worker calls again on WAITING.
	MaxWait time.Duration
	// IdleLimit ends the discussion when nothing arrives for this long
	// across consecutive WAITING calls (the old poll.sh's 5 minutes).
	IdleLimit time.Duration
	// Poll is how often the inbox is checked.
	Poll time.Duration
}

// DefaultNextOptions are the settings `discuss next` uses.
func DefaultNextOptions() NextOptions {
	return NextOptions{MaxWait: 90 * time.Second, IdleLimit: 5 * time.Minute, Poll: 2 * time.Second}
}

// discussDirNameRe matches the per-discussion directory, "discuss-<id>".
var discussDirNameRe = regexp.MustCompile(`^discuss-[0-9]+$`)

// ErrNoHook is returned when `discuss next` runs without the
// discuss-worker hook having allowed it just before.
var ErrNoHook = errors.New("refusing: this wait command must run inside the discuss-worker agent, " +
	"whose hook was not active. Stop and tell the user to run \"discuss install-agent\" and restart Claude Code")

// Next is `discuss next <work-dir>`, the only shell command the worker may
// run (LLM-1307; the discuss-worker agent's hook enforces it). It replaces
// poll.sh, reading and deleting inbox files, and the proxy's /pending: it
// waits until the transport has put something in inbox/, prints every
// inbox file, deletes them (which tells the transport they were read), and
// returns. The topic, votes waiting for a ballot and vote results all
// arrive as inbox files, so the worker needs nothing else.
//
// It hands over nothing unless the hook just allowed this call (the marker
// in hook.go): a worker running without the hook (another agent type, a
// stale or shadowed definition) gets ErrNoHook and no text from other
// agents. Files are read through an os.Root on the work dir, which refuses
// symlinks that lead outside it.
//
// The first output line is one of the Next* results. Inbox files are
// printed in name order, each after a "=== name ===" line; their text is
// written by the transport, with other agents' words fenced as untrusted.
// An inbox file is deleted only after its text was written out.
//
// token is the worker token from the prompt's wait command; it must be the
// discussion's current one (Paths.StartWorker).
func Next(workDir, token string, opts NextOptions, out io.Writer) (string, error) {
	if !discussDirNameRe.MatchString(filepath.Base(filepath.Clean(workDir))) {
		return "", fmt.Errorf("%s is not a discuss-<id> work directory", workDir)
	}
	if info, err := os.Lstat(workDir); err != nil || !info.IsDir() {
		return "", fmt.Errorf("work directory %s not found", workDir)
	}
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", workDir, err)
	}
	defer root.Close()
	paths := InitPaths(workDir)

	if token == "" || readWorkerToken(workDir) != token {
		return "", errors.New("refusing: this wait command belongs to another run of the discussion. Stop")
	}
	if !consumeHookMarker(root) {
		logLine(paths, "next: refused, no hook marker")
		return "", ErrNoHook
	}
	logLine(paths, "next: waiting")

	waitStart := readWaitStart(paths)
	deadline := time.Now().Add(opts.MaxWait)
	for {
		if files := paths.ReadInboxFiles(); len(files) > 0 {
			if _, err := fmt.Fprintln(out, NextNewMessages); err != nil {
				return "", err
			}
			delivered := 0
			for _, name := range files {
				rel := filepath.Join("inbox", name)
				if info, err := root.Lstat(rel); err != nil || !info.Mode().IsRegular() {
					continue
				}
				data, err := root.ReadFile(rel)
				if err != nil {
					continue
				}
				if _, err := fmt.Fprintf(out, "=== %s ===\n%s\n\n", name, strings.TrimRight(string(data), "\n")); err != nil {
					// Not delivered: leave it (and the rest) for the next call
					return "", err
				}
				root.Remove(rel)
				delivered++
			}
			// The wait is over: the next WAITING streak starts afresh
			os.Remove(paths.WaitStart)
			logLine(paths, fmt.Sprintf("next: delivered %d inbox file(s)", delivered))
			return NextNewMessages, nil
		}
		if paths.IsDone() {
			fmt.Fprintln(out, NextDone)
			logLine(paths, "next: done")
			return NextDone, nil
		}
		if time.Since(waitStart) >= opts.IdleLimit {
			os.WriteFile(paths.IdleTimeoutFile, []byte("idle"), 0600)
			os.Remove(paths.WaitStart)
			fmt.Fprintln(out, NextIdleTimeout)
			logLine(paths, "next: idle timeout")
			return NextIdleTimeout, nil
		}
		if !time.Now().Before(deadline) {
			fmt.Fprintln(out, NextWaiting)
			logLine(paths, "next: still waiting")
			return NextWaiting, nil
		}
		time.Sleep(opts.Poll)
	}
}

// readWaitStart returns when the current wait began: the time saved by an
// earlier call that returned WAITING, or now (saved for the next call).
func readWaitStart(paths *Paths) time.Time {
	if data, err := os.ReadFile(paths.WaitStart); err == nil {
		if ms, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); err == nil {
			return time.UnixMilli(ms)
		}
	}
	now := time.Now()
	os.WriteFile(paths.WaitStart, []byte(strconv.FormatInt(now.UnixMilli(), 10)), 0600)
	return now
}

// logLine appends a timestamped line to subagent.log, which the transport
// and the troubleshooting docs read. The worker used to write it itself.
func logLine(paths *Paths, line string) {
	f, err := os.OpenFile(paths.SubagentLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "[%s] %s\n", time.Now().Format("15:04:05"), line)
}
