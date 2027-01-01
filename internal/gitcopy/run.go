// Package gitcopy runs git's programs and knows the layout of the git copy.
// docs/design/servers.md ("Git programs on the server") is the specification.
package gitcopy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// Command is one run of a git program.
type Command struct {
	// GitDir is the absolute path for --git-dir. It is empty for upload-pack and
	// receive-pack, which get the path as their argument.
	GitDir string
	// Args come after the common settings, so they may begin with further ones.
	Args []string
	// Plain leaves out the settings of a git copy. With attr.tree set, check-attr
	// would read no file.
	Plain    bool
	Env      []string // further variables, such as TAL_RUN
	Protocol string   // GIT_PROTOCOL as the client sent it
	Dir      string   // working directory
	// Stdin must end or fail by itself: Run returns only when it has been read.
	Stdin io.Reader
	// Loose is for input that does not end by itself: Run does not wait for it,
	// and the read of it ends when the source does.
	Loose  bool
	Stdout io.Writer
	Stderr io.Writer // gets all of standard error; an Error keeps only its head
	// ExtraFiles hands the lock of data_dir to the programs that write refs, and to repack.
	ExtraFiles []*os.File
	DataLimit  uint64        // RLIMIT_DATA, for a program that reads a pack from outside; 0 sets none
	Timeout    time.Duration // 0: only the context
	MaxOutput  int64         // bytes of standard output; 0: any number
	Nice       int           // of the whole process group; 0: as this server
}

// Error is a git program that did not end well. It counts as "unavailable".
type Error struct {
	Args   []string
	Stderr []byte // at most the first 64 KiB
	// Err is that of the context if it stopped the program, format.ErrTooLarge
	// for too much output, else that of the process.
	Err error
}

func (e *Error) Error() string {
	return fmt.Sprintf("git %s: %v: %s", strings.Join(e.Args, " "), e.Err, bytes.TrimSpace(e.Stderr))
}

func (e *Error) Unwrap() []error { return []error{db.ErrUnavailable, e.Err} }

// settings go to every program that works on a git copy.
var settings = []string{
	"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "core.fsync=pack,reference",
	"-c", "core.bigFileThreshold=16m", "-c", "transfer.hideRefs=refs/tal",
	"-c", "pack.threads=1", "-c", "pack.windowMemory=64m", "-c", "pack.deltaCacheSize=64m",
	// Without this git asks the .gitattributes of HEAD, whose patterns can run for ever.
	"-c", "attr.tree=4b825dc642cb6eb9a060e54bf8d69288fbee4904",
}

// killAfter is the time between SIGTERM and SIGKILL. A test sets it shorter.
var killAfter = 5 * time.Second

// Run starts git in its own process group and waits for it. The environment is
// built from nothing. When the context ends, the group gets SIGTERM, and SIGKILL
// after 5 seconds.
func Run(ctx context.Context, c Command) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if c.Timeout > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, c.Timeout)
		defer stop()
	}

	var args []string
	if c.GitDir != "" {
		args = append(args, "--git-dir="+c.GitDir)
	}
	if !c.Plain {
		args = append(args, settings...)
	}
	cmd := exec.CommandContext(ctx, "git", append(args, c.Args...)...)
	cmd.Dir = c.Dir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "HOME=/nonexistent",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
	}, c.Env...)
	switch c.Protocol {
	case "version=0", "version=1", "version=2":
		cmd.Env = append(cmd.Env, "GIT_PROTOCOL="+c.Protocol)
	}
	cmd.ExtraFiles = c.ExtraFiles
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	cmd.Stdout = c.Stdout
	if c.MaxOutput > 0 && c.Stdout != nil {
		cmd.Stdout = &capped{w: c.Stdout, left: c.MaxOutput, over: func() { cancel(format.ErrTooLarge) }}
	}
	stderr := &head{}
	cmd.Stderr = stderr
	if c.Stderr != nil {
		cmd.Stderr = io.MultiWriter(stderr, c.Stderr)
	}
	var in *gate
	if c.Stdin != nil {
		in = &gate{r: c.Stdin, open: make(chan struct{})}
		if !c.Loose {
			cmd.Stdin = in
		} else {
			pipe, err := cmd.StdinPipe()
			if err != nil {
				return &Error{Args: c.Args, Err: err}
			}
			go func() {
				io.Copy(pipe, in)
				pipe.Close()
			}()
		}
	}

	var kill *time.Timer
	cmd.Cancel = func() error {
		pid := cmd.Process.Pid
		kill = time.AfterFunc(killAfter, func() { syscall.Kill(-pid, syscall.SIGKILL) })
		return syscall.Kill(-pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = killAfter + 5*time.Second

	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		if in != nil {
			in.err = err
			close(in.open) // or the reader of Loose input waits for ever
		}
		return &Error{Args: c.Args, Err: err}
	}
	service := serviceOf(c.Args)
	db.GitProcesses.Add(1, service)
	// git gets no byte of input before its limits are set.
	limitErr := limit(cmd.Process.Pid, c.DataLimit)
	if c.Nice != 0 {
		// A lower priority is a courtesy: without it the work is the same.
		syscall.Setpriority(syscall.PRIO_PGRP, cmd.Process.Pid, c.Nice)
	}
	if limitErr != nil {
		cancel(limitErr)
	}
	if in != nil {
		in.err = limitErr
		close(in.open)
	}
	err := cmd.Wait()
	db.GitProcesses.Add(-1, service)
	if s := cmd.ProcessState; s != nil {
		db.GitCPUSeconds.Add((s.UserTime() + s.SystemTime()).Seconds(), service)
	}
	if kill != nil {
		kill.Stop()
	}
	// A program that ended well has done its work, even if the context ended just after.
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	// Nothing that git started may stay behind.
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	return &Error{Args: c.Args, Stderr: stderr.b, Err: err}
}

// serviceOf is the git program of a command line, without the settings before it.
func serviceOf(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "-c" || args[i] == "--shallow-file" {
			i++
		} else {
			return args[i]
		}
	}
	return ""
}

// gate holds back the input until open is closed.
type gate struct {
	r    io.Reader
	open chan struct{}
	err  error
}

func (g *gate) Read(p []byte) (int, error) {
	<-g.open
	if g.err != nil {
		return 0, g.err
	}
	return g.r.Read(p)
}

type capped struct {
	w    io.Writer
	left int64
	over func()
}

func (c *capped) Write(p []byte) (int, error) {
	if int64(len(p)) > c.left {
		c.over()
		return 0, format.ErrTooLarge
	}
	c.left -= int64(len(p))
	return c.w.Write(p)
}

// head keeps the first 64 KiB and drops the rest.
type head struct{ b []byte }

func (h *head) Write(p []byte) (int, error) {
	h.b = append(h.b, p[:min(len(p), 64<<10-len(h.b))]...)
	return len(p), nil
}

// Version gives the version of the installed git, such as "2.43.0". It refuses
// one older than 2.43, the oldest that the design was tried with.
func Version(ctx context.Context) (string, error) {
	var out bytes.Buffer
	if err := Run(ctx, Command{Plain: true, Args: []string{"version"}, Stdout: &out}); err != nil {
		return "", err
	}
	return checkVersion(out.String())
}

func checkVersion(out string) (string, error) {
	var major, minor int
	if _, err := fmt.Sscanf(out, "git version %d.%d", &major, &minor); err != nil || major < 2 || major == 2 && minor < 43 {
		return "", fmt.Errorf("git 2.43 or newer is needed, found %q", strings.TrimSpace(out))
	}
	return strings.Fields(out)[2], nil
}
