package store

import (
	"context"
	"crypto/rand"
	"database/sql"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The row writers of repositories. The operations repo_create and repo_fork
// call them; they check names and rights and write rules and events.

// insertPool writes a new pool with its secret salt key.
func insertPool(ctx context.Context, tx *sql.Tx) (format.RowID, error) {
	pool := newRowID()
	var key [32]byte
	rand.Read(key[:])
	_, err := tx.ExecContext(ctx, `INSERT INTO pools (pool_id, salt_key, created_at) VALUES ($1,$2,$3)`, pool[:], key[:], now())
	return pool, err
}

type repoRow struct {
	pool          format.RowID
	owner, name   string
	visibility    string
	defaultBranch string
	forkedFrom    format.RowID // none: not a fork
	server        format.RowID // its home; none: nobody
}

// insertRepo writes a repository and its home, with epoch 1.
func insertRepo(ctx context.Context, tx *sql.Tx, r repoRow) (format.RowID, error) {
	repo := newRowID()
	if _, err := tx.ExecContext(ctx, `INSERT INTO repos
		(repo_id, pool_id, owner, name, visibility, default_branch, forked_from, mode, move_no, event_no, event_shown, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'normal',0,0,0,$8)`,
		repo[:], r.pool[:], r.owner, r.name, r.visibility, r.defaultBranch, orNull(r.forkedFrom), now()); err != nil {
		return repo, err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO homes (repo_id, server_id, epoch, read_copies) VALUES ($1,$2,1,0)`,
		repo[:], orNull(r.server))
	return repo, err
}

// forkRepo is the storage part of repo_fork: a repository in the pool of the
// source, with copies of its refs and of reached, so that it reads what the
// refs reach. Drafts and uploads are not copied.
func (s *Store) forkRepo(ctx context.Context, c *access.Caller, source format.RowID, owner, name string, server format.RowID) (format.RowID, error) {
	var fork format.RowID
	err := s.db.Retry(ctx, func() error {
		pool, err := poolOf(ctx, s.db.Read, source)
		if err != nil {
			return err
		}
		return s.db.Tx(ctx, func(tx *sql.Tx) error {
			if err := s.db.LockPool(ctx, tx, pool); err != nil {
				return err
			}
			// Without the lock on the source, refs and reached could be of
			// different moments.
			read := `SELECT visibility, default_branch FROM repos WHERE repo_id=$1`
			if s.db.Postgres() {
				read += ` FOR SHARE`
			}
			r := repoRow{pool: pool, owner: owner, name: name, forkedFrom: source, server: server}
			if err := tx.QueryRowContext(ctx, read, source[:]).Scan(&r.visibility, &r.defaultBranch); err != nil {
				return err
			}
			if fork, err = insertRepo(ctx, tx, r); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO refs (repo_id, name, pool_id, changeset_id, tag_id, move_no)
				SELECT $1, name, pool_id, changeset_id, tag_id, row_number() OVER (ORDER BY name) FROM refs WHERE repo_id=$2`,
				fork[:], source[:]); err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `INSERT INTO ref_moves
				(repo_id, move_no, ref, new_id, new_tag_id, forced, principal_id, token_id, launched_by, via, created_at)
				SELECT repo_id, move_no, name, changeset_id, tag_id, 0, $2, $3, $4, 'fork', $5 FROM refs WHERE repo_id=$1`,
				fork[:], c.Principal[:], orNull(c.TokenID), orNull(c.Launcher), now())
			if err != nil {
				return err
			}
			moves, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE repos SET move_no=$1 WHERE repo_id=$2`, moves, fork[:]); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO reached (repo_id, chain_id, depth) SELECT $1, chain_id, depth FROM reached WHERE repo_id=$2`,
				fork[:], source[:])
			return err
		})
	})
	return fork, err
}
