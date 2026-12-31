package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// probe writes a row in a transaction of the work, as a removal does.
func probe(ctx context.Context, s *Store, key string) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		return s.AddJob(ctx, tx, key, "probe", format.RowID{}, struct{}{}, 0)
	})
}

// A job of a removal that this worker lost writes nothing more: after a change
// of home, which gives the lease up, and after another worker took the job.
func TestRemovalFence(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		for _, kind := range fencedKinds {
			add(t, s, kind, kind, 0)
			first := take(t, s, kind)
			var second *Job
			must(t, s.RunJob(ctx, first, func(working context.Context, _ *Job) (time.Duration, error) {
				must(t, probe(working, s, kind+" held"))
				exec(t, s, `UPDATE jobs SET lease_until=0 WHERE job_key='`+kind+`'`)
				if err := probe(working, s, kind+" given up"); !errors.Is(err, errLease) {
					t.Error(kind, "writes without its lease:", err)
				}
				second = take(t, s, kind)
				if err := probe(working, s, kind+" taken"); !errors.Is(err, errLease) {
					t.Error(kind, "writes beside the next worker:", err)
				}
				return Once, nil
			}))
			must(t, s.RunJob(ctx, second, func(working context.Context, _ *Job) (time.Duration, error) {
				return Once, probe(working, s, kind+" again")
			}))
			if n := one[int](t, s, `SELECT count(*) FROM jobs WHERE kind='probe'`); n != 2 {
				t.Error(kind, "rows:", n)
			}
			exec(t, s, `DELETE FROM jobs`)
		}
	})
}

// The renewal runs beside the writes of the work: neither waits for ever, and
// each write finds the lease that the worker has by then.
func TestRemovalFenceBesideRenew(t *testing.T) {
	old := renewEvery
	renewEvery = time.Millisecond
	defer func() { renewEvery = old }()
	eachStore(t, func(t *testing.T, s *Store) {
		add(t, s, "a", "removal_run", 0)
		j := take(t, s, "removal_run")
		first := j.lease
		must(t, s.RunJob(ctx, j, func(working context.Context, _ *Job) (time.Duration, error) {
			for i := range 200 {
				if err := probe(working, s, fmt.Sprint("p", i)); err != nil {
					return 0, err
				}
				time.Sleep(time.Millisecond / 4)
			}
			return Once, nil
		}))
		if j.lease == first {
			t.Error("never renewed")
		}
	})
}

// A transaction of a removal that is longer than the job lease keeps the job on
// PostgreSQL: the renewal runs beside it. Else the next server takes the job,
// and no server ever ends it.
func TestRemovalFenceLongTransaction(t *testing.T) {
	life, every := leaseLife, renewEvery
	leaseLife, renewEvery = 2*time.Second, 200*time.Millisecond
	defer func() { leaseLife, renewEvery = life, every }()
	eachStore(t, func(t *testing.T, s *Store) {
		if !s.db.Postgres() {
			return // the one writer of SQLite keeps the renewal and all others out
		}
		add(t, s, "a", "removal_run", 0)
		j := take(t, s, "removal_run")
		must(t, s.RunJob(ctx, j, func(working context.Context, _ *Job) (time.Duration, error) {
			return Once, s.update(working, func(tx *sql.Tx) error {
				time.Sleep(leaseLife + time.Second)
				if other, err := s.TakeJob(ctx, "removal_run"); err != nil || other != nil {
					t.Error("another server takes the job:", err)
				}
				return s.AddJob(working, tx, "b", "probe", format.RowID{}, struct{}{}, 0)
			})
		}))
		if n := one[int](t, s, `SELECT count(*) FROM jobs WHERE kind='probe'`); n != 1 {
			t.Error("rows:", n)
		}
	})
}
