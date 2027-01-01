package gitcopy

// The jobs of a removal: what needs the git directories (removal.md, "Step 7").

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// RemovalKinds are the jobs of a removal that any server takes, and
// HomeRemovalKinds those that only the home of their repository takes. One
// goroutine runs both, one job at a time.
var (
	RemovalKinds     = []string{"removal_scan", "removal_run"}
	HomeRemovalKinds = []string{"removal_repo"}
)

// errSteps: the removal waits for steps at the homes of its repositories.
var errSteps = errors.New("gitcopy: steps of the removal are left")

// Removal is the jobs of removals.
func (c *Copies) Removal(ctx context.Context, j *store.Job) (time.Duration, error) {
	if j.Kind == "removal_repo" {
		return c.RemovalStep(ctx, j)
	}
	var w store.RemovalWork
	if err := json.Unmarshal(j.Payload, &w); err != nil {
		return 0, err
	}
	var err error
	if j.Kind == "removal_scan" {
		err = c.Store.RemovalScan(ctx, w.Removal)
	} else {
		err = c.removalRun(ctx, w.Removal)
	}
	return c.removalEnd(ctx, w.Removal, err)
}

func (c *Copies) removalEnd(ctx context.Context, id format.RowID, err error) (time.Duration, error) {
	switch {
	case errors.Is(err, errSteps):
		return time.Second, nil
	case errors.Is(err, store.ErrSplitting), errors.Is(err, store.ErrEarlier):
		return 10 * time.Second, nil
	case err != nil && ctx.Err() == nil:
		// removal_get and the log show the cause, without what is removed.
		return 0, c.Store.RemovalFailed(ctx, id, err)
	}
	return store.Once, err
}

// RemovalStep is the job removal_repo: one step of a removal on one repository,
// at its home. A step whose phase has passed has nothing left to do.
func (c *Copies) RemovalStep(ctx context.Context, j *store.Job) (time.Duration, error) {
	var w store.RemovalWork
	if err := json.Unmarshal(j.Payload, &w); err != nil {
		return 0, err
	}
	return c.HomeJob(func(ctx context.Context, j *store.Job) (time.Duration, error) {
		st, err := c.Store.RemovalStateOf(ctx, w.Removal)
		if err == nil {
			running := st.State == "running"
			switch {
			case w.Step == "clean" && (st.State == "blocked" || running) && (st.Phase == "ready" || st.Phase == "rewrite"):
				err = c.removalClean(ctx, w.Removal, j.Repo)
			case w.Step == "copy" && running && (st.Phase == "copies" || st.Phase == "hold"):
				err = c.removalCopy(ctx, w.Removal, j.Repo)
			case w.Step == "open" && running && st.Phase == "open":
				if err = c.removalSwap(ctx, w.Removal, j.Repo); err == nil {
					err = c.Store.RemovalOpened(ctx, w.Removal, j.Repo)
				}
			case w.Step == "purge" && running && st.Phase == "purge":
				err = c.removalDropDirs(ctx, j.Repo)
			}
		}
		if err == nil {
			fault.Point("removal.step")
		}
		return c.removalEnd(ctx, w.Removal, err)
	})(ctx, j)
}

// removalClean opens a repository that the removal does not change, if its copy
// has none of the old objects.
func (c *Copies) removalClean(ctx context.Context, id, repo format.RowID) error {
	release, err := c.Maintenance(ctx, repo)
	if err != nil {
		return err
	}
	defer release()
	old, err := c.Store.RemovalOldIDs(ctx, id)
	if err != nil {
		return err
	}
	has, err := c.holds(ctx, repo, old)
	// One damaged copy must not stop the removal: its repository stays closed,
	// and the switch gives it a new copy.
	if err != nil && ctx.Err() == nil {
		c.Log.Error("removal: the git copy cannot be read", "repo_id", repo.String(), "cause", err.Error())
		return nil
	}
	if err != nil || has {
		return err
	}
	return c.Store.RemovalOpenClean(ctx, id, repo)
}

// holds says whether a copy of the repository on this disk has one of the
// objects.
func (c *Copies) holds(ctx context.Context, repo format.RowID, ids []format.GitID) (bool, error) {
	dirs, err := filepath.Glob(filepath.Join(c.DataDir, "git", repo.String(), "*", "r.git"))
	if err != nil || len(ids) == 0 {
		return false, err
	}
	for _, dir := range dirs {
		have, err := present(ctx, dir, ids)
		if err != nil || len(have) > 0 {
			return true, err
		}
	}
	return false, nil
}

