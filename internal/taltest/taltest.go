// Package taltest holds the helpers that the tests of all packages share.
package taltest

import (
	"bytes"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/fault"
)

// Git runs the installed git in dir, with no configuration of the machine and a
// fixed name, email and time, so equal steps give equal ids. It returns stdout.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	if err := gitVersion(); err != "" {
		t.Fatal(err)
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Tal Test", "GIT_AUTHOR_EMAIL=test@tal.invalid", "GIT_AUTHOR_DATE=@1700000000 +0000",
		"GIT_COMMITTER_NAME=Tal Test", "GIT_COMMITTER_EMAIL=test@tal.invalid", "GIT_COMMITTER_DATE=@1700000000 +0000",
	}
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, &errs)
	}
	return out.String()
}

var gitVersion = sync.OnceValue(func() string {
	out, err := exec.Command("git", "version").Output()
	if err != nil || tooOld(string(out)) {
		return "git 2.43 or newer is needed (install the package git); got: " + strings.TrimSpace(string(out))
	}
	return ""
})

// tooOld reads the output of "git version".
func tooOld(out string) bool {
	f := strings.Fields(out)
	if len(f) < 3 {
		return true
	}
	major, minor, _ := strings.Cut(f[2], ".")
	minor, _, _ = strings.Cut(minor, ".")
	a, err1 := strconv.Atoi(major)
	b, err2 := strconv.Atoi(minor)
	return err1 != nil || err2 != nil || a < 2 || a == 2 && b < 43
}

// SetHook reads TAL_TEST_KILL=point:n and makes the process kill itself at the
// n-th call of that point. Only test programs call it.
func SetHook() {
	spec := os.Getenv("TAL_TEST_KILL")
	if spec == "" {
		return
	}
	name, number, _ := strings.Cut(spec, ":")
	n, err := strconv.ParseInt(number, 10, 64)
	if name == "" || err != nil || n < 1 {
		panic("TAL_TEST_KILL is not point:count: " + spec)
	}
	var calls atomic.Int64
	fault.Hook = func(point string) {
		if point == name && calls.Add(1) == n {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			time.Sleep(time.Minute) // nothing after the point may run
		}
	}
}

// Need skips the test if something that not every machine has is missing. With
// TAL_TEST_FULL=1 that is a failure.
func Need(t testing.TB, ok bool, what string) {
	t.Helper()
	switch {
	case ok:
	case os.Getenv("TAL_TEST_FULL") == "1":
		t.Fatalf("%s is missing, and TAL_TEST_FULL=1 allows no skip", what)
	default:
		t.Skipf("%s is missing", what)
	}
}
