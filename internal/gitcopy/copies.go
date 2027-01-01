package gitcopy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// The git copies of the home (servers.md, "Opening the git copy"; events.md,
// "Showing an event"). A copy is derived from the rows and can be rebuilt.
//
// Config is what the git side of one server needs.
type Config struct {
	DB      *db.DB
	Store   *store.Store
	Limiter *access.Limiter
	DataDir string
	Server  format.RowID // this server: it keeps the copies of which it is the home
	Lock    *os.File     // of DataDir; every git that writes refs holds it too
	Log     *slog.Logger
	// PublicURL is the public_url without a slash at its end: git-lfs gets it.
	PublicURL string
	// Leased says whether the lease of this server is good; nil: always.
	Leased func() bool
}

// Copies is the git copies of the repositories whose home is this server.
type Copies struct {
	Config
	ctx     context.Context // ends what goes on after its request
	stop    context.CancelFunc
	going   sync.WaitGroup
	restore chan struct{} // at most two copies are built at once
	slots   runSlots
	lists   chan struct{}
	route   GitRunner // nil: Local
	// follower asks the home of a repository for what a read copy lacks; nil
	// where there are no read copies (readcopy.go).
	follower FollowFunc

	mu      sync.Mutex
	closed  bool
	repos   map[format.RowID]*gitCopy
	touched map[format.RowID]time.Time // when a token was last noted as used
	blocked map[string]time.Time       // who has used up unknown_ids_per_day, and until when
	push    receiver                   // receive.go
	packs   packCache                  // packcache.go
	bases   sync.Mutex                 // held while a base is made or old ones are deleted
}

// gitCopy is what this process knows of one copy.
type gitCopy struct {
	mu   sync.Mutex // the mutex of the repository in events.md
	head string     // what HEAD was last set to; written under mu and at

	maint chan struct{}     // the maintenance lock: holds one (maintain.go)
	read  readCopy          // the read copy of this server, if it has one
	reads map[*readRun]bool // the fetches from it, guarded by at

	at    sync.Mutex // guards head and the four below; a writer of objects does not wait for mu
	dir   string     // the git directory; "" while not open
	epoch int64
	runs  *sync.WaitGroup  // of Reading
	live  map[*gitRun]bool // the register of running
	lost  bool             // by Lose, until the copy is open again
}

func (g *gitCopy) opened() (dir string, epoch int64) {
	g.at.Lock()
	defer g.at.Unlock()
	return g.dir, g.epoch
}

func (g *gitCopy) set(dir string, epoch int64) {
	g.at.Lock()
	defer g.at.Unlock()
	g.dir, g.epoch, g.head = dir, epoch, ""
	if dir != "" {
		g.lost = false
	}
}

// How often KeepCurrent looks. A test sets it shorter.
var keepEvery = time.Minute

// How long a request waits for a copy. A test sets it longer.
var copyWait = 2 * time.Second

// New gives the copies of one server. ctx lives as long as the server does.
func New(ctx context.Context, cfg Config) *Copies {
	if dir, err := filepath.Abs(cfg.DataDir); err == nil {
		cfg.DataDir = dir // git gets every copy as an absolute path
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	c := &Copies{Config: cfg, restore: make(chan struct{}, 2), lists: make(chan struct{}, listsAtOnce), slots: newSlots(),
		repos: map[format.RowID]*gitCopy{}, touched: map[format.RowID]time.Time{}, blocked: map[string]time.Time{}}
	c.ctx, c.stop = context.WithCancel(ctx)
	return c
}

// Close ends the work that goes on and waits for it.
func (c *Copies) Close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.stop()
	c.going.Wait()
}

func (c *Copies) copyOf(repo format.RowID) *gitCopy {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.repos[repo]
	if g == nil {
		g = &gitCopy{maint: make(chan struct{}, 1)}
		c.repos[repo] = g
	}
	return g
}

func busy(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{db.ErrUnavailable}, args...)...)
}

// with runs f under the mutex of the repository. f goes on if ctx ends first:
// a move that happened must reach the copy, whoever asked for it. If f finds
// that it needs the maintenance lock, it runs again with it.
func (c *Copies) with(ctx context.Context, repo format.RowID, f func(context.Context, *gitCopy) error) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return busy("the server stops")
	}
	c.going.Add(1)
	c.mu.Unlock()
	done := make(chan error, 1)
	g := c.copyOf(repo)
	go func() {
		defer c.going.Done()
		// Git's programs of a lost home end here too.
		work, ended := c.running(c.ctx, repo, false)
		run := func(ctx context.Context) (err error) {
			g.mu.Lock()
			defer g.mu.Unlock()
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("git copy of %s: panic: %v\n%s", repo, p, debug.Stack())
				}
			}()
			return f(ctx, g)
		}
		err := run(work)
		if errors.Is(err, errNeedsLock) {
			var release func()
			if release, err = c.Maintenance(work, repo); err == nil {
				err = run(context.WithValue(work, heldKey{}, true))
				release()
			}
		}
		ended() // before the answer: the caller may look for runs at once
		if err != nil && c.ctx.Err() == nil {
			c.Log.Error("git copy", "repo_id", repo.String(), "cause", err.Error())
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return busy("the git copy is not ready: %w", ctx.Err())
	}
}

