package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// Repo is a repository as the operations on it need it.
type Repo struct {
	Access        access.Repo // id, owner, visibility and fork source, for access.May
	Pool          format.RowID
	Name          string // owner/name
	DefaultBranch string
	Mode          string
}

const selectRepo = `SELECT r.repo_id, r.pool_id, p.principal_id, r.owner, r.name, r.visibility, r.default_branch, r.mode,
  r.forked_from, r.created_at, r.event_shown
  FROM repos r JOIN principals p ON p.name=r.owner AND p.kind IN ('person','group') `

type repoRow struct {
	Repo
	createdAt, eventShown int64
}

func scanRepo(rows interface{ Scan(...any) error }) (repoRow, error) {
	var r repoRow
	var id, pool, owner, forked []byte
	var ownerName, name string
	if err := rows.Scan(&id, &pool, &owner, &ownerName, &name, &r.Access.Visibility, &r.DefaultBranch, &r.Mode,
		&forked, &r.createdAt, &r.eventShown); err != nil {
		return r, err
	}
	r.Access.ID, r.Access.Owner, r.Pool = format.RowID(id), format.RowID(owner), format.RowID(pool)
	if forked != nil {
		source := format.RowID(forked)
		r.Access.ForkedFrom = &source
	}
	r.Name = ownerName + "/" + name
	return r, nil
}

// The same text for "unknown" and "not yours", as in access.
func noRepo() error { return fmt.Errorf("%w: no such repository", access.ErrNotFound) }

// isText keeps NUL and bad UTF-8 away from the database: PostgreSQL refuses both.
func isText(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

// findRepo takes owner/name or the id of a repository, in any mode.
func findRepo(ctx context.Context, q querier, name string) (repoRow, error) {
	var r repoRow
	var row *sql.Row
	if owner, repo, ok := strings.Cut(strings.ToLower(name), "/"); ok {
		if !isText(name) {
			return r, noRepo()
		}
		row = q.QueryRowContext(ctx, selectRepo+`WHERE r.owner=$1 AND r.name=$2`, owner, repo)
	} else {
		var id format.RowID
		if id.UnmarshalText([]byte(name)) != nil {
			return r, noRepo()
		}
		row = q.QueryRowContext(ctx, selectRepo+`WHERE r.repo_id=$1`, id[:])
	}
	r, err := scanRepo(row)
	if errors.Is(err, sql.ErrNoRows) {
		return r, noRepo()
	}
	return r, err
}

// FindRepo takes owner/name or the id of a repository. A deleted one is not
// found. It checks no right: the caller does that in the same transaction, or
// uses OpenRepo.
func FindRepo(ctx context.Context, tx *sql.Tx, name string) (*Repo, error) {
	r, err := findRepo(ctx, tx, name)
	if err != nil {
		return nil, err
	}
	if r.Mode == "deleted" || r.Mode == "purging" {
		return nil, noRepo()
	}
	return &r.Repo, nil
}

// FindCopied is FindRepo for the git copy: a deleted repository keeps its copy
// up to date, so that its events are shown.
func FindCopied(ctx context.Context, tx *sql.Tx, id format.RowID) (*Repo, error) {
	r, err := findRepo(ctx, tx, id.String())
	if err == nil && r.Mode == "purging" {
		err = noRepo()
	}
	if err != nil {
		return nil, err
	}
	return &r.Repo, nil
}

// view runs fn in a transaction that only reads.
func (s *Store) view(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.db.Retry(ctx, func() error {
		tx, err := s.db.Read.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return fn(tx)
	})
}

// OpenRepo finds a repository and checks that c has the right on it: the start
// of each operation on a repository.
func (s *Store) OpenRepo(ctx context.Context, c *access.Caller, name, right string) (*Repo, error) {
	var out *Repo
	err := s.view(ctx, func(tx *sql.Tx) (err error) {
		if out, err = FindRepo(ctx, tx, name); err != nil {
			return err
		}
		return access.Require(ctx, tx, c, access.Ask{Right: right}, &out.Access, out.Name)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
