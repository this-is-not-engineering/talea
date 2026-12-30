package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	talea "github.com/this-is-not-engineering/talea/client"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const logKept = 20 << 10 // the server keeps as much

var killAfter = 10 * time.Second // from TERM to KILL; a test makes it short

// runner runs one check after the other: claim, fetch the files, run the
// command, report (checks.md, "The runner"). It isolates nothing: the command
// makes the wall.
func runner(ctx context.Context, args []string) error {
	// What follows the minutes belongs to the command, flags too.
	if len(args) < 3 {
		return fmt.Errorf("%w: runner <name> <minutes> <command> [argument...]", errUsage)
	}
	minutes, err := strconv.Atoi(args[1])
	// claim takes at most 360, and the lease is one minute longer than the limit.
	if err != nil || minutes < 1 || minutes > 359 {
		return fmt.Errorf("%w: runner: minutes is 1 to 359", errUsage)
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	in := store.ClaimInput{Name: args[0], Minutes: minutes + 1, WaitS: 25}
	for pause := time.Duration(0); ctx.Err() == nil; {
		var out store.ClaimOutput
		_, err := c.call(ctx, "claim", in, &out)
		if err == nil && out.Job != nil {
			// A signal ends no job: it is finished and reported.
			err = c.runJob(context.WithoutCancel(ctx), out.Job, time.Duration(minutes)*time.Minute, args[2:])
		}
		var e *talea.Error
		switch {
		case errors.As(err, &e) && e.Code == "denied":
			return err // 401 or 403: the supervisor shows an expired token
		case err == nil:
			pause = 0
		case ctx.Err() == nil:
			pause = min(max(2*pause, time.Second), time.Minute)
			fmt.Fprintf(os.Stderr, "tal runner: %v; again in %s\n", err, pause)
			select {
			case <-ctx.Done():
			case <-time.After(pause):
			}
		}
	}
	return nil
}

// runJob runs one claimed job and reports it. An error is a refused token.
func (c *client) runJob(ctx context.Context, job *store.CheckJob, limit time.Duration, command []string) error {
	start := time.Now()
	in := store.CheckSetInput{Repo: job.Repo, ChangesetID: job.ChangesetID.String(), Name: job.Name, State: "pass",
		Attempt: job.Attempt, RequestedAt: job.RequestedAt}
	log, err := c.test(ctx, job, start.Add(limit), command)
	var e *talea.Error
	if errors.As(err, &e) && e.Code == "denied" {
		return err
	}
	if err != nil {
		in.State = "fail"
		if len(log) > 0 && log[len(log)-1] != '\n' {
			log = append(log, '\n')
		}
		log = fmt.Appendf(log, "[runner] %v\n", err)
	}
	in.Output = strings.ToValidUTF8(string(log[max(0, len(log)-logKept):]), "\uFFFD")

	// The report is repeated until the lease ends.
	lease, cancel := context.WithDeadline(ctx, start.Add(limit+time.Minute))
	defer cancel()
	for pause := time.Second; ; pause = min(2*pause, time.Minute) {
		var out store.CheckSetOutput
		_, err := c.call(lease, "check_set", in, &out)
		var answer *talea.Error
		switch {
		case err == nil:
			fmt.Fprintf(os.Stderr, "tal runner: %s %s %s: %s\n", in.Repo, in.ChangesetID, in.Name, out.State)
			return nil
		case errors.As(err, &answer) && answer.Code == "denied":
			return err
		case answer != nil && answer.Code != "rate_limited" && answer.Code != "unavailable" || lease.Err() != nil:
			fmt.Fprintf(os.Stderr, "tal runner: %s %s %s: not reported: %v\n", in.Repo, in.ChangesetID, in.Name, err)
			return nil
		}
		select {
		case <-lease.Done():
		case <-time.After(pause):
		}
	}
}

// test gives the command the files of the job as its standard input. It passed
// if the error is nil. The end of what it wrote comes back.
func (c *client) test(ctx context.Context, job *store.CheckJob, end time.Time, command []string) ([]byte, error) {
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	tree, err := c.fetchTree(ctx, job.Tree)
	if err != nil {
		return nil, fmt.Errorf("the files did not all arrive: %w", err)
	}
	defer tree.Close()

	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "TAL_") }),
		"TAL_REPO="+job.Repo, "TAL_CHANGESET="+job.ChangesetID.String(), "TAL_GIT_ID="+job.GitID.String())
	var log tail
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tree, &log, &log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var late atomic.Bool
	cmd.Cancel = func() error {
		late.Store(true)
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = killAfter
	err = cmd.Run()
	if cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // nothing of a job goes on
	}
	switch {
	case late.Load() || cmd.Process == nil && ctx.Err() != nil:
		return log.b, errors.New("the time limit was reached")
	case cmd.ProcessState != nil && cmd.ProcessState.Success():
		return log.b, nil // also when a child of it held the output open
	}
	return log.b, err
}

// fetchTree stores the tar of a job in a file without a name. So the command may
// read it at its own pace, or not at all, and a broken one is seen before.
func (c *client) fetchTree(ctx context.Context, path string) (*os.File, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, errors.New("the job has no path of its files")
	}
	f, err := os.CreateTemp("", "tal-job-*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, err
	}
	err = again(ctx, func() error {
		res, err := c.Do(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return err
		}
		if res.StatusCode != http.StatusOK {
			_, err = talea.Answer(res)
			return err
		}
		defer res.Body.Close()
		if err := f.Truncate(0); err != nil {
			return err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		_, err = io.Copy(f, res.Body)
		return err
	})
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// tail keeps the end of what is written to it.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 2*logKept {
		t.b = append(t.b[:0], t.b[len(t.b)-logKept:]...)
	}
	return len(p), nil
}
