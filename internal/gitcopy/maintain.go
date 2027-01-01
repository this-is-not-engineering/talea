package gitcopy

// The maintenance lock of a git copy, and the job repack (servers.md, "Repack
// and prune"). Only the repack deletes objects: those that no ref reaches and
// that are older than a day. So whoever points a ref at such an object, which is
// in the copy already, holds the lock until the ref is set.

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// Variables only for the tests.
var (
	maxPacks  = 50               // more of them are repacked at once
	bringWait = 10 * time.Second // for the lock, in a land (merging.md)
)

const (
	repackEvery = 7 * 24 * time.Hour
	repackRetry = 10 * time.Minute
	staleAfter  = 24 * time.Hour // the age of cruft, and of a file that a crash left
	lastFull    = "full_repack"  // beside r.git: its time is that of the last full repack
)

// errNeedsLock: the write would use an object that the copy has and no ref
// reaches. The call is made again with the maintenance lock.
var errNeedsLock = errors.New("gitcopy: the maintenance lock is needed")

// heldKey marks a context whose work runs under the maintenance lock.
type heldKey struct{}

// Maintenance takes the maintenance lock of the copy of repo. It is one lock in
// memory for each copy. A push takes it before it lets git move a pack that the
// copy has already (git-side.md, step 9). It comes before the mutex of syncCopy.
// The holder releases it once; a second release does nothing.
func (c *Copies) Maintenance(ctx context.Context, repo format.RowID) (release func(), err error) {
	lock := c.copyOf(repo).maint
	select {
	case lock <- struct{}{}:
		return sync.OnceFunc(func() { <-lock }), nil
	case <-ctx.Done():
		return nil, busy("the git copy is being repacked: %w", ctx.Err())
	}
}

// Reading marks a run that reads objects of the copy which a ref may not reach
// any more by the time it reads them: a fetch, an import, a push. A repack that
// prunes waits for the runs that began before it.
func (c *Copies) Reading(repo format.RowID) (done func()) {
	g := c.copyOf(repo)
	g.at.Lock()
	defer g.at.Unlock()
	if g.runs == nil {
		g.runs = &sync.WaitGroup{}
	}
	g.runs.Add(1)
	return sync.OnceFunc(g.runs.Done)
}

// earlierRuns waits for the runs that have begun, without holding up new ones.
func (c *Copies) earlierRuns(ctx context.Context, repo format.RowID) error {
	g := c.copyOf(repo)
	g.at.Lock()
	runs := g.runs
	g.runs = nil
	g.at.Unlock()
	if runs == nil {
		return nil
	}
	ended := make(chan struct{})
	go func() { runs.Wait(); close(ended) }()
	select {
	case <-ended:
		return nil
	case <-ctx.Done():
		// The next try has to wait for them too.
		g.at.Lock()
		defer g.at.Unlock()
		if g.runs == nil {
			g.runs = &sync.WaitGroup{}
		}
		next := g.runs
		next.Add(1)
		go func() { <-ended; next.Done() }()
		return ctx.Err()
	}
}

// syncHeld is Sync for a caller that holds the maintenance lock.
func (c *Copies) syncHeld(ctx context.Context, repo format.RowID, eventNo int64) error {
	return c.with(ctx, repo, func(ctx context.Context, g *gitCopy) error {
		ctx = context.WithValue(ctx, heldKey{}, true)
		if err := c.open(ctx, g, repo); err != nil {
			return err
		}
		return c.sync(ctx, g, repo, eventNo)
	})
}

func packsOf(dir string) ([]string, error) {
	return filepath.Glob(filepath.Join(dir, "objects", "pack", "*.pack"))
}

// repackSoon makes the job due when the copy has too many packs. It is looked
// at after each move.
func (c *Copies) repackSoon(ctx context.Context, repo format.RowID, dir string) {
	if packs, err := packsOf(dir); err != nil || len(packs) <= maxPacks {
		return
	}
	if err := c.Store.RepackDue(ctx, repo); err != nil {
		c.Log.Warn("ask for a repack", "repo_id", repo.String(), "cause", err.Error())
	}
}

// fullDue says whether the next repack is the full one, which prunes: once a
// week if a tenth of the bytes or more is new, or if cruft is older than a day.
// A copy that never had one, or that an import filled, gets one at once.
func fullDue(dir string, packs []string) bool {
	last, err := os.Stat(filepath.Join(filepath.Dir(dir), lastFull))
	if err != nil {
		return true
	}
	if time.Since(last.ModTime()) < repackEvery {
		return false
	}
	var all, added int64
	for _, p := range packs {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		all += info.Size()
		if info.ModTime().After(last.ModTime()) {
			added += info.Size()
		}
		if _, err := os.Stat(strings.TrimSuffix(p, ".pack") + ".mtimes"); err == nil && time.Since(info.ModTime()) > staleAfter {
			return true
		}
	}
	return added*10 >= all
}

