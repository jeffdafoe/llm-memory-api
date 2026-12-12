package discuss

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newNextDir(t *testing.T) *Paths {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "discuss-3")
	paths := InitPaths(dir)
	if err := paths.EnsureDirectories(); err != nil {
		t.Fatal(err)
	}
	return paths
}

var fastNext = NextOptions{MaxWait: 50 * time.Millisecond, IdleLimit: time.Hour, Poll: 10 * time.Millisecond}

// next prints every inbox file and deletes it, which is how the transport
// knows the worker has read it.
func TestNextDeliversAndDeletesInbox(t *testing.T) {
	paths := newNextDir(t)
	paths.WriteInboxFile("37.txt", "From: work\n\nhello")
	paths.WriteInboxFile("vote-pending-2.txt", "[VOTE PENDING] Vote #2")
	os.WriteFile(filepath.Join(paths.Inbox, "38.txt.tmp"), []byte("half"), 0600)

	var out bytes.Buffer
	status, err := Next(filepath.Dir(paths.Inbox), fastNext, &out)
	if err != nil || status != NextNewMessages {
		t.Fatalf("status %q, %v", status, err)
	}
	text := out.String()
	if !strings.HasPrefix(text, "NEW_MESSAGES\n") || !strings.Contains(text, "=== 37.txt ===\nFrom: work\n\nhello") ||
		!strings.Contains(text, "[VOTE PENDING] Vote #2") || strings.Contains(text, "half") {
		t.Fatalf("output:\n%s", text)
	}
	if files := paths.ReadInboxFiles(); len(files) != 0 {
		t.Errorf("inbox not emptied: %v", files)
	}
	if _, err := os.Stat(filepath.Join(paths.Inbox, "38.txt.tmp")); err != nil {
		t.Error("a half-written file was consumed")
	}
}

func TestNextDoneAndWaiting(t *testing.T) {
	paths := newNextDir(t)
	dir := filepath.Dir(paths.Inbox)
	var out bytes.Buffer
	if status, _ := Next(dir, fastNext, &out); status != NextWaiting {
		t.Fatalf("empty inbox: %q", status)
	}
	paths.WriteDone("concluded")
	if status, _ := Next(dir, fastNext, &out); status != NextDone {
		t.Fatalf("after done: %q", status)
	}
}

// The idle limit spans consecutive WAITING answers, like poll.sh's five
// minutes did, and ends the discussion with the idle-timeout file the
// transport watches.
func TestNextIdleTimeout(t *testing.T) {
	paths := newNextDir(t)
	old := time.Now().Add(-10 * time.Minute).UnixMilli()
	os.WriteFile(paths.WaitStart, []byte(strconv.FormatInt(old, 10)), 0600)
	opts := fastNext
	opts.IdleLimit = 5 * time.Minute
	var out bytes.Buffer
	if status, _ := Next(filepath.Dir(paths.Inbox), opts, &out); status != NextIdleTimeout {
		t.Fatalf("status %q", status)
	}
	if !paths.IsIdleTimeout() {
		t.Error("no idle-timeout file for the transport")
	}
}

func TestNextRefusesOtherDirs(t *testing.T) {
	var out bytes.Buffer
	if _, err := Next(t.TempDir(), fastNext, &out); err == nil {
		t.Fatal("ran on a directory that is not discuss-<id>")
	}
}
