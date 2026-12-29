package server

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// jobRunners is the five goroutines of storage.md, "Jobs", without the one for
// removal_* jobs, which has its own.
const jobRunners = 4

// importRunners is how many imports and follows run at once (import.md,
// "Limits"). They are long, so they have their own goroutines, and so have the
// jobs of git copies: repacks, 2 at once (servers.md, "Limits"), purges and
// what a fork needs.
const (
	importRunners = 2
	repackRunners = 2
)

// runJobs takes and runs jobs until stop ends, which ends the running ones too.
// may says whether a job may start.
func runJobs(stop context.Context, s *store.Store, imports, removals work, copies map[string]work, may func() bool, log *slog.Logger) {
	var wait sync.WaitGroup
	for i := range jobRunners + 1 + importRunners + repackRunners {
		kinds, run := store.StoreJobs, work(s.Work)
		switch {
		case i == jobRunners+importRunners+repackRunners:
			kinds, run = gitcopy.RemovalKinds, removals
		case i >= jobRunners+importRunners:
			kinds, run = slices.Sorted(maps.Keys(copies)), byKind(copies)
		case i >= jobRunners:
			kinds, run = []string{"import", "follow", "follow_switch", "mirror"}, imports
		}
		wait.Go(func() {
			for stop.Err() == nil {
				if may() {
					j, err := s.TakeJob(stop, kinds...)
					if j != nil {
						err = s.RunJob(stop, j, guarded(run))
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

// byKind gives each job to the work of its kind.
func byKind(of map[string]work) work {
	return func(ctx context.Context, j *store.Job) (time.Duration, error) { return of[j.Kind](ctx, j) }
}

// work does one job (store.RunJob).
type work = func(context.Context, *store.Job) (time.Duration, error)

// guarded keeps a panic of one job from ending the server again and again.
func guarded(run work) work {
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
		return run(ctx, j)
	}
}
