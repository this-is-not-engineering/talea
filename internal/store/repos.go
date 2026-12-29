package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The row writers of repositories, for repo_create and repo_fork. They run in
// the transaction of the caller, which has checked the names and the rights and
// writes the rules and events of the operation.

// InsertPool writes a new pool with its secret salt key.
func InsertPool(ctx context.Context, tx *sql.Tx) (format.RowID, error) {
	pool := newRowID()
	var key [32]byte
	rand.Read(key[:])
	_, err := tx.ExecContext(ctx, `INSERT INTO pools (pool_id, salt_key, created_at) VALUES ($1,$2,$3)`, pool[:], key[:], now())
	return pool, err
}

// RepoRow is a new repository.
type RepoRow struct {
	Pool          format.RowID
	Owner, Name   string
	Visibility    string
	DefaultBranch string
	ForkedFrom    format.RowID // zero: not a fork
	Server        format.RowID // its home; zero: nobody
}

// InsertRepo writes a repository and its home, with epoch 1. For repo_create
// the caller holds the row of the owner FOR KEY SHARE (ForkRepo does it itself).
func InsertRepo(ctx context.Context, tx *sql.Tx, r RepoRow) (format.RowID, error) {
	repo := newRowID()
	if _, err := tx.ExecContext(ctx, `INSERT INTO repos
		(repo_id, pool_id, owner, name, visibility, default_branch, forked_from, mode, move_no, event_no, event_shown, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'normal',0,0,0,$8)`,
		repo[:], r.Pool[:], r.Owner, r.Name, r.Visibility, r.DefaultBranch, orNull(r.ForkedFrom), now()); err != nil {
		return repo, err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO homes (repo_id, server_id, epoch, read_copies) VALUES ($1,$2,1,0)`,
		repo[:], orNull(r.Server))
	return repo, err
}

// ForkRepo is the storage part of repo_fork: a repository in the pool of the
// source, with copies of its refs and of reached, so that it reads what the
// refs reach. Drafts and uploads are not copied. r has the owner, name and home;
// the rest comes from the source.
func (s *Store) ForkRepo(ctx context.Context, tx *sql.Tx, c *access.Caller, source format.RowID, r RepoRow) (format.RowID, error) {
	var none format.RowID
	pool, err := poolOf(ctx, tx, source)
	if err != nil {
		return none, err
	}
	if err := s.db.LockPool(ctx, tx, pool); err != nil {
		return none, err
	}
	// Without the lock on the source, refs and reached could be of different
	// moments.
	read := `SELECT visibility, default_branch FROM repos WHERE repo_id=$1`
	if s.db.Postgres() {
		read += ` FOR SHARE`
	}
	r.Pool, r.ForkedFrom = pool, source
	if err := tx.QueryRowContext(ctx, read, source[:]).Scan(&r.Visibility, &r.DefaultBranch); err != nil {
		return none, err
	}
	// A rename of the owner must not pass between (access.md).
	owner := `SELECT 1 FROM principals WHERE name=$1 AND kind IN ('person','group') AND owner_id IS NULL`
	if s.db.Postgres() {
		owner += ` FOR KEY SHARE`
	}
	var one int
	if err := tx.QueryRowContext(ctx, owner, r.Owner).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return none, fmt.Errorf("%w: no such owner", access.ErrNotFound)
	} else if err != nil {
		return none, err
	}
	fork, err := InsertRepo(ctx, tx, r)
	if err != nil {
		return none, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO refs (repo_id, name, pool_id, changeset_id, tag_id, move_no)
		SELECT $1, name, pool_id, changeset_id, tag_id, row_number() OVER (ORDER BY name) FROM refs WHERE repo_id=$2`,
		fork[:], source[:]); err != nil {
		return none, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO ref_moves
		(repo_id, move_no, ref, new_id, new_tag_id, forced, principal_id, token_id, launched_by, via, created_at)
		SELECT repo_id, move_no, name, changeset_id, tag_id, 0, $2, $3, $4, 'fork', $5 FROM refs WHERE repo_id=$1`,
		fork[:], c.Principal[:], orNull(c.TokenID), orNull(c.Launcher), now())
	if err != nil {
		return none, err
	}
	moves, err := res.RowsAffected()
	if err != nil {
		return none, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repos SET move_no=$1 WHERE repo_id=$2`, moves, fork[:]); err != nil {
		return none, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO reached (repo_id, chain_id, depth) SELECT $1, chain_id, depth FROM reached WHERE repo_id=$2`,
		fork[:], source[:])
	if err != nil {
		return fork, err
	}
	return fork, forkObjects(ctx, tx, c, fork, source)
}
