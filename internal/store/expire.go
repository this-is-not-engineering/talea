package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"path"
	"slices"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// What expires, and the collector (storage.md, "Expiry and deletion").

const (
	expireBatch  = 100
	collectBatch = 200
	removalWait  = time.Minute // of a job "collect" for a pool with a removal
	unlinkBatch  = 1000
	fileKept     = 14 * 24 * time.Hour  // of a deleted content row
	strayKept    = 7 * 24 * time.Hour   // of a file without a row
	tokenKept    = 400 * 24 * time.Hour // of a token or key after its end (access.md)
)

// lockForCollect makes the collectors of a pool run one after the other. Two
// that each delete one of two children would else both leave the parent. Creates
// do not wait.
func (s *Store) lockForCollect(ctx context.Context, tx *sql.Tx, pool format.RowID) error {
	if !s.db.Postgres() {
		return nil // one writer
	}
	_, err := tx.ExecContext(ctx, `SELECT 1 FROM pools WHERE pool_id=$1 FOR NO KEY UPDATE`, pool[:])
	return err
}

// column reads one column of ids.
func column(ctx context.Context, q querier, stmt string, args ...any) ([]format.ID, error) {
	var out []format.ID
	err := each(ctx, q, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			out = append(out, format.ID(id))
		}
		return err
	}, stmt, args...)
	return out, err
}

