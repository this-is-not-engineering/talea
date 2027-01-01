// Package store holds the native store: contents, changesets, trees, what each
// repository may read of them, and the rules about these rows.
// docs/design/storage.md is the specification. Only this package names the
// tables of the native store.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// Store is the native store of one server.
type Store struct {
	db  *db.DB
	dir string // data_dir

	bucket *Bucket       // nil: the files that never change are below dir
	cache  *contentCache // of the bucket

	objectsSwept atomic.Int64 // when expireObjects last ran, in microseconds

	durable sync.Map // directories whose own entry is on disk

	mu        sync.Mutex // guards the three below, and sending
	trees     map[treeKey]*format.Node
	treeBytes int
	treeDrops int               // how often the trees were emptied
	sending   map[*serving]bool // guarded by mu

	events hub // the calls that wait for events

	// The removal numbers and ends that DropRemoved saw; only it uses them.
	removalsSeen map[format.RowID]int64
}

// New gives the store of a migrated database. Content files go below dataDir,
// which exists.
func New(d *db.DB, dataDir string) *Store {
	return &Store{db: d, dir: filepath.Clean(dataDir), trees: map[treeKey]*format.Node{}}
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// each calls scan for every row. It closes the rows before it returns, because a
// transaction of PostgreSQL runs one statement at a time.
func each(ctx context.Context, q querier, scan func(*sql.Rows) error, stmt string, args ...any) error {
	rows, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func now() int64 { return time.Now().UnixMicro() }

func newRowID() (id format.RowID) {
	rand.Read(id[:])
	return id
}

// orNull is NULL for the id that stands for none.
func orNull(id format.RowID) any {
	if id == (format.RowID{}) {
		return nil
	}
	return id[:]
}

// poolOf is the pool that holds the objects of a repository.
func poolOf(ctx context.Context, q querier, repo format.RowID) (format.RowID, error) {
	var b []byte
	err := q.QueryRowContext(ctx, `SELECT pool_id FROM repos WHERE repo_id = $1`, repo[:]).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return format.RowID{}, fmt.Errorf("%w: no such repository", access.ErrNotFound)
	}
	if err != nil {
		return format.RowID{}, err
	}
	return format.RowID(b), nil
}

const readableChangeset = `SELECT 1 FROM changesets c WHERE c.pool_id=$1 AND c.changeset_id=$2 AND (
  EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=$3 AND h.chain_id=c.chain_id AND h.depth>=c.depth)
  OR EXISTS (SELECT 1 FROM drafts d WHERE d.repo_id=$3 AND d.changeset_id=c.changeset_id AND d.expires_at>$4))`

// A tag is readable if a ref of the repository names it or a tag above it.
const readableTag = `WITH RECURSIVE t(tag_id) AS (
    SELECT tag_id FROM tags WHERE pool_id=$1 AND tag_id=$2
    UNION SELECT g.tag_id FROM t CROSS JOIN tags g WHERE g.pool_id=$1 AND g.target_tag_id=t.tag_id)
  SELECT 1 FROM t CROSS JOIN refs r WHERE r.pool_id=$1 AND r.tag_id=t.tag_id AND r.repo_id=$3 LIMIT 1`

func readable(ctx context.Context, q querier, pool, repo format.RowID, id format.ID) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, readableChangeset, pool[:], id[:], repo[:], now()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		err = q.QueryRowContext(ctx, readableTag, pool[:], id[:], repo[:]).Scan(&one)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Readable answers for each id of a changeset or tag. All other parts ask here,
// never the pool. A repository that does not exist reads nothing.
func (s *Store) Readable(ctx context.Context, repo format.RowID, ids []format.ID) ([]bool, error) {
	out := make([]bool, len(ids))
	pool, err := poolOf(ctx, s.db.Read, repo)
	if errors.Is(err, access.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		if out[i], err = readable(ctx, s.db.Read, pool, repo, id); err != nil {
			return nil, err
		}
	}
	return out, nil
}
