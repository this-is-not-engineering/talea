package gitcopy

// Push over HTTPS (git-side.md, "Push"). git receive-pack speaks the protocol
// and takes the pack. Its two hooks ask the server over a socket (hooks.go),
// which checks the objects (quarantine.go) and moves the refs (moves.go).

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	pushMemory      = 1 << 30 // RLIMIT_DATA of receive-pack
	maxCommandBytes = 16 << 20
	dropTime        = 30 * time.Second // the rest of a push that was refused
)

// firstByte is from the commands to the pack; a variable only for the tests.
var firstByte = 10 * time.Minute

// receiver is what the copies keep for pushes. The zero value takes none.
type receiver struct {
	land        LandFunc
	hooks, sock string // set by Hooks
	slots       runSlots

	mu     sync.Mutex
	runs   map[string]*pushRun
	active map[format.RowID]int
}

// pushCommand is one ref of a push, as the client and git write it.
type pushCommand struct {
	Ref string
	Old string
	New string
}

// pushRun is what the server keeps about one git receive-pack, under a random
// name that only the hooks of that run have.
type pushRun struct {
	id      string
	ctx     context.Context // of the request
	r       *http.Request
	caller  *access.Caller
	repo    *store.Repo
	dir     string
	sent    uint32 // the objects that the client says it sends
	shallow bool

	mu      sync.Mutex
	state   string // "new", "checking", "accepted", "done"
	kept    []pushedKept
	release func()         // of the maintenance lock; nil: not taken
	hooks   sync.WaitGroup // the hook calls that work for this run
}

func (run *pushRun) advance(from, to string) bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.state != from {
		return false
	}
	run.state = to
	return true
}

func (run *pushRun) unlock() {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.release != nil {
		run.release()
		run.release = nil
	}
}

func (c *Copies) receiveArgs(rest ...string) []string {
	return append([]string{
		"-c", "core.hooksPath=" + c.push.hooks, "-c", "receive.procReceiveRefs=refs",
		"-c", "receive.fsckObjects=true", "-c", "receive.unpackLimit=1", "-c", "receive.autogc=false",
		"-c", "receive.maxInputSize=2147483648", "-c", "receive.advertiseAtomic=true",
		"-c", "receive.hideRefs=refs/changes",
		// The ids of the refs of a shared object store are not for this caller.
		"-c", "core.alternateRefsCommand=true",
		"receive-pack",
	}, rest...)
}

// mayPush is steps 3 and 4 of the door for a push.
func (c *Copies) mayPush(ctx context.Context, caller *access.Caller, repo *store.Repo) *refusal {
	switch {
	case c.push.sock == "":
		return &refusal{status: http.StatusForbidden, text: "this server does not take pushes yet"}
	case caller.Anonymous:
		return &refusal{status: http.StatusUnauthorized, text: "login needed"}
	}
	var may bool
	if err := c.view(ctx, func(tx *sql.Tx) (err error) {
		may, err = access.MayPush(ctx, tx, caller, &repo.Access)
		return err
	}); err != nil {
		return busyRefusal(err)
	}
	denied := func(format string) *refusal {
		return &refusal{status: http.StatusForbidden, text: fmt.Sprintf(format, repo.Name)}
	}
	switch {
	case !may:
		return denied("denied: you may read %s, but not push to it")
	case repo.Mode == "following":
		return denied("denied: %s follows another server; push there")
	case repo.Mode == "archived":
		return denied("denied: %s is archived")
	}
	return nil
}

// advertisePush is step 1 of a push: the list of refs.
func (c *Copies) advertisePush(w http.ResponseWriter, r *http.Request, dir string) error {
	w.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
	w.Header().Set("Cache-Control", "no-cache")
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out := &reply{w: w, rc: http.NewResponseController(w), cancel: cancel,
		first: []byte(pkt("# service=git-receive-pack\n") + "0000")}
	err := Run(ctx, Command{Args: c.receiveArgs("--http-backend-info-refs", dir), Stdout: out, Timeout: runLimit})
	if out.end() && err != nil {
		return fmt.Errorf("%w: %w", errAnswered, err)
	}
	return err
}

// pushRequest is what the server reads of a push before git does.
type pushRequest struct {
	commands []pushCommand
	caps     []string
	shallow  bool
}

// sends says whether a pack follows the commands.
func (p *pushRequest) sends() bool {
	return slices.ContainsFunc(p.commands, func(c pushCommand) bool { return !isZero(c.New) })
}

func isZero(id string) bool { return id == strings.Repeat("0", 40) }

func isOID(id string) bool { return len(id) == 40 && strings.Trim(id, "0123456789abcdef") == "" }

