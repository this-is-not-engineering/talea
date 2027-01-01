package store

// The steps of a removal that each repository takes at its home, and what every
// server drops afterwards (removal.md, "Step 4"; servers.md, "Homes").

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// stepJobs matches the keys of the steps of one removal. Each key is
// "removal_repo <removal> <repo> <step>".
func stepJobs(removal format.RowID) string { return "removal_repo " + removal.String() + " %" }

// addSteps gives each of these repositories the job of one step, which its home
// takes.
func (s *Store) addSteps(ctx context.Context, tx *sql.Tx, removal format.RowID, step string, repos []format.RowID) error {
	for _, repo := range repos {
		key := "removal_repo " + removal.String() + " " + repo.String() + " " + step
		if err := s.AddJob(ctx, tx, key, "removal_repo", repo, RemovalWork{Removal: removal, Step: step}, 0); err != nil {
			return err
		}
	}
	return nil
}

// dropSteps deletes the steps of a removal. One that runs writes nothing more:
// its job is gone.
func dropSteps(ctx context.Context, tx *sql.Tx, removal format.RowID) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE job_key LIKE $1`, stepJobs(removal))
	return err
}

// AddRemovalSteps adds the jobs of one step of a removal. With the step "purge"
// the removal remembers that they were added.
func (s *Store) AddRemovalSteps(ctx context.Context, id format.RowID, step string, repos []format.RowID) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		if step == "purge" {
			r, err := readRemoval(ctx, tx, id)
			if err != nil {
				return err
			}
			var p progress
			if len(r.position) > 0 {
				if err := json.Unmarshal(r.position, &p); err != nil {
					return err
				}
			}
			p.Purging = true
			b, err := json.Marshal(p)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE removals SET position=$1 WHERE removal_id=$2`, b, id[:]); err != nil {
				return err
			}
		}
		return s.addSteps(ctx, tx, id, step, repos)
	})
}

// stepWait is how long a step may be due, and without a worker, before
// removal_get says that it waits: longer than the takeover of a dead home.
const stepWait = 2 * time.Minute

// RemovalStepsLeft counts the steps of a removal that are not done.
func (s *Store) RemovalStepsLeft(ctx context.Context, id format.RowID) (left int, err error) {
	err = s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE job_key LIKE $1`, stepJobs(id)).Scan(&left)
	return left, err
}

// noteWaiting puts into the row, not into the database, that steps wait for a
// home. removal_get calls it: no job of a blocked removal runs that could.
func (s *Store) noteWaiting(ctx context.Context, tx *sql.Tx, r *removalRow) error {
	t, err := s.clock(ctx, tx)
	if err != nil {
		return err
	}
	live := t // a home whose lease ends after this lives
	if !s.db.Postgres() {
		live = math.MinInt64 // SQLite has one server, and its lease is never read
	}
	// At a home that lives, a step that is due only waits for its turn.
	var waiting int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs j WHERE j.job_key LIKE $1 AND j.run_after<$2 AND j.lease_until<$2
		AND NOT EXISTS (SELECT 1 FROM homes h JOIN servers v ON v.server_id=h.server_id WHERE h.repo_id=j.repo_id AND v.lease_until>$3)`,
		stepJobs(r.id), t-stepWait.Microseconds(), live).Scan(&waiting); err != nil {
		return err
	}
	if waiting > 0 {
		r.lastError = sql.NullString{Valid: true,
			String: fmt.Sprintf("the work on %d repositories waits for its home: is a server with free disk space running?", waiting)}
	}
	return nil
}

// RemovalOldIDs gives the git ids of the changesets and tags that the removal
// changes: a repository that it does not change opens only without them.
func (s *Store) RemovalOldIDs(ctx context.Context, id format.RowID) (old []format.GitID, err error) {
	r, err := readRemoval(ctx, s.db.Read, id)
	if err != nil {
		return nil, err
	}
	targets, _, err := s.targetSet(ctx, s.db.Read, id)
	if err != nil {
		return nil, err
	}
	g, err := s.graph(ctx, r.pool)
	if err != nil {
		return nil, err
	}
	tags, err := poolTags(ctx, s.db.Read, r.pool)
	if err != nil {
		return nil, err
	}
	changed, tagged, err := s.affected(ctx, r.pool, g, tags, targets)
	for c := range changed {
		old = append(old, g.nodes[c].git)
	}
	for t := range tagged {
		old = append(old, tags[t].git)
	}
	return old, err
}

// DropRemoved empties the caches of a pool after a removal, also one that another
// server ran: it looks for a removal number, or an end of a removal, that it has
// not seen. A server looks at its start and then once a minute.
//
// The number changes at the switch, and the files go only in the purge: a worker
// that asked before the switch can fill a cache in between. So it looks for the
// end too.
func (s *Store) DropRemoved(ctx context.Context) error {
	pools := map[format.RowID]bool{} // with something new
	seen := map[format.RowID]int64{} // of a repository or of a removal
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id, pool []byte
		var no int64
		err := rows.Scan(&id, &pool, &no)
		if err == nil {
			seen[format.RowID(id)] = no
			if no > s.removalsSeen[format.RowID(id)] {
				pools[format.RowID(pool)] = true
			}
		}
		return err
	}, `SELECT repo_id, pool_id, removal_no FROM repos WHERE removal_no>0
		UNION ALL SELECT removal_id, pool_id, finished_at FROM removals WHERE state='done'`)
	if err != nil {
		return err
	}
	if len(pools) > 0 {
		s.dropTrees()
	}
	if s.cache != nil {
		// Also the pool that is gone, with all its repositories: no number tells.
		dirs, err := os.ReadDir(filepath.Join(s.dir, "cache", "contents"))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, d := range dirs {
			var pool format.RowID
			if pool.UnmarshalText([]byte(d.Name())) != nil {
				continue
			}
			var n int
			if err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM pools WHERE pool_id=$1`, pool[:]).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				pools[pool] = true
			}
		}
		for pool := range pools {
			if err := s.cache.dropPool(pool); err != nil {
				return disk(err)
			}
		}
	} else if err := os.RemoveAll(filepath.Join(s.dir, "cache", "contents")); err != nil {
		// Left by a time with a bucket, and nothing else drops it.
		return disk(err)
	}
	s.removalsSeen = seen // only now: a failed pass is done again
	return nil
}
