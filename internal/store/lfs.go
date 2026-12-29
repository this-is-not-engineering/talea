package store

// Large files (large-files.md): an LFS object is a content of the pool, and a
// row in lfs_objects says which repository was given its bytes.

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

const (
	// MaxObject is the limit of one LFS object.
	MaxObject = 5 << 30
	// A row without a pointer lives as long as a draft.
	objectLife = draftLife
	sweepEvery = 24 * time.Hour
	// A row that nothing reads counts as held only until a sweep may take it,
	// less a day for the call that relies on it.
	heldLife = objectLife - sweepEvery
)

// namedByPointer is rule 2 of "Who may read an object" for the row l: a
// changeset that the repository reaches, or has as a draft at %s, holds a
// pointer to it.
const namedByPointer = `EXISTS (
  SELECT 1 FROM lfs_pointers p
    JOIN changeset_files cf ON cf.pool_id = p.pool_id AND cf.content_id = p.content_id
    JOIN changesets c ON c.pool_id = cf.pool_id AND c.changeset_id = cf.changeset_id
  WHERE p.pool_id = l.pool_id AND p.oid = l.oid AND (
    EXISTS (SELECT 1 FROM reached r WHERE r.repo_id = l.repo_id
            AND r.chain_id = c.chain_id AND r.depth >= c.depth)
    OR EXISTS (SELECT 1 FROM drafts d WHERE d.repo_id = l.repo_id
            AND d.changeset_id = c.changeset_id AND d.expires_at > %s)))`

func oneSize(ctx context.Context, q querier, stmt string, args ...any) (int64, bool, error) {
	var size int64
	err := q.QueryRowContext(ctx, stmt, args...).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return size, err == nil, err
}

// ObjectReadable is the read rule: the bytes came to this repository, and a
// pointer that it shows names them. It gives the size of the object.
func (s *Store) ObjectReadable(ctx context.Context, repo format.RowID, oid format.ID) (int64, bool, error) {
	return oneSize(ctx, s.db.Read, `SELECT c2.size FROM lfs_objects l
		JOIN contents c2 ON c2.pool_id = l.pool_id AND c2.content_id = l.oid
		WHERE l.repo_id = $1 AND l.oid = $2 AND `+fmt.Sprintf(namedByPointer, "$3"), repo[:], oid[:], now())
}

// ObjectHeld tells whether this repository was given the object, and its size.
// It never tells what only the pool has.
func (s *Store) ObjectHeld(ctx context.Context, repo format.RowID, oid format.ID) (int64, bool, error) {
	return heldObject(ctx, s.db.Read, repo, oid)
}

func heldObject(ctx context.Context, q querier, repo format.RowID, oid format.ID) (int64, bool, error) {
	t := now()
	return oneSize(ctx, q, `SELECT c2.size FROM lfs_objects l JOIN contents c2 ON c2.pool_id = l.pool_id AND c2.content_id = l.oid
		WHERE l.repo_id = $1 AND l.oid = $2 AND (l.created_at > $3 OR `+fmt.Sprintf(namedByPointer, "$4")+`)`,
		repo[:], oid[:], t-heldLife.Microseconds(), t)
}

// ObjectRemoved tells whether a removal keeps this object out.
func (s *Store) ObjectRemoved(ctx context.Context, repo, pool format.RowID, oid format.ID) (bool, error) {
	_, found, err := targeted(ctx, s.db.Read, pool, repo, oid[:], "lfs", "content", true)
	return found, err
}

