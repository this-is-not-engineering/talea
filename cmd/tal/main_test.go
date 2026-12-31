package main

import (
	"io"
	"os"
	"syscall"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/server"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// The test program is also tal (quality.md, "One program in three roles"). The
// third role, the git hook, comes with step 4.
func TestMain(m *testing.M) {
	if gitcopy.IsHook(os.Args[0]) { // git started the test program through a link
		// Not main and os.Exit: the race detector sleeps a second before it ends.
		syscall.Exit(gitcopy.RunHook(os.Args[0], os.Stdin, os.Stdout, os.Stderr))
	}
	if os.Getenv("TAL_TEST_AS") == "browser" { // of tal login
		os.Exit(openPage(os.Args[1]))
	}
	if os.Getenv("TAL_TEST_AS") == "ssh" {
		os.Exit(sshClient(os.Args[1:]))
	}
	if os.Getenv("TAL_TEST_AS") == "tal" {
		taltest.SetHook() // reads TAL_TEST_KILL
		// These tests run on any disk, also one with little free space.
		gitcopy.LeastFreeImport, server.HomeShare = 0, 0
		// For the server the end of its input means that the test died. Other
		// commands read their input, or have none.
		if len(os.Args) > 1 && os.Args[1] == "serve" {
			go func() { io.Copy(io.Discard, os.Stdin); os.Exit(3) }()
		}
		main()
		os.Exit(0)
	}
	code := m.Run()
	taltest.StopPostgres()
	os.Exit(code)
}
