package store

// A download that runs when a removal blocks its repository ends
// (removal.md, "Step 3: the block").

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

const servingPoll = 2 * time.Second

type serving struct {
	repo format.RowID
	stop context.CancelCauseFunc
}

// Serving gives a context that ends with ErrBlocked when the repository gets the
// mode removing. The caller calls done when it has sent what it sends.
func (s *Store) Serving(ctx context.Context, repo format.RowID) (context.Context, func()) {
	ctx, stop := context.WithCancelCause(ctx)
	x := &serving{repo, stop}
	s.mu.Lock()
	if s.sending == nil {
		s.sending = map[*serving]bool{}
	}
	s.sending[x] = true
	s.mu.Unlock()
	return ctx, func() {
		s.mu.Lock()
		delete(s.sending, x)
		s.mu.Unlock()
		stop(nil)
	}
}

// StopRemoving ends what is being sent from a repository that is now removing,
// asked in one query.
func (s *Store) StopRemoving(ctx context.Context) error {
	s.mu.Lock()
	all := slices.Collect(maps.Keys(s.sending))
	s.mu.Unlock()
	if len(all) == 0 {
		return nil
	}
	var args []any
	var marks []string
	seen := map[format.RowID]bool{}
	for _, x := range all {
		if !seen[x.repo] {
			seen[x.repo] = true
			args = append(args, x.repo[:])
			marks = append(marks, "$"+strconv.Itoa(len(args)))
		}
	}
	removing := map[format.RowID]bool{}
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			removing[format.RowID(id)] = true
		}
		return err
	}, `SELECT repo_id FROM repos WHERE mode='removing' AND repo_id IN (`+strings.Join(marks, ",")+`)`, args...)
	for _, x := range all {
		if removing[x.repo] {
			x.stop(ErrBlocked)
		}
	}
	return err
}

// Blocked says whether what ctx of Serving was sending must end: a removal
// blocks the repository, or this server lost its home (ErrNotHome).
func Blocked(ctx context.Context) bool {
	cause := context.Cause(ctx)
	return errors.Is(cause, ErrBlocked) || errors.Is(cause, ErrNotHome)
}

// Cuttable is w, which takes no more once a removal blocks the repository of
// ctx: also not from a client that reads slowly. stop is called before the
// handler returns.
func Cuttable(ctx context.Context, w http.ResponseWriter) (out http.ResponseWriter, stop func()) {
	rc := http.NewResponseController(w)
	unset := context.AfterFunc(ctx, func() {
		if Blocked(ctx) {
			rc.SetWriteDeadline(time.Now())
		}
	})
	return &cuttable{w, ctx}, func() { unset() }
}

type cuttable struct {
	http.ResponseWriter
	ctx context.Context
}

func (c *cuttable) Write(p []byte) (int, error) {
	if Blocked(c.ctx) {
		return 0, ErrBlocked
	}
	return c.ResponseWriter.Write(p)
}

// Unwrap is for http.ResponseController.
func (c *cuttable) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// WatchRemovals runs StopRemoving until ctx ends.
func (s *Store) WatchRemovals(ctx context.Context) {
	tick := time.NewTicker(servingPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if err := s.StopRemoving(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "ask which repositories are removing", "cause", err.Error())
		}
	}
}
