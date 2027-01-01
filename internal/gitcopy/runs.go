package gitcopy

// The git runs and git jobs of this server, and the directories that it may not
// keep: those of a lost home end with it (servers.md, "Old git processes").

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// gitRun is one entry of the register: a clone, a fetch, a push, a job of a home
// or work on the copy.
type gitRun struct {
	push, cut bool // cut: Lose stopped it
	stop      context.CancelCauseFunc
}

// running registers work on the git copy of repo. The context ends when the home
// is lost, with the cause store.ErrNotHome, which also cuts a client as a
// removal does. The caller calls done when nothing of its work uses the copy.
// Register before the epoch is asked for: a home that is lost after that ends
// the run.
func (c *Copies) running(ctx context.Context, repo format.RowID, push bool) (context.Context, func()) {
	g := c.copyOf(repo)
	ctx, stop := context.WithCancelCause(ctx)
	run := &gitRun{push: push, stop: stop}
	g.at.Lock()
	defer g.at.Unlock()
	if g.live == nil {
		g.live = map[*gitRun]bool{}
	}
	g.live[run] = true
	return ctx, sync.OnceFunc(func() {
		stop(nil)
		g.at.Lock()
		delete(g.live, run)
		last := run.cut && !g.usedLocked()
		g.at.Unlock()
		if last {
			c.dropSoon(repo)
		}
	})
}

// readRun is a fetch from a read copy, which began with this removal number.
type readRun struct {
	no   int64
	stop context.CancelCauseFunc
}

// readRunning registers a fetch from the read copy of repo. Its context ends
// with ErrBlocked, which cuts the client, when the copy may not be sent any
// more: a removal gave the repository a new number, or the lease was lost.
func (c *Copies) readRunning(ctx context.Context, repo format.RowID) (context.Context, func(), error) {
	no, err := c.Store.RemovalNo(ctx, repo)
	if err != nil {
		return ctx, nil, err
	}
	g := c.copyOf(repo)
	ctx, stop := context.WithCancelCause(ctx)
	run := &readRun{no, stop}
	g.at.Lock()
	defer g.at.Unlock()
	if g.reads == nil {
		g.reads = map[*readRun]bool{}
	}
	g.reads[run] = true
	return ctx, func() {
		stop(nil)
		g.at.Lock()
		defer g.at.Unlock()
		delete(g.reads, run)
	}, nil
}

// stopReads ends the fetches from the read copy that began with another removal
// number than now, and counts those that are still in the register. No number
// is -1: with it, all of them end.
func (g *gitCopy) stopReads(now int64) (left int) {
	g.at.Lock()
	defer g.at.Unlock()
	for run := range g.reads {
		if run.no != now {
			run.stop(store.ErrBlocked)
			left++
		}
	}
	return left
}

func (c *Copies) stopOldReads(ctx context.Context, repo format.RowID) (left int, err error) {
	g := c.copyOf(repo)
	g.at.Lock()
	none := len(g.reads) == 0
	g.at.Unlock()
	if none {
		return 0, nil
	}
	now, err := c.Store.RemovalNo(ctx, repo)
	if err != nil {
		return 0, err
	}
	return g.stopReads(now), nil
}

// StopReads ends the fetches from all read copies: the lease was not kept, so a
// removal may be done without this server.
func (c *Copies) StopReads() {
	for _, g := range c.all() {
		g.stopReads(-1)
	}
}

// leasedOut takes nothing more once the lease is not good: also before the timer
// or the renewal that ends the fetch has run, as after a pause of the process.
type leasedOut struct {
	w      io.Writer
	ctx    context.Context
	leased func() bool // nil: there is no lease
}

func (o leasedOut) Write(p []byte) (int, error) {
	if store.Blocked(o.ctx) || o.leased != nil && !o.leased() {
		return 0, store.ErrBlocked
	}
	return o.w.Write(p)
}

// end stops the runs of one copy and counts those that are still in the
// register: the pushes only, or all of them because the home is lost.
func (g *gitCopy) end(pushesOnly bool) (left int) {
	g.at.Lock()
	defer g.at.Unlock()
	for run := range g.live {
		if run.push || !pushesOnly {
			run.stop(store.ErrNotHome)
			run.cut = run.cut || !pushesOnly
		}
	}
	g.lost = g.lost || !pushesOnly
	return len(g.live)
}

// used says whether a run may use the directory. After a loss only the runs that
// Lose stopped may: a later one is refused at the epoch, and callers that ask on
// and on must not keep the directory.
func (g *gitCopy) used() bool {
	g.at.Lock()
	defer g.at.Unlock()
	return g.usedLocked()
}

func (g *gitCopy) usedLocked() bool {
	for run := range g.live {
		if run.cut || !g.lost {
			return true
		}
	}
	return false
}

func (c *Copies) all() map[format.RowID]*gitCopy {
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.repos)
}

// StopPushes ends the running pushes, and the fetches from read copies: the
// lease was not renewed in time.
func (c *Copies) StopPushes() {
	for _, g := range c.all() {
		g.end(true)
	}
	c.StopReads()
}

// Lose ends all runs on a repository whose home this server is no more, and
// deletes its directory when no run uses it.
func (c *Copies) Lose(repo format.RowID) {
	if c.copyOf(repo).end(false) == 0 {
		c.dropSoon(repo)
	}
}

