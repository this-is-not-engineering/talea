package server

// The port that only other servers use (servers.md, "Between servers").

import (
	"context"
	"errors"
	"fmt"
	"net"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/internalpb"
	"github.com/this-is-not-engineering/talea/internal/merge"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// listenInternal makes the certificate of this start and takes internal_addr
// and the port after it, for git, both before the start writes anything:
// register puts them into the row of this server, and others may call at once.
// Without internal_addr there is neither.
func (s *instance) listenInternal() (rpc, git net.Listener, err error) {
	if s.cfg.InternalAddr == "" {
		return nil, nil, nil
	}
	if s.peers, err = newPeers(s.db); err != nil {
		return nil, nil, err
	}
	if rpc, err = net.Listen("tcp", s.cfg.InternalAddr); err != nil {
		return nil, nil, err
	}
	addr, err := gitAddr(rpc.Addr().String())
	if err == nil {
		git, err = net.Listen("tcp", addr)
	}
	if err != nil {
		rpc.Close()
		return nil, nil, fmt.Errorf("the port after internal_addr, for git: %w", err)
	}
	return rpc, git, nil
}

// writeService answers another server as the home. It never forwards.
type writeService struct {
	internalpb.UnimplementedWriteServiceServer
	s *instance
	m *merge.Merger
}

func (w writeService) Land(ctx context.Context, in *internalpb.LandRequest) (*internalpb.LandResponse, error) {
	var out merge.LandOutput
	err := w.run(ctx, in.Caller, in.RepoId, func(c *access.Caller, repo format.RowID) (err error) {
		out, err = w.m.Land(ctx, c, landOf(repo, in))
		return err
	})
	if err != nil {
		d, err := w.refusal(ctx, err)
		if err != nil {
			return nil, err
		}
		return &internalpb.LandResponse{Outcome: &internalpb.LandResponse_Refused{Refused: d}}, nil
	}
	defer out.Cleanup()
	return landedResponse(out), nil
}

func (w writeService) MoveRef(ctx context.Context, in *internalpb.MoveRefRequest) (*internalpb.MoveRefResponse, error) {
	var out merge.RefSetOutput
	err := w.run(ctx, in.Caller, in.RepoId, func(c *access.Caller, repo format.RowID) (err error) {
		out, err = w.m.SetRef(ctx, c, refSetOf(repo, in))
		return err
	})
	if err != nil {
		d, err := w.refusal(ctx, err)
		if err != nil {
			return nil, err
		}
		return &internalpb.MoveRefResponse{Outcome: &internalpb.MoveRefResponse_Refused{Refused: d}}, nil
	}
	return movedResponse(out), nil
}

// run is f for the caller of the message, if this server is the home.
func (w writeService) run(ctx context.Context, wire *internalpb.Caller, id []byte,
	f func(*access.Caller, format.RowID) error) error {
	c, err := w.s.peers.fromWire(ctx, wire)
	if err != nil {
		return err
	}
	// Before anything is written: a server that is not the home says so.
	repo := rowOf(id)
	if _, err := w.s.store.Epoch(ctx, repo, w.s.id); err != nil {
		return err
	}
	return f(c, repo)
}

// refusal is err as an answer. "Not home" and a call whose time is over are
// failures of the call itself, which the first server may try again.
func (w writeService) refusal(ctx context.Context, err error) (*internalpb.ErrorDetail, error) {
	if errors.Is(err, store.ErrNotHome) {
		return nil, status.Error(codes.FailedPrecondition, "this server is not the home")
	}
	if ctx.Err() != nil {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	d, cause := errorDetail(err)
	if cause != "" {
		w.s.log.Error("call of a server", "cause", cause)
	}
	return d, nil
}
