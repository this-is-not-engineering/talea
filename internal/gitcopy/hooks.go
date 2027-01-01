package gitcopy

// The server side of the hooks: GitHookService of internal.proto,
// as gRPC over a unix socket; PackObjects is in packcache.go. A hook is trusted
// with nothing: it has the name of its run, which works once for each hook.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/this-is-not-engineering/talea/internal/internalpb"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	hookTime    = 10 * time.Minute // of PreReceive, and of ProcReceive
	maxHookCall = 32 << 20         // the commands of a push can have 16 MiB
	faultText   = "The server could not take the push. Nothing was moved. Try again."
)

type preReceiveRequest struct {
	Commands   []pushCommand
	Quarantine string // the last element of the path
}

type preReceiveResponse struct {
	Accepted bool
	Messages []string
}

type procReceiveRequest struct {
	Commands []pushCommand
	Atomic   bool
}

// refResult is the answer for one ref. MovedRef and what follows are the
// options of proc-receive; "" : git shows the ref as it was pushed.
type refResult struct {
	Ref      string
	Refusal  string // "": the ref moved
	MovedRef string
	Old      string
	New      string
}

type procReceiveResponse struct {
	Results  []refResult
	Messages []string
}

// Hooks makes ready what a push and the pack cache need: the links to this
// program in data_dir/hooks, and the socket over which the hooks ask. Without it
// the server takes no push. It is called once, before the first request.
func (c *Copies) Hooks() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	hooks, run := filepath.Join(c.DataDir, "hooks"), filepath.Join(c.DataDir, "run")
	for _, dir := range []string{hooks, run} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	// Git goes on in silence without a hook: the links are made new at each start.
	for _, name := range []string{"pre-receive", "proc-receive", "pack-objects"} {
		link := filepath.Join(hooks, name)
		os.Remove(link)
		if err := os.Symlink(exe, link); err != nil {
			return err
		}
	}
	packs := filepath.Join(c.DataDir, "cache", "packs")
	if err := os.MkdirAll(packs, 0o700); err != nil {
		return err
	}
	var disk syscall.Statfs_t
	if err := syscall.Statfs(packs, &disk); err != nil {
		return err
	}
	sock := filepath.Join(run, "hook.sock")
	os.Remove(sock)
	at := sock
	if len(at) > 100 { // the address of a unix socket is short
		dir, err := os.Open(run)
		if err != nil {
			return err
		}
		defer dir.Close()
		at = fmt.Sprintf("/proc/self/fd/%d/hook.sock", dir.Fd())
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: at, Net: "unix"})
	if err != nil {
		return fmt.Errorf("listen for the hooks: %w", err)
	}
	l.SetUnlinkOnClose(false)
	if err := os.Chmod(sock, 0o600); err != nil {
		l.Close()
		return err
	}
	srv := grpc.NewServer(grpc.MaxRecvMsgSize(maxHookCall))
	internalpb.RegisterGitHookServiceServer(srv, hookService{c: c})
	go srv.Serve(l)
	context.AfterFunc(c.ctx, srv.Stop)
	c.push.hooks, c.push.sock, c.push.slots = hooks, sock, pushSlots()
	c.packs.hook, c.packs.life = filepath.Join(hooks, "pack-objects"), packLife
	c.packs.room = int64(disk.Blocks) * int64(disk.Bsize) / 10
	return nil
}

type hookService struct {
	internalpb.UnimplementedGitHookServiceServer
	c *Copies
}

func (s hookService) PreReceive(_ context.Context, in *internalpb.PreReceiveRequest) (*internalpb.PreReceiveResponse, error) {
	return hookCall(s.c, in.RunId, func(run *pushRun) (*internalpb.PreReceiveResponse, error) {
		out, err := s.c.preReceive(run, preReceiveRequest{Commands: pushCommands(in.Commands), Quarantine: in.Quarantine})
		return &internalpb.PreReceiveResponse{Accepted: out.Accepted, Messages: utf8Lines(out.Messages)}, err
	})
}

