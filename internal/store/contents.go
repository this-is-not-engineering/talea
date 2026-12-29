package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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
	c, err := s.writeFile(pool, r, size)
	if err != nil {
		return nil, disk(err)
	}
	// A text that was removed does not stay on disk until the sweep.
	if err := s.refuseBytes(ctx, repo, c); err != nil {
		if used, e := named(ctx, s.db.Read, c); e == nil && !used {
			removeFiles([]string{s.contentPath(c)})
		}
		return nil, err
	}
	return c, nil
}

func (s *Store) writeFile(pool format.RowID, r io.Reader, size int64) (*Content, error) {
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
	if err := f.Sync(); err != nil {
		return nil, err
	}

	var random [8]byte
	rand.Read(random[:])
	id := c.ID.String()
	c.name = fmt.Sprintf("%s/%s.%x%s", id[:2], id, random, suffix)
	path := s.contentPath(c)
	if err := s.mkdir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return nil, err
	}
	fault.Point("content.renamed")
	return c, syncDir(filepath.Dir(path))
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
	if _, err := os.Stat(s.contentPath(c)); err != nil {
		return false, disk(err)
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
	unused    []string
}

// Cleanup deletes the file that no row needs. Call it after the answer is sent.
func (u *Upload) Cleanup() { removeFiles(u.unused) }

func removeFiles(paths []string) {
	for _, p := range paths {
		os.Remove(p) // the sweep takes what stays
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
		out = &Upload{ID: c.ID, Git: c.Git, Size: c.Size, ExpiresAt: now() + uploadLife.Microseconds()}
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
				out.unused = []string{s.contentPath(c)}
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO uploads (repo_id, content_id, principal_id, pool_id, expires_at)
				VALUES ($1,$2,$3,$4,$5) ON CONFLICT (repo_id, content_id, principal_id) DO UPDATE SET expires_at = excluded.expires_at`,
				repo[:], c.ID[:], principal[:], c.pool[:], out.ExpiresAt)
			return err
		})
	})
	if err != nil {
		if errors.Is(err, access.ErrDenied) {
			removeFiles([]string{s.contentPath(c)})
		}
		return nil, err
	}
	return out, nil
}