// readCommands reads the packets up to the first flush. head is the bytes that
// were read, for git.
func readCommands(r io.Reader, limit int) (head []byte, req pushRequest, err error) {
	bad := errors.New("this is not a push request")
	for {
		var n [4]byte
		if _, err := io.ReadFull(r, n[:]); err != nil {
			return head, req, err
		}
		size, err := strconv.ParseUint(string(n[:]), 16, 32)
		if err != nil || size > 65520 || size != 0 && size <= 4 {
			return head, req, bad
		}
		head = append(head, n[:]...)
		if size == 0 {
			return head, req, nil
		}
		line := make([]byte, size-4)
		if _, err := io.ReadFull(r, line); err != nil {
			return head, req, err
		}
		if head = append(head, line...); len(head) > limit {
			return head, req, errors.New("too many refs in one push")
		}
		text, caps, found := strings.Cut(string(line), "\x00")
		if found {
			req.caps = strings.Fields(caps)
		}
		text = strings.TrimSuffix(text, "\n")
		if strings.HasPrefix(text, "shallow ") {
			req.shallow = true
			continue
		}
		f := strings.SplitN(text, " ", 3)
		if len(f) != 3 || !isOID(f[0]) || !isOID(f[1]) || f[2] == "" {
			return head, req, bad
		}
		req.commands = append(req.commands, pushCommand{Ref: f[2], Old: f[0], New: f[1]})
	}
}

// refusedReport is the answer of a push that is refused before git runs: the
// report of receive-pack, so that git shows the text for each ref.
func refusedReport(req pushRequest, text string) []byte {
	if len(req.commands) == 0 {
		return []byte(pkt("ERR " + text + "\n"))
	}
	var status bytes.Buffer
	status.WriteString(pkt("unpack " + text + "\n"))
	for _, cmd := range req.commands {
		status.WriteString(pkt("ng " + cmd.Ref + " " + text + "\n"))
	}
	status.WriteString("0000")
	if !slices.Contains(req.caps, "side-band-64k") {
		return status.Bytes()
	}
	var out bytes.Buffer
	for part := range slices.Chunk(status.Bytes(), 65515) {
		fmt.Fprintf(&out, "%04x\x01", len(part)+5)
		out.Write(part)
	}
	out.WriteString("0000")
	return out.Bytes()
}

// feed is the request as git reads it. Run may give up on its copy of it while
// the last read still waits, so the reads take turns.
type feed struct {
	mu sync.Mutex
	r  io.Reader
	rc *http.ResponseController
}

