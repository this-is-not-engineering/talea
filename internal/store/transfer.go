package store

// tal contents copy (servers.md, "From one shape to the next"): the files that
// never change go from where the configuration has them to another place.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// ContentBytes is the size of all content files.
func (s *Store) ContentBytes(ctx context.Context) (sum int64, err error) {
	err = s.objects().List(ctx, "contents/", func(_ string, size int64, _ time.Time) error {
		sum += size
		return nil
	})
	return sum, err
}

// CopyContents puts into the bucket to, or for nil into the data directory,
// each file that it lacks: contents, the records of removals and the files of
// snapshots. It takes out of the target what no row names and the source does
// not have. It can run beside the server. baseRoot is where the bases of pools
// lie on this server.
func (s *Store) CopyContents(ctx context.Context, to *Bucket, baseRoot string) (copied int, err error) {
	target := New(s.db, s.dir)
	target.bucket = to

	there := map[string]bool{}
	for _, part := range []string{"contents/", "removals/", "git/"} {
		if part == "git/" && to == nil {
			continue // on disk git/ is the copies themselves
		}
		if err := target.objects().List(ctx, part, func(name string, _ int64, _ time.Time) error {
			there[name] = true
			return nil
		}); err != nil {
			return 0, err
		}
	}

	// one copies a file from r, unless it is there.
	one := func(name string, open func() (io.ReadCloser, error)) error {
		if there[name] {
			return nil
		}
		r, err := open()
		if err != nil {
			return err
		}
		defer r.Close()
		f, err := s.tmpFile("copy-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		_, err = io.Copy(f, r)
		if err := errors.Join(err, f.Close()); err != nil {
			return fmt.Errorf("%w: copy %s: %w", db.ErrUnavailable, name, err)
		}
		if err := target.putFile(ctx, name, f.Name()); err != nil {
			return err
		}
		there[name] = true
		copied++
		return nil
	}
	from := func(name string) func() (io.ReadCloser, error) {
		return func() (io.ReadCloser, error) {
			r, err := s.objects().Get(ctx, name, 0, -1)
			return r, disk(err)
		}
	}

	var contents []Content
	if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var pool []byte
		var c Content
		err := rows.Scan(&pool, &c.name)
		if err == nil {
			c.pool = format.RowID(pool)
			contents = append(contents, c)
		}
		return err
	}, `SELECT pool_id, file_name FROM contents`); err != nil {
		return 0, err
	}
	for _, c := range contents {
		err := one(c.object(), from(c.object()))
		if errors.Is(err, fs.ErrNotExist) {
			// The server runs: the collector may have taken it since.
			has, herr := s.hasFile(ctx, c.pool, c.name)
			if herr != nil || !has {
				err = herr
			}
		}
		if err != nil {
			return copied, err
		}
	}

	var records []string
	if err := s.objects().List(ctx, "removals/", func(name string, _ int64, _ time.Time) error {
		records = append(records, name)
		return nil
	}); err != nil {
		return copied, err
	}
	for _, name := range records {
		if err := one(name, from(name)); err != nil {
			return copied, err
		}
	}
	if err := s.dropCopied(ctx, target, there); err != nil {
		return copied, err
	}
	if to == nil {
		return copied, nil // a base on disk stays in git/base/
	}

	snapshots, err := readSnapshots(ctx, s.db.Read, ``)
	if err != nil {
		return copied, err
	}
	for _, sn := range snapshots {
		for _, f := range sn.Files {
			name := sn.Object(f)
			open := from(name)
			if s.bucket == nil {
				if sn.Kind != "base" {
					continue
				}
				open = func() (io.ReadCloser, error) {
					return os.Open(filepath.Join(baseRoot, sn.ID.String(), "r.git", "objects", "pack", filepath.Base(f.Name)))
				}
			}
			// A base that is not there makes a fork copy that borrows nothing.
			err := one(name, verified(open, f))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return copied, err
			}
		}
	}
	return copied, nil
}

// dropCopied takes out of the target, with every version, what an earlier run
// put there and that has been deleted since, by a removal above all: no row
// names it, and a content the source does not have either. there lists the
// target from before the rows are read. Only below the pools and repositories of
// this database, those of removals too, whose pool may be collected: a place that is shared by mistake keeps the files of others.
func (s *Store) dropCopied(ctx context.Context, target *Store, there map[string]bool) error {
	source := map[string]bool{}
	if err := s.objects().List(ctx, "contents/", func(name string, _ int64, _ time.Time) error {
		source[name] = true
		return nil
	}); err != nil {
		return err
	}
	named, err := s.namedObjects(ctx)
	if err != nil {
		return err
	}
	if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var pool []byte
		var c Content
		err := rows.Scan(&pool, &c.name)
		if err == nil {
			c.pool = format.RowID(pool)
			named[c.object()] = true
		}
		return err
	}, `SELECT pool_id, file_name FROM contents`); err != nil {
		return err
	}
	ours := map[string]bool{}
	if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			ours[format.RowID(id).String()] = true
		}
		return err
	}, `SELECT pool_id FROM pools UNION SELECT pool_id FROM removals
		UNION SELECT repo_id FROM repos UNION SELECT repo_id FROM removal_repos`); err != nil {
		return err
	}
	for name := range there {
		part, rest, _ := strings.Cut(name, "/")
		owner, _, _ := strings.Cut(rest, "/")
		if named[name] || source[name] || part == "removals" || !ours[owner] {
			continue
		}
		if err := target.objects().Delete(ctx, name, true); err != nil {
			return err
		}
	}
	return nil
}

// verified fails a read whose bytes are not those of f.
func verified(open func() (io.ReadCloser, error), f SnapshotFile) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) {
		r, err := open()
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		return struct {
			io.Reader
			io.Closer
		}{readFunc(func(p []byte) (int, error) {
			n, err := r.Read(p)
			h.Write(p[:n])
			if err == io.EOF && hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
				err = fmt.Errorf("%w: %s has a wrong hash", format.ErrDamaged, f.Name)
			}
			return n, err
		}), r}, nil
	}
}

func (s *Store) hasFile(ctx context.Context, pool format.RowID, name string) (bool, error) {
	var one int
	err := s.db.Read.QueryRowContext(ctx, `SELECT 1 FROM contents WHERE pool_id=$1 AND file_name=$2`, pool[:], name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