// Sync is syncCopy (events.md): it returns when the copy has every move up to
// the event eventNo and these events are shown. The caller of MoveRefs calls it
// after the commit, with the last event number.
func (c *Copies) Sync(ctx context.Context, repo format.RowID, eventNo int64) error {
	return c.with(ctx, repo, func(ctx context.Context, g *gitCopy) error {
		if err := c.open(ctx, g, repo); err != nil {
			return err
		}
		return c.sync(ctx, g, repo, eventNo)
	})
}

// Open makes the copy ready, up to the last move, and gives its git directory.
func (c *Copies) Open(ctx context.Context, repo format.RowID) (string, error) {
	err := c.with(ctx, repo, func(ctx context.Context, g *gitCopy) error {
		if err := c.open(ctx, g, repo); err != nil {
			return err
		}
		return c.sync(ctx, g, repo, math.MaxInt64)
	})
	if err != nil {
		return "", err
	}
	dir, _ := c.copyOf(repo).opened()
	return dir, nil
}

// Bring writes into the copy the git objects of ids, changesets or annotated
// tags that the caller is about to point a ref at. It does nothing while the
// copy is not open: opening derives what the rows have.
//
// If the copy has one of the objects already and no ref reaches it, Bring takes
// the maintenance lock and returns release, else release is nil. The caller
// calls it when the ref is set in the copy, or when it gives up. held: the
// caller has the lock already.
func (c *Copies) Bring(ctx context.Context, repo format.RowID, held bool, ids ...format.ID) (release func(), err error) {
	ctx, ended := c.running(ctx, repo, false)
	defer ended()
	defer c.Reading(repo)()
	dir, _ := c.copyOf(repo).opened()
	if dir == "" {
		return nil, nil
	}
	pool, err := c.pool(ctx, repo)
	if err != nil {
		return nil, err
	}
	want := make([]format.GitID, len(ids))
	for i, id := range ids {
		if want[i], err = c.gitIDOf(ctx, pool, id); err != nil {
			return nil, err
		}
	}
	how := haveReached
	if held {
		how = haveLocked
	}
	err = c.derive(ctx, repo, pool, dir, want, how)
	if errors.Is(err, errNeedsLock) {
		wait, cancel := context.WithTimeout(ctx, bringWait)
		defer cancel()
		if release, err = c.Maintenance(wait, repo); err != nil {
			return nil, err
		}
		err = c.derive(ctx, repo, pool, dir, want, haveLocked)
	}
	if err != nil {
		if release != nil {
			release()
		}
		return nil, err
	}
	fault.Point("land.objects_in_copy")
	return release, nil
}

