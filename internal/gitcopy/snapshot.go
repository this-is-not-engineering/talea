package gitcopy

// Snapshots (servers.md): the files of a git directory in the bucket, so that a
// lost copy does not have to be derived from the rows. Only with a bucket.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const fetchAtOnce = 8

// Snapshot is the job "snapshot". It runs as long as the repository lives. With
// a server in its payload it then gives the home away (servers.md, "Moving a
// home on purpose").
func (c *Copies) Snapshot(ctx context.Context, j *store.Job) (time.Duration, error) {
	bucket := c.Store.Bucket()
	if bucket == nil {
		return store.Once, nil
	}
	var work store.SnapshotWork
	if err := json.Unmarshal(j.Payload, &work); err != nil {
		return 0, err
	}
	info, err := c.info(ctx, j.Repo)
	switch {
	case errors.Is(err, access.ErrNotFound) || err == nil && (info.Mode == "deleted" || info.Mode == "purging"):
		return store.Once, nil
	case err != nil:
		return 0, err
	case info.Mode == "removing":
		return repackRetry, nil
	}
	// Events may wait that the home before did not show.
	c.CatchUp(j.Repo)
	var repacked time.Time
	if epoch, err := c.Store.Epoch(ctx, j.Repo, c.Server); err == nil {
		if marker, err := os.Stat(filepath.Join(c.path(j.Repo, epoch), lastFull)); err == nil {
			repacked = marker.ModTime()
		}
	}
	wanted, wait, err := c.Store.SnapshotWanted(ctx, j.Repo, info.Pool, repacked, work.To != nil)
	if err != nil {
		return wait, err
	}
	if !wanted {
		if work.To == nil {
			return wait, nil
		}
		// Nothing moved since the last one.
		epoch, err := c.Store.Epoch(ctx, j.Repo, c.Server)
		if err != nil {
			return 0, err
		}
		return wait, c.give(ctx, j.Repo, epoch, *work.To)
	}
	if _, err := c.Open(ctx, j.Repo); err != nil {
		return 0, err
	}
	// The lock of repack: no pack goes away while it is sent.
	release, err := c.Maintenance(ctx, j.Repo)
	if err != nil {
		return 0, err
	}
	defer release()
	sn := store.Snapshot{Repo: j.Repo, Pool: info.Pool}
	rand.Read(sn.ID[:])
	var dir string
	// Under the mutex of syncCopy: the refs and the event they are of.
	if err := c.with(ctx, j.Repo, func(ctx context.Context, g *gitCopy) error {
		ctx = context.WithValue(ctx, heldKey{}, true)
		if err := c.open(ctx, g, j.Repo); err != nil {
			return err
		}
		if err := c.sync(ctx, g, j.Repo, 1<<63-1); err != nil {
			return err
		}
		dir, sn.Epoch = g.opened()
		st, err := c.Store.SnapshotState(ctx, j.Repo)
		if err != nil {
			return err
		}
		sn.EventNo, sn.RemovalNo = st.Shown, st.RemovalNo
		refs, err := refValues(ctx, dir)
		for id := range refs {
			sn.Tips = append(sn.Tips, id)
		}
		slices.SortFunc(sn.Tips, func(a, b format.GitID) int { return strings.Compare(a.String(), b.String()) })
		return err
	}); err != nil {
		return 0, err
	}
	if _, err := os.Stat(filepath.Join(dir, "objects", "info", "alternates")); err == nil {
		base, _, err := c.Store.BaseOf(ctx, info.Pool, j.Repo)
		if err != nil {
			return 0, err
		}
		if base != nil {
			sn.Base = &base.ID
		}
	}
	size, err := c.sendPacks(ctx, bucket, filepath.Join(dir, "objects", "pack"), &sn)
	if err != nil {
		return 0, err
	}
	if added, err := c.Store.AddSnapshot(ctx, sn, c.Server, size); err != nil || !added {
		return repackRetry, err
	}
	if err := c.Store.SweepSnapshotFiles(ctx, j.Repo); err != nil || work.To == nil {
		return wait, err
	}
	return wait, c.give(ctx, j.Repo, sn.Epoch, *work.To)
}

// give moves the home, and then treats the repository as lost.
func (c *Copies) give(ctx context.Context, repo format.RowID, epoch int64, to format.RowID) error {
	given, err := c.Store.GiveHome(ctx, repo, c.Server, epoch, to)
	if given {
		c.Lose(repo)
	}
	return err
}

// snapshotNames are the files of the complete packs below dir.
func snapshotNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	there := map[string]bool{}
	for _, e := range entries {
		there[e.Name()] = true
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		stem, ext := strings.TrimSuffix(name, filepath.Ext(name)), filepath.Ext(name)
		complete := strings.HasPrefix(name, "pack-") && there[stem+".pack"] && there[stem+".idx"] &&
			slices.Contains([]string{".pack", ".idx", ".rev", ".bitmap", ".mtimes"}, ext)
		index := name == "multi-pack-index" ||
			strings.HasPrefix(name, "multi-pack-index-") && (ext == ".bitmap" || ext == ".rev")
		if complete || index {
			out = append(out, name)
		}
	}
	return out, nil
}

