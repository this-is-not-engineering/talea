package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

func add(t testing.TB, s *Store, key, kind string, after time.Duration) {
	t.Helper()
	must(t, s.inTx(func(tx *sql.Tx) error {
		return s.AddJob(ctx, tx, key, kind, format.RowID{}, struct{}{}, after)
	}))
}

func take(t testing.TB, s *Store, kinds ...string) *Job {
	t.Helper()
	j, err := s.TakeJob(ctx, kinds...)
	must(t, err)
	return j
}

func done(context.Context, *Job) (time.Duration, error) { return Once, nil }

// storage.md, test 12: 16 workers, 2,000 jobs, each runs once.
func TestJobsOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		const jobs, workers = 2000, 16
		must(t, s.inTx(func(tx *sql.Tx) error {
			for i := range jobs {
				if err := s.AddJob(ctx, tx, fmt.Sprint("j", i), "test", format.RowID{}, i, 0); err != nil {
					return err
				}
			}
			return nil
		}))
		var mu sync.Mutex
		ran := map[string]int{}
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					j, err := s.TakeJob(ctx, "test", "other")
					if err != nil {
						t.Error(err)
						return
					}
					if j == nil {
						// PostgreSQL gives no row if another took the chosen one.
						var left int
						if err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE lease_until=0`).Scan(&left); err != nil || left == 0 {
							return
						}
						continue
					}
					err = s.RunJob(ctx, j, func(_ context.Context, j *Job) (time.Duration, error) {
						mu.Lock()
						defer mu.Unlock()
						ran[j.Key]++
						return Once, nil
					})
					if err != nil {
						t.Error(err)
					}
				}
			}()
		}
		wg.Wait()
		if len(ran) != jobs || count(t, s, "jobs") != 0 {
			t.Fatalf("%d jobs ran, %d rows left", len(ran), count(t, s, "jobs"))
		}
		for key, n := range ran {
			if n != 1 {
				t.Errorf("%s ran %d times", key, n)
			}
		}
	})
}

// A worker whose lease ended writes nothing more, and the job runs again.
func TestJobLease(t *testing.T) {
	old := renewEvery
	renewEvery = 20 * time.Millisecond
	defer func() { renewEvery = old }()
	eachStore(t, func(t *testing.T, s *Store) {
		add(t, s, "a", "test", 0)
		first := take(t, s, "test")
		if first == nil || take(t, s, "test") != nil {
			t.Fatal("a job is not held by exactly one")
		}
		if take(t, s, "other") != nil {
			t.Fatal("a job of another kind")
		}

		// The lease goes on while the work does.
		lease := func() int64 { return one[int64](t, s, `SELECT lease_until FROM jobs WHERE job_key='a'`) }
		before := lease()
		must(t, s.RunJob(ctx, first, func(context.Context, *Job) (time.Duration, error) {
			for end := time.Now().Add(5 * time.Second); lease() == before; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(end) {
					return 0, errors.New("the lease was not renewed")
				}
			}
			return time.Hour, nil
		}))

		// The lease ends and another worker takes the job.
		exec(t, s, `UPDATE jobs SET run_after=0`)
		slow := take(t, s, "test")
		var second *Job
		must(t, s.RunJob(ctx, slow, func(working context.Context, _ *Job) (time.Duration, error) {
			exec(t, s, `UPDATE jobs SET lease_until=1`)
			second = take(t, s, "test")
			select {
			case <-working.Done(): // the next renewal told
			case <-time.After(5 * time.Second):
				t.Error("the work was not stopped")
			}
			return Once, nil
		}))
		if second == nil || second.Attempts != 2 {
			t.Fatalf("the job did not run again: %+v", second)
		}
		if count(t, s, "jobs") != 1 || lease() != second.lease {
			t.Error("the worker without a lease wrote")
		}
		must(t, s.RunJob(ctx, second, done))
		if count(t, s, "jobs") != 0 {
			t.Error("the job is still there")
		}
	})
}

func TestJobEnds(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		runAfter := func() time.Duration {
			return time.Duration(one[int64](t, s, `SELECT run_after FROM jobs`)-now()) * time.Microsecond
		}
		near := func(want time.Duration) {
			t.Helper()
			if got := runAfter(); got < want-time.Minute/2 || got > want+time.Minute/2 {
				t.Errorf("run_after in %v, want %v", got, want)
			}
		}
		add(t, s, "a", "test", time.Hour)
		if take(t, s, "test") != nil {
			t.Fatal("a job ran before its time")
		}
		add(t, s, "a", "test", 0) // the key makes work single: the row stays
		near(time.Hour)

		// Failed: a longer pause each time, at most an hour, and never dropped.
		for attempts, pause := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute} {
			exec(t, s, `UPDATE jobs SET run_after=0`)
			j := take(t, s, "test")
			if j.Attempts != int64(attempts+1) {
				t.Fatalf("attempts = %d", j.Attempts)
			}
			failure := errors.New("it broke")
			if err := s.RunJob(ctx, j, func(context.Context, *Job) (time.Duration, error) { return Once, failure }); !errors.Is(err, failure) {
				t.Errorf("RunJob: %v", err)
			}
			near(pause)
			if got := one[string](t, s, `SELECT last_error FROM jobs`); got != "it broke" {
				t.Errorf("last_error %q", got)
			}
		}
		exec(t, s, `UPDATE jobs SET run_after=0, attempts=500`)
		s.RunJob(ctx, take(t, s, "test"), func(context.Context, *Job) (time.Duration, error) { return 0, errors.New("x") })
		near(time.Hour)

		// Repeating: the next time, or a run_after that was set during the run.
		exec(t, s, `UPDATE jobs SET run_after=0`)
		repeat := func(during func()) {
			must(t, s.RunJob(ctx, take(t, s, "test"), func(context.Context, *Job) (time.Duration, error) {
				during()
				return 10 * time.Minute, nil
			}))
		}
		repeat(func() {})
		near(10 * time.Minute)
		if n := one[int](t, s, `SELECT count(*) FROM jobs WHERE attempts=0 AND lease_until=0 AND last_error IS NULL`); n != 1 {
			t.Error("a repeating job is not clean after a good run")
		}
		exec(t, s, `UPDATE jobs SET run_after=0`)
		repeat(func() { exec(t, s, `UPDATE jobs SET run_after=$1`, now()+time.Hour.Microseconds()) })
		near(time.Hour)
	})
}

func TestStoreJobs(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		must(t, s.StartJobs(ctx))
		must(t, s.StartJobs(ctx))
		var ran []string
		for j := take(t, s, StoreJobs...); j != nil; j = take(t, s, StoreJobs...) {
			ran = append(ran, j.Kind)
			must(t, s.RunJob(ctx, j, s.Work))
		}
		slices.Sort(ran)
		if !slices.Equal(ran, []string{"events_expire", "expire", "objects_sweep", "verify_rows"}) || count(t, s, "jobs") != 4 {
			t.Errorf("ran %v, %d rows", ran, count(t, s, "jobs"))
		}
		add(t, s, "x", "no such kind", 0)
		j := take(t, s, "no such kind")
		if err := s.RunJob(ctx, j, s.Work); err == nil {
			t.Error("a kind that the store does not have ran")
		}
	})
}

// A server that stops gives its running job back at once.
func TestJobGivenBack(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		must(t, s.update(ctx, func(tx *sql.Tx) error {
			return s.AddJob(ctx, tx, "a", "test", format.RowID{}, struct{}{}, 0)
		}))
		j := take(t, s, "test")
		stopping, stop := context.WithCancel(ctx)
		err := s.RunJob(stopping, j, func(working context.Context, _ *Job) (time.Duration, error) {
			stop()
			<-working.Done()
			return Once, working.Err()
		})
		if !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if again := take(t, s, "test"); again == nil {
			t.Error("the job stayed leased")
		}
	})
}

// An error may hold what git printed. PostgreSQL takes only UTF-8 without NUL,
// and tal db copy takes the text there.
func TestJobErrorIsText(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		add(t, s, "a", "test", 0)
		_ = s.RunJob(ctx, take(t, s, "test"), func(context.Context, *Job) (time.Duration, error) {
			return 0, errors.New("git: \xff and \x00")
		})
		if got, want := one[string](t, s, `SELECT coalesce(last_error, '') FROM jobs`), "git: \uFFFD and \uFFFD"; got != want {
			t.Errorf("last_error %q, want %q", got, want)
		}
	})
}
