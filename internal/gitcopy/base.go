package gitcopy

// The base of a pool (servers.md): a bare git directory without refs that the
// forks borrow objects from. It is made once and nobody changes it.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// baseWait is how long the job of a fork copy waits before it looks again.
const baseWait = 2 * time.Second

func (c *Copies) baseDir(id format.RowID) string {
	return filepath.Join(c.DataDir, "git", "base", id.String())
}

// Base is the job "base".
func (c *Copies) Base(ctx context.Context, j *store.Job) (time.Duration, error) {
	var w store.BaseWork
	if err := json.Unmarshal(j.Payload, &w); err != nil {
		return 0, err
	}
	base, _, err := c.Store.BaseOf(ctx, w.Pool, j.Repo)
	if err != nil || base != nil {
		return store.Once, err
	}
	info, err := c.info(ctx, j.Repo)
	if errors.Is(err, access.ErrNotFound) || err == nil && info.Pool != w.Pool {
		return store.Once, nil
	}
	if err != nil {
		return 0, err
	}
	dir, err := c.Open(ctx, j.Repo)
	if err != nil {
		return 0, err
	}
	release, err := c.Maintenance(ctx, j.Repo)
	if err != nil {
		return 0, err
	}
	defer release()
	c.bases.Lock()
	defer c.bases.Unlock()
	return store.Once, c.makeBase(ctx, j.Repo, w.Pool, dir)
}

// makeBase packs what the refs of the copy at from reach. c.bases is held.
func (c *Copies) makeBase(ctx context.Context, repo, pool format.RowID, from string) error {
	refs, err := refValues(ctx, from)
	if err != nil || len(refs) == 0 {
		return err // an empty source: the forks have nothing to borrow
	}
	var tips []format.GitID
	var in strings.Builder
	for id := range refs {
		tips = append(tips, id)
		in.WriteString(id.String() + "\n")
	}
	slices.SortFunc(tips, func(a, b format.GitID) int { return bytes.Compare(a[:], b[:]) })
	var id format.RowID
	rand.Read(id[:])
	tmp := c.baseDir(id) + ".tmp"
	dir := filepath.Join(tmp, "r.git")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return busy("%w", err)
	}
	defer os.RemoveAll(tmp)
	if err := initBare(ctx, dir); err != nil {
		return err
	}
	if err := Run(ctx, Command{GitDir: from, Args: []string{"pack-objects", "--revs", "--delta-base-offset", "-q",
		filepath.Join(dir, "objects", "pack", "pack")}, Stdin: strings.NewReader(in.String()), Stdout: io.Discard}); err != nil {
		return err
	}
	files, size, err := packFiles(filepath.Join(dir, "objects", "pack"))
	if err != nil {
		return busy("%w", err)
	}
	epoch, err := c.Store.Epoch(ctx, repo, c.Server)
	if err != nil {
		return err
	}
	removalNo, err := c.Store.RemovalNo(ctx, repo)
	if err != nil {
		return err
	}
	if bucket := c.Store.Bucket(); bucket != nil {
		if err := putBase(ctx, bucket, dir, repo, removalNo, files); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, c.baseDir(id)); err != nil {
		return busy("%w", err)
	}
	return c.Store.AddBase(ctx, repo, pool, id, epoch, removalNo, files, tips, size)
}

func packFiles(dir string) (out []store.SnapshotFile, total int64, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, 0, err
	}
	for _, e := range entries {
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, 0, err
		}
		h := sha256.New()
		n, err := io.Copy(h, f)
		f.Close()
		if err != nil {
			return nil, 0, err
		}
		out, total = append(out, store.SnapshotFile{Name: e.Name(), SHA256: hex.EncodeToString(h.Sum(nil)), Size: n}), total+n
	}
	return out, total, nil
}

