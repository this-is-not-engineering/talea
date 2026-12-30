package store

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

const (
	// MaxContent is the limit of an ordinary content in a changeset. Above it
	// only an LFS object may be (MaxObject).
	MaxContent = 100 << 20

	compressUpTo = 8 << 20
	pointerBelow = 1024
	uploadLife   = 24 * time.Hour
)

// Content is one content in a file that no row names yet.
type Content struct {
	ID   format.ID
	Git  format.GitID
	Size int64 // of the raw bytes

	pool    format.RowID
	name    string // below the directory of the pool
	stored  int64  // bytes of the file
	pointer *format.Pointer
	gone    bool // the file is deleted: no row may name it
	// Nil for what the server made itself.
	searched *searchedFor
}

// object is the name of the file in the object store.
func (c *Content) object() string { return "contents/" + c.pool.String() + "/" + c.name }

func (c *Content) gzipped() bool { return strings.HasSuffix(c.name, ".gz") }

// UseBucket puts the files that never change into a bucket. Call it before the
// first use.
func (s *Store) UseBucket(b *Bucket) { s.bucket, s.cache = b, newCache(s) }

func (s *Store) objects() Objects {
	if s.bucket != nil {
		return s.bucket
	}
	return dirObjects{s}
}

// open reads a content: from its file, or in a bucket through the cache. A file
// that is too large for the cache is streamed.
func (s *Store) open(ctx context.Context, c *Content) (io.ReadSeekCloser, error) {
	if s.bucket == nil {
		return openFile(s.contentPath(c), c.Size)
	}
	if c.Size > cachedUpTo {
		r, err := s.stream(ctx, *c)
		if errors.Is(err, fs.ErrNotExist) {
			err = fmt.Errorf("%w: %w", db.ErrUnavailable, err)
		}
		if err != nil {
			return nil, err
		}
		return r, nil
	}
	f, err := s.cache.open(ctx, c)
	if errors.Is(err, fs.ErrNotExist) {
		err = fmt.Errorf("%w: %w", db.ErrUnavailable, err)
	}
	if err != nil {
		return nil, err
	}
	r, err := decode(f, c.gzipped(), c.Size)
	if err != nil || c.gzipped() {
		f.Close()
	}
	return r, err
}

// storedFile reads the raw bytes of a content straight from the object store.
type storedFile struct {
	io.Reader
	body io.ReadCloser
	read error // of the body, not of what it holds
}

func (s *Store) stored(ctx context.Context, c *Content) (*storedFile, error) {
	body, err := s.objects().Get(ctx, c.object(), 0, -1)
	if err != nil {
		return nil, disk(err)
	}
	return unpacked(body, c.gzipped())
}

// unpacked reads the raw bytes of what body, a stored file, holds.
func unpacked(body io.ReadCloser, gz bool) (*storedFile, error) {
	f := &storedFile{body: body}
	f.Reader = readFunc(func(p []byte) (int, error) {
		n, err := body.Read(p)
		if err != nil && err != io.EOF {
			f.read = err
		}
		return n, err
	})
	if gz {
		z, err := gzip.NewReader(f.Reader)
		if err != nil {
			defer f.Close()
			if f.lost() != nil {
				return nil, f.lost()
			}
			return nil, fmt.Errorf("%w: %w", format.ErrDamaged, err)
		}
		f.Reader = z
	}
	return f, nil
}

func (f *storedFile) lost() error {
	if f.read == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", db.ErrUnavailable, f.read)
}

func (f *storedFile) Close() error { return f.body.Close() }

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

// deleteFile deletes one content file. all also removes what a bucket keeps of
// it, for a removed text.
func (s *Store) deleteFile(ctx context.Context, pool format.RowID, name string, all bool) error {
	if s.cache != nil {
		s.cache.forget(pool.String() + "/" + name)
	}
	return s.objects().Delete(ctx, (&Content{pool: pool, name: name}).object(), all)
}

// putFile stores the file at path under name. The path is gone afterwards.
func (s *Store) putFile(ctx context.Context, name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return disk(err)
	}
	defer os.Remove(path)
	defer f.Close()
	var sum [32]byte
	var size int64
	if s.bucket != nil {
		if sum, size, err = sum256(f); err != nil {
			return disk(err)
		}
	}
	return s.objects().Put(ctx, name, f, size, sum)
}

func (s *Store) tmpFile(pattern string) (*os.File, error) {
	tmp := filepath.Join(s.dir, "tmp")
	if err := s.mkdir(tmp); err != nil {
		return nil, disk(err)
	}
	f, err := os.CreateTemp(tmp, pattern)
	return f, disk(err)
}

