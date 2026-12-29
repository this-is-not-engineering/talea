package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// The rows that ask for the job repack of a git copy (servers.md, "Repack and
// prune"). The job itself is in gitcopy.

// RepackJobKey is the key of the job of a repository.
func RepackJobKey(repo format.RowID) string { return "repack/" + repo.String() }

// RepackWeekly adds the job of a repository, a week from now, if it is not there.
func (s *Store) RepackWeekly(ctx context.Context, repo format.RowID) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		return s.AddJob(ctx, tx, RepackJobKey(repo), "repack", repo, struct{}{}, 7*24*time.Hour)
	})
}

// RepackDue makes the job of a repository due now.
func (s *Store) RepackDue(ctx context.Context, repo format.RowID) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		return s.due(ctx, tx, RepackJobKey(repo), "repack", repo, 0)
	})
}

// due adds a job, or brings the one with this key forward to this time. One that
// runs now runs again (RunJob keeps a time that was set during the run).
func (s *Store) due(ctx context.Context, tx *sql.Tx, key, kind string, repo format.RowID, after time.Duration) error {
	if err := s.AddJob(ctx, tx, key, kind, repo, struct{}{}, after); err != nil {
		return err
	}
	t, err := s.clock(ctx, tx)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE jobs SET run_after=$1 WHERE job_key=$2 AND (run_after > $1 OR lease_until > $3)`,
		t+after.Microseconds(), key, t)
	return err
}
