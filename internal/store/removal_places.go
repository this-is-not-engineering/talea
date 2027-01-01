package store

// The rule erased_place of tal verify (quality.md, "Bytes and the git copy").

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"slices"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// erasedPlace is where a content stood that a removal took whole. A changeset
// keeps its id under every removal and in every pool, a content does not.
type erasedPlace struct {
	Changeset format.ID    `json:"changeset_id"`
	Path      restorePrint `json:"path"`
}

// placesOf gives the places of the contents that a removal takes whole.
func (s *Store) placesOf(ctx context.Context, j *job, targets []removalTarget, key [32]byte) (out []erasedPlace, err error) {
	for _, t := range targets {
		if t.kind != "content" || t.replacement == nil || !slices.Contains(j.req.Erase, t.id) {
			continue
		}
		if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
			var changeset, path []byte
			err := rows.Scan(&changeset, &path)
			if err == nil {
				out = append(out, erasedPlace{format.ID(changeset), printOf(path, nil, key)})
			}
			return err
		}, `SELECT changeset_id, path FROM changeset_files WHERE pool_id=$1 AND content_id=$2`, j.pool[:], t.id[:]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// erasedPlaces reports each place of a finished removal that holds something
// other than a token. It uses nothing of what a restore decides.
func (s *Store) erasedPlaces(ctx context.Context, sum *Summary, report func(Fault)) error {
	records, err := s.removalFiles(ctx)
	if err != nil {
		return err
	}
	for _, f := range records {
		if len(f.Places) == 0 {
			continue
		}
		r, err := readRemoval(ctx, s.db.Read, f.RemovalID)
		if errors.Is(err, access.ErrNotFound) || err == nil && r.state != "done" {
			continue
		}
		if err != nil {
			return err
		}
		// The pool of the removal. A repository that has left it since has a copy
		// of the tokens; a restore to before a split has another pool.
		pool := f.Pool
		var one int
		err = s.db.Read.QueryRowContext(ctx, `SELECT 1 FROM repos WHERE pool_id=$1 LIMIT 1`, pool[:]).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			pool, err = s.poolFor(ctx, &f)
		}
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		key, err := restoreKey(ctx, s.db.Read, pool)
		if err != nil {
			return err
		}
		for _, p := range f.Places {
			path := p.Path.print(key)
			var found []Content
			if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
				var name, id []byte
				var c Content
				err := rows.Scan(&name, &id, &c.Size)
				if err == nil && len(name) == p.Path.Len && path.Find(name) == 0 {
					c.ID = format.ID(id)
					found = append(found, c)
				}
				return err
			}, `SELECT f.path, f.content_id, c.size FROM changeset_files f
				JOIN contents c ON c.pool_id=f.pool_id AND c.content_id=f.content_id WHERE f.pool_id=$1 AND f.changeset_id=$2`,
				pool[:], p.Changeset[:]); err != nil {
				return err
			}
			for _, c := range found {
				// A token has this size: no other content is read.
				if c.Size == tokenSize {
					b, err := s.contentBytes(ctx, pool, c.ID)
					// content_bytes reports a missing or damaged file.
					if errors.Is(err, fs.ErrNotExist) || errors.Is(err, format.ErrDamaged) || err == nil && wholeContent.Match(b) {
						continue
					}
					if err != nil {
						return err
					}
				}
				sum.Faults++
				report(Fault{Rule: "erased_place", Object: [2]string{f.RemovalID.String(), "content " + c.ID.String()}})
			}
		}
	}
	return nil
}