// PutObject stores size bytes of r, which must have the id oid, and gives them
// to the repository. The caller has checked the right to write, and calls
// cleanup after the answer is sent.
func (s *Store) PutObject(ctx context.Context, repo, principal format.RowID, oid format.ID, r io.Reader, size int64) (cleanup func(), err error) {
	c, err := s.WriteContent(ctx, repo, r, size, MaxObject)
	if err != nil {
		return nil, err
	}
	if c.ID != oid {
		removeFiles([]string{s.contentPath(c)})
		return nil, fmt.Errorf("%w: the bytes do not have the id %s", format.ErrInvalid, oid)
	}
	var unused []string
	err = s.update(ctx, func(tx *sql.Tx) error {
		unused = nil
		if err := s.db.LockPool(ctx, tx, c.pool); err != nil {
			return err
		}
		if err := keptOut(ctx, tx, c.pool, repo, oid); err != nil {
			return err
		}
		used, err := s.insertContent(ctx, tx, c.pool, c)
		if err != nil {
			return err
		}
		if !used {
			unused = []string{s.contentPath(c)}
		}
		return insertObject(ctx, tx, repo, c.pool, principal, oid)
	})
	if err != nil {
		if errors.Is(err, access.ErrDenied) {
			removeFiles([]string{s.contentPath(c)})
		}
		return nil, err
	}
	return func() { removeFiles(unused) }, nil
}

// keptOut refuses what a removal keeps out, in the transaction that would give
// it to the repository.
func keptOut(ctx context.Context, q querier, pool, repo format.RowID, id format.ID) error {
	removal, found, err := targeted(ctx, q, pool, repo, id[:], "lfs", "content", true)
	if err == nil && found {
		err = &RemovedError{Removal: removal}
	}
	return err
}

// A row that is there gets young again: the sweep may not take what a call
// relies on now.
const young = ` ON CONFLICT (repo_id, oid) DO UPDATE SET created_at = excluded.created_at`

func insertObject(ctx context.Context, tx *sql.Tx, repo, pool, principal format.RowID, oid format.ID) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO lfs_objects (repo_id, oid, pool_id, principal_id, created_at)
		VALUES ($1,$2,$3,$4,$5)`+young, repo[:], oid[:], pool[:], principal[:], now())
	return err
}

// Object is an LFS object that a new changeset gives to its repository.
type Object struct {
	ID format.ID
	// Content has the bytes of this call. Nil: the caller uploaded them.
	Content *Content
}

// giveObject writes the rows of one object of a new changeset.
func (s *Store) giveObject(ctx context.Context, tx *sql.Tx, repo, pool format.RowID, c *access.Caller, o Object) (unused []string, err error) {
	if err := keptOut(ctx, tx, pool, repo, o.ID); err != nil {
		return nil, err
	}
	if o.Content != nil {
		used, err := s.insertContent(ctx, tx, pool, o.Content)
		if err != nil {
			return nil, err
		}
		if !used {
			unused = []string{s.contentPath(o.Content)}
		}
		return unused, insertObject(ctx, tx, repo, pool, c.Principal, o.ID)
	}
	t := now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO lfs_objects (repo_id, oid, pool_id, principal_id, created_at)
		SELECT repo_id, content_id, pool_id, principal_id, $1 FROM uploads
		WHERE repo_id=$2 AND content_id=$3 AND principal_id=$4 AND expires_at>$1`+young, t, repo[:], o.ID[:], c.Principal[:]); err != nil {
		return nil, err
	}
	_, held, err := heldObject(ctx, tx, repo, o.ID)
	if err == nil && !held {
		err = fmt.Errorf("%w: no such upload", access.ErrNotFound)
	}
	return nil, err
}

// NewPointer is a pointer that a write brings into a repository.
type NewPointer struct {
	Path    []byte
	Content format.ID // of the pointer file
	Pointer format.Pointer
}

