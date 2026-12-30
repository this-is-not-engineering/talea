package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The queries for one revision (reading.md). Only a Readable says what a
// repository may show; OpenContent, ReadTail and ReadTag trust their caller to
// have the id from one.

// openNeedles gives what the open removals of a repository keep from its
// readers. It refuses at once when one of them hides everything.
func (s *Store) openNeedles(ctx context.Context, repo, pool format.RowID) (ns needles, scanning format.RowID, err error) {
	var whole format.RowID
	var hides bool
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id, stored []byte
		var all int
		var phase string
		if err := rows.Scan(&id, &all, &phase, &stored); err != nil {
			return err
		}
		if all != 0 && phase != "open" && phase != "purge" {
			whole, hides = format.RowID(id), true
		}
		if phase == "scan" {
			scanning = format.RowID(id)
		}
		req, err := parseRequest(stored)
		if err != nil {
			return err
		}
		ns = append(ns, req.needles()...)
		return nil
	}, `SELECT removal_id, whole_repo, phase, request FROM removals
		WHERE pool_id=$1 AND state IN ('blocked','running') AND (repo_id IS NULL OR repo_id=$2)`, pool[:], repo[:])
	if err == nil && hides {
		err = fmt.Errorf("%w (%s)", ErrBlocked, whole)
	}
	return ns, scanning, err
}

// checkText searches a text for the literals before it is given out.
func (s *Store) checkText(ctx context.Context, repo, pool format.RowID, text []byte, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	ns, _, err := s.openNeedles(ctx, repo, pool)
	if err != nil {
		return nil, err
	}
	if ns.in(text) {
		return nil, ErrBlocked
	}
	return text, nil
}

func (s *Store) checkBlocked(ctx context.Context, repo, pool format.RowID, id format.ID, kind, other string) error {
	removal, found, err := targeted(ctx, s.db.Read, pool, repo, id[:], kind, other, false)
	if err == nil && found {
		err = fmt.Errorf("%w (%s)", ErrBlocked, removal)
	}
	return err
}

type memory struct{ *bytes.Reader }

func (memory) Close() error { return nil }

// OpenContent returns the raw bytes of a content and their size. It returns
// ErrBlocked for what a removal blocks in this repository or in its pool.
func (s *Store) OpenContent(ctx context.Context, repo, pool format.RowID, content format.ID) (io.ReadSeekCloser, int64, error) {
	if err := s.checkBlocked(ctx, repo, pool, content, "content", "lfs"); err != nil {
		return nil, 0, err
	}
	ns, scanning, err := s.openNeedles(ctx, repo, pool)
	if err != nil {
		return nil, 0, err
	}
	c := Content{pool: pool, ID: content}
	err = s.db.Read.QueryRowContext(ctx, `SELECT file_name, size FROM contents WHERE pool_id=$1 AND content_id=$2`,
		pool[:], content[:]).Scan(&c.name, &c.Size)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, fmt.Errorf("%w: no such content", access.ErrNotFound)
	}
	if err != nil {
		return nil, 0, err
	}
	r, err := s.open(ctx, &c)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: content %s: %w", db.ErrUnavailable, content, err)
	}
	if len(ns) == 0 {
		return r, c.Size, nil
	}
	// Searched before the first byte is given out. A long one waits for the
	// scan, which makes it a target if it has the text.
	found := scanning != format.RowID{}
	if c.Size <= MaxContent {
		var at int
		at, err = ns.inReader(r)
		if found = at >= 0; err == nil {
			_, err = r.Seek(0, io.SeekStart)
		}
	}
	if err == nil && found {
		err = ErrBlocked
	}
	if err != nil {
		r.Close()
		return nil, 0, err
	}
	return r, c.Size, nil
}

// openFile reads a content file whose raw bytes must have this size. A compressed
// one is decoded into memory, at most 8 MiB.
func openFile(path string, size int64) (io.ReadSeekCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	gz := strings.HasSuffix(path, ".gz")
	r, err := decode(f, gz, size)
	if err != nil || gz {
		f.Close()
	}
	return r, err
}

