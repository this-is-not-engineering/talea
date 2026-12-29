package merge

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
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

// repacking starts a repack between the write of the objects and the move.
type repacking struct {
	*gitcopy.Copies
	start func()
}

func (r repacking) Bring(ctx context.Context, repo format.RowID, held bool, ids ...format.ID) (func(), error) {
	release, err := r.Copies.Bring(ctx, repo, held, ids...)
	if err == nil {
		r.start()
	}
	return release, err
}

// merging.md, "Tests that prove it", 17: a draft whose objects have been in the
// copy for two days lands while a repack runs.
func TestLandOldDraftBesideRepack(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies() // makes testServer the home
		copies := gitcopy.New(context.Background(), gitcopy.Config{DB: e.d, Store: e.s, Limiter: access.NewLimiter(),
			DataDir: t.TempDir(), Server: testServer, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
		t.Cleanup(copies.Close)
		e.m.AtHome(testServer, copies)
		base := e.put(root, files{"a": "1\n"})
		e.land(landIn(base))
		draft := e.put(base, files{"a": "1\n", "b": "2\n"})
		release, err := copies.Bring(ctx, e.repo.ID, false, draft)
		e.must(err)
		if release != nil {
			t.Fatal("new objects need no lock")
		}
		dir, err := copies.Open(ctx, e.repo.ID)
		e.must(err)
		packs, err := filepath.Glob(filepath.Join(dir, "objects", "pack", "pack-*"))
		e.must(err)
		old := time.Now().Add(-48 * time.Hour)
		for _, p := range packs {
			e.must(os.Chtimes(p, old, old))
		}

		done := make(chan error, 1)
		e.m.AtHome(testServer, repacking{copies, func() {
			e.must(e.s.RepackDue(ctx, e.repo.ID))
			job, err := e.s.TakeJob(ctx, "repack")
			e.must(err)
			if job == nil {
				t.Fatal("no repack job")
			}
			go func() { done <- e.s.RunJob(ctx, job, copies.Repack) }()
			select {
			case err := <-done:
				t.Fatal("the repack did not wait for the land:", err)
			case <-time.After(500 * time.Millisecond):
			}
		}})
		out := e.land(landIn(draft))
		select {
		case err := <-done:
			e.must(err)
		case <-time.After(time.Minute):
			t.Fatal("the repack did not end")
		}
		if got := strings.TrimSpace(taltest.Git(t, dir, "rev-parse", "refs/heads/main")); got != out.NewGitID.String() {
			t.Errorf("main is %s in the copy, want %s", got, out.NewGitID)
		}
		taltest.Git(t, dir, "fsck", "--full")
	})
}
