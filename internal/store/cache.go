package store

// The read cache of contents that are in a bucket (servers.md, "Object
// storage"). It never answers alone: every read first asks the database whether
// the repository shows these contents.

import (
	"cmp"
	"container/list"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// Variables only for the tests.
var (
	cachedUpTo int64 = 64 << 20 // a larger file is streamed
	heldBack   int64 = 64 << 10 // of a streamed file, until its hash is right
)

// How long a download may take. Others wait for it, so it does not end with the
// request that began it.
const downloadWithin = 5 * time.Minute

type contentCache struct {
	s   *Store
	max int64 // bytes: a tenth of the disk

	mu    sync.Mutex
	used  *list.List // of *cached, the one that was used last first
	files map[string]*list.Element
	size  int64
	busy  map[string]*loading
	drops map[string]int // of a pool: how often it was dropped
}

type cached struct {
	name    string // <pool>/<ab>/<file>
	size    int64
	checked bool // this process has compared its hash
}

// loading is a download that others wait for.
type loading struct {
	done chan struct{} // closed when it ends
	err  error         // why it failed, read after done
}

// newCache fills its list from the directory, oldest first.
func newCache(s *Store) *contentCache {
	c := &contentCache{s: s, used: list.New(), files: map[string]*list.Element{}, busy: map[string]*loading{}, drops: map[string]int{}}
	var disk syscall.Statfs_t
	if err := syscall.Statfs(s.dir, &disk); err == nil {
		c.max = int64(disk.Blocks) * int64(disk.Bsize) / 10
	}
	type file struct {
		cached
		at time.Time
	}
	var found []file
	filepath.WalkDir(c.dir(), func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return nil
		}
		info, err := e.Info()
		rel, rerr := filepath.Rel(c.dir(), path)
		if err == nil && rerr == nil {
			found = append(found, file{cached{name: filepath.ToSlash(rel), size: info.Size()}, info.ModTime()})
		}
		return nil
	})
	slices.SortFunc(found, func(a, b file) int { return cmp.Compare(a.at.UnixNano(), b.at.UnixNano()) })
	for _, f := range found {
		c.add(f.cached)
	}
	return c
}

func (c *contentCache) dir() string { return filepath.Join(c.s.dir, "cache", "contents") }

func (c *contentCache) path(name string) string {
	return filepath.Join(c.dir(), filepath.FromSlash(name))
}

// add puts a file first and drops those unused for the longest time. c.mu is held.
func (c *contentCache) add(f cached) {
	c.files[f.name] = c.used.PushFront(&f)
	c.size += f.size
	for c.size > c.max && c.used.Len() > 0 {
		c.remove(c.used.Back().Value.(*cached).name)
	}
}

// remove deletes a file. c.mu is held. A reader that has it open goes on.
func (c *contentCache) remove(name string) {
	if e := c.files[name]; e != nil {
		c.size -= e.Value.(*cached).size
		c.used.Remove(e)
		delete(c.files, name)
	}
	os.Remove(c.path(name))
}

func (c *contentCache) forget(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.remove(name)
}

// dropPool deletes the files of a pool, also those that a download that runs
// now would add.
func (c *contentCache) dropPool(pool format.RowID) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := pool.String()
	c.drops[p]++
	for name := range c.files {
		if strings.HasPrefix(name, p+"/") {
			c.remove(name)
		}
	}
	return os.RemoveAll(c.path(p))
}

// hit gives the file of an entry, or nil if it is not good any more: another
// size than it had, or, the first time, another hash. c.mu is held, and is free
// while the hash is compared.
func (c *contentCache) hit(e *list.Element, ct *Content) *os.File {
	entry := e.Value.(*cached)
	f, err := os.Open(c.path(entry.name))
	if err != nil {
		return nil
	}
	info, err := f.Stat()
	ok := err == nil && info.Size() == entry.size
	if ok && !entry.checked {
		c.mu.Unlock()
		ok = hashesTo(f, ct)
		c.mu.Lock()
		entry.checked = ok
	}
	if !ok {
		f.Close()
		return nil
	}
	return f
}

