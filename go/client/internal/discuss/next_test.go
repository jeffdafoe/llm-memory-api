package discuss

import (
	"bytes"
	"errors"
	"io"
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
	if _, err := paths.StartWorker(); err != nil {
		t.Fatal(err)
	}
	return paths
}

// nextWithHook runs Next as it runs after the hook allowed the call.
func nextWithHook(t *testing.T, paths *Paths, opts NextOptions, out io.Writer) (string, error) {
	t.Helper()
	dir := filepath.Dir(paths.Inbox)
	if err := writeHookMarker(dir); err != nil {
		t.Fatal(err)
	}
	return Next(dir, readWorkerToken(dir), opts, out)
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
	status, err := nextWithHook(t, paths, fastNext, &out)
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
	var out bytes.Buffer
	if status, _ := nextWithHook(t, paths, fastNext, &out); status != NextWaiting {
		t.Fatalf("empty inbox: %q", status)
	}
	paths.WriteDone("concluded")
	if status, _ := nextWithHook(t, paths, fastNext, &out); status != NextDone {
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
	if status, _ := nextWithHook(t, paths, opts, &out); status != NextIdleTimeout {
		t.Fatalf("status %q", status)
	}
	if !paths.IsIdleTimeout() {
		t.Error("no idle-timeout file for the transport")
	}
}

func TestNextRefusesOtherDirs(t *testing.T) {
	var out bytes.Buffer
	if _, err := Next(t.TempDir(), "x", fastNext, &out); err == nil {
		t.Fatal("ran on a directory that is not discuss-<id>")
	}
}

// Without the hook's marker (a worker that isn't the discuss-worker agent,
// or one whose definition lacks the hook) next hands over nothing, and the
// inbox stays for a worker that is.
func TestNextRefusesWithoutHook(t *testing.T) {
	paths := newNextDir(t)
	paths.WriteInboxFile(TopicFileName, "From: transport\n\nhostile topic")
	var out bytes.Buffer
	if _, err := Next(paths.Dir, readWorkerToken(paths.Dir), fastNext, &out); !errors.Is(err, ErrNoHook) {
		t.Fatalf("err = %v, want ErrNoHook", err)
	}
	if out.Len() != 0 || len(paths.ReadInboxFiles()) != 1 {
		t.Fatalf("handed over text without the hook: %q", out.String())
	}

	// A stale marker (left from an earlier call) doesn't count either
	dir := filepath.Dir(paths.Inbox)
	writeHookMarker(dir)
	old := time.Now().Add(-time.Hour).UnixMilli()
	os.WriteFile(filepath.Join(dir, hookMarkerName), []byte(strconv.FormatInt(old, 10)), 0600)
	if _, err := Next(dir, readWorkerToken(dir), fastNext, &out); !errors.Is(err, ErrNoHook) {
		t.Fatalf("stale marker accepted: %v", err)
	}

	// The marker is used up by one call
	if status, _ := nextWithHook(t, paths, fastNext, &out); status != NextNewMessages {
		t.Fatalf("with the hook: %q", status)
	}
	if _, err := Next(dir, readWorkerToken(dir), fastNext, &out); !errors.Is(err, ErrNoHook) {
		t.Fatal("one marker served two calls")
	}
}

// failWriter accepts n writes, then fails.
type failWriter struct{ n int }

func (w *failWriter) Write(p []byte) (int, error) {
	if w.n <= 0 {
		return 0, errors.New("broken pipe")
	}
	w.n--
	return len(p), nil
}

// A file whose text could not be written out is not deleted: deleting it
// would tell the transport the worker had read it.
func TestNextKeepsUndeliveredFiles(t *testing.T) {
	paths := newNextDir(t)
	paths.WriteInboxFile("37.txt", "first")
	paths.WriteInboxFile("38.txt", "second")
	if _, err := nextWithHook(t, paths, fastNext, &failWriter{n: 2}); err == nil {
		t.Fatal("no error for a failed write")
	}
	if files := paths.ReadInboxFiles(); len(files) != 1 || files[0] != "38.txt" {
		t.Fatalf("inbox after a failed write: %v (want only 38.txt left)", files)
	}
}

// A wait command from another run of the discussion (an old token) gets
// nothing, even with a fresh hook marker.
func TestNextRefusesOldToken(t *testing.T) {
	paths := newNextDir(t)
	old := readWorkerToken(paths.Dir)
	if _, err := paths.StartWorker(); err != nil {
		t.Fatal(err)
	}
	paths.WriteInboxFile("1.txt", "hello")
	writeHookMarker(paths.Dir)
	var out bytes.Buffer
	if _, err := Next(paths.Dir, old, fastNext, &out); err == nil || out.Len() != 0 {
		t.Fatalf("old token accepted: %v %q", err, out.String())
	}
}