func affected(ctx context.Context, tx *sql.Tx, stmt string, args ...any) (int64, error) {
	res, err := tx.ExecContext(ctx, stmt, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// collectWork is the payload of a job "collect".
type collectWork struct {
	Pool       format.RowID `json:"pool"`
	Changesets []format.ID  `json:"changesets,omitempty"`
	Contents   []format.ID  `json:"contents,omitempty"`
}

// unlinkWork is the payload of a job "unlink".
type unlinkWork struct {
	Pool  format.RowID `json:"pool"`
	Names []string     `json:"names"`
}

// collect deletes what nothing names any more, starting from these changesets
// and contents of a pool. Foreign keys guard it: a create that wins the race
// gives it an error, and the transaction runs again.
func (s *Store) collect(ctx context.Context, tx *sql.Tx, pool format.RowID, changesets, contents []format.ID) error {
	if err := s.lockForCollect(ctx, tx, pool); err != nil {
		return err
	}
	var trees []format.ID
	todo := slices.Clone(changesets)
	contents = slices.Clone(contents)
	for done := 0; len(todo) > 0; done++ {
		if done == collectBatch {
			err := s.AddJob(ctx, tx, "collect/"+newRowID().String(), "collect", format.RowID{},
				collectWork{Pool: pool, Changesets: todo}, 0)
			if err != nil {
				return err
			}
			break
		}
		id := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		var held [4][]format.ID
		for i, stmt := range []string{
			`SELECT parent_id FROM changeset_parents WHERE pool_id=$1 AND changeset_id=$2`,
			`SELECT tree_id FROM changeset_trees WHERE pool_id=$1 AND changeset_id=$2`,
			`SELECT content_id FROM changeset_files WHERE pool_id=$1 AND changeset_id=$2 AND content_id IS NOT NULL`,
			`SELECT tag_id FROM tags WHERE pool_id=$1 AND changeset_id=$2`,
		} {
			var err error
			if held[i], err = column(ctx, tx, stmt, pool[:], id[:]); err != nil {
				return err
			}
		}
		n, err := affected(ctx, tx, `DELETE FROM changesets WHERE pool_id=$1 AND changeset_id=$2
			AND NOT EXISTS (SELECT 1 FROM refs r WHERE r.pool_id=$1 AND r.changeset_id=$2)
			AND NOT EXISTS (SELECT 1 FROM drafts d WHERE d.pool_id=$1 AND d.changeset_id=$2)
			AND NOT EXISTS (SELECT 1 FROM changeset_parents p WHERE p.pool_id=$1 AND p.parent_id=$2)`, pool[:], id[:])
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		// erased has no foreign key: its rows go with their object.
		for _, object := range append(held[3], id) {
			if _, err := tx.ExecContext(ctx, `DELETE FROM erased WHERE pool_id=$1 AND object_id=$2`, pool[:], object[:]); err != nil {
				return err
			}
		}
		todo = append(todo, held[0]...)
		trees = append(trees, held[1]...)
		contents = append(contents, held[2]...)
	}

	for len(trees) > 0 {
		id := trees[len(trees)-1]
		trees = trees[:len(trees)-1]
		var base []byte
		err := tx.QueryRowContext(ctx, `DELETE FROM trees WHERE pool_id=$1 AND tree_id=$2
			AND NOT EXISTS (SELECT 1 FROM changeset_trees c WHERE c.pool_id=$1 AND c.tree_id=$2)
			AND NOT EXISTS (SELECT 1 FROM trees b WHERE b.pool_id=$1 AND b.base_id=$2)
			RETURNING base_id`, pool[:], id[:]).Scan(&base)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if base != nil {
			trees = append(trees, format.ID(base))
		}
	}

	// In order of id, like the inserts of a create.
	slices.SortFunc(contents, func(a, b format.ID) int { return bytes.Compare(a[:], b[:]) })
	var names []string
	for _, id := range slices.Compact(contents) {
		var name string
		err := tx.QueryRowContext(ctx, `DELETE FROM contents WHERE pool_id=$1 AND content_id=$2
			AND NOT EXISTS (SELECT 1 FROM changeset_files f WHERE f.pool_id=$1 AND f.content_id=$2)
			AND NOT EXISTS (SELECT 1 FROM uploads u WHERE u.pool_id=$1 AND u.content_id=$2)
			AND NOT EXISTS (SELECT 1 FROM lfs_objects l WHERE l.pool_id=$1 AND l.oid=$2)
			RETURNING file_name`, pool[:], id[:]).Scan(&name)
		switch {
		case err == nil:
			names = append(names, name)
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	for part := range slices.Chunk(names, unlinkBatch) {
		err := s.AddJob(ctx, tx, "unlink/"+newRowID().String(), "unlink", format.RowID{}, unlinkWork{pool, part}, fileKept)
		if err != nil {
			return err
		}
	}
	return nil
}

// collectJob runs one job "collect". Its row goes in the transaction of the
// work, and with the last one of a pool without repositories goes the pool.
// While the pool has a removal it waits, as Expire does: a changeset that it
// would take can have a new form that the removal has yet to switch to.
func (s *Store) collectJob(ctx context.Context, j *Job) (time.Duration, error) {
	var w collectWork
	if err := json.Unmarshal(j.Payload, &w); err != nil {
		return 0, err
	}
	removing := false
	err := j.hold(func(lease int64) error {
		return s.update(ctx, func(tx *sql.Tx) error {
			// The lock first: a removal cannot begin behind the question.
			if err := s.lockForCollect(ctx, tx, w.Pool); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM removals
				WHERE pool_id=$1 AND state IN ('blocked','running'))`, w.Pool[:]).Scan(&removing); err != nil || removing {
				return err
			}
			if err := s.collect(ctx, tx, w.Pool, w.Changesets, w.Contents); err != nil {
				return err
			}
			if err := leased(ctx, tx, `DELETE FROM jobs WHERE job_key=$1 AND lease_until=$2`, j.Key, lease); err != nil {
				return err
			}
			var used bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM repos WHERE pool_id=$1)
				OR EXISTS (SELECT 1 FROM jobs WHERE kind='collect' AND payload LIKE $2)`,
				w.Pool[:], `%"`+w.Pool.String()+`"%`).Scan(&used)
			if err != nil || used {
				return err
			}
			for _, stmt := range []string{
				`DELETE FROM git_trees WHERE pool_id=$1`,
				`DELETE FROM snapshots WHERE pool_id=$1`,
				`DELETE FROM pools WHERE pool_id=$1`,
			} {
				if _, err := tx.ExecContext(ctx, stmt, w.Pool[:]); err != nil {
					return err
				}
			}
			return nil
		})
	})
	if err != nil || removing {
		return removalWait, err
	}
	fault.Point("collect.committed")
	return Once, nil
}

// unlink deletes the files of one job "unlink". Names are never used again, so
// it can run twice.
func (s *Store) unlink(ctx context.Context, j *Job) error {
	var w unlinkWork
	if err := json.Unmarshal(j.Payload, &w); err != nil {
		return err
	}
	for i, name := range w.Names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if i == len(w.Names)/2 {
			fault.Point("unlink.half")
		}
		if err := s.deleteFile(ctx, w.Pool, name, false); err != nil {
			return err
		}
	}
	return nil
}

type expiredRow struct {
	repo, pool format.RowID
	id         format.ID
	principal  []byte // set for an upload
}

// A repository whose pool is being split is left alone (storage.md), and a pool
// with a removal, which has its drafts in the plan.
// The deletes ask again: the job can appear between the list and the delete.
func notSplit(table string) string {
	return ` AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.kind='split_pool' AND j.repo_id=` + table + `.repo_id)
		AND NOT EXISTS (SELECT 1 FROM removals r WHERE r.pool_id=` + table + `.pool_id AND r.state IN ('blocked','running'))`
}

// Expire deletes the drafts and uploads that have ended, at most 100 of each,
// and what only they named. It also deletes old tokens and keys. full tells that
// more may wait.
func (s *Store) Expire(ctx context.Context) (full bool, err error) {
	t, err := s.clock(ctx, s.db.Read)
	if err != nil {
		return false, err
	}
	var rows []expiredRow
	drafts, uploads := 0, 0
	err = each(ctx, s.db.Read, func(r *sql.Rows) error {
		var repo, pool, id []byte
		err := r.Scan(&repo, &id, &pool)
		if err == nil {
			drafts++
			rows = append(rows, expiredRow{repo: format.RowID(repo), pool: format.RowID(pool), id: format.ID(id)})
		}
		return err
	}, `SELECT repo_id, changeset_id, pool_id FROM drafts d WHERE expires_at<=$1`+notSplit("d")+` ORDER BY expires_at LIMIT $2`, t, expireBatch)
	if err != nil {
		return false, err
	}
	err = each(ctx, s.db.Read, func(r *sql.Rows) error {
		var repo, pool, id, principal []byte
		err := r.Scan(&repo, &id, &principal, &pool)
		if err == nil {
			uploads++
			rows = append(rows, expiredRow{repo: format.RowID(repo), pool: format.RowID(pool), id: format.ID(id), principal: principal})
		}
		return err
	}, `SELECT repo_id, content_id, principal_id, pool_id FROM uploads d WHERE expires_at<=$1`+notSplit("d")+` ORDER BY expires_at LIMIT $2`, t, expireBatch)
	if err != nil {
		return false, err
	}

	// One row that fails must not keep all the others.
	var failed []error
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := s.update(ctx, func(tx *sql.Tx) error { return s.expireRow(ctx, tx, row, t) }); err != nil {
			failed = append(failed, err)
			continue
		}
		fault.Point("collect.committed")
	}
	old := t - tokenKept.Microseconds()
	failed = append(failed, s.update(ctx, func(tx *sql.Tx) error {
		// A token that is a parent stays until its children are gone.
		if _, err := tx.ExecContext(ctx, `DELETE FROM tokens WHERE expires_at<$1
			AND NOT EXISTS (SELECT 1 FROM tokens c WHERE c.parent_id=tokens.token_id)`, old); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM ssh_keys WHERE expires_at<$1`, old)
		return err
	}))
	failed = append(failed, s.emptyOutput(ctx), s.expireObjects(ctx, t))
	return drafts == expireBatch || uploads == expireBatch, errors.Join(failed...)
}

// expireRow deletes one draft or upload, if it has still ended, and collects
// what it named.
func (s *Store) expireRow(ctx context.Context, tx *sql.Tx, row expiredRow, t int64) error {
	if err := s.lockForCollect(ctx, tx, row.pool); err != nil {
		return err
	}
	if row.principal != nil {
		// With the pool: after a split the row is in another one, and waits for the next run.
		n, err := affected(ctx, tx, `DELETE FROM uploads WHERE repo_id=$1 AND content_id=$2 AND principal_id=$3 AND expires_at<=$4 AND pool_id=$5`+notSplit("uploads"),
			row.repo[:], row.id[:], row.principal, t, row.pool[:])
		if err != nil || n == 0 {
			return err
		}
		return s.collect(ctx, tx, row.pool, nil, []format.ID{row.id})
	}
	n, err := affected(ctx, tx, `DELETE FROM drafts WHERE repo_id=$1 AND changeset_id=$2 AND expires_at<=$3 AND pool_id=$4`+notSplit("drafts"),
		row.repo[:], row.id[:], t, row.pool[:])
	if err != nil || n == 0 {
		return err
	}
	db.Changesets.Add(1, "expired")
	// The checks of a changeset that no ref reaches go with its draft.
	if _, err := tx.ExecContext(ctx, `DELETE FROM checks WHERE repo_id=$1 AND changeset_id=$2 AND NOT EXISTS (
		SELECT 1 FROM changesets c CROSS JOIN reached h
		WHERE c.pool_id=$3 AND c.changeset_id=$2 AND h.repo_id=$1 AND h.chain_id=c.chain_id AND h.depth>=c.depth)`,
		row.repo[:], row.id[:], row.pool[:]); err != nil {
		return err
	}
	return s.collect(ctx, tx, row.pool, []format.ID{row.id}, nil)
}

// stray is a content file that no row and no waiting job "unlink" names.
type stray struct {
	pool, name string // name is below the directory of the pool
	old        bool   // so old that the sweep takes it
	unlinked   bool   // a job unlink names it, and keeps it until it runs
}

// strays lists them without those that a job unlink keeps.
func (s *Store) strays(ctx context.Context) ([]stray, error) {
	found, err := s.rowless(ctx)
	return slices.DeleteFunc(found, func(f stray) bool { return f.unlinked }), err
}

// rowless lists every content file without a row. It reads contents first and
// jobs second: the collector moves a name from the one to the other in one
// transaction.
func (s *Store) rowless(ctx context.Context) ([]stray, error) {
	var found []stray
	err := s.objects().List(ctx, "contents/", func(object string, _ int64, modified time.Time) error {
		poolName, name, _ := strings.Cut(strings.TrimPrefix(object, "contents/"), "/")
		var pool format.RowID
		var id format.ID
		_, file, _ := strings.Cut(name, "/")
		hexID, _, _ := strings.Cut(file, ".")
		if pool.UnmarshalText([]byte(poolName)) == nil && id.UnmarshalText([]byte(hexID)) == nil {
			has, err := named(ctx, s.db.Read, &Content{ID: id, pool: pool, name: name})
			if err != nil || has {
				return err
			}
		}
		found = append(found, stray{pool: poolName, name: name, old: time.Since(modified) > strayKept})
		return nil
	})
	if err != nil || len(found) == 0 {
		return nil, err
	}
	kept := map[string]bool{}
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var payload string
		var w unlinkWork
		err := rows.Scan(&payload)
		if err == nil {
			err = json.Unmarshal([]byte(payload), &w)
		}
		for _, name := range w.Names {
			kept[w.Pool.String()+"/"+name] = true
		}
		return err
	}, `SELECT payload FROM jobs WHERE kind='unlink'`)
	if err != nil {
		return nil, err
	}
	for i := range found {
		found[i].unlinked = kept[found[i].pool+"/"+found[i].name]
	}
	return found, nil
}

// Sweep deletes the content files that have had no row for 7 days: those that a
// crash left between a file and its row (servers.md, job objects_sweep).
func (s *Store) Sweep(ctx context.Context) error {
	found, err := s.strays(ctx)
	if err != nil {
		return err
	}
	for _, f := range found {
		if !f.old {
			continue
		}
		if err := s.objects().Delete(ctx, path.Join("contents", f.pool, f.name), false); err != nil {
			return err
		}
	}
	return s.sweepSnapshots(ctx)
}