// LoseOthers loses each copy that this server works on and whose home it is not
// any more, or not with this epoch. held is from the rows.
func (c *Copies) LoseOthers(held map[format.RowID]store.Held) {
	for repo, g := range c.all() {
		dir, epoch := g.opened()
		if h, ok := held[repo]; !ok || dir != "" && h.Epoch != epoch {
			c.Lose(repo)
		}
	}
}

// background runs f beside the caller; Close waits for it.
func (c *Copies) background(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.going.Go(f)
	}
}

func (c *Copies) dropSoon(repo format.RowID) {
	c.background(func() {
		if err := c.dropForeign(c.ctx, repo); err != nil && c.ctx.Err() == nil {
			c.Log.Warn("drop a git copy", "repo_id", repo.String(), "cause", err.Error())
		}
	})
}

// CatchUp brings the copy of a home that was just claimed up to date, if events
// wait for it: else a caller waits until the next round.
func (c *Copies) CatchUp(repo format.RowID) {
	c.background(func() {
		last, shown, _, err := c.Store.Hidden(c.ctx, repo)
		if err == nil && shown < last {
			c.Sync(c.ctx, repo, math.MaxInt64) // logged there; the next round tries again
		}
	})
}

// foreign gives the paths in git/<repo> that the home with this epoch does not
// keep: the numbers of other epochs. Its own, the one before, and what a build
// or a removal makes stay.
func (c *Copies) foreign(repo format.RowID, epoch int64) (out []string, err error) {
	dir := filepath.Join(c.DataDir, "git", repo.String())
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	own := strconv.FormatInt(epoch, 10)
	for _, e := range entries {
		switch e.Name() {
		case own, strconv.FormatInt(epoch-1, 10), own + ".tmp", own + ".old":
			continue
		}
		number := strings.TrimSuffix(strings.TrimSuffix(e.Name(), ".tmp"), ".old")
		if _, err := strconv.ParseInt(number, 10, 64); err == nil {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, err
}

// dropForeign deletes what this server may not keep of one repository: all of
// it, if it is not the home or the repository is gone. A repository with runs
// stays as it is; the next call finds it.
func (c *Copies) dropForeign(ctx context.Context, repo format.RowID) error {
	g := c.copyOf(repo)
	// Before the mutex too: a build holds it for long.
	if g.used() {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.used() {
		return nil
	}
	// Asked under the mutex: it may be a new home since the caller looked.
	epoch, err := c.Store.Epoch(ctx, repo, c.Server)
	if errors.Is(err, store.ErrNotHome) {
		g.set("", 0)
		// ready does not wait for mu: it may have given the directory since.
		if g.used() {
			return nil
		}
		return c.dropAllButRead(repo)
	}
	if err != nil {
		return err
	}
	// An epoch that rose by two takes the open directory too.
	if _, open := g.opened(); open != epoch {
		g.set("", 0)
		if g.used() {
			return nil
		}
	}
	paths, err := c.foreign(repo, epoch)
	for _, path := range paths {
		err = errors.Join(err, os.RemoveAll(path))
	}
	return err
}

// DropForeign deletes the directories of the homes that this server has lost,
// and of repositories that are gone: also of one that another server purged.
func (c *Copies) DropForeign(ctx context.Context) error {
	held, err := c.Store.HeldHomes(ctx, c.Server)
	if err != nil {
		return err
	}
	dirs, err := os.ReadDir(filepath.Join(c.DataDir, "git"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	for _, d := range dirs {
		var repo format.RowID
		if repo.UnmarshalText([]byte(d.Name())) != nil {
			continue // git/base
		}
		if h, ok := held[repo]; ok {
			// Most have nothing to drop, and need not wait for their mutex.
			if paths, ferr := c.foreign(repo, h.Epoch); len(paths) == 0 {
				err = errors.Join(err, ferr)
				continue
			}
		}
		err = errors.Join(err, c.dropForeign(ctx, repo))
	}
	return err
}

// followHeads sets HEAD where repo_set at another server changed the default
// branch: that is no move, so no event shows it (events.md, "HEAD").
func (c *Copies) followHeads(ctx context.Context) error {
	held, err := c.Store.HeldHomes(ctx, c.Server)
	if err != nil {
		return err
	}
	for repo, g := range c.all() {
		h, ok := held[repo]
		if dir, _ := g.opened(); !ok || dir == "" {
			continue
		}
		c.with(ctx, repo, func(ctx context.Context, g *gitCopy) error { // logged there
			if dir, _ := g.opened(); dir == "" || g.head == h.Branch {
				return nil
			}
			return c.followDefault(ctx, g, repo)
		})
	}
	return nil
}

// HomeJob is the work of a job that touches a git copy: it ends with the home.
func (c *Copies) HomeJob(work func(context.Context, *store.Job) (time.Duration, error)) func(context.Context, *store.Job) (time.Duration, error) {
	return func(ctx context.Context, j *store.Job) (time.Duration, error) {
		ctx, done := c.running(ctx, j.Repo, false)
		defer done()
		return work(ctx, j)
	}
}

// restDropped runs between the two removals of dropAllButRead. A test sets it.
var restDropped = func() {}

// dropAllButRead deletes all of git/<repo> but the read copy of this server,
// which SweepReadCopies looks after.
func (c *Copies) dropAllButRead(repo format.RowID) error {
	dir := filepath.Join(c.DataDir, "git", repo.String())
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	for _, e := range entries {
		if e.Name() != "read" && e.Name() != "read.tmp" {
			err = errors.Join(err, os.RemoveAll(filepath.Join(dir, e.Name())))
		}
	}
	restDropped()
	os.Remove(dir) // fails while a read copy is in it, also one made meanwhile
	return err
}
