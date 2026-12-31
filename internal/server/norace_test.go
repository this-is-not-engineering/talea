//go:build !race

package server

import "time"

// busyLockWait is the longest wait for a lock that TestBusyRepository accepts
// (servers.md, test 16).
const busyLockWait = time.Second