func (f *feed) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.r.Read(p)
	if err == io.EOF {
		// Or the server takes the silence of a client that waits for a dead one.
		f.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

// receivePack is POST git-receive-pack: one push.
func (c *Copies) receivePack(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	w.Header().Set("Cache-Control", "no-cache")
	rc := http.NewResponseController(w)
	rc.EnableFullDuplex() // git answers while it reads; HTTP/2 does so anyway
	rc.SetReadDeadline(time.Now().Add(quiet))
	body := &patient{r: r.Body, rc: rc}
	caller, repo, no := c.door(r)
	if no == nil {
		no = c.mayPush(ctx, caller, repo)
	}
	var req pushRequest
	// The client gets the reason, not a broken pipe: the rest is read and dropped.
	refuse := func(no *refusal) {
		c.log(ctx, "git_receive_pack", caller, r, no)
		rc.SetWriteDeadline(time.Now().Add(quiet))
		w.Write(refusedReport(req, no.text))
		rc.Flush()
		rc.SetReadDeadline(time.Now().Add(dropTime))
		io.Copy(io.Discard, r.Body)
	}
	if r.Header.Get("Content-Encoding") != "" {
		refuse(&refusal{text: "a compressed push cannot be read"})
		return
	}
	// The commands are kept in memory, up to 16 MiB of them: only for a caller
	// who may push and counts against git_at_once.
	done := func() {}
	if no == nil {
		done, no = c.hold(ctx, caller, r, "git_at_once")
	}
	defer done()
	limit := maxCommandBytes
	if no != nil {
		limit = smallRequest
	}
	head, req, err := readCommands(body, limit)
	if err != nil {
		req = pushRequest{}
		if no == nil {
			no = &refusal{text: "this is not a push request", cause: err}
		}
		refuse(no)
		return
	}
	if len(req.commands) == 0 {
		return // git tries the way before it sends a large request
	}
	if no != nil {
		refuse(no)
		return
	}
	release, ok := c.push.slots.take(ctx, repo.Access.ID)
	if !ok {
		refuse(busyRefusal(nil))
		return
	}
	defer release()
	// The push ends if the home is lost, or the lease is not renewed in time:
	// also while it waits for the client.
	ctx, ended := c.running(ctx, repo.Access.ID, true)
	defer ended()
	defer context.AfterFunc(ctx, func() {
		if store.Blocked(ctx) {
			rc.SetReadDeadline(time.Now())
			rc.SetWriteDeadline(time.Now())
		}
	})()
	dir, err := c.ready(ctx, repo)
	if err != nil {
		refuse(busyRefusal(err))
		return
	}
	// A repack does not prune what this run may still read.
	defer c.Reading(repo.Access.ID)()

	run := &pushRun{ctx: ctx, r: r, caller: caller, repo: repo, dir: dir, shallow: req.shallow, state: "new"}
	if req.sends() {
		header := make([]byte, 12)
		rc.SetReadDeadline(time.Now().Add(firstByte))
		if _, err := io.ReadFull(r.Body, header); err != nil {
			refuse(&refusal{text: "the pack did not come", cause: err})
			return
		}
		run.sent = binary.BigEndian.Uint32(header[8:])
		head = append(head, header...)
	}
	sock, err := filepath.Rel(dir, c.push.sock) // short, whatever data_dir is called
	if err != nil {
		refuse(busyRefusal(err))
		return
	}
	c.startRun(run)
	failed := true
	defer func() { c.endRun(run, failed) }()

	// A removal that begins now ends the push.
	serving, finished := c.Store.Serving(ctx, repo.Access.ID)
	defer finished()
	// The read that waits for the client ends as well, also one that begins now.
	body.cut = serving
	stop := context.AfterFunc(serving, func() {
		if store.Blocked(serving) {
			rc.SetReadDeadline(time.Now())
		}
	})
	defer stop()
	gitCtx, cancel := context.WithCancel(serving)
	defer cancel()
	// A check stops with git, also one whose git was killed.
	run.ctx = gitCtx
	out := &reply{w: w, rc: rc, cancel: cancel}
	in := &feed{r: io.MultiReader(bytes.NewReader(head), body), rc: rc}
	err = Run(gitCtx, Command{
		Args: c.receiveArgs("--stateless-rpc", dir), Protocol: r.Header.Get("Git-Protocol"),
		Env:   []string{"TAL_RUN=" + run.id, "TAL_SOCK=" + sock},
		Stdin: in, Stdout: out, DataLimit: pushMemory, Timeout: runLimit, ExtraFiles: c.held(),
	})
	sent := out.end()
	failed = err != nil && !errors.Is(err, exec.ErrWaitDelay)
	switch {
	case failed && (sent || store.Blocked(serving)):
		c.log(ctx, "git_receive_pack", caller, r, &refusal{text: "cut", cause: err})
		panic(http.ErrAbortHandler)
	case failed:
		refuse(busyRefusal(err))
		return
	}
	c.log(ctx, "git_receive_pack", caller, r, nil)
	rc.SetReadDeadline(time.Now().Add(dropTime))
	io.Copy(io.Discard, in)
}

func (c *Copies) startRun(run *pushRun) {
	var b [32]byte
	rand.Read(b[:])
	run.id = hex.EncodeToString(b[:])
	c.push.mu.Lock()
	defer c.push.mu.Unlock()
	if c.push.runs == nil {
		c.push.runs, c.push.active = map[string]*pushRun{}, map[format.RowID]int{}
	}
	c.push.runs[run.id] = run
	c.push.active[run.repo.Access.ID]++
}

// endRun forgets the run, after the hook calls that still work for it: a move
// goes on without its git, and needs the maintenance lock until it has ended.
// A git that was stopped leaves its quarantine: after a failed run it is deleted
// if no other push runs here, else when it is older than any run.
func (c *Copies) endRun(run *pushRun, failed bool) {
	c.push.mu.Lock()
	delete(c.push.runs, run.id)
	c.push.mu.Unlock()
	run.hooks.Wait()
	run.unlock()
	c.push.mu.Lock()
	defer c.push.mu.Unlock()
	id := run.repo.Access.ID
	c.push.active[id]--
	alone := c.push.active[id] == 0
	if alone {
		delete(c.push.active, id)
	}
	// Also after a good run: a server that died in a push left its quarantine.
	left, _ := filepath.Glob(filepath.Join(run.dir, "objects", "tmp_objdir-incoming-*"))
	for _, path := range left {
		if info, err := os.Stat(path); failed && alone || err == nil && time.Since(info.ModTime()) > runLimit {
			if err := os.RemoveAll(path); err != nil {
				c.Log.Warn("delete a quarantine", "path", path, "cause", err.Error())
			}
		}
	}
}

// pushSlots are the runs of receive-pack: one for each processor, and one
// repository gets at most half.
func pushSlots() runSlots {
	n := runtime.NumCPU()
	return runSlots{all: make(chan struct{}, n), half: max(1, n/2), repos: map[format.RowID]chan struct{}{}}
}