// hashesTo tells whether f, a stored file, gives the id of ct. It leaves f at its
// start.
func hashesTo(f *os.File, ct *Content) bool {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false
	}
	h := format.NewContentHash(uint64(ct.Size))
	r, err := decode(f, ct.gzipped(), ct.Size)
	if err == nil {
		_, err = io.Copy(h, r)
	}
	var id format.ID
	if err == nil {
		id, _, err = h.Sum()
	}
	if _, serr := f.Seek(0, io.SeekStart); err != nil || serr != nil {
		return false
	}
	return id == ct.ID
}

// open gives the file of ct, downloaded if it is not there or no longer good.
// Calls for one file share one download, and its error.
func (c *contentCache) open(ctx context.Context, ct *Content) (f *os.File, err error) {
	name := ct.pool.String() + "/" + ct.name
	c.mu.Lock()
	for {
		if e := c.files[name]; e != nil {
			if f := c.hit(e, ct); f != nil {
				if c.files[name] == e {
					c.used.MoveToFront(e)
				}
				c.mu.Unlock()
				return f, nil
			}
			if c.files[name] == e {
				c.remove(name)
			}
			continue
		}
		other := c.busy[name]
		if other == nil {
			break // c.mu stays held
		}
		c.mu.Unlock()
		select {
		case <-other.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if other.err != nil {
			return nil, other.err
		}
		c.mu.Lock()
	}
	load := &loading{done: make(chan struct{})}
	c.busy[name] = load
	pool := ct.pool.String()
	drops := c.drops[pool]
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.busy, name)
		load.err = err
		close(load.done)
	}()

	once, cancel := context.WithTimeout(context.WithoutCancel(ctx), downloadWithin)
	defer cancel()
	tmp, err := c.s.download(once, ct)
	if err != nil {
		return nil, err
	}
	f, err = os.Open(tmp)
	if err != nil {
		os.Remove(tmp)
		return nil, disk(err)
	}
	info, err := f.Stat()
	if err == nil {
		err = c.s.mkdirTmp(filepath.Dir(c.path(name)))
	}
	if err != nil {
		f.Close()
		os.Remove(tmp)
		return nil, disk(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.drops[pool] != drops || os.Rename(tmp, c.path(name)) != nil {
		os.Remove(tmp) // the caller reads what it opened
		return f, nil
	}
	c.add(cached{name, info.Size(), true})
	return f, nil
}

// mkdirTmp makes a directory of the cache, which need not survive anything.
func (s *Store) mkdirTmp(dir string) error { return os.MkdirAll(dir, 0o700) }

// download writes the stored bytes of ct to a file in tmp/ and checks that they
// give the id of the content.
func (s *Store) download(ctx context.Context, ct *Content) (path string, err error) {
	tmp := filepath.Join(s.dir, "tmp")
	if err := s.mkdir(tmp); err != nil {
		return "", disk(err)
	}
	f, err := os.CreateTemp(tmp, "download-*")
	if err != nil {
		return "", disk(err)
	}
	defer f.Close()
	defer func() {
		if err != nil {
			os.Remove(f.Name())
		}
	}()
	// An answer that is cut is asked for again.
	err = retry(ctx, func() error {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return disk(err)
		}
		if err := f.Truncate(0); err != nil {
			return disk(err)
		}
		body, err := s.objects().Get(ctx, ct.object(), 0, -1)
		if err != nil {
			return err
		}
		defer body.Close()
		if _, err := io.Copy(f, body); err != nil {
			return fmt.Errorf("%w: the bucket: get %s: %w", db.ErrUnavailable, ct.object(), err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if !hashesTo(f, ct) {
		return "", badObject(ct.object())
	}
	// The cache renames it: a power loss must not leave the name without bytes.
	if err := f.Sync(); err != nil {
		return "", disk(err)
	}
	return f.Name(), nil
}

// badObject notes a file of the bucket with other bytes than its row says.
func badObject(name string) error {
	db.ObjectBad.Add(1)
	slog.Error("a file of the bucket has a wrong hash", "name", name)
	return fmt.Errorf("%w: %s has a wrong hash", db.ErrUnavailable, name)
}

// streamed reads a file that is too large for the cache. Read from its start to
// its end it is checked: the last bytes are held back until the hash is right.
// A range cannot be checked and is served as it is.
type streamed struct {
	ctx  context.Context
	s    *Store
	ct   Content
	off  int64
	body io.ReadCloser // at off; nil: not asked yet
	hash interface {
		io.Writer
		Sum() (format.ID, format.GitID, error)
	} // nil: not read from the start
	end []byte // the checked last bytes
}

func (s *Store) stream(ctx context.Context, ct Content) (*streamed, error) {
	r := &streamed{ctx: ctx, s: s, ct: ct}
	r.rewind()
	return r, r.ask() // a missing file fails before an answer begins
}

func (r *streamed) rewind() {
	r.hash = format.NewContentHash(uint64(r.ct.Size))
}

func (r *streamed) ask() (err error) {
	if r.body == nil {
		r.body, err = r.s.objects().Get(r.ctx, r.ct.object(), r.off, -1)
	}
	return err
}

func (r *streamed) Read(p []byte) (int, error) {
	if r.off >= r.ct.Size {
		return 0, io.EOF
	}
	held := r.ct.Size - min(heldBack, r.ct.Size)
	if r.hash != nil && r.off >= held {
		if r.end == nil {
			if err := r.check(); err != nil {
				return 0, err
			}
		}
		n := copy(p, r.end[r.off-held:])
		r.off += int64(n)
		return n, nil
	}
	if err := r.ask(); err != nil {
		return 0, err
	}
	limit := r.ct.Size
	if r.hash != nil {
		limit = held
	}
	p = p[:min(int64(len(p)), limit-r.off)]
	n, err := r.body.Read(p)
	r.off += int64(n)
	if r.hash != nil {
		r.hash.Write(p[:n])
	}
	if errors.Is(err, io.EOF) {
		if err = nil; r.off < limit {
			err = io.ErrUnexpectedEOF
		}
	}
	if err != nil {
		err = fmt.Errorf("%w: the bucket: get %s: %w", db.ErrUnavailable, r.ct.object(), err)
	}
	return n, err
}

// check reads the rest of the file and compares its hash. r.off is where the
// held bytes begin.
func (r *streamed) check() error {
	if err := r.ask(); err != nil {
		return err
	}
	end := make([]byte, r.ct.Size-r.off)
	if _, err := io.ReadFull(r.body, end); err != nil {
		return fmt.Errorf("%w: the bucket: get %s: %w", db.ErrUnavailable, r.ct.object(), err)
	}
	r.hash.Write(end)
	more, _ := io.Copy(io.Discard, io.LimitReader(r.body, 1))
	if id, _, err := r.hash.Sum(); err != nil || id != r.ct.ID || more != 0 {
		return badObject(r.ct.object())
	}
	r.end = end
	return nil
}

func (r *streamed) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += r.off
	case io.SeekEnd:
		offset += r.ct.Size
	}
	if offset < 0 {
		return 0, errors.New("seek before the start")
	}
	if offset != r.off {
		r.Close()
		r.off, r.end, r.hash = offset, nil, nil
		if offset == 0 {
			r.rewind()
		}
	}
	return offset, nil
}

func (r *streamed) Close() error {
	if r.body == nil {
		return nil
	}
	err := r.body.Close()
	r.body = nil
	return err
}

// sum256 is the SHA-256 of a file, and its size.
func sum256(f *os.File) (sum [32]byte, size int64, err error) {
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return sum, 0, err
	}
	h := sha256.New()
	if size, err = io.Copy(h, f); err != nil {
		return sum, 0, err
	}
	return [32]byte(h.Sum(nil)), size, nil
}