// MissingPointers is rules 1 and 2 of "The pointer rule": it gives the pointers
// whose object the repository does not have. also is a second repository whose
// rows count, or the zero id. Rule 3, a server of their own, is for the caller.
func (s *Store) MissingPointers(ctx context.Context, repo, also format.RowID, list []NewPointer) (missing []NewPointer, err error) {
	pool, err := poolOf(ctx, s.db.Read, repo)
	if err != nil {
		return nil, err
	}
	for _, p := range list {
		size, held, err := heldObject(ctx, s.db.Read, repo, p.Pointer.OID)
		if err != nil {
			return nil, err
		}
		if (!held || size != p.Pointer.Size) && also != (format.RowID{}) {
			if size, held, err = heldObject(ctx, s.db.Read, also, p.Pointer.OID); err != nil {
				return nil, err
			}
		}
		if held && size == p.Pointer.Size {
			continue
		}
		_, reached, err := oneSize(ctx, s.db.Read, `SELECT 1 FROM changeset_files f
			CROSS JOIN changesets c CROSS JOIN reached r
			WHERE f.pool_id=$1 AND f.content_id=$2 AND c.pool_id=f.pool_id AND c.changeset_id=f.changeset_id
			  AND r.repo_id=$3 AND r.chain_id=c.chain_id AND r.depth>=c.depth LIMIT 1`, pool[:], p.Content[:], repo[:])
		if err != nil {
			return nil, err
		}
		if !reached {
			missing = append(missing, p)
		}
	}
	return missing, nil
}

// giveObjects gives repo the rows that from has for the pointers of id and of
// every changeset below it that repo cannot read yet.
func giveObjects(ctx context.Context, tx *sql.Tx, c *access.Caller, pool, repo, from format.RowID, id format.ID) error {
	var objects int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM lfs_objects WHERE repo_id=$1 LIMIT 1) o`,
		from[:]).Scan(&objects); err != nil || objects == 0 {
		return err
	}
	t := now()
	for todo, seen := []format.ID{id}, map[format.ID]bool{id: true}; len(todo) > 0; {
		at := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		known, err := readable(ctx, tx, pool, repo, at)
		if err != nil {
			return err
		}
		if known {
			continue
		}
		// IN: one statement may not change a row twice.
		if _, err := tx.ExecContext(ctx, `INSERT INTO lfs_objects (repo_id, oid, pool_id, principal_id, created_at)
			SELECT $1, o.oid, o.pool_id, $2, $3 FROM lfs_objects o
			WHERE o.repo_id=$6 AND o.oid IN (SELECT p.oid FROM changeset_files f CROSS JOIN lfs_pointers p
			  WHERE f.pool_id=$4 AND f.changeset_id=$5 AND p.pool_id=f.pool_id AND p.content_id=f.content_id)`+young, repo[:], c.Principal[:], t, pool[:], at[:], from[:]); err != nil {
			return err
		}
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var b []byte
			err := rows.Scan(&b)
			if err == nil && !seen[format.ID(b)] {
				seen[format.ID(b)] = true
				todo = append(todo, format.ID(b))
			}
			return err
		}, `SELECT parent_id FROM changeset_parents WHERE pool_id=$1 AND changeset_id=$2`, pool[:], at[:]); err != nil {
			return err
		}
	}
	return nil
}

// forkObjects gives a fork the rows of its source that a pointer needs which the
// fork's own refs reach. Objects of the source's drafts stay behind.
func forkObjects(ctx context.Context, tx *sql.Tx, c *access.Caller, fork, source format.RowID) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO lfs_objects (repo_id, oid, pool_id, principal_id, created_at)
		SELECT $1, l.oid, l.pool_id, $2, $3 FROM lfs_objects l WHERE l.repo_id=$4 AND EXISTS (
		  SELECT 1 FROM lfs_pointers p
		    JOIN changeset_files cf ON cf.pool_id = p.pool_id AND cf.content_id = p.content_id
		    JOIN changesets c ON c.pool_id = cf.pool_id AND c.changeset_id = cf.changeset_id
		    JOIN reached r ON r.repo_id = $1 AND r.chain_id = c.chain_id AND r.depth >= c.depth
		  WHERE p.pool_id = l.pool_id AND p.oid = l.oid)`+young, fork[:], c.Principal[:], now(), source[:])
	return err
}

