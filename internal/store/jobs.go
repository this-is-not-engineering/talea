package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The table jobs is the only scheduler (storage.md, "Jobs"). The server has the
// loop: it takes a job, runs it and repeats. The lease is the proof of who has a
// job, and a job must be safe to run twice.

// Only the tests change them.
var (
	leaseLife  = 5 * time.Minute
	renewEvery = time.Minute
)

// Once is the answer of a job that runs one time and then goes away.
const Once time.Duration = -1

// StoreJobs are the kinds that Work runs.
var StoreJobs = []string{"expire", "collect", "unlink", "objects_sweep", "verify_rows", "events_expire", "split_pool", wipeKind}

var errLease = errors.New("store: another worker has the job")

// Job is one job that this worker has.
type Job struct {
	Key, Kind string
	Repo      format.RowID // zero: none
	Payload   []byte
	Attempts  int64

	started int64
	mu      sync.Mutex // held by every statement that uses lease
	lease   int64
}

// hold gives f the lease_until that this worker wrote last. It is not renewed
// while f runs.
func (j *Job) hold(f func(lease int64) error) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return f(j.lease)
}

// clock is the time of jobs and expiry: on PostgreSQL that of the database
// (servers.md).
func (s *Store) clock(ctx context.Context, q querier) (int64, error) {
	if !s.db.Postgres() {
		return now(), nil
	}
	var t int64
	err := q.QueryRowContext(ctx, `SELECT (extract(epoch FROM clock_timestamp()) * 1000000)::bigint`).Scan(&t)
	return t, err
}

// fence is the key of the context of a job of a removal. Its value is the job.
type fence struct{}

var fencedKinds = []string{"removal_scan", "removal_run", "removal_repo"}

// update runs f in one write transaction, again after a lost race. In the work of
// a job of a removal the transaction commits only while this worker has the job:
// one that lost it, also by a change of home, writes nothing (removal.md).
func (s *Store) update(ctx context.Context, f func(tx *sql.Tx) error) error {
	j, _ := ctx.Value(fence{}).(*Job)
	if j == nil {
		return s.db.Retry(ctx, func() error { return s.db.Tx(ctx, f) })
	}
	fenced := func(hold func(func(lease int64) error) error) error {
		return s.db.Retry(ctx, func() error {
			return s.db.Tx(ctx, func(tx *sql.Tx) error {
				if err := f(tx); err != nil {
					return err
				}
				return hold(func(lease int64) error {
					return leased(ctx, tx, `UPDATE jobs SET lease_until=lease_until WHERE job_key=$1 AND lease_until=$2`, j.Key, lease)
				})
			})
		})
	}
	// Only for the last statement: the renewal goes on beside a long f, or the
	// next server would take the job and do no better.
	if s.db.Postgres() {
		return fenced(j.hold)
	}
	// The job before the transaction: renew has it too while it waits for the
	// one writer of SQLite.
	// shortcut: on SQLite the lease is not renewed while f runs; only the one
	// server that uses the file can take the job then.
	return j.hold(func(lease int64) error {
		return fenced(func(g func(int64) error) error { return g(lease) })
	})
}