// decode gives the raw bytes of a stored file: f itself, or what a compressed
// one holds. It does not close f.
func decode(f *os.File, gz bool, size int64) (io.ReadSeekCloser, error) {
	if !gz {
		info, err := f.Stat()
		if err == nil && info.Size() != size {
			err = fmt.Errorf("%w: the file has another size", format.ErrDamaged)
		}
		if err != nil {
			return nil, err
		}
		return f, nil
	}
	if size > compressUpTo {
		return nil, fmt.Errorf("%w: a compressed file above the limit", format.ErrDamaged)
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", format.ErrDamaged, err)
	}
	data, err := io.ReadAll(io.LimitReader(z, size+1))
	if err == nil && int64(len(data)) != size {
		err = errors.New("another size")
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", format.ErrDamaged, err)
	}
	return memory{bytes.NewReader(data)}, nil
}

func (s *Store) readText(ctx context.Context, what, stmt string, pool format.RowID, id format.ID) ([]byte, error) {
	var tail []byte
	err := s.db.Read.QueryRowContext(ctx, stmt, pool[:], id[:]).Scan(&tail)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: no such %s", access.ErrNotFound, what)
	}
	return tail, err
}

// ReadTail returns the text of a changeset: the git commit from "author " on.
func (s *Store) ReadTail(ctx context.Context, repo, pool format.RowID, changeset format.ID) ([]byte, error) {
	if err := s.checkBlocked(ctx, repo, pool, changeset, "tail", "tail"); err != nil {
		return nil, err
	}
	tail, err := s.readText(ctx, "changeset", `SELECT tail FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, pool, changeset)
	return s.checkText(ctx, repo, pool, tail, err)
}

// ReadTag returns the text of an annotated tag, after its object and type lines.
func (s *Store) ReadTag(ctx context.Context, repo, pool format.RowID, tag format.ID) ([]byte, error) {
	if err := s.checkBlocked(ctx, repo, pool, tag, "tag", "tag"); err != nil {
		return nil, err
	}
	tail, err := s.readText(ctx, "tag", `SELECT tail FROM tags WHERE pool_id=$1 AND tag_id=$2`, pool, tag)
	return s.checkText(ctx, repo, pool, tail, err)
}

// Parent is one parent of a changeset.
type Parent struct {
	ID  format.ID
	Git format.GitID
}

// Origin is who brought a changeset into this repository, verified. The names of
// accounts are those of now.
type Origin struct {
	By         string
	ActingFor  string // a claim of the caller
	LaunchedBy string // who started a run under a shared identity
	Via        string
	At         int64
}

// LandedOn is where a changeset landed.
type LandedOn struct {
	Ref    string
	MoveNo int64
	Landed format.ID
}

// Header is what changeset_get shows, without the files.
type Header struct {
	Git         format.GitID
	Parents     []Parent // first parent first
	Tail        []byte
	CommittedAt int64   // microseconds
	Origin      *Origin // nil: an import wrote none
	Landed      []LandedOn
	// DraftExpiresAt is set if the changeset is a draft that no ref reaches.
	DraftExpiresAt int64
}

// Header reads one changeset.
func (s *Store) Header(ctx context.Context, r *Readable) (*Header, error) {
	h := &Header{}
	var err error
	if h.Tail, err = s.ReadTail(ctx, r.repo, r.pool, r.id); err != nil {
		return nil, err
	}
	var git []byte
	if err := s.db.Read.QueryRowContext(ctx, `SELECT git_id, committed_at FROM changesets WHERE pool_id=$1 AND changeset_id=$2`,
		r.pool[:], r.id[:]).Scan(&git, &h.CommittedAt); errors.Is(err, sql.ErrNoRows) {
		return nil, noRevision()
	} else if err != nil {
		return nil, err
	}
	h.Git = format.GitID(git)
	if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id, git []byte
		err := rows.Scan(&id, &git)
		if err == nil {
			h.Parents = append(h.Parents, Parent{format.ID(id), format.GitID(git)})
		}
		return err
	}, `SELECT p.changeset_id, p.git_id FROM changeset_parents e CROSS JOIN changesets p
		WHERE e.pool_id=$1 AND e.changeset_id=$2 AND p.pool_id=e.pool_id AND p.changeset_id=e.parent_id ORDER BY e.position`,
		r.pool[:], r.id[:]); err != nil {
		return nil, err
	}
	// Only the row of this repository: that of a fork must not show.
	var o Origin
	var actingFor, launcher sql.NullString
	err = s.db.Read.QueryRowContext(ctx, `SELECT p.name, o.acting_for, l.name, o.via, o.created_at FROM origins o
		JOIN principals p ON p.principal_id=o.principal_id LEFT JOIN principals l ON l.principal_id=o.launched_by
		WHERE o.pool_id=$1 AND o.changeset_id=$2 AND o.repo_id=$3`, r.pool[:], r.id[:], r.repo[:]).
		Scan(&o.By, &actingFor, &launcher, &o.Via, &o.At)
	switch {
	case err == nil:
		o.ActingFor, o.LaunchedBy, h.Origin = actingFor.String, launcher.String, &o
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var l LandedOn
		var landed []byte
		err := rows.Scan(&l.Ref, &l.MoveNo, &landed)
		if err == nil {
			l.Landed = format.ID(landed)
			h.Landed = append(h.Landed, l)
		}
		return err
	}, `SELECT ref, move_no, landed_id FROM landed WHERE repo_id=$1 AND source_id=$2 ORDER BY move_no`, r.repo[:], r.id[:]); err != nil {
		return nil, err
	}
	err = s.db.Read.QueryRowContext(ctx, `SELECT d.expires_at FROM drafts d JOIN changesets c
		ON c.pool_id=d.pool_id AND c.changeset_id=d.changeset_id
		WHERE d.repo_id=$1 AND d.changeset_id=$2 AND d.expires_at>$3
		AND NOT EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=d.repo_id AND h.chain_id=c.chain_id AND h.depth>=c.depth)`,
		r.repo[:], r.id[:], now()).Scan(&h.DraftExpiresAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return h, nil
}

// Changes is the file list of a changeset: its difference to the first parent,
// in the order of the paths.
func (s *Store) Changes(ctx context.Context, r *Readable) ([]format.Change, error) {
	var out []format.Change
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var c format.Change
		var mode int64
		var content, submodule []byte
		if err := rows.Scan(&c.Path, &mode, &content, &submodule); err != nil {
			return err
		}
		c.Mode = format.Mode(mode)
		copy(c.Blob[:], content)
		copy(c.Link[:], submodule)
		out = append(out, c)
		return nil
	}, `SELECT path, mode, content_id, submodule_id FROM changeset_files WHERE pool_id=$1 AND changeset_id=$2 ORDER BY path`,
		r.pool[:], r.id[:])
	return out, err
}

func noPath() error { return fmt.Errorf("%w: no such path at this revision", access.ErrNotFound) }

// Lookup gives the entry at a path; the empty path is the root. The names and
// nodes are shared with the cache: do not change them.
func (s *Store) Lookup(ctx context.Context, r *Readable, path []byte) (format.Entry, error) {
	n, err := s.tree(ctx, r.pool, r.tree)
	if err != nil {
		return format.Entry{}, err
	}
	e := format.Entry{Mode: n.Mode(), ID: r.tree, Git: n.GitID()}
	if len(path) == 0 {
		return e, nil
	}
	for name := range bytes.SplitSeq(path, []byte{'/'}) {
		if e.Mode < format.ModeDir {
			return format.Entry{}, noPath()
		}
		if n, err = s.tree(ctx, r.pool, e.ID); err != nil {
			return format.Entry{}, err
		}
		found := entry(n, name)
		if found == nil {
			return format.Entry{}, noPath()
		}
		e = *found
	}
	return e, nil
}

// Walk visits the entries below dir in the byte order of their full paths, in
// which a directory counts as "name/". It visits a directory before what is in
// it, and goes into it if enter says so; a nil enter lists one level.
//
// after starts the walk behind a visited entry: its full path, with "/" at the
// end for a directory. visit returns fs.SkipAll to stop.
func (s *Store) Walk(ctx context.Context, r *Readable, dir, after []byte, enter func(dir []byte) bool,
	visit func(path []byte, e format.Entry) error) error {
	top, err := s.Lookup(ctx, r, dir)
	if err != nil {
		return err
	}
	if top.Mode < format.ModeDir {
		return noPath()
	}
	var walk func(id format.ID, dir []byte) error
	walk = func(id format.ID, dir []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := s.tree(ctx, r.pool, id)
		if err != nil {
			return err
		}
		type child struct {
			key []byte
			e   format.Entry
		}
		children := make([]child, len(n.Entries))
		for i, e := range n.Entries {
			key := slices.Clone(dir)
			if len(dir) > 0 {
				key = append(key, '/')
			}
			key = append(key, e.Name...)
			if e.Mode >= format.ModeDir {
				key = append(key, '/')
			}
			children[i] = child{key, e}
		}
		slices.SortFunc(children, func(a, b child) int { return bytes.Compare(a.key, b.key) })
		for _, c := range children {
			isDir := c.e.Mode >= format.ModeDir
			path := c.key
			if isDir {
				path = path[: len(path)-1 : len(path)-1]
			}
			switch {
			case bytes.Compare(c.key, after) > 0:
				if err := visit(path, c.e); err != nil {
					return err
				}
			case !isDir || !bytes.HasPrefix(after, c.key):
				continue
			}
			if isDir && enter != nil && enter(path) {
				if err := walk(c.e.ID, path); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(top.ID, dir); !errors.Is(err, fs.SkipAll) {
		return err
	}
	return nil
}

// Draft is one entry of draft_list.
type Draft struct {
	ID                   format.ID
	By                   string // "": no origin in this repository
	CreatedAt, ExpiresAt int64
}

// Drafts lists the drafts of a repository, newest first, at most limit of them.
// by narrows to one account. after is the last one of the page before; nil: from
// the start.
func (s *Store) Drafts(ctx context.Context, repo *Repo, by string, after *Draft, limit int) ([]Draft, error) {
	if !isText(by) {
		return nil, nil
	}
	from := Draft{CreatedAt: math.MaxInt64}
	if after != nil {
		from = *after
	}
	var out []Draft
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var d Draft
		var id []byte
		err := rows.Scan(&id, &d.By, &d.CreatedAt, &d.ExpiresAt)
		if err == nil {
			d.ID = format.ID(id)
			out = append(out, d)
		}
		return err
	}, `SELECT d.changeset_id, COALESCE(p.name,''), d.created_at, d.expires_at FROM drafts d
		LEFT JOIN origins o ON o.pool_id=d.pool_id AND o.changeset_id=d.changeset_id AND o.repo_id=d.repo_id
		LEFT JOIN principals p ON p.principal_id=o.principal_id
		WHERE d.repo_id=$1 AND d.expires_at>$2 AND (CAST($3 AS TEXT)='' OR p.name=$3)
		AND (d.created_at, d.changeset_id) < ($4,$5)
		ORDER BY d.created_at DESC, d.changeset_id DESC LIMIT $6`,
		repo.Access.ID[:], now(), by, from.CreatedAt, from.ID[:], limit)
	return out, err
}

// Uploaded tells whether this account sent these bytes to this repository in the
// last 24 hours, so that it may name them in a change.
func (s *Store) Uploaded(ctx context.Context, repo, principal format.RowID, content format.ID) (bool, error) {
	var one int
	err := s.db.Read.QueryRowContext(ctx, `SELECT 1 FROM uploads WHERE repo_id=$1 AND content_id=$2 AND principal_id=$3 AND expires_at>$4`,
		repo[:], content[:], principal[:], now()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
