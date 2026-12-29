package server

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// jobRunners is the five goroutines of storage.md, "Jobs", without the one for
// removal_* jobs, which come with step 5. None of today's kinds is long.
const jobRunners = 4

// runJobs takes and runs jobs until stop ends, which ends the running ones too.
// may says whether a job may start.
func runJobs(stop context.Context, s *store.Store, may func() bool, log *slog.Logger) {
	var wait sync.WaitGroup
	for range jobRunners {
		wait.Go(func() {
			for stop.Err() == nil {
				if may() {
					j, err := s.TakeJob(stop, store.StoreJobs...)
					if j != nil {
						err = s.RunJob(stop, j, guarded(s.Work))
					}
					if err != nil && stop.Err() == nil {
						log.Error("job", "cause", err.Error())
					} else if j != nil {
						continue
					}
				}
				select {
				case <-stop.Done():
				case <-time.After(time.Second):
				}
			}
		})
	}
	wait.Wait()
}

// guarded keeps a panic of one job from ending the server again and again.
func guarded(work func(context.Context, *store.Job) (time.Duration, error)) func(context.Context, *store.Job) (time.Duration, error) {
	return func(ctx context.Context, j *store.Job) (again time.Duration, err error) {
		defer func() {
			if err != nil && ctx.Err() == nil {
				db.JobFailures.Add(1, j.Kind)
			}
		}()
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("job %s: panic: %v\n%s", j.Key, p, debug.Stack())
			}
		}()
		return work(ctx, j)
	}
}
