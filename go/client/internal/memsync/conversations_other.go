//go:build !unix

package memsync

import "os"

// sessionOpenFlags: Windows has no FIFOs that an open would block on.
const sessionOpenFlags = os.O_RDONLY
