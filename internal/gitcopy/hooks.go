package gitcopy

// The server side of the two hooks of a push: GitHookService of internal.proto.
// The calls go over a unix socket as JSON with the names of its fields, so that
// the hook program needs no gRPC. A hook is trusted with nothing: it has the
// name of its run, which works once for each hook.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	hookTime    = 10 * time.Minute // of PreReceive, and of ProcReceive
	maxHookCall = 32 << 20
	faultText   = "The server could not take the push. Nothing was moved. Try again."
)

type preReceiveRequest struct {
	Run        string        `json:"run_id"`
	Commands   []pushCommand `json:"commands"`
	Quarantine string        `json:"quarantine"` // the last element of the path
}

type preReceiveResponse struct {
	Accepted bool     `json:"accepted"`
	Messages []string `json:"messages"`
}

type procReceiveRequest struct {
	Run      string        `json:"run_id"`
	Commands []pushCommand `json:"commands"`
	Atomic   bool          `json:"atomic"`
}

// refResult is the answer for one ref. MovedRef and what follows are the
// options of proc-receive; "" : git shows the ref as it was pushed.
type refResult struct {
	Ref      string `json:"ref"`
	Refusal  string `json:"refusal"` // "": the ref moved
	MovedRef string `json:"moved_ref"`
	Old      string `json:"old_git_id"`
	New      string `json:"new_git_id"`
}

type procReceiveResponse struct {
	Results  []refResult `json:"results"`
	Messages []string    `json:"messages"`
}

// Hooks makes ready what a push needs: the links to this program in
// data_dir/hooks, and the socket over which the hooks ask. Without it the
// server takes no push. It is called once, before the first request.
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
	// Git goes on in silence without a hook: both links are made new at each start.
	for _, name := range []string{"pre-receive", "proc-receive"} {
		link := filepath.Join(hooks, name)
		os.Remove(link)
		if err := os.Symlink(exe, link); err != nil {
			return err
		}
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
	mux := http.NewServeMux()
	mux.HandleFunc("POST /pre-receive", hookCall(c, c.preReceive))
	mux.HandleFunc("POST /proc-receive", hookCall(c, c.procReceive))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(l)
	context.AfterFunc(c.ctx, func() { srv.Close() })
	c.push.hooks, c.push.sock, c.push.slots = hooks, sock, pushSlots()
	return nil
}

func (r preReceiveRequest) run() string  { return r.Run }
func (r procReceiveRequest) run() string { return r.Run }

// hookCall serves one method: it finds the run that the hook names.
func hookCall[In interface{ run() string }, Out any](c *Copies, f func(*pushRun, In) (Out, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in In
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxHookCall)).Decode(&in); err != nil {
			http.Error(w, "the call cannot be read", http.StatusBadRequest)
			return
		}
		c.push.mu.Lock()
		run := c.push.runs[in.run()]
		if run != nil {
			run.hooks.Add(1)
			defer run.hooks.Done()
		}
		c.push.mu.Unlock()
		if run == nil {
			http.Error(w, "no such run", http.StatusNotFound)
			return
		}
		out, err := f(run, in)
		if err != nil {
			c.Log.Error("push", "repo", run.repo.Name, "cause", err.Error())
			http.Error(w, "the run failed", http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(out)
	}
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
	return preReceiveResponse{Messages: []string{faultText}}, nil
}
