package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The queries of combine (merging.md). An id that they take comes from a walk
// down from a Readable, so the repository may show it.

// RepoByID is the repository with this id, for a caller that has checked its
// right.
func (s *Store) RepoByID(ctx context.Context, id format.RowID) (out *Repo, err error) {
	err = s.view(ctx, func(tx *sql.Tx) error {
		out, err = FindRepo(ctx, tx, id.String())
		return err
	})
	return out, err
}

// Refused gives the paths that c may not write in the repository.
func (s *Store) Refused(ctx context.Context, c *access.Caller, repo format.RowID, paths [][]byte) (out [][]byte, err error) {
	err = s.view(ctx, func(tx *sql.Tx) error {
		out = nil
		r, err := FindRepo(ctx, tx, repo.String())
		if err != nil {
			return err
		}
		for _, p := range paths {
			answer, err := access.May(ctx, tx, c, access.Ask{Right: "write", Path: &p}, &r.Access)
			if err != nil {
				return err
			}
			if answer != access.Yes {
				out = append(out, p)
			}
		}
		return nil
	})
	return out, err
}

// SealedID is the id that c has in a pool: what StoreChangeset will give it.
func (s *Store) SealedID(ctx context.Context, pool format.RowID, c *format.Changeset) (format.ID, error) {
	var key []byte
	if err := s.db.Read.QueryRowContext(ctx, `SELECT salt_key FROM pools WHERE pool_id=$1`, pool[:]).Scan(&key); err != nil {
		return format.ID{}, err
	}
	proof, err := c.Seal(key)
	if err != nil {
		return format.ID{}, err
	}
	return proof.ID(), nil
}

// Blob gives what a tree entry needs of a content of the pool.
func (s *Store) Blob(ctx context.Context, pool format.RowID, id format.ID) (format.Blob, error) {
	var git []byte
	var size int64
	err := s.db.Read.QueryRowContext(ctx, `SELECT git_id, size FROM contents WHERE pool_id=$1 AND content_id=$2`,
		pool[:], id[:]).Scan(&git, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return format.Blob{}, fmt.Errorf("%w: no such content", access.ErrNotFound)
	}
	if err != nil {
		return format.Blob{}, err
	}
	return format.Blob{Git: format.GitID(git), Size: uint64(size)}, nil
}

// LandedAs is the changeset as which source landed on a branch; zero: it did
// not.
func (s *Store) LandedAs(ctx context.Context, repo format.RowID, ref string, source format.ID) (format.ID, error) {
	var landed []byte
	err := s.db.Read.QueryRowContext(ctx, `SELECT landed_id FROM landed WHERE repo_id=$1 AND ref=$2 AND source_id=$3`,
		repo[:], ref, source[:]).Scan(&landed)
	if errors.Is(err, sql.ErrNoRows) {
		return format.ID{}, nil
	}
	if err != nil {
		return format.ID{}, err
	}
	return format.ID(landed), nil
}

// ResolvedMerge gives a merge with a resolution that tip contains and that
// brought source in; zero: there is none. tip then contains source, but not
// necessarily its work (merging.md, "Security"). A source on the first-parent
// chain of tip was put there as it is.
func (s *Store) ResolvedMerge(ctx context.Context, pool format.RowID, tip, source format.ID) (found format.ID, err error) {
	err = s.view(ctx, func(tx *sql.Tx) error {
		if err := s.fixJoins(ctx, tx); err != nil {
			return err
		}
		at, err := positionOf(ctx, tx, pool, source)
		if err != nil {
			return err
		}
		top, err := positionOf(ctx, tx, pool, tip)
		if err != nil {
			return err
		}
		if on, err := onFirstParents(ctx, tx, pool, at, top); on || err != nil {
			return err
		}
		type merge struct{ id, from, onto format.ID }
		var merges []merge
		// shortcut: every resolved merge of the pool is asked in turn; keep
		// an index of them when that is too slow.
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var id, from, onto []byte
			err := rows.Scan(&id, &from, &onto)
			if err == nil {
				merges = append(merges, merge{format.ID(id), format.ID(from), format.ID(onto)})
			}
			return err
		}, `SELECT changeset_id, from_id, onto_id FROM rewrites WHERE pool_id=$1 AND how='merge' AND resolved_files>0`,
			pool[:]); err != nil {
			return err
		}
		for _, m := range merges {
			// What onto had already was not up to the resolution.
			brought, err := contains(ctx, tx, pool, m.from, source)
			if err != nil {
				return err
			}
			if !brought {
				continue
			}
			had, err := contains(ctx, tx, pool, m.onto, source)
			if err != nil {
				return err
			}
			if had {
				continue
			}
			if on, err := contains(ctx, tx, pool, tip, m.id); err != nil || on {
				if on {
					found = m.id
				}
				return err
			}
		}
		return nil
	})
	return found, err
}

// Rewrite is what the server made a new changeset from: its rows of rewrites.
type Rewrite struct {
	From             []format.ID // the sources
	How              string
	Onto             format.ID // the changeset that the call named as the target
	Merged, Resolved int
	// Lost are those of From whose work the result does not keep: their rows
	// count as resolved, so that land does not follow them.
	Lost []format.ID
}

func insertRewrite(ctx context.Context, tx *sql.Tx, in NewChangeset, pool format.RowID, id format.ID) error {
	r := in.Rewrite
	if r == nil {
		return nil
	}
	for _, from := range r.From {
		if from == id {
			continue
		}
		resolved := r.Resolved
		if slices.Contains(r.Lost, from) {
			resolved = max(resolved, 1)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO rewrites (repo_id, changeset_id, from_id, pool_id, how, onto_id,
			principal_id, merged_files, resolved_files, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			ON CONFLICT (pool_id, changeset_id, repo_id, from_id) DO NOTHING`,
			in.Repo[:], id[:], from[:], pool[:], r.How, r.Onto[:], in.Caller.Principal[:], r.Merged, resolved, now()); err != nil {
			return err
		}
	}
	return nil
}