// borrow makes a new copy of a fork borrow from the base of its pool. how is
// what derive may then rely on, and not the lines that keep rev-list out of the
// base.
func (c *Copies) borrow(ctx context.Context, info *store.Repo, dir string) (how presence, not string, err error) {
	if info.Access.ForkedFrom == nil {
		return haveNone, "", nil
	}
	base, waits, err := c.Store.BaseOf(ctx, info.Pool, info.Access.ID)
	switch {
	case err != nil:
		return haveNone, "", err
	case base == nil && waits:
		return haveNone, "", busy("the base of the pool is not built yet")
	case base == nil || base.Repo == info.Access.ID:
		return haveNone, "", nil
	}
	objects, err := filepath.Abs(filepath.Join(c.baseDir(base.ID), "r.git", "objects"))
	if err != nil {
		return haveNone, "", busy("%w", err)
	}
	// A base that is not on this disk comes from the bucket. Without one, or if
	// it cannot be fetched, the copy borrows nothing and is built complete.
	if _, err := os.Stat(objects); errors.Is(err, fs.ErrNotExist) {
		bucket := c.Store.Bucket()
		if bucket == nil {
			return haveNone, "", nil
		}
		if err := c.fetchBase(ctx, bucket, base); err != nil {
			c.Log.Warn("fetch the base of a pool", "repo_id", info.Access.ID.String(), "cause", err.Error())
			return haveNone, "", nil
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return haveNone, "", busy("%w", err)
	}
	for _, tip := range base.Tips {
		not += "^" + tip.String() + "\n"
	}
	return haveAll, not, nil
}

// ForkCopy is the job "git_copy": it builds the copy of a new fork, which shows
// its events.
func (c *Copies) ForkCopy(ctx context.Context, j *store.Job) (time.Duration, error) {
	info, err := c.info(ctx, j.Repo)
	if errors.Is(err, access.ErrNotFound) || err == nil && info.Mode == "deleted" {
		return store.Once, nil
	}
	if err != nil {
		return 0, err
	}
	if info.Access.ForkedFrom != nil {
		base, waits, err := c.Store.BaseOf(ctx, info.Pool, j.Repo)
		if err != nil {
			return 0, err
		}
		if base == nil && waits {
			return baseWait, nil
		}
	}
	_, err = c.Open(ctx, j.Repo)
	return store.Once, err
}

// dropBases deletes each base that has no row and that no copy borrows from.
func (c *Copies) dropBases(ctx context.Context) {
	if !c.bases.TryLock() { // one is being made
		return
	}
	defer c.bases.Unlock()
	dirs, err := os.ReadDir(filepath.Join(c.DataDir, "git", "base"))
	if err != nil {
		return
	}
	rows, err := c.Store.Bases(ctx)
	if err != nil {
		c.Log.Warn("look for old bases", "cause", err.Error())
		return
	}
	var borrowed strings.Builder
	alternates, err := filepath.Glob(filepath.Join(c.DataDir, "git", "*", "*", "r.git", "objects", "info", "alternates"))
	if err != nil {
		return
	}
	for _, a := range alternates {
		b, err := os.ReadFile(a)
		if err != nil {
			return // better keep than break a copy
		}
		borrowed.Write(b)
	}
	for _, d := range dirs {
		var id format.RowID
		if id.UnmarshalText([]byte(d.Name())) == nil && (rows[id] || strings.Contains(borrowed.String(), d.Name())) {
			continue
		}
		if _, err := os.Stat(filepath.Join(c.DataDir, "git", "base", d.Name(), keepBase)); err == nil {
			continue // the switch of a removal gives it a row
		}
		if err := os.RemoveAll(filepath.Join(c.DataDir, "git", "base", d.Name())); err != nil {
			c.Log.Warn("remove a base", "cause", err.Error())
		}
	}
}

// Unborrow is the job "unborrow": the copy of a repository that left its pool
// takes in what it borrows from the base of the old one.
func (c *Copies) Unborrow(ctx context.Context, j *store.Job) (time.Duration, error) {
	info, err := c.info(ctx, j.Repo)
	if errors.Is(err, access.ErrNotFound) || err == nil && info.Mode == "purging" {
		return store.Once, nil
	}
	if err != nil {
		return 0, err
	}
	dir, err := c.Open(ctx, j.Repo)
	if err != nil {
		return 0, err
	}
	// A run that began earlier may read what only the base has.
	if err := c.earlierRuns(ctx, j.Repo); err != nil {
		return 0, err
	}
	release, err := c.Maintenance(ctx, j.Repo)
	if err != nil {
		return 0, err
	}
	defer release()
	alternates := filepath.Join(dir, "objects", "info", "alternates")
	if _, err := os.Stat(alternates); errors.Is(err, fs.ErrNotExist) {
		return store.Once, nil
	}
	// Without -l, so that the borrowed objects come into the new pack. No cruft
	// pack: it keeps a young commit without a parent that only the base has.
	if err := c.maintain(ctx, dir, "repack", "-a", "-d", "-q"); err != nil {
		return 0, err
	}
	// A graph from before may name what is dropped here.
	if err := c.maintain(ctx, dir, "commit-graph", "write", "--reachable", "--no-progress"); err != nil {
		return 0, err
	}
	if err := os.Remove(alternates); err != nil {
		return 0, busy("%w", err)
	}
	// The snapshots from before need the base.
	if err := c.Store.DropCopySnapshots(ctx, j.Repo); err != nil {
		return 0, err
	}
	return store.Once, c.Store.SnapshotDue(ctx, j.Repo)
}