// sendPacks lists the files of sn and puts those that the bucket does not have.
func (c *Copies) sendPacks(ctx context.Context, bucket *store.Bucket, dir string, sn *store.Snapshot) (total int64, err error) {
	names, err := snapshotNames(dir)
	if err != nil {
		return 0, busy("%w", err)
	}
	earlier, err := c.Store.CopySnapshots(ctx, sn.Repo)
	if err != nil {
		return 0, err
	}
	// A .pack is named by what it holds, so its hash is taken from a row. A name
	// that a row has and the bucket has too is not sent again.
	hashes, named := map[string]store.SnapshotFile{}, map[string]bool{}
	for _, old := range earlier {
		for _, f := range old.Files {
			hashes[f.Name], named[old.Object(f)] = f, true
		}
	}
	there := map[string]bool{}
	if err := bucket.List(ctx, "git/"+sn.Repo.String()+"/", func(name string, _ int64, _ time.Time) error {
		there[name] = true
		return nil
	}); err != nil {
		return 0, err
	}
	for _, name := range names {
		err := func() error {
			f, err := os.Open(filepath.Join(dir, name))
			if err != nil {
				return busy("%w", err)
			}
			defer f.Close()
			info, err := f.Stat()
			if err != nil {
				return busy("%w", err)
			}
			file, known := hashes[name]
			if !known || file.Size != info.Size() || filepath.Ext(name) != ".pack" {
				h := sha256.New()
				if _, err := io.Copy(h, f); err != nil {
					return busy("%w", err)
				}
				file = store.SnapshotFile{Name: name, SHA256: hex.EncodeToString(h.Sum(nil)), Size: info.Size()}
			}
			sn.Files, total = append(sn.Files, file), total+file.Size
			object := sn.Object(file)
			if there[object] && named[object] {
				return nil
			}
			fault.Point("snapshot.put")
			return putFile(ctx, bucket, object, f, file)
		}()
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}

func putFile(ctx context.Context, bucket *store.Bucket, object string, f *os.File, file store.SnapshotFile) error {
	sum, err := hex.DecodeString(file.SHA256)
	if err != nil || len(sum) != sha256.Size {
		return busy("a hash of %d bytes", len(sum))
	}
	return bucket.Put(ctx, object, f, file.Size, [32]byte(sum))
}

// putBase puts the files of a base that is built in dir.
func putBase(ctx context.Context, bucket *store.Bucket, dir string, repo format.RowID, removalNo int64, files []store.SnapshotFile) error {
	for _, file := range files {
		f, err := os.Open(filepath.Join(dir, "objects", "pack", file.Name))
		if err != nil {
			return busy("%w", err)
		}
		err = putFile(ctx, bucket, store.SnapshotObject(repo, removalNo, file.SHA256), f, file)
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// fetch downloads files into dir, a few at once, and checks every hash.
func fetch(ctx context.Context, bucket *store.Bucket, dir string, files []store.SnapshotFile, object func(store.SnapshotFile) string) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var wg sync.WaitGroup
	free := make(chan struct{}, fetchAtOnce)
	failed := make(chan error, len(files))
	for _, file := range files {
		free <- struct{}{}
		wg.Go(func() {
			defer func() { <-free }()
			err := fetchOne(ctx, bucket, dir, file, object(file))
			if err != nil && ctx.Err() == nil { // once more, for a cut answer
				err = fetchOne(ctx, bucket, dir, file, object(file))
			}
			if err != nil {
				failed <- err
				stop()
			}
		})
	}
	wg.Wait()
	select {
	case err := <-failed:
		return err
	default:
		return ctx.Err()
	}
}

func fetchOne(ctx context.Context, bucket *store.Bucket, dir string, file store.SnapshotFile, object string) error {
	// The name comes from a row: it may not leave the directory.
	if filepath.Base(file.Name) != file.Name || strings.HasPrefix(file.Name, ".") {
		return fmt.Errorf("%w: a snapshot names the file %q", format.ErrDamaged, file.Name)
	}
	body, err := bucket.Get(ctx, object, 0, -1)
	if err != nil {
		return err
	}
	defer body.Close()
	f, err := os.OpenFile(filepath.Join(dir, file.Name), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return busy("%w", err)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), body)
	// The directory gets its name later: its files must be on the disk then.
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return busy("%w", err)
	}
	if n != file.Size || hex.EncodeToString(h.Sum(nil)) != file.SHA256 {
		return fmt.Errorf("%w: %s has a wrong hash", format.ErrDamaged, object)
	}
	return nil
}

// fetchBase makes the directory of a base that is not on this disk, from the
// bucket.
func (c *Copies) fetchBase(ctx context.Context, bucket *store.Bucket, base *store.Base) error {
	c.bases.Lock()
	defer c.bases.Unlock()
	final := c.baseDir(base.ID)
	if _, err := os.Stat(filepath.Join(final, "r.git", "objects")); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	tmp := final + ".tmp"
	dir := filepath.Join(tmp, "r.git")
	if err := errors.Join(os.RemoveAll(tmp), os.MkdirAll(tmp, 0o700)); err != nil {
		return busy("%w", err)
	}
	defer os.RemoveAll(tmp)
	if err := initBare(ctx, dir); err != nil {
		return err
	}
	if err := fetch(ctx, bucket, filepath.Join(dir, "objects", "pack"), base.Files, base.Object); err != nil {
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		return busy("%w", err)
	}
	return nil
}