func (s hookService) ProcReceive(_ context.Context, in *internalpb.ProcReceiveRequest) (*internalpb.ProcReceiveResponse, error) {
	return hookCall(s.c, in.RunId, func(run *pushRun) (*internalpb.ProcReceiveResponse, error) {
		out, err := s.c.procReceive(run, procReceiveRequest{Commands: pushCommands(in.Commands), Atomic: in.Atomic})
		res := &internalpb.ProcReceiveResponse{Messages: utf8Lines(out.Messages)}
		for _, r := range out.Results {
			// Each is a git id of our own, or "".
			old, _ := hex.DecodeString(r.Old)
			next, _ := hex.DecodeString(r.New)
			res.Results = append(res.Results, &internalpb.ProcResult{Ref: []byte(r.Ref), Refusal: utf8Line(r.Refusal),
				MovedRef: []byte(r.MovedRef), OldGitId: old, NewGitId: next})
		}
		return res, err
	})
}

// pushCommands gives the ids as git writes them. An id of another length is
// refused where the commands are checked.
func pushCommands(in []*internalpb.PushCommand) []pushCommand {
	out := make([]pushCommand, len(in))
	for i, c := range in {
		out[i] = pushCommand{Ref: string(c.Ref), Old: hex.EncodeToString(c.OldGitId), New: hex.EncodeToString(c.NewGitId)}
	}
	return out
}

// A string of a message is UTF-8, a path or a name of git need not be.
func utf8Line(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }

func utf8Lines(lines []string) []string {
	for i := range lines {
		lines[i] = utf8Line(lines[i])
	}
	return lines
}

// hookCall serves one method: it finds the run that the hook names.
func hookCall[Out any](c *Copies, id string, f func(*pushRun) (Out, error)) (out Out, err error) {
	c.push.mu.Lock()
	run := c.push.runs[id]
	if run != nil {
		run.hooks.Add(1)
		defer run.hooks.Done()
	}
	c.push.mu.Unlock()
	if run == nil {
		return out, status.Error(codes.NotFound, "no such run")
	}
	// gRPC catches no panic: without this one push would end the server.
	defer func() {
		if p := recover(); p != nil {
			c.Log.Error("push", "repo", run.repo.Name, "cause", fmt.Sprintf("panic: %v\n%s", p, debug.Stack()))
			err = status.Error(codes.Internal, "the run failed")
		}
	}()
	if out, err = f(run); err != nil {
		c.Log.Error("push", "repo", run.repo.Name, "cause", err.Error())
		return out, status.Error(codes.Internal, "the run failed")
	}
	return out, nil
}

// Refused is why a push, or one ref of it, was refused, as a person reads it.
type Refused struct {
	Line string
	More []string // further lines for the error stream
}

func (r *Refused) Error() string { return r.Line }

func refused(format string, args ...any) *Refused {
	return &Refused{Line: clean(fmt.Sprintf(format, args...))}
}

// clean takes out what could change the terminal of the person who pushes.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r >= 0x7f && r < 0xa0 {
			return -1
		}
		return r
	}, s)
}

func (c *Copies) preReceive(run *pushRun, in preReceiveRequest) (preReceiveResponse, error) {
	if !run.advance("new", "checking") {
		return preReceiveResponse{}, errors.New("pre-receive: the run is not new")
	}
	ctx, cancel := context.WithTimeout(run.ctx, hookTime)
	defer cancel()
	err := c.checkPush(ctx, run, in)
	var no *Refused
	switch {
	case err == nil:
		return preReceiveResponse{Accepted: true}, nil
	case errors.As(err, &no):
		return preReceiveResponse{Messages: append([]string{no.Line}, no.More...)}, nil
	}
	c.Log.Error("push", "repo", run.repo.Name, "cause", err.Error())
	return preReceiveResponse{Messages: []string{failedPush(err)}}, nil
}

// failedPush is the line for a push that failed for no reason of its own. A home
// that was given away in the push is as busy as one that was lost before it.
func failedPush(err error) string {
	if errors.Is(err, store.ErrNotHome) {
		return busyText
	}
	return faultText
}
