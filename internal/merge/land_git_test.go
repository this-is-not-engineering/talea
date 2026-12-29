package merge

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// merging.md, "Tests that prove it", 17, as far as step 2 goes: a draft lands
// with its own id and a rebased one, and git has both.
func TestLandGit(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies() // makes testServer the home
		limiter := access.NewLimiter()
		copies := gitcopy.New(context.Background(), gitcopy.Config{DB: e.d, Store: e.s, Limiter: limiter,
			DataDir: t.TempDir(), Server: testServer, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
		t.Cleanup(copies.Close)
		e.m.AtHome(testServer, copies)

		base := e.put(root, files{"a": "1\n"})
		one, two := e.put(base, files{"a": "1\n", "b": "2\n"}), e.put(base, files{"a": "1\n", "c": "3\n"})
		for i, source := range []Land{landIn(base), landIn(one), landIn(two)} {
			out := e.land(source)
			if out.CopyBehind {
				t.Fatalf("land %d: the copy is behind", i)
			}
			dir, err := copies.Open(ctx, e.repo.ID)
			e.must(err)
			if got := strings.TrimSpace(taltest.Git(t, dir, "rev-parse", "refs/heads/main")); got != out.NewGitID.String() {
				t.Errorf("land %d: main is %s in the copy, want %s", i, got, out.NewGitID)
			}
			taltest.Git(t, dir, "fsck", "--full")
		}
		e.shownAll()
	})
}
