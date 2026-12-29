package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The queries for history, ancestry, blame and archive (reading.md). An id that
// they take comes from a walk down from a Readable, so the repository may show
// it.

// GraphRow is one changeset of the commit graph.
type GraphRow struct {
	ID               format.ID
	Time, Generation int64
	Parents          []format.ID // first parent first
}

// GraphRows reads the graph of a whole pool from one snapshot, parents before
// children.
func (s *Store) GraphRows(ctx context.Context, pool format.RowID) ([]GraphRow, error) {
	tx, err := s.db.Read.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return graphRows(ctx, tx,
		`SELECT changeset_id, committed_at, generation FROM changesets WHERE pool_id=$1 ORDER BY generation`,
		`SELECT changeset_id, parent_id FROM changeset_parents WHERE pool_id=$1 ORDER BY changeset_id, position`,
		pool[:])
}

// GraphRowsOf reads these changesets, at most 500, in no order. One that the
// pool does not have is left out.
func (s *Store) GraphRowsOf(ctx context.Context, pool format.RowID, ids []format.ID) ([]GraphRow, error) {
	args := []any{pool[:]}
	var list strings.Builder
	for i, id := range ids {
		if i > 0 {
			list.WriteByte(',')
		}
		fmt.Fprintf(&list, "$%d", i+2)
		args = append(args, id[:])
	}
	in := " WHERE pool_id=$1 AND changeset_id IN (" + list.String() + ")"
	return graphRows(ctx, s.db.Read, `SELECT changeset_id, committed_at, generation FROM changesets`+in,
		`SELECT changeset_id, parent_id FROM changeset_parents`+in+` ORDER BY changeset_id, position`, args...)
}

func graphRows(ctx context.Context, q querier, changesets, parents string, args ...any) ([]GraphRow, error) {
	var out []GraphRow
	at := map[format.ID]int{}
	if err := each(ctx, q, func(rows *sql.Rows) error {
		var g GraphRow
		var id []byte
		err := rows.Scan(&id, &g.Time, &g.Generation)
		if err == nil {
			g.ID = format.ID(id)
			at[g.ID] = len(out)
			out = append(out, g)
		}
		return err
	}, changesets, args...); err != nil {
		return nil, err
	}
	err := each(ctx, q, func(rows *sql.Rows) error {
		var id, parent []byte
		err := rows.Scan(&id, &parent)
		if i, ok := at[format.ID(id)]; err == nil && ok {
			out[i].Parents = append(out[i].Parents, format.ID(parent))
		}
		return err
	}, parents, args...)
	return out, err
}

// Ancestor is a changeset below r in the history. The caller found its id by a
// walk down from r, which is what makes it readable.
func (s *Store) Ancestor(ctx context.Context, r *Readable, id format.ID) (*Readable, error) {
	return s.load(ctx, &Repo{Access: access.Repo{ID: r.repo}, Pool: r.pool}, id)
}

// PathRow is one row of changeset_files.
type PathRow struct {
	Changeset format.ID
	format.Change
}

// pathRows reads the rows of a path and of what is below it: the byte after '/'
// is '0'. They are two selects, because with OR neither database takes
// changeset_files_by_path once the table has rows.
const pathRows = `SELECT changeset_id, path, mode, content_id, submodule_id FROM changeset_files WHERE pool_id = $1 AND path = $2
UNION ALL SELECT changeset_id, path, mode, content_id, submodule_id FROM changeset_files WHERE pool_id = $1 AND path >= $3 AND path < $4
LIMIT $5`

// PathRows gives every row of the pool for a path, a file or a directory, at
// most limit of them. They are only candidates: a row may be of another fork.
func (s *Store) PathRows(ctx context.Context, r *Readable, path []byte, limit int) ([]PathRow, error) {
	var out []PathRow
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var p PathRow
		var mode int64
		var changeset, content, submodule []byte
		if err := rows.Scan(&changeset, &p.Path, &mode, &content, &submodule); err != nil {
			return err
		}
		if len(out) == limit {
			return fmt.Errorf("%w: the path has too many changes, name a deeper path", format.ErrTooLarge)
		}
		p.Changeset, p.Mode = format.ID(changeset), format.Mode(mode)
		copy(p.Blob[:], content)
		copy(p.Link[:], submodule)
		out = append(out, p)
		return nil
	}, pathRows, r.pool[:], path, append(path[:len(path):len(path)], '/'), append(path[:len(path):len(path)], '0'), limit+1)
	return out, err
}

// Item is what a list of changesets shows of one.
type Item struct {
	Git         format.GitID
	CommittedAt int64
	By          string // "": no origin in this repository
	Tail        []byte // nil: a removal blocks the text
}

// Item reads one changeset below r.
func (s *Store) Item(ctx context.Context, r *Readable, id format.ID) (*Item, error) {
	i := &Item{}
	var git []byte
	// Only the origin of this repository: that of a fork must not show.
	err := s.db.Read.QueryRowContext(ctx, `SELECT c.git_id, c.committed_at, COALESCE(p.name,'') FROM changesets c
		LEFT JOIN origins o ON o.pool_id=c.pool_id AND o.changeset_id=c.changeset_id AND o.repo_id=$3
		LEFT JOIN principals p ON p.principal_id=o.principal_id
		WHERE c.pool_id=$1 AND c.changeset_id=$2`, r.pool[:], id[:], r.repo[:]).Scan(&git, &i.CommittedAt, &i.By)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noRevision()
	}
	if err != nil {
		return nil, err
	}
	i.Git = format.GitID(git)
	if i.Tail, err = s.ReadTail(ctx, r.repo, r.pool, id); errors.Is(err, ErrBlocked) {
		err = nil
	}
	return i, err
}

// RemovalNo is the number of finished removals of a repository: bytes of an old
// revision can change only when it grows.
func (s *Store) RemovalNo(ctx context.Context, repo format.RowID) (n int64, err error) {
	err = s.db.Read.QueryRowContext(ctx, `SELECT removal_no FROM repos WHERE repo_id=$1`, repo[:]).Scan(&n)
	return n, err
}
