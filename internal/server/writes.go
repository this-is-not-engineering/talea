package server

// land and ref_set run on the home of their repository: here as a method call,
// elsewhere over gRPC (servers.md, "The gRPC service").

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/api"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/internalpb"
	"github.com/this-is-not-engineering/talea/internal/merge"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// Variables only for the tests. The values are those of servers.md.
var (
	landDeadline = 90 * time.Second
	moveDeadline = 15 * time.Second
	// How long after a broken connection the same live home is tried again. A
	// second time it is a whole lease, within which a dead home loses it.
	brokenAgain = 2 * time.Second
)

const tries = 3

// writes is the api.Writes of a server.
type writes struct {
	s *instance
	m *merge.Merger
}

func (w writes) Land(ctx context.Context, c *access.Caller, in merge.Land) (out merge.LandOutput, err error) {
	r, err := w.m.ResolveLand(ctx, c, in)
	if err != nil {
		return out, err
	}
	// A second try finds what the first one did, also if its answer got lost.
	mine := r.RequestKey == ""
	if mine {
		r.RequestKey = rand.Text()
	}
	var repo format.RowID
	if err := repo.UnmarshalText([]byte(r.Repo)); err != nil {
		return out, err
	}
	err = w.s.atHome(ctx, "land", repo, landDeadline,
		func(ctx context.Context) (err error) {
			out, err = w.m.Land(ctx, c, r)
			return err
		},
		func(ctx context.Context, home internalpb.WriteServiceClient) error {
			res, err := home.Land(ctx, landRequest(c, repo, r))
			if err != nil {
				return err
			}
			out, err = landOutput(res)
			if r.DryRun {
				out.SetDryRun()
			}
			return err
		})
	if err == nil && mine && out.Already {
		// An earlier try of this call did the work: that is no "already".
		if e, lost := w.s.store.Requested(ctx, repo, c, r.RequestKey, r.Ref); lost == nil && e != nil && e.MoveNo == out.MoveNo {
			out.Already = false
		}
	}
	return out, ownKey(mine, err)
}

func (w writes) SetRef(ctx context.Context, c *access.Caller, in merge.RefSet) (out merge.RefSetOutput, err error) {
	r, err := w.m.ResolveRefSet(ctx, c, in)
	if err != nil {
		return out, err
	}
	mine := r.RequestKey == ""
	if mine {
		r.RequestKey = rand.Text()
	}
	var repo format.RowID
	if err := repo.UnmarshalText([]byte(r.Repo)); err != nil {
		return out, err
	}
	err = w.s.atHome(ctx, "ref_set", repo, moveDeadline,
		func(ctx context.Context) (err error) {
			out, err = w.m.SetRef(ctx, c, r)
			return err
		},
		func(ctx context.Context, home internalpb.WriteServiceClient) error {
			res, err := home.MoveRef(ctx, moveRequest(c, repo, r))
			if err != nil {
				return err
			}
			out, err = refSetOutput(r.Ref, res)
			return err
		})
	return out, ownKey(mine, err)
}

// ownKey is err for a call without a request_key: it must not ask the caller to
// send a new one.
func ownKey(mine bool, err error) error {
	if err == nil || !mine {
		return err
	}
	d := api.Describe(err)
	// A detail of the home is still JSON.
	if reason, _ := json.Marshal(d.Details["reason"]); string(reason) != `"request_key"` {
		return err
	}
	d.Message = "the ref changed again after an earlier try of this call moved it; read the ref and call again"
	return &d
}

// atHome runs here if this server is the home of repo, else there with the home.
// Only "not home" and a broken connection are tried again, after a look at
// homes, and limit is for all tries together. A call here ends with ctx alone.
func (s *instance) atHome(ctx context.Context, call string, repo format.RowID, limit time.Duration,
	here func(context.Context) error, there func(context.Context, internalpb.WriteServiceClient) error) error {
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	h := homes{s}
	home, err := h.find(bounded, repo)
	if err == nil && !home.Live {
		home, err = h.next(bounded, repo, store.Home{}, 0)
	}
	if err != nil {
		return err
	}
	again := brokenAgain
	for try := 1; ; try++ {
		remote := home.Server != s.id
		if remote {
			err = s.atPeer(bounded, home, there)
		} else {
			err = here(ctx)
		}
		broken := status.Code(err) == codes.Unavailable
		retry := broken || status.Code(err) == codes.FailedPrecondition || errors.Is(err, store.ErrNotHome)
		if retry && try < tries {
			var after time.Duration
			if broken {
				after, again = again, leaseLife
			}
			next, gone := h.next(bounded, repo, home, after)
			if gone == nil {
				home = next
				continue
			}
		}
		// A refusal is an answer. A failed call of gRPC is none.
		if _, failed := status.FromError(err); err == nil || !failed && !retry {
			return err
		}
		if remote && ctx.Err() == nil {
			db.ForwardFailures.Add(1, call)
		}
		return fmt.Errorf("%w: the home of the repository did not answer: %v", db.ErrUnavailable, err)
	}
}

// atPeer calls the server of home.
func (s *instance) atPeer(ctx context.Context, home store.Home,
	there func(context.Context, internalpb.WriteServiceClient) error) error {
	if s.peers == nil {
		return status.Error(codes.Unavailable, "this server has no internal_addr")
	}
	conn, err := s.peers.dial(home.Addr, home.Cert)
	if err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	return there(ctx, internalpb.NewWriteServiceClient(conn))
}
