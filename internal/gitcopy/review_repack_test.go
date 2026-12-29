package gitcopy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// What a killed git leaves behind must not stop the repack or a ref for ever.
func TestRepackAfterKill(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		e.history(repo)
		dir := e.copyDir(repo)
		old := time.Now().Add(-48 * time.Hour)
		left := []string{
			"objects/info/commit-graph.lock",
			"objects/pack/multi-pack-index.lock",
			"packed-refs.new",
			"objects/pack/.tmp-1-pack-0000000000000000000000000000000000000000.pack",
			"objects/pack/pack-0000000000000000000000000000000000000000.keep",
		}
		for _, name := range left {
			path := filepath.Join(dir, name)
			e.must(os.WriteFile(path, nil, 0o600))
			e.must(os.Chtimes(path, old, old))
		}
		full(t, dir)
		e.must(e.repack(repo))
		for _, name := range left {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				t.Error("still there:", name)
			}
		}
		fsck(t, dir)
		e.same(dir, "ana/app", []string{"refs/heads/main", "refs/heads/side", "refs/tags/light"})
	})
}

// The same file left by a killed update-ref: the repair removes it.
func TestStalePackedRefsNew(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		e.history(repo)
		dir := e.copyDir(repo)
		_, err := stock(t, dir, "pack-refs", "--all")
		e.must(err)
		e.must(os.WriteFile(filepath.Join(dir, "packed-refs.new"), nil, 0o600))
		side, err := e.s.RefsNow(bg, repo)
		e.must(err)
		e.set(repo, "refs/heads/side", side["refs/heads/side"].ID, format.ID{})
		e.same(dir, "ana/app", []string{"refs/heads/main", "refs/tags/light"})
	})
}

// A source that has nothing left that can be held here empties nothing
// (events.md, step 3), also when only step 5 finds that out.
func TestFollowSourceWithoutCommits(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		r := newRemote(t)
		there := r.add(t, "app.git", generated(t))
		git := func(args ...string) string { return strings.TrimSpace(taltest.Git(t, there, args...)) }
		id := e.repo("ana/app")
		im := e.importer(r.host())
		e.followStart("ana/app", r.URL+"/app.git", "")
		wantFollow(t, e.followed(im, "ana/app"), "running", "")
		before, err := e.s.RefTips(bg, id)
		e.must(err)

		blob := git("rev-parse", "refs/heads/trunk:"+strings.Fields(git("ls-tree", "--name-only", "refs/heads/trunk"))[0])
		for _, ref := range strings.Fields(git("for-each-ref", "--format=%(refname)")) {
			git("update-ref", "-d", ref)
		}
		git("update-ref", "refs/tags/only-a-blob", blob)
		wantFollow(t, e.followed(im, "ana/app"), "stopped", "source_empty")
		after, err := e.s.RefTips(bg, id)
		e.must(err)
		if len(after) != len(before) {
			t.Error("refs before and after:", before, after)
		}
		e.rows()
	})
}

// follow_run beside the end of a run that stopped the follow: the run that it
// asks for is not lost with the old job.
func TestFollowRunWhileARunEnds(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		id := e.repo("ana/app")
		e.followStart("ana/app", "https://forge.example/app.git", "")
		j, err := e.s.TakeJob(bg, "follow")
		e.must(err)
		row, err := e.s.FollowRow(bg, id)
		e.must(err)
		e.must(e.s.RunJob(bg, j, func(context.Context, *store.Job) (time.Duration, error) {
			// The row says stopped, and the job is not ended yet.
			e.must(e.s.FollowEnd(bg, id, row.CreatedAt, store.FollowOutcome{State: "stopped"}))
			_, err := e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/app"})
			e.must(err)
			return store.Once, nil
		}))
		if e.jobs() != 1 {
			t.Fatal("jobs after follow_run:", e.jobs())
		}
		j, err = e.s.TakeJob(bg, "follow")
		e.must(err)
		if j == nil {
			t.Fatal("the job does not run again")
		}
	})
}

// What the full repack wrote itself is not new a week later (servers.md,
// "Repack and prune": a tenth of the bytes or more is new).
func TestRepackOwnPackIsNotNew(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		e.history(repo)
		dir := e.copyDir(repo)
		full(t, dir)
		e.must(e.repack(repo))
		files, err := filepath.Glob(filepath.Join(dir, "objects", "pack", "*"))
		e.must(err)
		// A week passes: every time goes back by the same.
		for _, f := range append(files, filepath.Join(filepath.Dir(dir), lastFull)) {
			info, err := os.Stat(f)
			e.must(err)
			then := info.ModTime().Add(-8 * 24 * time.Hour)
			e.must(os.Chtimes(f, then, then))
		}
		packs, err := packsOf(dir)
		e.must(err)
		if fullDue(dir, packs) {
			t.Error("another full repack is due, and nothing is new")
		}
	})
}
