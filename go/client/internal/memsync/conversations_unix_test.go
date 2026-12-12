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
        unblockFIFO(filepath.Join(dir, sessionPlain+".jsonl"))
        t.Fatal("blocked opening the FIFO")
    }
}

// The name is a regular file when it is checked, and is swapped for a FIFO
// before the open: the open must not block (O_NONBLOCK), and what it opened
// is refused.
func TestPreprocessSessionRefusesFIFOSwappedBeforeOpen(t *testing.T) {
    dir := t.TempDir()
    path := filepath.Join(dir, sessionPlain+".jsonl")
    write(t, path, sessionLine("checked text"))
    root, err := os.OpenRoot(dir)
    if err != nil {
        t.Fatal(err)
    }
    defer root.Close()

    defer func() { testHookBeforeSessionOpen = func(string) {} }()
    testHookBeforeSessionOpen = func(string) {
        if err := os.Remove(path); err != nil {
            t.Fatal(err)
        }
        if err := syscall.Mkfifo(path, 0600); err != nil {
            t.Skipf("cannot make a FIFO here: %v", err)
        }
    }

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
        unblockFIFO(path)
        t.Fatal("blocked opening the FIFO")
    }
}

// unblockFIFO opens the FIFO for writing without blocking, which releases a
// reader blocked in its open; with no reader there it fails at once.
func unblockFIFO(path string) {
    if w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
        w.Close()
    }
}
