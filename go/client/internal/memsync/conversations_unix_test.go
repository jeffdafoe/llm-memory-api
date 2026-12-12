//go:build unix

package memsync

import (
    "os"
    "path/filepath"
    "syscall"
    "testing"
    "time"
)

// A FIFO under a session's name is refused at once. Opening it for reading
// would block until something writes to it.
func TestPreprocessSessionRefusesFIFO(t *testing.T) {
    dir := t.TempDir()
    if err := syscall.Mkfifo(filepath.Join(dir, sessionPlain+".jsonl"), 0600); err != nil {
        t.Skipf("cannot make a FIFO here: %v", err)
    }
    root, err := os.OpenRoot(dir)
    if err != nil {
        t.Fatal(err)
    }
    defer root.Close()

    done := make(chan error, 1)
    go func() {
        _, _, err := preprocessSession(root, sessionPlain+".jsonl", "agent", "user")
        done <- err
    }()
    select {
    case err := <-done:
        if err == nil {
            t.Error("read the FIFO as a session")
        }
    case <-time.After(5 * time.Second):
        // Unblock the open so the test process can end.
        if w, err := os.OpenFile(filepath.Join(dir, sessionPlain+".jsonl"), os.O_WRONLY, 0); err == nil {
            w.Close()
        }
        t.Fatal("blocked opening the FIFO")
    }
}