// expireObjects deletes, once a day, each row that no pointer needs and that is
// older than a draft lives, and what only it named (large-files.md).
func (s *Store) expireObjects(ctx context.Context, t int64) error {
	last := s.objectsSwept.Load()
	if t-last < sweepEvery.Microseconds() || !s.objectsSwept.CompareAndSwap(last, t) {
		return nil
	}
	old := t - objectLife.Microseconds()
	afterRepo, afterOID := []byte{}, []byte{}
	for {
		type row struct{ repo, oid, pool []byte }
		var rows []row
		err := each(ctx, s.db.Read, func(r *sql.Rows) error {
			var x row
			err := r.Scan(&x.repo, &x.oid, &x.pool)
			rows = append(rows, x)
			return err
		}, `SELECT l.repo_id, l.oid, l.pool_id FROM lfs_objects l
			WHERE (l.repo_id, l.oid) > ($1, $2) AND l.created_at<=$3 AND NOT `+fmt.Sprintf(namedByPointer, "$4")+notSplit("l")+`
			ORDER BY l.repo_id, l.oid LIMIT $5`, afterRepo, afterOID, old, t, expireBatch)
		if err != nil {
			s.objectsSwept.Store(last)
			return err
		}
		for _, x := range rows {
			pool := format.RowID(x.pool)
			if err := s.update(ctx, func(tx *sql.Tx) error {
				if err := s.lockForCollect(ctx, tx, pool); err != nil {
					return err
				}
				n, err := affected(ctx, tx, `DELETE FROM lfs_objects AS l WHERE l.repo_id=$1 AND l.oid=$2 AND l.created_at<=$3
					AND l.pool_id=$5 AND NOT `+fmt.Sprintf(namedByPointer, "$4")+notSplit("l"), x.repo, x.oid, old, t, x.pool)
				if err != nil || n == 0 {
					return err
				}
				return s.collect(ctx, tx, pool, nil, []format.ID{format.ID(x.oid)})
			}); err != nil {
				s.objectsSwept.Store(last)
				return err
			}
			afterRepo, afterOID = x.repo, x.oid
		}
		if len(rows) < expireBatch {
			return nil
		}
	}
}

// LFS is what a reader learns about a file that is a pointer.
type LFS struct {
	OID       format.ID `json:"oid"`
	Size      int64     `json:"size"`
	Available bool      `json:"available"` // the read rule
}

// Pointers gives, for each of these contents that is a pointer, what it names.
func (s *Store) Pointers(ctx context.Context, repo, pool format.RowID, contents []format.ID) (map[format.ID]LFS, error) {
	out := map[format.ID]LFS{}
	for _, id := range contents {
		var oid []byte
		var l LFS
		err := s.db.Read.QueryRowContext(ctx, `SELECT oid, size FROM lfs_pointers WHERE pool_id=$1 AND content_id=$2`,
			pool[:], id[:]).Scan(&oid, &l.Size)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		l.OID = format.ID(oid)
		if _, l.Available, err = s.ObjectReadable(ctx, repo, l.OID); err != nil {
			return nil, err
		}
		out[id] = l
	}
	return out, nil
}

// Reached tells whether a ref of repo reaches the changeset, or reached it.
func (s *Store) Reached(ctx context.Context, repo format.RowID, id format.ID) (bool, error) {
	_, found, err := oneSize(ctx, s.db.Read, `SELECT 1 FROM repos o
		JOIN changesets c ON c.pool_id = o.pool_id AND c.changeset_id = $2
		JOIN reached r ON r.repo_id = o.repo_id AND r.chain_id = c.chain_id AND r.depth >= c.depth
		WHERE o.repo_id = $1`, repo[:], id[:])
	return found, err
}

