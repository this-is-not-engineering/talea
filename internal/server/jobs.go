package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// jobRunners is the goroutines that run the jobs of the store (storage.md,
// "Jobs").
const jobRunners = 4

// importRunners is how many imports and follows run at once (import.md,
// "Limits"). They are long, so they have their own goroutines, and so have the
// jobs of git copies: repacks, 2 at once (servers.md, "Limits"), purges and
// what a fork needs.
const (
	importRunners = 2
	repackRunners = 2
)

// runJobs takes and runs jobs until stop ends, which ends the running ones too,
// and looks for homes without a server meanwhile. No job starts without a lease.
func (s *instance) runJobs(stop context.Context, imports, removals work, copies map[string]work) {
	var wait sync.WaitGroup
	s.readCopies(stop, &wait)
	wait.Go(func() { s.search(stop) })
	// The caches of this server follow a removal that another one ran.
	wait.Go(func() { s.everyMinute(stop, "drop what a removal took", s.store.DropRemoved) })
	for i := range jobRunners + 1 + importRunners + repackRunners {
		kinds, run := store.StoreJobs, work(s.store.Work)
		switch {
		case i == jobRunners+importRunners+repackRunners:
			kinds, run = slices.Concat(gitcopy.RemovalKinds, gitcopy.HomeRemovalKinds), removals
		case i >= jobRunners+importRunners:
			kinds, run = slices.Sorted(maps.Keys(copies)), byKind(copies)
		case i >= jobRunners:
			kinds, run = []string{"import", "follow", "follow_switch", "mirror"}, imports
		}
		var home, anywhere []string
		for _, k := range kinds {
			if slices.Contains(store.HomeJobs, k) {
				home = append(home, k)
			} else {
				anywhere = append(anywhere, k)
			}
		}
		wait.Go(func() {
			for stop.Err() == nil {
				if s.leased() {
					j, err := s.takeJob(stop, home, anywhere)
					if j != nil {
						err = s.store.RunJob(stop, j, guarded(run))
					}
					if err != nil && stop.Err() == nil {
						s.log.Error("job", "cause", err.Error())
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

// takeJob takes the next job: of the kinds of anywhere on every server, of
// those of home only as the home of its repository. A due job without a live
// home counts as a request for it: the server claims it, and takes the job in a
// later round.
func (s *instance) takeJob(ctx context.Context, home, anywhere []string) (*store.Job, error) {
	j, err := s.store.TakeJob(ctx, anywhere...)
	if j != nil || err != nil {
		return j, err
	}
	j, err = s.store.TakeHomeJob(ctx, s.id, home...)
	if j != nil || err != nil || len(home) == 0 || !s.claims() {
		return j, err
	}
	repo, ok, err := s.store.HomelessJob(ctx, home...)
	if ok {
		err = s.claim(ctx, repo)
	}
	if errors.Is(err, errNoSpace) {
		err = nil // the search says it
	}
	return nil, err
}

// lookEvery is a minute; a test sets it shorter.
var lookEvery = time.Minute

// everyMinute runs f at once and then once a minute, until stop ends.
func (s *instance) everyMinute(stop context.Context, name string, f func(context.Context) error) {
	s.every(stop, lookEvery, name, f)
}

// every runs f at once and then after each pause, until stop ends.
func (s *instance) every(stop context.Context, pause time.Duration, name string, f func(context.Context) error) {
	for {
		if err := f(stop); err != nil && stop.Err() == nil {
			s.log.Error(name, "cause", err.Error())
		}
		select {
		case <-stop.Done():
			return
		case <-time.After(pause):
		}
	}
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
