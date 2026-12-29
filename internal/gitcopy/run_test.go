package gitcopy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// sh runs a shell line in git's environment, as an alias of git.
func sh(line string) Command {
	return Command{Plain: true, Args: []string{"-c", "alias.x=!" + line, "x"}}
}

func output(t *testing.T, c Command) string {
	t.Helper()
	var out bytes.Buffer
	c.Stdout = &out
	if err := Run(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// gone says whether the process has ended; a zombie has.
func gone(pid string) bool {
	for range 200 {
		stat, err := os.ReadFile("/proc/" + strings.TrimSpace(pid) + "/stat")
		if err != nil || strings.Contains(string(stat), ") Z ") {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func TestEnvironmentIsBuiltFromNothing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_DIR", "/elsewhere")
	t.Setenv("PGPASSWORD", "secret")
	c := sh("env")
	c.Env = []string{"TAL_RUN=7"}
	c.Protocol = "version=2"
	env := "\n" + output(t, c)
	for _, want := range []string{"HOME=/nonexistent", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_PROTOCOL=version=2", "TAL_RUN=7"} {
		if !strings.Contains(env, "\n"+want+"\n") {
			t.Errorf("%s is missing", want)
		}
	}
	for _, not := range []string{"secret", "/elsewhere"} {
		if strings.Contains(env, not) {
			t.Errorf("%s reached git", not)
		}
	}
	c.Protocol = "version=2:x"
	if strings.Contains(output(t, c), "GIT_PROTOCOL") {
		t.Error("a protocol that is not 0, 1 or 2 reached git")
	}
}

func TestSettings(t *testing.T) {
	get := Command{Args: []string{"config", "--get", "attr.tree"}}
	if got := output(t, get); got != "4b825dc642cb6eb9a060e54bf8d69288fbee4904\n" {
		t.Fatalf("attr.tree is %q", got)
	}
	get.Plain = true
	if err := Run(t.Context(), get); !errors.Is(err, db.ErrUnavailable) {
		t.Fatalf("a plain run has a setting: %v", err)
	}
}

func TestStoppedGroupDies(t *testing.T) {
	old := killAfter
	killAfter = 200 * time.Millisecond
	defer func() { killAfter = old }()

	// The shell and its child ignore SIGTERM, so only SIGKILL of the group ends them.
	c := sh("trap '' TERM; sleep 60 & echo $!; wait")
	var out bytes.Buffer
	c.Stdout = &out
	c.Timeout = 500 * time.Millisecond
	start := time.Now()
	err := Run(t.Context(), c)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, db.ErrUnavailable) {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
	if !gone(out.String()) {
		t.Fatalf("process %s is left", out.String())
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Run(ctx, sh("true")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestOutputLimit(t *testing.T) {
	c := sh("yes")
	var out bytes.Buffer
	c.Stdout, c.MaxOutput = &out, 100_000
	if err := Run(t.Context(), c); !errors.Is(err, format.ErrTooLarge) {
		t.Fatal(err)
	}
	if out.Len() > 100_000 {
		t.Fatal(out.Len())
	}
	// The error keeps only a part of what git said.
	var gitErr *Error
	err := Run(t.Context(), sh("head -c 200000 /dev/zero >&2; exit 1"))
	if !errors.As(err, &gitErr) || len(gitErr.Stderr) != 64<<10 {
		t.Fatal(err)
	}
}

func TestLimitsAreSetBeforeInput(t *testing.T) {
	want := strconv.Itoa(1 << 30)
	seen := 0
	c := Command{Args: []string{"hash-object", "--stdin"}, DataLimit: 1 << 30}
	c.Stdin = readerFunc(func([]byte) (int, error) { // the first byte is asked for: look at git itself
		stats, _ := filepath.Glob("/proc/[0-9]*/stat")
		for _, name := range stats {
			b, _ := os.ReadFile(name)
			_, rest, _ := strings.Cut(string(b), "(git) ")
			if f := strings.Fields(rest); len(f) < 2 || f[1] != strconv.Itoa(os.Getpid()) {
				continue
			}
			seen++
			limits, _ := os.ReadFile(filepath.Join(filepath.Dir(name), "limits"))
			_, line, _ := strings.Cut(string(limits), "Max data size")
			if f := strings.Fields(line); len(f) < 2 || f[0] != want || f[1] != want {
				t.Errorf("limits: %q", f)
			}
			if b, _ := os.ReadFile(filepath.Join(filepath.Dir(name), "oom_score_adj")); strings.TrimSpace(string(b)) != "500" {
				t.Errorf("oom_score_adj: %q", b)
			}
		}
		return 0, io.EOF
	})
	if err := Run(t.Context(), c); err != nil || seen != 1 {
		t.Fatal(seen, err)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestVersion(t *testing.T) {
	v, err := Version(t.Context())
	if err != nil || v == "" {
		t.Fatal(v, err)
	}
	for out, ok := range map[string]bool{
		"git version 2.43.0\n": true, "git version 2.98.1\n": true, "git version 3.0.0": true,
		"git version 2.39.3 (Apple Git-146)": false, "git version 1.99.0": false, "nonsense": false, "": false,
	} {
		if _, err := checkVersion(out); (err == nil) != ok {
			t.Errorf("%q: %v", out, err)
		}
	}
}