// adopt gives each copy the epoch of this start (servers.md, "Old git
// processes"). Else a copy that nobody asks for between two starts is lost.
func (c *Copies) adopt(ctx context.Context) {
	dirs, err := os.ReadDir(filepath.Join(c.DataDir, "git"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.Log.Warn("look for git copies", "cause", err.Error())
	}
	for _, d := range dirs {
		var repo format.RowID
		if repo.UnmarshalText([]byte(d.Name())) != nil {
			continue
		}
		// Of a repository that was purged while its directory stayed.
		if _, err := c.info(ctx, repo); errors.Is(err, access.ErrNotFound) {
			if err := os.RemoveAll(filepath.Join(c.DataDir, "git", repo.String())); err != nil {
				c.Log.Warn("remove a git copy", "repo_id", repo.String(), "cause", err.Error())
			}
			continue
		}
		c.with(ctx, repo, func(ctx context.Context, g *gitCopy) error {
			if epoch, err := c.Store.Epoch(ctx, repo, c.Server); err == nil {
				// Fails if there is none, or if this epoch has a copy.
				os.Rename(c.path(repo, epoch-1), c.path(repo, epoch))
			}
			return nil
		})
	}
}

// Purge is the job purge_repo: the rows go, then the copy on disk.
func (c *Copies) Purge(ctx context.Context, j *store.Job) (time.Duration, error) {
	gone, again, err := c.Store.PurgeRepo(ctx, j)
	if err == nil && gone {
		err = os.RemoveAll(filepath.Join(c.DataDir, "git", j.Repo.String()))
	}
	return again, err
}

// KeepCurrent is called once after each start, when the homes are taken. It
// keeps the copies of the last start. Then, at once and once a minute, it drops
// what this server may not keep, sets HEAD, and repairs every copy of this home
// that lacks a move (events.md, "After a crash"). It returns when ctx ends.
func (c *Copies) KeepCurrent(ctx context.Context) {
	c.adopt(ctx)
	for {
		if err := c.DropForeign(ctx); err != nil && ctx.Err() == nil {
			c.Log.Error("drop old git copies", "cause", err.Error())
		}
		c.dropBases(ctx)
		if err := c.followHeads(ctx); err != nil && ctx.Err() == nil {
			c.Log.Error("look for another default branch", "cause", err.Error())
		}
		behind, err := c.Store.Behind(ctx, c.Server)
		if err != nil && ctx.Err() == nil {
			c.Log.Error("look for copies that are behind", "cause", err.Error())
		}
		for _, repo := range behind {
			c.with(ctx, repo, func(ctx context.Context, g *gitCopy) error {
				if err := c.open(ctx, g, repo); err != nil {
					return err
				}
				dir, epoch := g.opened()
				_, err := c.repair(ctx, dir, epoch, repo)
				return err
			}) // logged there; the next round tries again
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(keepEvery):
		}
	}
}

func (c *Copies) path(repo format.RowID, epoch int64) string {
	return filepath.Join(c.DataDir, "git", repo.String(), strconv.FormatInt(epoch, 10))
}

// usable says whether dir holds a copy that no removal has made invalid.
func usable(dir string, removalNo int64) bool {
	b, err := os.ReadFile(filepath.Join(dir, "removal_no"))
	if err != nil || strings.TrimSpace(string(b)) != strconv.FormatInt(removalNo, 10) {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, "r.git", "HEAD"))
	return err == nil
}

// open makes the copy of the present epoch, if it is not open. g.mu is held.
func (c *Copies) open(ctx context.Context, g *gitCopy, repo format.RowID) error {
	epoch, err := c.Store.Epoch(ctx, repo, c.Server)
	if err != nil {
		return err
	}
	if dir, have := g.opened(); dir != "" && have == epoch {
		if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
			return c.followDefault(ctx, g, repo) // repo_set may have changed it
		}
	}
	g.set("", 0)
	select {
	case c.restore <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-c.restore }()

	removalNo, err := c.Store.RemovalNo(ctx, repo)
	if err != nil {
		return err
	}
	final := c.path(repo, epoch)
	if !usable(final, removalNo) {
		if err := os.RemoveAll(final); err != nil {
			return busy("%w", err)
		}
		// The copy of the last epoch: nobody else was the home in between.
		if last := c.path(repo, epoch-1); usable(last, removalNo) {
			if err := os.Rename(last, final); err != nil {
				return busy("%w", err)
			}
		} else if adopted, err := c.adoptRead(ctx, repo, final, removalNo); err != nil {
			return err
		} else if !adopted {
			if err := c.build(ctx, repo, final, removalNo); err != nil {
				return err
			}
		}
	}
	c.drop(filepath.Dir(final), epoch)
	// Set what differs by now and show the events that waited.
	dir := filepath.Join(final, "r.git")
	if _, err := c.repair(ctx, dir, epoch, repo); err != nil {
		return err
	}
	g.set(dir, epoch)
	if err := c.Store.RepackWeekly(ctx, repo); err != nil {
		return err
	}
	if err := c.Store.SnapshotWatch(ctx, repo); err != nil {
		return err
	}
	return c.followDefault(ctx, g, repo)
}

// followDefault sets HEAD to the default branch of the rows. g.mu is held.
func (c *Copies) followDefault(ctx context.Context, g *gitCopy, repo format.RowID) error {
	info, err := c.info(ctx, repo)
	if err != nil {
		return err
	}
	return c.setHead(ctx, g, info.DefaultBranch)
}

// drop deletes what older epochs and broken builds left.
func (c *Copies) drop(dir string, epoch int64) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.Log.Warn("drop old git copies", "cause", err.Error())
	}
	for _, e := range entries {
		name, tmp := strings.CutSuffix(e.Name(), ".tmp")
		n, err := strconv.ParseInt(name, 10, 64)
		if err == nil && (n < epoch || tmp) {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				c.Log.Warn("drop an old git copy", "cause", err.Error())
			}
		}
	}
}

