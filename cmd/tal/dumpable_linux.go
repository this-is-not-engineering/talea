package main

import "golang.org/x/sys/unix"

// undumpable keeps a git program of this account from reading the memory of the
// server, where the passwords are (servers.md, "Security").
func undumpable() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }
