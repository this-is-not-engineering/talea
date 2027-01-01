package gitcopy

// The program in the role of a git hook (servers.md): data_dir/hooks holds links
// to it, and git starts it by the name of the hook. It only carries what git
// says to the server and back.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/this-is-not-engineering/talea/internal/internalpb"
)

// IsHook says whether git started this program as a hook.
func IsHook(arg0 string) bool {
	name := filepath.Base(arg0)
	return name == "pre-receive" || name == "proc-receive" || name == "pack-objects"
}

// RunHook does the work of the hook arg0 and gives the exit status. msg goes to
// the person who pushes.
func RunHook(arg0 string, in io.Reader, out, msg io.Writer) int {
	if filepath.Base(arg0) == "pack-objects" {
		return packObjectsHook(os.Args[1:], in, out, msg)
	}
	var err error
	if filepath.Base(arg0) == "pre-receive" {
		var accepted bool
		if accepted, err = preReceiveHook(in, msg); err == nil && !accepted {
			return 1
		}
	} else {
		err = procReceiveHook(in, out, msg)
	}
	if err != nil {
		// What the server did is not known here; the cause is in its log.
		fmt.Fprintln(msg, "The server did not answer. Run git fetch to see what it took.")
		return 1
	}
	return 0
}

// callServer makes one call over the socket of the server that started git.
func callServer(limit time.Duration, call func(context.Context, internalpb.GitHookServiceClient) error) error {
	sock := os.Getenv("TAL_SOCK")
	conn, err := grpc.NewClient("passthrough:///hook", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy(),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxHookCall), grpc.MaxCallSendMsgSize(maxHookCall)),
		// The path is relative, so that it stays short: no address holds it.
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", sock)
		}))
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	return call(ctx, internalpb.NewGitHookServiceClient(conn))
}

// command is one command of a push, with the ids as git writes them.
func command(ref, old, next string) (*internalpb.PushCommand, error) {
	a, errOld := hex.DecodeString(old)
	b, errNew := hex.DecodeString(next)
	return &internalpb.PushCommand{Ref: []byte(ref), OldGitId: a, NewGitId: b}, errors.Join(errOld, errNew)
}

func preReceiveHook(in io.Reader, msg io.Writer) (accepted bool, err error) {
	req := &internalpb.PreReceiveRequest{RunId: os.Getenv("TAL_RUN")}
	if q := os.Getenv("GIT_QUARANTINE_PATH"); q != "" {
		req.Quarantine = filepath.Base(q)
	}
	lines := bufio.NewScanner(in)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		f := strings.SplitN(lines.Text(), " ", 3)
		if len(f) != 3 {
			return false, errors.New("a strange line from git")
		}
		c, err := command(f[2], f[0], f[1])
		if err != nil {
			return false, err
		}
		req.Commands = append(req.Commands, c)
	}
	if err := lines.Err(); err != nil {
		return false, err
	}
	var res *internalpb.PreReceiveResponse
	if err := callServer(hookTime+time.Minute, func(ctx context.Context, server internalpb.GitHookServiceClient) (err error) {
		res, err = server.PreReceive(ctx, req)
		return err
	}); err != nil {
		return false, err
	}
	for _, line := range res.Messages {
		fmt.Fprintln(msg, line)
	}
	return res.Accepted, nil
}

// readPkt reads one packet. A flush packet gives ok false.
func readPkt(r io.Reader) (line string, ok bool, err error) {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return "", false, err
	}
	size, err := strconv.ParseUint(string(n[:]), 16, 32)
	if err != nil || size != 0 && size < 4 || size > 65520 {
		return "", false, errors.New("a packet without a length")
	}
	if size == 0 {
		return "", false, nil
	}
	b := make([]byte, size-4)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", false, err
	}
	return string(b), true, nil
}

// readSection reads packets up to a flush.
func readSection(r io.Reader) (lines []string, err error) {
	for {
		line, ok, err := readPkt(r)
		if err != nil || !ok {
			return lines, err
		}
		lines = append(lines, strings.TrimSuffix(line, "\n"))
	}
}