// MissingObject is one entry of lfs_missing.
type MissingObject struct {
	OID         format.ID `json:"oid"`
	Size        int64     `json:"size"`
	Path        string    `json:"path"`
	ChangesetID format.ID `json:"changeset_id"`
}

// MissingObjects gives the pointers that the refs reach and whose object the
// repository was not given, in the order of oid, from after on. drafts: those
// of the drafts of an import too, whose refs have not moved yet.
func (s *Store) MissingObjects(ctx context.Context, repo format.RowID, after []byte, limit int, drafts bool) ([]MissingObject, error) {
	held := `EXISTS (SELECT 1 FROM reached r WHERE r.repo_id = $1 AND r.chain_id = c.chain_id AND r.depth >= c.depth)`
	if drafts { // an import has no principal on its drafts
		held = `(` + held + fmt.Sprintf(` OR EXISTS (SELECT 1 FROM drafts d WHERE d.repo_id = $1 AND d.changeset_id = c.changeset_id
			AND d.principal_id IS NULL AND d.expires_at > %d))`, now())
	}
	reachedPointer := ` FROM lfs_pointers p
		JOIN changeset_files cf ON cf.pool_id = p.pool_id AND cf.content_id = p.content_id
		JOIN changesets c ON c.pool_id = cf.pool_id AND c.changeset_id = cf.changeset_id
		JOIN repos o ON o.repo_id = $1 AND o.pool_id = p.pool_id
		WHERE ` + held
	var out []MissingObject
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var oid []byte
		var m MissingObject
		err := rows.Scan(&oid, &m.Size)
		if err == nil {
			m.OID = format.ID(oid)
			out = append(out, m)
		}
		return err
	}, `SELECT p.oid, min(p.size)`+reachedPointer+` AND p.oid > $2
		AND NOT EXISTS (SELECT 1 FROM lfs_objects l WHERE l.repo_id = $1 AND l.oid = p.oid)
		GROUP BY p.oid ORDER BY p.oid LIMIT $3`, repo[:], append([]byte{}, after...), limit)
	if err != nil {
		return nil, err
	}
	for i := range out {
		var path, id []byte
		if err := s.db.Read.QueryRowContext(ctx, `SELECT cf.path, cf.changeset_id`+reachedPointer+` AND p.oid = $2
			ORDER BY c.generation DESC, cf.path LIMIT 1`, repo[:], out[i].OID[:]).Scan(&path, &id); err != nil {
			return nil, err
		}
		out[i].Path, out[i].ChangesetID = string(path), format.ID(id)
	}
	return out, nil
}

// LFSMissingInput is the input of lfs_missing.
type LFSMissingInput struct {
	Repo   string `json:"repo"`
	Cursor string `json:"cursor,omitempty"`
}

// LFSMissingOutput is the output of lfs_missing.
type LFSMissingOutput struct {
	Objects []MissingObject `json:"objects"`
	Cursor  string          `json:"cursor,omitempty"`
}

// LFSMissing is the operation lfs_missing.
func (s *Store) LFSMissing(ctx context.Context, c *access.Caller, in LFSMissingInput) (out LFSMissingOutput, err error) {
	limit, after, err := page(0, in.Cursor)
	if err != nil {
		return out, err
	}
	last, err := hex.DecodeString(after)
	if err != nil {
		return out, fmt.Errorf("%w: the cursor cannot be read", format.ErrInvalid)
	}
	var repo format.RowID
	if err := s.view(ctx, func(tx *sql.Tx) error {
		r, err := opened(ctx, tx, c, in.Repo)
		repo = r.Access.ID
		return err
	}); err != nil {
		return out, err
	}
	list, err := s.MissingObjects(ctx, repo, last, limit+1, false)
	if err != nil {
		return out, err
	}
	if len(list) > limit {
		list = list[:limit]
		out.Cursor = nextPage(hex.EncodeToString(list[limit-1].OID[:]))
	}
	out.Objects = append([]MissingObject{}, list...)
	return out, nil
}
