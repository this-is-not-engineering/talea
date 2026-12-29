package gitcopy

// The program in the role of a git hook (servers.md): data_dir/hooks holds links
// to it, and git starts it by the name of the hook. It only carries what git
// says to the server and back.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// IsHook says whether git started this program as a hook.
func IsHook(arg0 string) bool {
	name := filepath.Base(arg0)
	return name == "pre-receive" || name == "proc-receive"
}

// RunHook does the work of the hook arg0 and gives the exit status. msg goes to
// the person who pushes.
func RunHook(arg0 string, in io.Reader, out, msg io.Writer) int {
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

func callServer(method string, request, response any) error {
	sock := os.Getenv("TAL_SOCK")
	client := &http.Client{Timeout: hookTime + time.Minute, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", sock)
		},
	}}
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	res, err := client.Post("http://hook/"+method, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New(res.Status)
	}
	return json.NewDecoder(res.Body).Decode(response)
}

func preReceiveHook(in io.Reader, msg io.Writer) (accepted bool, err error) {
	req := preReceiveRequest{Run: os.Getenv("TAL_RUN")}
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
		req.Commands = append(req.Commands, pushCommand{Old: f[0], New: f[1], Ref: f[2]})
	}
	if err := lines.Err(); err != nil {
		return false, err
	}
	var res preReceiveResponse
	if err := callServer("pre-receive", req, &res); err != nil {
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
	req := procReceiveRequest{Run: os.Getenv("TAL_RUN")}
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
		req.Commands = append(req.Commands, pushCommand{Old: f[0], New: f[1], Ref: f[2]})
	}
	var res procReceiveResponse
	if err := callServer("proc-receive", req, &res); err != nil {
		return err
	}
	for _, line := range res.Messages {
		fmt.Fprintln(msg, line)
	}
	var w strings.Builder
	for _, r := range res.Results {
		if r.Refusal != "" {
			w.WriteString(pkt("ng " + r.Ref + " " + r.Refusal + "\n"))
			continue
		}
		w.WriteString(pkt("ok " + r.Ref + "\n"))
		if r.MovedRef != "" {
			w.WriteString(pkt("option refname " + r.MovedRef + "\n"))
			w.WriteString(pkt("option old-oid " + r.Old + "\n"))
			w.WriteString(pkt("option new-oid " + r.New + "\n"))
		}
	}
	w.WriteString("0000")
	_, err = io.WriteString(out, w.String())
	return err
}
