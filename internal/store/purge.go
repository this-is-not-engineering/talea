package store

// The job purge_repo (storage.md, "Expiry and deletion"): 30 days after
// repo_delete the rows of a repository go.

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

const (
	purgeBatch = 10_000
	purgeWait  = time.Hour // for a removal, a split or an unborrow to end
)

type purgeState int

const (
	purgeMore purgeState = iota // a batch went
	purgeDone                   // the repository has no rows any more
	purgeStop                   // it is not deleted
	purgeLater
)

// PurgeRepo runs one job purge_repo. gone: the repository is purged and the
// caller deletes its git copy. else again is what RunJob wants.
func (s *Store) PurgeRepo(ctx context.Context, j *Job) (gone bool, again time.Duration, err error) {
	for {
		state, err := s.purgeStep(ctx, j, purgeBatch)
		switch {
		case err != nil:
			return false, 0, err
		case state == purgeLater:
			return false, purgeWait, nil
		case state != purgeMore:
			return state == purgeDone, Once, nil
		}
	}
}

// purgeStep does one transaction of the purge.
func (s *Store) purgeStep(ctx context.Context, j *Job, batch int) (state purgeState, err error) {
	repo := j.Repo
	err = j.hold(func(lease int64) error {
		return s.update(ctx, func(tx *sql.Tx) error {
			// The lease proves that no repo_restore took the job away.
			if err := leased(ctx, tx, `UPDATE jobs SET lease_until=lease_until WHERE job_key=$1 AND lease_until=$2`,
				j.Key, lease); err != nil {
				return err
			}
			var pool []byte
			err := tx.QueryRowContext(ctx, `SELECT pool_id FROM repos WHERE repo_id=$1`, repo[:]).Scan(&pool)
			if errors.Is(err, sql.ErrNoRows) {
				state = purgeStop
				return nil
			}
			if err != nil {
				return err
			}
			// The pool before the repository, as everywhere.
			if err := s.lockForCollect(ctx, tx, format.RowID(pool)); err != nil {
				return err
			}
			read := `SELECT mode, visibility FROM repos WHERE repo_id=$1`
			if s.db.Postgres() {
				read += ` FOR UPDATE`
			}
			var mode, visibility string
			if err := tx.QueryRowContext(ctx, read, repo[:]).Scan(&mode, &visibility); err != nil {
				return err
			}
			if mode != "deleted" && mode != "purging" {
				state = purgeStop
				return nil
			}
			var holds int
			if err := tx.QueryRowContext(ctx, `SELECT
				(SELECT count(*) FROM removals r WHERE r.state IN ('blocked','running') AND (r.repo_id=$1
				   OR EXISTS (SELECT 1 FROM removal_repos x WHERE x.removal_id=r.removal_id AND x.repo_id=$1)))
				+ (SELECT count(*) FROM jobs WHERE repo_id=$1 AND kind IN ('split_pool','unborrow'))`,
				repo[:]).Scan(&holds); err != nil {
				return err
			}
			if holds > 0 {
				state = purgeLater
				return nil
			}
			if _, err := tx.ExecContext(ctx, `UPDATE repos SET mode='purging' WHERE repo_id=$1`, repo[:]); err != nil {
				return err
			}
			// events and landed name rows of ref_moves. The lowest numbers go
			// first, so that the rules about gaps hold between two batches.
			for _, del := range []string{
				`DELETE FROM events WHERE repo_id=$1 AND event_no IN
					(SELECT event_no FROM events WHERE repo_id=$1 ORDER BY event_no LIMIT $2)`,
				`DELETE FROM checks WHERE repo_id=$1 AND (changeset_id, name) IN
					(SELECT changeset_id, name FROM checks WHERE repo_id=$1 LIMIT $2)`,
				`DELETE FROM landed WHERE repo_id=$1 AND (ref, source_id) IN
					(SELECT ref, source_id FROM landed WHERE repo_id=$1 LIMIT $2)`,
				`DELETE FROM ref_moves WHERE repo_id=$1 AND move_no IN
					(SELECT move_no FROM ref_moves WHERE repo_id=$1 ORDER BY move_no LIMIT $2)`,
			} {
				n, err := affected(ctx, tx, del, repo[:], batch)
				if err != nil || n > 0 {
					state = purgeMore
					return err
				}
			}
			state = purgeDone
			return s.purgeLast(ctx, tx, repo, format.RowID(pool), visibility)
		})
	})
	return state, err
}

