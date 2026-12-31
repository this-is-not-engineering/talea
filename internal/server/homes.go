package server

// How this server becomes the home of a repository, and how a request finds the
// home (servers.md, "Taking a home").

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// Variables only for the tests. The values are those of servers.md.
var (
	searchEvery = 2 * time.Second
	HomeShare   = 0.10 // of the disk must be free to take a home; the tests of tal set 0
	nextAsk     = 500 * time.Millisecond
	nextWait    = 20 * time.Second
)

var errNoSpace = fmt.Errorf("%w: no server has the free disk for one more home", db.ErrUnavailable)

// claims says whether this server may take a home: only if its own lease was
// good for one whole lease, so that after an outage of the database nobody takes
// from a server that is only late with its renewal. SQLite has one server, which
// takes every home at its start.
func (s *instance) claims() bool {
	return s.db.Postgres() && !s.draining.Load() && s.leased() && time.Since(*s.since.Load()) >= leaseLife
}

// claim makes a live server the home of repo, if it has none: this one, or with
// little free disk the one with the most.
func (s *instance) claim(ctx context.Context, repo format.RowID) error {
	if !s.claims() {
		return nil
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.cfg.DataDir, &st); err != nil {
		return err
	}
	to, name := s.id, s.name
	if float64(st.Bavail) < HomeShare*float64(st.Blocks) {
		// The rows have bytes, not shares: measured by this disk.
		var ok bool
		var err error
		to, name, ok, err = s.store.RoomiestServer(ctx, s.id, int64(HomeShare*float64(st.Blocks)*float64(st.Bsize)))
		if err != nil {
			return err
		}
		if !ok {
			return errNoSpace
		}
	}
	_, ok, err := s.store.ClaimHome(ctx, repo, to, name)
	// Events of the server before may wait to be shown.
	if ok && to == s.id && s.copies != nil {
		s.copies.CatchUp(repo)
	}
	return err
}

// search claims the homes of servers that are gone, one at a time, so that
// several servers share them.
func (s *instance) search(ctx context.Context) {
	tick := time.NewTicker(searchEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !s.claims() {
			continue
		}
		repo, ok, err := s.store.Homeless(ctx)
		if ok {
			err = s.claim(ctx, repo)
		}
		if err != nil && ctx.Err() == nil {
			s.log.Error("look for a repository without a home", "cause", err.Error())
		}
	}
}

// homes finds the home for a request that needs it.
type homes struct{ *instance }

// find gives the home of repo. It claims the repository if no home is live;
// Live of the answer says whether that worked.
func (h homes) find(ctx context.Context, repo format.RowID) (store.Home, error) {
	home, err := h.store.HomeOf(ctx, repo)
	if err != nil || home.Live || home.Server == h.id {
		return home, err
	}
	if err := h.claim(ctx, repo); err != nil {
		return home, err
	}
	return h.store.HomeOf(ctx, repo)
}

// next waits, after tried did not answer as the home, for another server or
// epoch. With again > 0, tried itself answers too once that long has passed and it
// is still live: a connection to it may only have broken. When the time is over,
// next says ErrNotHome, whatever it saw last.
func (h homes) next(ctx context.Context, repo format.RowID, tried store.Home, again time.Duration) (store.Home, error) {
	began := time.Now()
	ctx, cancel := context.WithTimeout(ctx, nextWait)
	defer cancel()
	for {
		home, err := h.find(ctx, repo)
		switch {
		case errors.Is(err, access.ErrNotFound):
			return home, err
		case err == nil && home.Live && (home.Server != tried.Server || home.Epoch != tried.Epoch ||
			again > 0 && time.Since(began) >= again):
			return home, nil
		}
		// Any other error may pass: the database was away, or no server has space.
		select {
		case <-ctx.Done():
			return store.Home{}, store.ErrNotHome
		case <-time.After(nextAsk):
		}
	}
}