func (s *Store) writeObject(ctx context.Context, name string, b []byte) error {
	f, err := s.tmpFile("object-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err := errors.Join(err, f.Close()); err != nil {
		return disk(err)
	}
	return s.putFile(ctx, name, f.Name())
}

func (s *Store) readObject(ctx context.Context, name string) ([]byte, error) {
	r, err := s.objects().Get(ctx, name, 0, -1)
	if err != nil {
		return nil, disk(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("%w: get %s: %w", db.ErrUnavailable, name, err)
	}
	return b, nil
}

// discard deletes files that no row needs. The sweep takes what stays.
func (s *Store) discard(all bool, contents ...*Content) {
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	for _, c := range contents {
		c.gone = true
		if err := s.deleteFile(ctx, c.pool, c.name, all); err != nil {
			slog.Warn("a file that no row needs stays until the sweep", "error", err)
		}
	}
}

func (s *Store) contentPath(c *Content) string {
	return filepath.Join(s.dir, "contents", c.pool.String(), filepath.FromSlash(c.name))
}

// disk turns a fault of a file into "unavailable". Other errors are those of the
// caller's input.
func disk(err error) error {
	var pe *fs.PathError
	var le *os.LinkError
	if errors.As(err, &pe) || errors.As(err, &le) {
		return fmt.Errorf("%w: %w", db.ErrUnavailable, err)
	}
	return err
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// mkdir makes dir and what is missing above it, below the data directory, and
// puts each entry on disk. A row may only name a file that survives a power loss.
func (s *Store) mkdir(dir string) error {
	if _, ok := s.durable.Load(dir); ok || dir == s.dir {
		return nil
	}
	parent := filepath.Dir(dir)
	if err := s.mkdir(parent); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := syncDir(parent); err != nil {
		return err
	}
	s.durable.Store(dir, true)
	return nil
}

// WriteContent stores size bytes of r in a new file of the pool of repo. The
// row comes later, in the transaction that needs it (StoreChangeset). It does
// the same work when the pool has the bytes, so that nobody learns that. A file
// that never gets a row is deleted by the sweep.
func (s *Store) WriteContent(ctx context.Context, repo format.RowID, r io.Reader, size, limit int64) (*Content, error) {
	switch {
	case size < 0:
		return nil, fmt.Errorf("%w: a negative size", format.ErrInvalid)
	case size > limit:
		return nil, fmt.Errorf("%w: a content has at most %d bytes", format.ErrTooLarge, limit)
	}
	pool, err := poolOf(ctx, s.db.Read, repo)
	if err != nil {
		return nil, err
	}
	// A text that was removed is not stored at all.
	c, err := s.writeFile(ctx, pool, r, size, func(c *Content, f *os.File) error { return s.refuseBytes(ctx, repo, c, f) })
	if err != nil {
		return nil, disk(err)
	}
	return c, nil
}

// writeFile stores a new file of the pool. check, if set, reads it before it is
// stored.
func (s *Store) writeFile(ctx context.Context, pool format.RowID, r io.Reader, size int64, check func(*Content, *os.File) error) (*Content, error) {
	tmp := filepath.Join(s.dir, "tmp")
	if err := s.mkdir(tmp); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(tmp, "content-*")
	if err != nil {
		return nil, err
	}
	// After the rename there is nothing left to remove.
	defer os.Remove(f.Name())
	defer f.Close()

	c := &Content{Size: size, pool: pool}
	h := format.NewContentHash(uint64(size))
	r = io.LimitReader(r, size+1) // one more, so that a longer input is seen
	suffix := ""
	if size <= compressUpTo {
		data, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		h.Write(data)
		if len(data) < pointerBelow {
			if p, ok := format.ParsePointer(data); ok {
				c.pointer = &p
			}
		}
		var z bytes.Buffer
		w := gzip.NewWriter(&z)
		w.Write(data)
		if err := w.Close(); err != nil {
			return nil, err
		}
		if int64(z.Len())*10 < size*9 {
			data, suffix = z.Bytes(), ".gz"
		}
		if _, err := f.Write(data); err != nil {
			return nil, err
		}
		c.stored = int64(len(data))
	} else if c.stored, err = io.Copy(io.MultiWriter(f, h), r); err != nil {
		return nil, err
	}
	if c.ID, c.Git, err = h.Sum(); err != nil {
		return nil, err
	}
	fault.Point("content.temp_written")

	var random [8]byte
	rand.Read(random[:])
	id := c.ID.String()
	c.name = fmt.Sprintf("%s/%s.%x%s", id[:2], id, random, suffix)
	if check != nil {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		if err := check(c, f); err != nil {
			return nil, err
		}
	}
	var sum [32]byte
	if s.bucket != nil { // the directory needs no checksum
		if sum, _, err = sum256(f); err != nil {
			return nil, err
		}
	}
	if err := s.objects().Put(ctx, c.object(), f, c.stored, sum); err != nil {
		return nil, err
	}
	fault.Point("content.renamed")
	return c, nil
}

// named tells whether a row names the file of c. Only a file that no row names
// may be deleted: a caller can pass one Content to two calls.
func named(ctx context.Context, q querier, c *Content) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM contents WHERE pool_id=$1 AND content_id=$2 AND file_name=$3`,
		c.pool[:], c.ID[:], c.name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// insertContent writes the row of c, if the pool lacks it. used tells that a row
// names the file of c; else the file is not needed.
func (s *Store) insertContent(ctx context.Context, tx *sql.Tx, pool format.RowID, c *Content) (used bool, err error) {
	if c.pool != pool {
		return false, fmt.Errorf("%w: the content was written for another pool", db.ErrUnavailable)
	}
	// The unique git id keeps the first file. Equal bytes have the same id, so
	// another id under this git id is a collision of SHA-1.
	var other []byte
	err = tx.QueryRowContext(ctx, `SELECT content_id FROM contents WHERE pool_id=$1 AND git_id=$2`, pool[:], c.Git[:]).Scan(&other)
	switch {
	case err == nil && format.ID(other) != c.ID:
		return false, fmt.Errorf("%w: another content has the git id %s", format.ErrInvalid, c.Git)
	case err == nil:
		return named(ctx, tx, c)
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	// An earlier call can have deleted it. A row must never name a missing file.
	// A bucket is not asked inside a transaction.
	if c.gone {
		return false, fmt.Errorf("%w: the file of the content is gone", db.ErrUnavailable)
	}
	if late, err := unsearched(ctx, tx, c); err != nil || late {
		return false, cmp.Or(err, errRemovalBegan)
	}
	if s.bucket == nil {
		if _, err := os.Stat(s.contentPath(c)); err != nil {
			return false, disk(err)
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO contents (pool_id, content_id, git_id, size, file_name, stored_size, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (pool_id, content_id) DO NOTHING`,
		pool[:], c.ID[:], c.Git[:], c.Size, c.name, c.stored, now())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return named(ctx, tx, c)
	}
	if c.pointer != nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO lfs_pointers (pool_id, content_id, oid, size) VALUES ($1,$2,$3,$4)`,
			pool[:], c.ID[:], c.pointer.OID[:], c.pointer.Size)
	}
	return true, err
}

// Upload is the answer to an upload.
type Upload struct {
	ID        format.ID
	Git       format.GitID
	Size      int64
	ExpiresAt int64 // microseconds
	store     *Store
	unused    []*Content
}

// Cleanup deletes the file that no row needs. Call it after the answer is sent.
func (u *Upload) Cleanup() {
	if len(u.unused) > 0 {
		u.store.discard(false, u.unused...)
	}
}

// Upload keeps size bytes of r for 24 hours, for this repository and this
// principal only. The caller has checked the right to write.
func (s *Store) Upload(ctx context.Context, repo, principal format.RowID, r io.Reader, size int64) (*Upload, error) {
	c, err := s.WriteContent(ctx, repo, r, size, MaxObject)
	if err != nil {
		return nil, err
	}
	var out *Upload
	err = s.db.Retry(ctx, func() error {
		out = &Upload{ID: c.ID, Git: c.Git, Size: c.Size, ExpiresAt: now() + uploadLife.Microseconds(), store: s}
		return s.db.Tx(ctx, func(tx *sql.Tx) error {
			if err := s.db.LockPool(ctx, tx, c.pool); err != nil {
				return err
			}
			if err := keptOut(ctx, tx, c.pool, repo, c.ID); err != nil {
				return err
			}
			used, err := s.insertContent(ctx, tx, c.pool, c)
			if err != nil {
				return err
			}
			if !used {
				out.unused = []*Content{c}
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO uploads (repo_id, content_id, principal_id, pool_id, expires_at)
				VALUES ($1,$2,$3,$4,$5) ON CONFLICT (repo_id, content_id, principal_id) DO UPDATE SET expires_at = excluded.expires_at`,
				repo[:], c.ID[:], principal[:], c.pool[:], out.ExpiresAt)
			return err
		})
	})
	if err != nil {
		if errors.Is(err, access.ErrDenied) || errors.Is(err, errRemovalBegan) {
			s.discard(true, c)
		}
		return nil, err
	}
	return out, nil
}