// purgeLast deletes what is left, the repository row too, and leaves the
// changesets and contents to a job collect.
func (s *Store) purgeLast(ctx context.Context, tx *sql.Tx, repo, pool format.RowID, visibility string) error {
	w := collectWork{Pool: pool}
	var err error
	if w.Changesets, err = column(ctx, tx, `SELECT changeset_id FROM refs WHERE repo_id=$1
		UNION SELECT changeset_id FROM drafts WHERE repo_id=$1`, repo[:]); err != nil {
		return err
	}
	if w.Contents, err = column(ctx, tx, `SELECT content_id FROM uploads WHERE repo_id=$1
		UNION SELECT oid FROM lfs_objects WHERE repo_id=$1`, repo[:]); err != nil {
		return err
	}
	if err := s.AddJob(ctx, tx, "collect/"+newRowID().String(), "collect", format.RowID{}, w, 0); err != nil {
		return err
	}
	// Everyone could read a public source, so its forks lose nothing with the link.
	if visibility == "public" {
		if _, err := tx.ExecContext(ctx, `UPDATE repos SET forked_from=NULL WHERE forked_from=$1`, repo[:]); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM grants WHERE scope=$1`, "repo:"+repo.String()); err != nil {
		return err
	}
	// homes and copies go with repos. A job of these kinds would wait for a home
	// for ever.
	for _, del := range []string{
		`DELETE FROM jobs WHERE repo_id=$1 AND kind IN ('import','follow','follow_switch','mirror','snapshot',
			'repack','base','unborrow','git_copy','purge_repo','removal_repo')`,
		`DELETE FROM refs WHERE repo_id=$1`,
		`DELETE FROM reached WHERE repo_id=$1`,
		`DELETE FROM drafts WHERE repo_id=$1`,
		`DELETE FROM uploads WHERE repo_id=$1`,
		`DELETE FROM lfs_objects WHERE repo_id=$1`,
		`DELETE FROM change_versions WHERE repo_id=$1`,
		`DELETE FROM changes WHERE repo_id=$1`,
		// A resolved merge that another repository got from here stays known,
		// or land there would answer "already" for a source without its work.
		`INSERT INTO rewrites (repo_id, changeset_id, from_id, pool_id, how, onto_id, principal_id, merged_files, resolved_files, created_at)
			SELECT k.repo_id, w.changeset_id, w.from_id, w.pool_id, w.how, w.onto_id, w.principal_id, w.merged_files, w.resolved_files, w.created_at
			FROM rewrites w JOIN changesets c ON c.pool_id=w.pool_id AND c.changeset_id=w.changeset_id
			JOIN repos k ON k.pool_id=w.pool_id AND k.repo_id<>w.repo_id
			WHERE w.repo_id=$1 AND w.how='merge' AND w.resolved_files>0
			  AND (EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=k.repo_id AND h.chain_id=c.chain_id AND h.depth>=c.depth)
			    OR EXISTS (SELECT 1 FROM drafts d WHERE d.repo_id=k.repo_id AND d.changeset_id=w.changeset_id))
			ON CONFLICT (pool_id, changeset_id, repo_id, from_id) DO NOTHING`,
		`DELETE FROM rewrites WHERE repo_id=$1`,
		`DELETE FROM follows WHERE repo_id=$1`,
		`DELETE FROM imports WHERE repo_id=$1`,
		`DELETE FROM ref_rules WHERE repo_id=$1`,
		`DELETE FROM path_rules WHERE repo_id=$1`,
		`DELETE FROM snapshots WHERE repo_id=$1 AND kind='copy'`,
		`DELETE FROM repos WHERE repo_id=$1`,
	} {
		if _, err := tx.ExecContext(ctx, del, repo[:]); err != nil {
			return err
		}
	}
	return nil
}