// build derives a new copy from the rows under a temporary name, then gives it
// its own.
func (c *Copies) build(ctx context.Context, repo format.RowID, final string, removalNo int64) error {
	var from []*store.Snapshot
	if c.Store.Bucket() != nil {
		all, err := c.Store.CopySnapshots(ctx, repo)
		if err != nil {
			return err
		}
		for i := range all {
			from = append(from, &all[i])
		}
	}
	// A snapshot that cannot be used costs time and no data: the older one is
	// taken, then the rows.
	for _, sn := range from {
		err := c.buildFrom(ctx, repo, final, removalNo, sn)
		if err == nil || ctx.Err() != nil {
			return err
		}
		c.Log.Warn("a snapshot cannot be used", "repo_id", repo.String(), "cause", err.Error())
	}
	return c.buildFrom(ctx, repo, final, removalNo, nil)
}

// buildFrom makes the copy from the files of a snapshot, or of none, and from
// the rows.
func (c *Copies) buildFrom(ctx context.Context, repo format.RowID, final string, removalNo int64, sn *store.Snapshot) error {
	tmp := final + ".tmp"
	dir := filepath.Join(tmp, "r.git")
	if err := errors.Join(os.RemoveAll(tmp), os.MkdirAll(tmp, 0o700)); err != nil {
		return busy("%w", err)
	}
	if err := initBare(ctx, dir); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, "removal_no"), []byte(strconv.FormatInt(removalNo, 10)+"\n"), 0o600); err != nil {
		return busy("%w", err)
	}
	info, err := c.info(ctx, repo)
	if err != nil {
		return err
	}
	pool := info.Pool
	// A fork borrows what the base of its pool has.
	how, not, err := c.borrow(ctx, info, dir)
	if err != nil {
		return err
	}
	if sn != nil {
		if err := c.unpack(ctx, info, dir, how, sn); err != nil {
			return err
		}
		// What the packs and the base have needs nothing below it.
		how = haveAll
		for _, tip := range sn.Tips {
			not += "^" + tip.String() + "\n"
		}
	}
	tips, err := c.Store.RefTips(ctx, repo)
	if err != nil {
		return err
	}
	var want []format.GitID
	var set bytes.Buffer
	for name, id := range tips {
		want = append(want, id)
		fmt.Fprintf(&set, "create %s %s\n", name, id)
	}
	if err := c.derive(ctx, repo, pool, dir, want, how); err != nil {
		return err
	}
	if err := c.updateRefs(ctx, dir, set.Bytes()); err != nil {
		return err
	}
	// Nothing that a ref needs may be missing.
	// What the base holds was checked when it was made.
	if err := Run(ctx, Command{GitDir: dir, Args: []string{"rev-list", "--quiet", "--objects", "--all", "--stdin"},
		Stdin: strings.NewReader(not)}); err != nil {
		return err
	}
	fault.Point("rebuild.temp_ready")
	if err := os.Rename(tmp, final); err != nil {
		return busy("%w", err)
	}
	fault.Point("rebuild.renamed")
	return nil
}

// unpack fetches the packs of a snapshot into the new copy at dir; how is that
// of borrow.
func (c *Copies) unpack(ctx context.Context, info *store.Repo, dir string, how presence, sn *store.Snapshot) error {
	// The packs of a fork lack what its base holds: without that base they are
	// not complete.
	if sn.Base != nil {
		base, _, err := c.Store.BaseOf(ctx, info.Pool, info.Access.ID)
		if err != nil {
			return err
		}
		if how != haveAll || base == nil || base.ID != *sn.Base {
			return errors.New("the base of this snapshot is not there")
		}
	}
	return fetch(ctx, c.Store.Bucket(), filepath.Join(dir, "objects", "pack"), sn.Files, sn.Object)
}

func initBare(ctx context.Context, dir string) error {
	args := []string{"init", "--bare", "--quiet", "--object-format=sha1"}
	version, err := Version(ctx)
	if err != nil {
		return err
	}
	// git 2.43 does not know the option and has no other format.
	var major, minor int
	if fmt.Sscanf(version, "%d.%d", &major, &minor); major > 2 || minor >= 45 {
		args = append(args, "--ref-format=files")
	}
	return Run(ctx, Command{Args: append(args, dir)})
}

// updateRefs gives git one transaction. An empty one is none.
func (c *Copies) updateRefs(ctx context.Context, dir string, lines []byte) error {
	if len(lines) == 0 {
		return nil
	}
	return Run(ctx, Command{GitDir: dir, Args: []string{"update-ref", "--stdin"}, Stdin: bytes.NewReader(lines), ExtraFiles: c.held()})
}

