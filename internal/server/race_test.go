//go:build race

package server

import "time"

// busyLockWait is the longest wait for a lock that TestBusyRepository accepts. The
// race detector slows our process while it holds the lock, so it is more here,
// still below the lock_timeout of 5 s.
const busyLockWait = 4 * time.Second