// procReceiveHook speaks the protocol of proc-receive (githooks(5)).
func procReceiveHook(in io.Reader, out, msg io.Writer) error {
	hello, err := readSection(in)
	if err != nil || len(hello) == 0 {
		return errors.Join(errors.New("no version from git"), err)
	}
	version, features, _ := strings.Cut(hello[0], "\x00")
	if version != "version=1" {
		return errors.New("git speaks another version")
	}
	req := &internalpb.ProcReceiveRequest{RunId: os.Getenv("TAL_RUN")}
	answer := "version=1"
	for _, f := range strings.Fields(features) {
		if f == "atomic" {
			req.Atomic = true
			answer += "\x00atomic"
		}
	}
	if _, err := io.WriteString(out, pkt(answer+"\n")+"0000"); err != nil {
		return err
	}
	commands, err := readSection(in)
	if err != nil {
		return err
	}
	for _, line := range commands {
		f := strings.SplitN(line, " ", 3)
		if len(f) != 3 {
			return errors.New("a strange command from git")
		}
		c, err := command(f[2], f[0], f[1])
		if err != nil {
			return err
		}
		req.Commands = append(req.Commands, c)
	}
	var res *internalpb.ProcReceiveResponse
	if err := callServer(hookTime+time.Minute, func(ctx context.Context, server internalpb.GitHookServiceClient) (err error) {
		res, err = server.ProcReceive(ctx, req)
		return err
	}); err != nil {
		return err
	}
	for _, line := range res.Messages {
		fmt.Fprintln(msg, line)
	}
	var w strings.Builder
	for _, r := range res.Results {
		if r.Refusal != "" {
			w.WriteString(pkt("ng " + string(r.Ref) + " " + r.Refusal + "\n"))
			continue
		}
		w.WriteString(pkt("ok " + string(r.Ref) + "\n"))
		if len(r.MovedRef) > 0 {
			w.WriteString(pkt("option refname " + string(r.MovedRef) + "\n"))
			w.WriteString(pkt("option old-oid " + hex.EncodeToString(r.OldGitId) + "\n"))
			w.WriteString(pkt("option new-oid " + hex.EncodeToString(r.NewGitId) + "\n"))
		}
	}
	w.WriteString("0000")
	_, err = io.WriteString(out, w.String())
	return err
}

// packObjectsHook stands for git pack-objects (uploadpack.packObjectsHook):
// args are "git" and what follows it, in the pack goes out. The pack comes from
// the server, or from a git pack-objects that the hook starts itself.
func packObjectsHook(args []string, in io.Reader, out, msg io.Writer) int {
	input, err := io.ReadAll(in)
	if err != nil || len(args) < 2 || args[0] != "git" {
		fmt.Fprintln(msg, "The request for a pack cannot be read.")
		return 1
	}
	args = args[1:]
	var wrote, own bool
	err = callServer(runLimit, func(ctx context.Context, server internalpb.GitHookServiceClient) error {
		stream, err := server.PackObjects(ctx, &internalpb.PackObjectsRequest{RunId: os.Getenv("TAL_RUN"), Args: args, Input: input})
		if err != nil {
			return err
		}
		for {
			res, err := stream.Recv()
			switch {
			case err == io.EOF:
				return nil
			case err != nil:
				return err
			case res.GetRunYourself():
				own = true
			default:
				wrote = true
				if _, err := out.Write(res.GetData()); err != nil {
					return err
				}
			}
		}
	})
	// Aborted is the server's word for a git that failed. A server that did not
	// answer at all is no reason to fail the fetch.
	if err != nil && (wrote || status.Code(err) == codes.Aborted) {
		fmt.Fprintln(msg, "The server could not make the pack. Try again.")
		return 1
	}
	if err == nil && !own {
		return 0
	}
	cmd := exec.Command("git", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(input), out, msg
	if err := cmd.Run(); err != nil {
		return 1
	}
	return 0
}