// held is the lock of data_dir for a program that writes refs: it keeps the
// next server waiting while the program still runs.
func (c *Copies) held() []*os.File {
	if c.Lock == nil {
		return nil
	}
	return []*os.File{c.Lock}
}

// sync is steps 2 to 6 of syncCopy. g.mu is held and the copy is open.
func (c *Copies) sync(ctx context.Context, g *gitCopy, repo format.RowID, want int64) error {
	last, shown, moves, err := c.Store.Hidden(ctx, repo)
	if err != nil || shown >= min(want, last) {
		return err
	}
	dir, epoch := g.opened()
	var deletions, rest bytes.Buffer
	for _, m := range moves { // the deletions come first
		switch {
		case m.New == nil:
			fmt.Fprintf(&deletions, "delete %s %s\n", m.Ref, m.Old)
		case m.Old == nil:
			fmt.Fprintf(&rest, "create %s %s\n", m.Ref, m.New)
		default:
			fmt.Fprintf(&rest, "update %s %s %s\n", m.Ref, m.New, m.Old)
		}
	}
	// Two transactions: one fails when feat goes and feat/x comes.
	start := time.Now()
	err = c.updateRefs(ctx, dir, deletions.Bytes())
	if err == nil {
		fault.Point("copy.deletes_done")
		err = c.updateRefs(ctx, dir, rest.Bytes())
	}
	if err == nil {
		db.MoveSeconds.Since(start, "copy")
		fault.Point("copy.refs_set")
		shown := time.Now()
		err = c.Store.ShowEvents(ctx, repo, epoch, last)
		db.MoveSeconds.Since(shown, "show")
		c.repackSoon(ctx, repo, dir)
	}
	if err != nil && ctx.Err() == nil {
		// The copy may hold a part of the moves, or lack an object.
		c.Log.Warn("repair the git copy", "repo_id", repo.String(), "cause", err.Error())
		_, err = c.repair(ctx, dir, epoch, repo)
	}
	return err
}

// repair compares every branch and tag of the copy with the rows, writes what
// is missing, sets what differs and shows the events. It gives the refs that the
// copy has now: a land may have moved the rows since.
func (c *Copies) repair(ctx context.Context, dir string, epoch int64, repo format.RowID) (map[string]format.GitID, error) {
	if err := dropRefLocks(dir); err != nil {
		return nil, busy("%w", err)
	}
	// The numbers before the refs: a later move stays hidden.
	last, shown, _, err := c.Store.Hidden(ctx, repo)
	if err != nil {
		return nil, err
	}
	tips, err := c.Store.RefTips(ctx, repo)
	if err != nil {
		return nil, err
	}
	now := maps.Clone(tips)
	var out bytes.Buffer
	if err := Run(ctx, Command{GitDir: dir, Args: []string{"for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags"}, Stdout: &out}); err != nil {
		return nil, err
	}
	var deletions, rest bytes.Buffer
	for line := range strings.Lines(out.String()) {
		id, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		git, ok := tips[name]
		switch {
		case !ok:
			fmt.Fprintf(&deletions, "delete %s\n", name)
		case git.String() == id:
			delete(tips, name)
		}
	}
	var want []format.GitID
	for name, id := range tips {
		want = append(want, id)
		fmt.Fprintf(&rest, "update %s %s\n", name, id)
	}
	if len(want) > 0 {
		pool, err := c.pool(ctx, repo)
		if err != nil {
			return nil, err
		}
		how := haveReached
		if ctx.Value(heldKey{}) != nil {
			how = haveLocked
		}
		if err := c.derive(ctx, repo, pool, dir, want, how); err != nil {
			return nil, err
		}
	}
	if err := c.updateRefs(ctx, dir, deletions.Bytes()); err != nil {
		return nil, err
	}
	if err := c.updateRefs(ctx, dir, rest.Bytes()); err != nil {
		return nil, err
	}
	if shown >= last {
		return now, nil
	}
	return now, c.Store.ShowEvents(ctx, repo, epoch, last)
}

// setHead makes HEAD name the default branch. g.mu is held.
func (c *Copies) setHead(ctx context.Context, g *gitCopy, branch string) error {
	if g.head == branch {
		return nil
	}
	dir, _ := g.opened()
	if err := os.Remove(filepath.Join(dir, "HEAD.lock")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return busy("%w", err)
	}
	err := Run(ctx, Command{GitDir: dir, Args: []string{"symbolic-ref", "HEAD", branch}, ExtraFiles: c.held()})
	if err == nil {
		g.at.Lock()
		g.head = branch
		g.at.Unlock()
	}
	return err
}