// AddJob writes a job that may run after this time. A job with this key that
// waits already stays as it is. payload is encoded as JSON.
func (s *Store) AddJob(ctx context.Context, tx *sql.Tx, key, kind string, repo format.RowID, payload any, after time.Duration) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	t, err := s.clock(ctx, tx)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO jobs (job_key, kind, repo_id, payload, run_after, lease_until, attempts)
		VALUES ($1,$2,$3,$4,$5,0,0) ON CONFLICT (job_key) DO NOTHING`, key, kind, orNull(repo), string(b), t+after.Microseconds())
	return err
}

// StartJobs adds the jobs of the store that repeat, if they are missing.
func (s *Store) StartJobs(ctx context.Context) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		for _, kind := range []string{"expire", "objects_sweep", "verify_rows", "events_expire"} {
			if err := s.AddJob(ctx, tx, kind, kind, format.RowID{}, struct{}{}, 0); err != nil {
				return err
			}
		}
		return nil
	})
}

// TakeJob leases the next job of one of these kinds that is due. nil: none.
func (s *Store) TakeJob(ctx context.Context, kinds ...string) (*Job, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	return s.leaseJob(ctx, `SELECT job_key FROM jobs WHERE run_after <= $2 AND lease_until <= $2 AND kind IN (`+marks(3, len(kinds))+`)
		ORDER BY run_after LIMIT 1`, anys(kinds)...)
}

// leaseJob leases the job that the query pick names. $1 of it is the new lease, $2
// the time now, and what follows is rest.
func (s *Store) leaseJob(ctx context.Context, pick string, rest ...any) (*Job, error) {
	take := `UPDATE jobs SET lease_until = $1, attempts = attempts + 1
		WHERE lease_until <= $2 AND job_key = (` + pick + `)
		RETURNING job_key, kind, repo_id, payload, attempts`
	var out *Job
	err := s.update(ctx, func(tx *sql.Tx) error {
		out = nil
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		j := &Job{started: t, lease: t + leaseLife.Microseconds()}
		args := append([]any{j.lease, t}, rest...)
		var repo []byte
		var payload string
		err = tx.QueryRowContext(ctx, take, args...).Scan(&j.Key, &j.Kind, &repo, &payload, &j.Attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if repo != nil {
			j.Repo = format.RowID(repo)
		}
		j.Payload, out = []byte(payload), j
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// leased runs a statement whose last two parameters are the key and the lease of
// j. errLease: no row, so someone else has the job.
func leased(ctx context.Context, tx *sql.Tx, stmt string, args ...any) error {
	res, err := tx.ExecContext(ctx, stmt, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		err = errLease
	}
	return err
}

func (s *Store) renew(ctx context.Context, j *Job) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	var next int64
	err := s.update(ctx, func(tx *sql.Tx) error {
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		next = t + leaseLife.Microseconds()
		return leased(ctx, tx, `UPDATE jobs SET lease_until=$1 WHERE job_key=$2 AND lease_until=$3`, next, j.Key, j.lease)
	})
	if err == nil {
		j.lease = next
	}
	return err
}

// RunJob runs work and ends the job: it renews the lease every minute and stops
// work if the lease is lost. work answers with Once, or with the pause before a
// repeating job runs again. An error puts the job back with a longer pause each
// time; no job is dropped.
func (s *Store) RunJob(ctx context.Context, j *Job, work func(context.Context, *Job) (time.Duration, error)) error {
	working, stop := context.WithCancel(ctx)
	defer stop()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(renewEvery)
		defer tick.Stop()
		for {
			select {
			case <-working.Done():
				return
			case <-tick.C:
				// After another error the lease still tells at the next statement.
				if errors.Is(s.renew(ctx, j), errLease) {
					stop()
					return
				}
			}
		}
	}()
	writing := working // the renewal reads working: it stays as it is
	if slices.Contains(fencedKinds, j.Kind) {
		writing = context.WithValue(working, fence{}, j)
	}
	again, failed := work(writing, j)
	stop()
	<-stopped
	if ctx.Err() != nil {
		// The server stops: it gives the job back (servers.md). If that fails,
		// the lease ends by itself.
		back, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		j.hold(func(lease int64) error {
			return s.update(back, func(tx *sql.Tx) error {
				t, err := s.clock(back, tx)
				if err != nil {
					return err
				}
				// Due from now, or it looks as if it had waited for long. A
				// run_after that someone set during the run stays.
				return leased(back, tx, `UPDATE jobs SET lease_until=0, run_after = CASE WHEN run_after >= $1 THEN run_after ELSE $2 END
					WHERE job_key=$3 AND lease_until=$4`, j.started, t, j.Key, lease)
			})
		})
		return ctx.Err()
	}
	if failed == nil {
		fault.Point("job.done")
	}
	err := j.hold(func(lease int64) error { return s.endJob(ctx, j, lease, again, failed) })
	if errors.Is(err, errLease) {
		err = nil // gone, or someone else has it: write nothing
	}
	return errors.Join(failed, err)
}

func (s *Store) endJob(ctx context.Context, j *Job, lease int64, again time.Duration, failed error) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		switch {
		case failed != nil:
			// 2 to the power of attempts minutes, at most an hour.
			pause := min(time.Hour, time.Minute<<min(j.Attempts, 6))
			return leased(ctx, tx, `UPDATE jobs SET lease_until=0, last_error=$1, run_after=$2 WHERE job_key=$3 AND lease_until=$4`,
				cleanOutput(failed.Error()), t+pause.Microseconds(), j.Key, lease)
		case again == Once:
			return leased(ctx, tx, `DELETE FROM jobs WHERE job_key=$1 AND lease_until=$2`, j.Key, lease)
		}
		// A run_after that someone set during the run stays (events.md).
		return leased(ctx, tx, `UPDATE jobs SET lease_until=0, attempts=0, last_error=NULL,
			run_after = CASE WHEN run_after >= $1 THEN run_after ELSE $2 END WHERE job_key=$3 AND lease_until=$4`,
			j.started, t+again.Microseconds(), j.Key, lease)
	})
}

// Work runs a job of one of the kinds of StoreJobs. It is the work of RunJob.
func (s *Store) Work(ctx context.Context, j *Job) (time.Duration, error) {
	switch j.Kind {
	case "expire":
		full, err := s.Expire(ctx)
		if full {
			return 0, err
		}
		return 10 * time.Minute, err
	case "collect":
		return s.collectJob(ctx, j)
	case "unlink":
		return Once, s.unlink(ctx, j)
	case "objects_sweep":
		return 7 * 24 * time.Hour, s.Sweep(ctx)
	case "verify_rows":
		faults, err := s.CheckRows(ctx)
		if err == nil {
			db.VerifyFaults.Reset()
		}
		for _, f := range faults {
			db.VerifyFaults.Add(1, f.Rule)
		}
		for _, f := range faults {
			slog.ErrorContext(ctx, "a row rule failed", "rule", f.Rule, "object", f.Object)
		}
		return 24 * time.Hour, err
	case "split_pool":
		return s.splitPool(ctx, j)
	case wipeKind:
		var w wipeWork
		if err := json.Unmarshal(j.Payload, &w); err != nil {
			return 0, err
		}
		return Once, s.wipeGit(ctx, w)
	case "events_expire":
		return 24 * time.Hour, errors.Join(s.ExpireEvents(ctx), s.expireChanges(ctx))
	}
	return Once, fmt.Errorf("store: no job of the kind %q", j.Kind)
}
