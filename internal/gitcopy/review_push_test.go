package gitcopy

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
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

// git can die while a hook call works, which may then take the maintenance lock:
// the run ends only when the call has, or the lock would never be given back.
func TestRunEndsAfterItsHooks(t *testing.T) {
	c := &Copies{}
	run := &pushRun{repo: &store.Repo{}, dir: t.TempDir(), state: "new"}
	c.startRun(run)
	started, let := make(chan struct{}), make(chan struct{})
	call := hookCall(c, func(run *pushRun, _ preReceiveRequest) (preReceiveResponse, error) {
		close(started)
		<-let
		run.mu.Lock()
		run.release = func() {}
		run.mu.Unlock()
		return preReceiveResponse{}, nil
	})
	go call(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/pre-receive", strings.NewReader(`{"run_id":"`+run.id+`"}`)))
	<-started
	ended := make(chan struct{})
	go func() { c.endRun(run, false); close(ended) }()
	select {
	case <-ended:
		t.Error("the run ended under a hook call")
	case <-time.After(200 * time.Millisecond):
	}
	close(let)
	<-ended
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.release != nil {
		t.Error("the lock of the run was not given back")
	}
}