func (c *Copies) removalRun(ctx context.Context, id format.RowID) error {
	for {
		// Never beside a step.
		left, err := c.Store.RemovalStepsLeft(ctx, id)
		if err != nil {
			return err
		}
		if left > 0 {
			return errSteps
		}
		st, err := c.Store.RemovalStateOf(ctx, id)
		if err != nil || st.State != "running" {
			return err
		}
		switch st.Phase {
		case "rewrite":
			err = c.Store.RemovalRewrite(ctx, id)
		case "copies", "hold":
			err = c.removalCopies(ctx, id, st)
		case "open":
			err = c.removalOpen(ctx, id, st)
		case "purge":
			if !st.Purging {
				var all []format.RowID
				for _, x := range st.Repos {
					all = append(all, x.ID)
				}
				if err = c.steps(ctx, id, "purge", all); err != nil {
					break
				}
			}
			// A read copy of a live server still holds the old history: its server
			// drops it at its next round (readcopy.go).
			if n, err := c.Store.StaleReadCopies(ctx, id); err != nil {
				return err
			} else if n > 0 {
				return errSteps
			}
			// The new base has its row now; the old one has none.
			c.dropBases(ctx)
			return c.Store.RemovalPurge(ctx, id)
		case "scan": // a restore
			if err = c.Store.RemovalScan(ctx, id); err == nil {
				return nil // the scan added this job again
			}
		default:
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// steps gives each repository one step at its home, which also writes the state
// of the repository. It returns errSteps while one is left.
func (c *Copies) steps(ctx context.Context, id format.RowID, step string, repos []format.RowID) error {
	if err := c.Store.AddRemovalSteps(ctx, id, step, repos); err != nil {
		return err
	}
	left, err := c.Store.RemovalStepsLeft(ctx, id)
	if err == nil && left > 0 {
		err = errSteps
	}
	return err
}

func (c *Copies) work(repo, removal format.RowID) string {
	return filepath.Join(c.DataDir, "git", repo.String(), removal.String()+".removal")
}

// newest is the copy of the repository with the highest epoch, or "".
func (c *Copies) newest(repo format.RowID) string {
	entries, _ := os.ReadDir(filepath.Join(c.DataDir, "git", repo.String()))
	best, out := int64(-1), ""
	for _, e := range entries {
		n, err := strconv.ParseInt(e.Name(), 10, 64)
		dir := filepath.Join(c.DataDir, "git", repo.String(), e.Name(), "r.git")
		if _, serr := os.Stat(filepath.Join(dir, "HEAD")); err == nil && serr == nil && n > best {
			best, out = n, dir
		}
	}
	return out
}

// removalCopies builds the new base, lets each home build the new copy of its
// repository beside the old one, and then exchanges the rows.
func (c *Copies) removalCopies(ctx context.Context, id format.RowID, st store.RemovalState) error {
	if err := c.Store.RemovalWriteFile(ctx, id); err != nil {
		return err
	}
	var closed []format.RowID
	for _, x := range st.Repos {
		if x.State == "closed" {
			closed = append(closed, x.ID)
		}
	}
	// The steps build from the rows: one more round, so that they have what is
	// there now.
	if len(closed) > 0 {
		if _, err := c.Store.RemovalRound(ctx, id); err != nil {
			return err
		}
	}
	base, err := c.removalNewBase(ctx, id, st.Pool)
	if err != nil {
		return err
	}
	if len(closed) > 0 {
		if err := c.steps(ctx, id, "copy", closed); err != nil {
			return err
		}
	}
	if err := c.Store.RemovalHold(ctx, id); err != nil {
		return err
	}
	return c.Store.RemovalSwitch(ctx, id, base)
}

// removalCopy is the step "copy".
func (c *Copies) removalCopy(ctx context.Context, id, repo format.RowID) error {
	base, err := c.Store.RemovalBase(ctx, id, nil)
	if err != nil {
		return err
	}
	if err := c.removalBuild(ctx, id, repo, base); err != nil {
		return fmt.Errorf("the new copy of %s: %w", repo, err)
	}
	fault.Point("removal.copies")
	return c.Store.RemovalBuilt(ctx, id, repo)
}

// fetchNewBase gets the base that another server built, before it has a row. It
// does nothing without a bucket, or if the base is here.
func (c *Copies) fetchNewBase(ctx context.Context, id format.RowID, base *store.NewBase) error {
	bucket := c.Store.Bucket()
	if bucket == nil {
		return nil
	}
	no, err := c.Store.RemovalNextNo(ctx, id, base.Repo)
	if err != nil {
		return err
	}
	return c.fetchBase(ctx, bucket, &store.Base{ID: base.ID, Repo: base.Repo, Files: base.Files, Tips: base.Tips, RemovalNo: no})
}

// removalNewBase builds a base without the removed objects, if the one of the
// pool holds one.
func (c *Copies) removalNewBase(ctx context.Context, id, pool format.RowID) (*store.NewBase, error) {
	had, err := c.Store.RemovalBase(ctx, id, nil)
	if err != nil {
		return nil, err
	}
	if had != nil {
		// One that cannot be fetched is built again.
		if err := c.fetchNewBase(ctx, id, had); err != nil && ctx.Err() == nil {
			c.Log.Warn("removal: fetch the new base", "removal_id", id.String(), "cause", err.Error())
		}
		if _, err := os.Stat(filepath.Join(c.baseDir(had.ID), "r.git")); err == nil {
			return had, nil
		}
	}
	old, _, err := c.Store.BaseOf(ctx, pool, format.RowID{})
	if err != nil || old == nil {
		return nil, err
	}
	oldDir := filepath.Join(c.baseDir(old.ID), "r.git")
	// The new copies of forks borrow from it, also if it does not change, and
	// what is only in the bucket is checked too.
	if _, err := os.Stat(oldDir); errors.Is(err, fs.ErrNotExist) {
		if bucket := c.Store.Bucket(); bucket != nil {
			err = c.fetchBase(ctx, bucket, old)
		}
		// Gone for good: with its row no new copy could be built.
		if errors.Is(err, fs.ErrNotExist) {
			c.Log.Warn("removal: the base of the pool is gone", "removal_id", id.String(), "cause", err.Error())
			return nil, c.Store.DropBase(ctx, old.ID)
		}
		if err != nil {
			return nil, err
		}
	}
	view, err := c.Store.RemovalViewOf(ctx, id)
	if err != nil {
		return nil, err
	}
	refs := map[string]format.GitID{}
	changes := false
	for i, tip := range old.Tips {
		to, ok := view.Map(tip)
		changes = changes || to != tip || !ok
		if ok {
			refs["refs/tags/tip"+strconv.Itoa(i)] = to // a tip may be an annotated tag
		}
	}
	if !changes {
		return nil, nil
	}
	// Held until the position names the base: dropBases keeps it from then on.
	c.bases.Lock()
	defer c.bases.Unlock()
	var new format.RowID
	rand.Read(new[:])
	tmp := c.baseDir(new) + ".tmp"
	defer os.RemoveAll(tmp)
	if err := c.newCopy(ctx, view, pool, old.Repo, oldDir, tmp, refs, nil); err != nil {
		return nil, fmt.Errorf("the new base: %w", err)
	}
	files, size, err := packFiles(filepath.Join(tmp, "r.git", "objects", "pack"))
	if err != nil {
		return nil, busy("%w", err)
	}
	if bucket := c.Store.Bucket(); bucket != nil {
		no, err := c.Store.RemovalNextNo(ctx, id, old.Repo)
		if err != nil {
			return nil, err
		}
		if err := putBase(ctx, bucket, filepath.Join(tmp, "r.git"), old.Repo, no, files); err != nil {
			return nil, err
		}
	}
	if err := os.Rename(tmp, c.baseDir(new)); err != nil {
		return nil, busy("%w", err)
	}
	// Its home may be another server.
	home, err := c.Store.HomeOf(ctx, old.Repo)
	if err != nil {
		return nil, err
	}
	var tips []format.GitID
	for _, id := range refs {
		tips = append(tips, id)
	}
	slices.SortFunc(tips, func(a, b format.GitID) int { return bytes.Compare(a[:], b[:]) })
	return c.Store.RemovalBase(ctx, id, &store.NewBase{ID: new, Repo: old.Repo, Epoch: home.Epoch, Files: files, Tips: tips, Size: size})
}

// removalBuild builds the new copy of one repository beside the old one. A
// repository without a copy gets one from the rows when it is asked for.
func (c *Copies) removalBuild(ctx context.Context, id, repo format.RowID, base *store.NewBase) error {
	oldDir := c.newest(repo)
	if oldDir == "" {
		return nil
	}
	// Six times the old copy: both exist together, and a pack without deltas
	// for a while.
	var size int64
	filepath.WalkDir(oldDir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if info, err := e.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	var disk syscall.Statfs_t
	if err := syscall.Statfs(oldDir, &disk); err == nil && int64(disk.Bavail)*int64(disk.Bsize) < 6*size {
		return busy("the new copy needs %d bytes of free space", 6*size)
	}
	info, err := c.info(ctx, repo)
	if err != nil {
		return err
	}
	view, err := c.Store.RemovalViewOf(ctx, id)
	if err != nil {
		return err
	}
	tips, err := c.Store.RefTips(ctx, repo)
	if err != nil {
		return err
	}
	refs := map[string]format.GitID{}
	for name, git := range tips {
		// A ref that moved since the view is set when the copy is brought up
		// to date.
		if to, ok := view.Map(git); ok {
			refs[name] = to
		}
	}
	var borrow *store.NewBase
	if info.Access.ForkedFrom != nil && base != nil && base.Repo != repo {
		borrow = base
		if err := c.fetchNewBase(ctx, id, base); err != nil {
			return err
		}
	}
	if borrow == nil && info.Access.ForkedFrom != nil && base == nil {
		old, _, err := c.Store.BaseOf(ctx, info.Pool, repo)
		if err != nil {
			return err
		}
		if old != nil && old.Repo != repo {
			borrow = &store.NewBase{ID: old.ID, Tips: old.Tips}
			if bucket := c.Store.Bucket(); bucket != nil {
				if err := c.fetchBase(ctx, bucket, old); err != nil {
					return err
				}
			}
		}
	}
	work := c.work(repo, id)
	tmp := work + ".tmp"
	if err := errors.Join(os.RemoveAll(tmp), os.RemoveAll(work)); err != nil {
		return busy("%w", err)
	}
	err = c.newCopy(ctx, view, info.Pool, repo, oldDir, tmp, refs, borrow)
	if err == nil {
		err = c.checkCopy(ctx, id, view, filepath.Join(tmp, "r.git"), refs)
	}
	if err != nil {
		// A damaged old copy is built from the rows after the switch, like every
		// lost copy.
		if !damaged(ctx, oldDir) {
			return err
		}
		c.Log.Error("removal: the git copy is damaged", "repo_id", repo.String(), "cause", err.Error())
		return os.RemoveAll(tmp)
	}
	if err := Run(ctx, Command{GitDir: filepath.Join(tmp, "r.git"), Args: []string{"symbolic-ref", "HEAD", info.DefaultBranch}}); err != nil {
		return err
	}
	if err := os.Rename(tmp, work); err != nil {
		return busy("%w", err)
	}
	return nil
}

// newCopy makes tmp/r.git with these refs from the old directory and the
// changed objects. The old directory is never an alternate of the result.
func (c *Copies) newCopy(ctx context.Context, view *store.RemovalView, pool, repo format.RowID, oldDir, tmp string,
	refs map[string]format.GitID, base *store.NewBase) error {
	work := filepath.Join(tmp, "with-old")
	dir := filepath.Join(tmp, "r.git")
	if err := errors.Join(os.RemoveAll(tmp), os.MkdirAll(tmp, 0o700)); err != nil {
		return busy("%w", err)
	}
	for _, d := range []string{work, dir} {
		if err := initBare(ctx, d); err != nil {
			return err
		}
	}
	borrow := func(dir string, objects ...string) error {
		var list strings.Builder
		for _, o := range objects {
			abs, err := filepath.Abs(o)
			if err != nil {
				return busy("%w", err)
			}
			list.WriteString(abs + "\n")
		}
		if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(list.String()), 0o600); err != nil {
			return busy("%w", err)
		}
		return nil
	}
	old := filepath.Join(oldDir, "objects")
	if err := borrow(work, old); err != nil {
		return err
	}
	d := &deriver{c: c, ctx: ctx, repo: repo, pool: pool, view: view, how: haveAll,
		commits: map[format.ID]*store.GitCommit{}, done: map[format.GitID]bool{}}
	var roots []format.ID
	var tags []tagOf
	seen := map[format.ID]bool{}
	// The tips by their old ids: the view knows each object under it.
	byNew := map[format.GitID]format.ID{}
	for _, old := range view.Known() {
		if to, ok := view.Map(old.Git); ok {
			byNew[to] = old.ID
		}
	}
	for _, git := range refs {
		object, ok := byNew[git]
		if !ok {
			return fmt.Errorf("no row has the object %s", git)
		}
		for !seen[object] {
			if !view.IsTag(object) {
				roots = append(roots, object)
				break
			}
			seen[object] = true
			tag, changeset, err := view.Tag(ctx, object)
			if err != nil {
				return err
			}
			tags = append(tags, tagOf{object, tag})
			if tag.Kind == format.TargetChangeset {
				object = changeset
			} else {
				object = tag.Target
			}
		}
	}
	order, err := d.missing(work, roots)
	if err != nil {
		return err
	}
	if err := WritePack(ctx, work, func(add Add) error {
		d.add = add
		for _, commit := range order {
			if err := d.commit(commit); err != nil {
				return err
			}
		}
		for _, tag := range tags {
			if err := d.tag(tag); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	var want strings.Builder
	var set bytes.Buffer
	for name, git := range refs {
		want.WriteString(git.String() + "\n")
		fmt.Fprintf(&set, "create %s %s\n", name, git)
	}
	if base != nil {
		objects := filepath.Join(c.baseDir(base.ID), "r.git", "objects")
		// pack-objects walks in work. A repository that does not reach a tip of
		// the new base has no such object there.
		if err := errors.Join(borrow(dir, objects), borrow(work, old, objects)); err != nil {
			return err
		}
		for _, tip := range base.Tips {
			want.WriteString("^" + tip.String() + "\n")
		}
	}
	// Only what the new refs reach: that keeps the removed objects out. Deltas
	// are computed again, or the changed objects would have none.
	//
	// shortcut: all deltas, not only those of the changed objects; a repack of
	// those alone first when a copy has gigabytes.
	if len(refs) > 0 {
		if err := Run(ctx, Command{GitDir: work, Args: []string{"pack-objects", "--revs", "--no-reuse-delta",
			"--delta-base-offset", "-q", filepath.Join(dir, "objects", "pack", "pack")},
			Stdin: strings.NewReader(want.String()), Stdout: io.Discard}); err != nil {
			return err
		}
	}
	if err := c.updateRefs(ctx, dir, set.Bytes()); err != nil {
		return err
	}
	return os.RemoveAll(work)
}

// check is step 6 of building: nothing is missing, no old id is there, and each
// ref has the id that the rows say.
func (c *Copies) checkCopy(ctx context.Context, id format.RowID, view *store.RemovalView, dir string, refs map[string]format.GitID) error {
	if err := Run(ctx, Command{GitDir: dir, Args: []string{"fsck", "--connectivity-only", "--no-dangling", "--no-progress"},
		Stdout: io.Discard}); err != nil {
		return fmt.Errorf("check of the new copy: %w", err)
	}
	old, err := c.Store.RemovedContents(ctx, id)
	if err != nil {
		return err
	}
	if view != nil {
		old = append(old, view.Old()...)
	}
	if len(old) > 0 {
		have, err := present(ctx, dir, old)
		if err != nil {
			return err
		}
		for git := range have {
			return fmt.Errorf("check of the new copy: the removed object %s is there", git)
		}
	}
	for name, git := range refs {
		var out bytes.Buffer
		if err := Run(ctx, Command{GitDir: dir, Args: []string{"rev-parse", "--verify", "--quiet", name}, Stdout: &out}); err != nil {
			return fmt.Errorf("check of the new copy: %s: %w", name, err)
		}
		if strings.TrimSpace(out.String()) != git.String() {
			return fmt.Errorf("check of the new copy: %s has another id than the rows", name)
		}
	}
	return nil
}

// NoRetired is the rule no_retired of tal verify: no copy or base of a pool on
// this disk has an id that a removal replaced.
func NoRetired(ctx context.Context, s *store.Store, dataDir string, report func(store.Fault)) (faults int, err error) {
	pools, err := s.RetiredPools(ctx)
	if err != nil {
		return 0, err
	}
	for _, p := range pools {
		var dirs []string
		for _, repo := range p.Repos {
			found, err := filepath.Glob(filepath.Join(dataDir, "git", repo.String(), "*", "r.git"))
			if err != nil {
				return faults, err
			}
			dirs = append(dirs, found...)
		}
		if p.Base != nil {
			dir := filepath.Join(dataDir, "git", "base", p.Base.String(), "r.git")
			if _, err := os.Stat(dir); err == nil {
				dirs = append(dirs, dir)
			}
		}
		for _, dir := range dirs {
			have, err := present(ctx, dir, p.IDs)
			if err != nil {
				return faults, err
			}
			for git := range have {
				faults++
				report(store.Fault{Rule: "no_retired", Object: [2]string{p.Pool.String(), git.String()}})
			}
		}
	}
	return faults, nil
}

// removalOpen lets each home put its new copy in the place of the old one.
func (c *Copies) removalOpen(ctx context.Context, id format.RowID, st store.RemovalState) error {
	var shut []format.RowID
	for _, x := range st.Repos {
		if x.State != "open" {
			shut = append(shut, x.ID)
		}
	}
	if len(shut) > 0 {
		if err := c.steps(ctx, id, "open", shut); err != nil {
			return err
		}
	}
	return c.Store.RemovalPhase(ctx, id, "open", "purge")
}

func (c *Copies) removalSwap(ctx context.Context, id, repo format.RowID) error {
	work := c.work(repo, id)
	if _, err := os.Stat(work); errors.Is(err, fs.ErrNotExist) {
		// Renamed before a crash, there was no copy, or the old one is damaged:
		// an open one is not used on, so the next use builds it from the rows.
		return c.with(ctx, repo, func(_ context.Context, g *gitCopy) error {
			g.set("", 0)
			return nil
		})
	}
	release, err := c.Maintenance(ctx, repo)
	if err != nil {
		return err
	}
	defer release()
	// A land that began before the switch writes objects of the old history.
	if err := c.earlierRuns(ctx, repo); err != nil {
		return busy("%w", err)
	}
	// A run that began before may have made a pack under the new number.
	c.packs.forget(repo)
	return c.with(ctx, repo, func(ctx context.Context, g *gitCopy) error {
		ctx = context.WithValue(ctx, heldKey{}, true)
		epoch, err := c.Store.Epoch(ctx, repo, c.Server)
		if err != nil {
			return err
		}
		removalNo, err := c.Store.RemovalNo(ctx, repo)
		if err != nil {
			return err
		}
		dir := filepath.Join(work, "r.git")
		if err := os.WriteFile(filepath.Join(work, "removal_no"), []byte(strconv.FormatInt(removalNo, 10)+"\n"), 0o600); err != nil {
			return busy("%w", err)
		}
		// What was landed since the copies were built, or was too new for them. It
		// is read past every block: a second removal that blocks some of it builds
		// its own copy from this one, and this one would wait for it else.
		// The check is against the refs that the copy got: a land moves the rows
		// meanwhile, and its move reaches the copy afterwards.
		tips, err := c.repair(context.WithValue(ctx, rowsKey{}, true), dir, epoch, repo)
		if err != nil {
			return err
		}
		fault.Point("removal.open_repaired")
		if err := c.checkCopy(ctx, id, nil, dir, tips); err != nil {
			return err
		}
		g.set("", 0)
		// Moved aside, not deleted: a land may write into it now. The purge
		// deletes it.
		final, aside := c.path(repo, epoch), c.path(repo, epoch)+".old"
		if err := os.RemoveAll(aside); err != nil {
			return busy("%w", err)
		}
		if err := os.Rename(final, aside); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return busy("%w", err)
		}
		if err := os.Rename(work, final); err != nil {
			return busy("%w", err)
		}
		fault.Point("removal.open_renamed")
		return nil
	})
}

// removalDropDirs is the step "purge": it deletes the old git directories of one
// repository, and its packs in the cache.
func (c *Copies) removalDropDirs(ctx context.Context, repo format.RowID) error {
	c.packs.forget(repo) // packs of the old history
	release, err := c.Maintenance(ctx, repo)
	if err != nil {
		return err
	}
	err = c.with(ctx, repo, func(ctx context.Context, g *gitCopy) error {
		epoch, err := c.Store.Epoch(ctx, repo, c.Server)
		if err != nil {
			return err
		}
		removalNo, err := c.Store.RemovalNo(ctx, repo)
		if err != nil {
			return err
		}
		dir := filepath.Join(c.DataDir, "git", repo.String())
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return busy("%w", err)
		}
		for _, e := range entries {
			path := filepath.Join(dir, e.Name())
			if path == c.path(repo, epoch) && usable(path, removalNo) {
				continue
			}
			g.set("", 0)
			if err := os.RemoveAll(path); err != nil {
				return busy("%w", err)
			}
		}
		return nil
	})
	release()
	if err == nil {
		c.dropBases(ctx) // the old base, which the deleted copies borrowed from
	}
	return err
}
