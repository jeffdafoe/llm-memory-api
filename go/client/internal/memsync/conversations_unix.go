//go:build unix

package memsync

import (
    "os"
    "syscall"
)

// sessionOpenFlags opens a session file without blocking: if the name was
// swapped for a FIFO after it was checked, the open returns at once instead
// of waiting for a writer. O_NONBLOCK changes nothing for a regular file.
const sessionOpenFlags = os.O_RDONLY | syscall.O_NONBLOCK
