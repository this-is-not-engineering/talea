package main

import (
	"io"
	"os"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// The test program is also tal (quality.md, "One program in three roles"). The
// third role, the git hook, comes with step 4.
func TestMain(m *testing.M) {
	if os.Getenv("TAL_TEST_AS") == "tal" {
		taltest.SetHook() // reads TAL_TEST_KILL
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
