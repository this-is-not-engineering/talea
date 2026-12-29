package gitcopy

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// A tree bomb names millions of paths in a few bytes: the paths that a token is
// asked about are not all kept in memory.
func TestCheckPathsBomb(t *testing.T) {
	dir := t.TempDir()
	git := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"--git-dir=" + dir}, args...)...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@b", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@b"}
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(args, err)
		}
		return string(bytes.TrimSpace(out))
	}
	git("", "init", "--quiet", "--bare")
	id, mode := git("x\n", "hash-object", "-w", "--stdin"), "100644 blob "
	for range 3 {
		var tree strings.Builder
		for _, name := range "abcdefghij" {
			tree.WriteString(mode + id + "\t" + string(name) + "\n")
		}
		id, mode = git(tree.String(), "mktree"), "040000 tree "
	}
	var commit format.GitID
	if err := commit.UnmarshalText([]byte(git("", "commit-tree", "-m", "bomb", id))); err != nil {
		t.Fatal(err)
	}
	old := maxDiff
	maxDiff = 1 << 10
	defer func() { maxDiff = old }()
	var no *Refused
	if err := new(Copies).checkPaths(context.Background(), &pushRun{}, dir, commit, false); !errors.As(err, &no) {
		t.Fatal(err)
	}
}