// Repack is the work of the job repack of one repository (store.RunJob).
func (c *Copies) Repack(ctx context.Context, j *store.Job) (time.Duration, error) {
	info, err := c.info(ctx, j.Repo)
	switch {
	case errors.Is(err, access.ErrNotFound):
		return store.Once, nil
	case err != nil:
		return 0, err
	case info.Mode == "deleted" || info.Mode == "purging":
		return store.Once, nil
	case info.Mode == "removing":
		return repackRetry, nil
	}
	// No expiry while the copy is behind: first it is brought up to date.
	dir, err := c.Open(ctx, j.Repo)
	if err != nil {
		c.Log.Warn("repack waits for the git copy", "repo_id", j.Repo.String(), "cause", err.Error())
		return repackRetry, nil
	}
	packs, err := packsOf(dir)
	if err != nil {
		return 0, unavailable(err)
	}
	full := len(packs) > 0 && fullDue(dir, packs)
	if !full && len(packs) <= maxPacks {
		return repackEvery, nil
	}
	if full {
		// Before the lock: a land does not wait for a slow clone.
		if err := c.earlierRuns(ctx, j.Repo); err != nil {
			return 0, err
		}
	}
	release, err := c.Maintenance(ctx, j.Repo)
	if err != nil {
		return 0, err
	}
	defer release()
	// A move since then may have left the copy behind again. Under the mutex of
	// syncCopy also the refs are packed.
	if err := c.with(ctx, j.Repo, func(ctx context.Context, g *gitCopy) error {
		ctx = context.WithValue(ctx, heldKey{}, true)
		if err := c.open(ctx, g, j.Repo); err != nil {
			return err
		}
		if err := c.sync(ctx, g, j.Repo, 1<<63-1); err != nil {
			return err
		}
		dir, _ = g.opened()
		if err := dropRefLocks(dir); err != nil {
			return unavailable(err)
		}
		if err := c.dropChangeRefs(ctx, dir); err != nil {
			return err
		}
		return Run(ctx, Command{GitDir: dir, Args: []string{"pack-refs", "--all"}, ExtraFiles: c.held()})
	}); err != nil {
		return 0, err
	}
	if err := c.repackDir(ctx, dir, full); err != nil {
		return 0, err
	}
	if full {
		if err := c.Store.SnapshotDue(ctx, j.Repo); err != nil {
			return 0, err
		}
	}
	return repackEvery, nil
}

// repackDir repacks the copy at dir; full is the repack that prunes. The caller
// lets no other repack run on it.
func (c *Copies) repackDir(ctx context.Context, dir string, full bool) error {
	// What a killed repack left. Only a repack writes these, and this one has the lock.
	for _, name := range []string{"objects/info/commit-graph.lock", "objects/pack/multi-pack-index.lock"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return unavailable(err)
		}
	}
	// -l keeps the objects of the base of a pool out of a fork.
	how := []string{"--geometric=2"}
	if full {
		how = []string{"--cruft", "--cruft-expiration=1.day.ago"}
	}
	threads := "pack.threads=" + strconv.Itoa(max(1, runtime.NumCPU()/2))
	args := append([]string{"-c", threads, "repack", "-d", "-l", "-q"}, how...)
	if err := c.maintain(ctx, dir, append(args, "--write-midx", "--write-bitmap-index")...); err != nil {
		return err
	}
	if full {
		if err := c.maintain(ctx, dir, "commit-graph", "write", "--reachable", "--no-progress"); err != nil {
			return err
		}
		marker := filepath.Join(filepath.Dir(dir), lastFull)
		// The time of the end: what the repack wrote itself is not new next week.
		now := time.Now()
		if err := errors.Join(os.WriteFile(marker, nil, 0o600), os.Chtimes(marker, now, now)); err != nil {
			return unavailable(err)
		}
	}
	if err := dropTemporary(dir); err != nil {
		return unavailable(err)
	}
	return nil
}

// maintain runs one program of a repack. It inherits the lock of data_dir,
// because it deletes packs.
func (c *Copies) maintain(ctx context.Context, dir string, args ...string) error {
	var out bytes.Buffer
	return Run(ctx, Command{GitDir: dir, Args: args, Stdout: &out, MaxOutput: 1 << 20, ExtraFiles: c.held(), Nice: 10, Timeout: runLimit})
}

// dropTemporary deletes what a crashed program left among the packs: temporary
// files of git, and the .keep of a killed push, which would hold its pack for
// ever. A young file may be that of a program that runs.
func dropTemporary(dir string) error {
	entries, err := os.ReadDir(filepath.Join(dir, "objects", "pack"))
	if err != nil {
		return err
	}
	for _, e := range entries {
		left := strings.HasPrefix(e.Name(), "tmp_") || strings.HasPrefix(e.Name(), ".tmp-") || strings.HasSuffix(e.Name(), ".keep")
		if info, err := e.Info(); err == nil && left && time.Since(info.ModTime()) > staleAfter {
			if err := os.Remove(filepath.Join(dir, "objects", "pack", e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
