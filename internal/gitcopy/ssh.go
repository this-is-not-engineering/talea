package gitcopy

// One git command over SSH (git-side.md, "SSH details" and "One fetch"). The
// door, the check of the ids and the hooks are those of HTTPS.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// Variables only for the tests.
var firstCommand = 6 * time.Hour // from the list of refs to the commands of a push

// SSHSession is one exec of git-upload-pack, git-receive-pack or
// git-lfs-authenticate on a connection that has signed with a registered key.
type SSHSession struct {
	Service     string // "git-upload-pack", "git-receive-pack" or "git-lfs-authenticate"
	Repo        string // owner/name in lower case, without .git
	Fingerprint []byte // of the key that signed
	Addr        netip.Addr
	Protocol    string // GIT_PROTOCOL: "", "version=1" or "version=2"
	In          io.Reader
	Out         io.Writer
	Errors      io.Writer // of git-lfs-authenticate: what it prints for a person
	Upload      bool      // of git-lfs-authenticate
	Cut         func()    // closes the connection: the time limit of a quiet client
}

// sshRun is a session with its time limits.
type sshRun struct {
	SSHSession
	r       *http.Request // the address and the path, for what HTTPS shares
	in, out int64         // bytes

	mu   sync.Mutex
	wait time.Duration // for the next block of input; 0: none
	then time.Duration // the wait once a byte has come; 0: as before
}

func (s *sshRun) limit(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wait, s.then = d, 0
}

// begin gives the client d to start to speak; then it may not stop.
func (s *sshRun) begin(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wait, s.then = d, quiet
}

// Read cuts a client that says nothing for the time of limit.
func (s *sshRun) Read(p []byte) (int, error) {
	s.mu.Lock()
	wait := s.wait
	s.mu.Unlock()
	if wait > 0 {
		defer time.AfterFunc(wait, s.Cut).Stop()
	}
	n, err := s.In.Read(p)
	s.mu.Lock()
	s.in += int64(n)
	if n > 0 && s.then > 0 {
		s.wait, s.then = s.then, 0
	}
	s.mu.Unlock()
	return n, err
}

// Write cuts a client that takes nothing.
func (s *sshRun) Write(p []byte) (int, error) {
	defer time.AfterFunc(quiet, s.Cut).Stop()
	n, err := s.Out.Write(p)
	s.mu.Lock()
	s.out += int64(n)
	s.mu.Unlock()
	return n, err
}

// ServeSSH runs one git command of an SSH session and gives its exit status.
// ctx ends when the connection does.
func (c *Copies) ServeSSH(ctx context.Context, session SSHSession) int {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
	if err != nil {
		return 1
	}
	owner, name, _ := strings.Cut(session.Repo, "/")
	r.SetPathValue("owner", owner)
	r.SetPathValue("name", name)
	r.RemoteAddr = netip.AddrPortFrom(session.Addr, 0).String()
	s := &sshRun{SSHSession: session, r: r}
	op := "git_upload_pack"
	switch s.Service {
	case "git-receive-pack":
		op = "git_receive_pack"
	case "git-lfs-authenticate":
		op = "git_lfs_authenticate"
	}
	defer func(start time.Time) {
		db.RequestSeconds.Since(start, op, "git_ssh")
		s.mu.Lock()
		defer s.mu.Unlock()
		db.RequestBytes.Add(float64(s.in), "git_ssh", "in")
		db.RequestBytes.Add(float64(s.out), "git_ssh", "out")
	}(time.Now())
	switch op {
	case "git_receive_pack":
		return c.sshReceive(ctx, s)
	case "git_lfs_authenticate":
		return c.sshAuthenticate(ctx, s)
	}
	return c.sshUpload(ctx, s)
}

// sshDoor is steps 1 to 4 of "The door", run again for each request of a
// session: a revoked key or a lost right stops it there.
func (c *Copies) sshDoor(ctx context.Context, s *sshRun) (*access.Caller, *store.Repo, *refusal) {
	caller := &access.Caller{Anonymous: true, Via: "git_ssh"}
	err := c.view(ctx, func(tx *sql.Tx) error {
		found, err := access.Resolve(ctx, tx, access.Credential{Fingerprint: s.Fingerprint}, "git_ssh")
		if err == nil {
			caller = found
		}
		return err
	})
	switch {
	case errors.Is(err, access.ErrToken):
		db.AuthFailures.Add(1, "git_ssh")
		return caller, nil, &refusal{status: http.StatusUnauthorized, text: "the key is not valid", cause: err}
	case err != nil:
		return caller, nil, busyRefusal(err)
	}
	repo, no := c.openRepo(ctx, caller, s.Repo)
	return caller, repo, no
}

// no sends a refusal as a packet, which git prints as "remote error".
func (c *Copies) no(ctx context.Context, op string, caller *access.Caller, s *sshRun, no *refusal) int {
	c.log(ctx, op, caller, s.r, no)
	io.WriteString(s, pkt("ERR "+no.text+"\n"))
	return 1
}

// sshSection reads packets up to and with a flush packet, and for protocol 0
// also up to "done": what a client sends before it waits for an answer.
func sshSection(r io.Reader, v2 bool, first func()) ([]byte, error) {
	var out []byte
	for {
		var n [4]byte
		if _, err := io.ReadFull(r, n[:]); err != nil {
			if err == io.EOF && len(out) > 0 {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		if len(out) == 0 && first != nil {
			first()
		}
		size, ok := packetLength(n)
		if !ok {
			return nil, errors.New("a packet has no length")
		}
		out = append(out, n[:]...)
		if len(out)+max(size-4, 0) > maxRequest {
			return nil, errors.New("the request is too large")
		}
		if size == 0 {
			return out, nil
		}
		if size <= 2 { // delimiter, end
			continue
		}
		at := len(out)
		out = append(out, make([]byte, size-4)...)
		if _, err := io.ReadFull(r, out[at:]); err != nil {
			return nil, io.ErrUnexpectedEOF
		}
		if !v2 && string(bytes.TrimSuffix(out[at:], []byte("\n"))) == "done" {
			return out, nil
		}
	}
}

func packetLength(n [4]byte) (int, bool) {
	size := 0
	for _, b := range n {
		d := strings.IndexByte("0123456789abcdef", b|0x20)
		if d < 0 || b|0x20 != b && b < 'A' {
			return 0, false
		}
		size = size<<4 | d
	}
	return size, size != 3 && size <= 65520
}

// growing is one request: above smallRequest it counts against git_at_once
// before it is read further, as over HTTPS.
type growing struct {
	r     io.Reader
	n     int
	large func() (func(), *refusal)
	done  func() // nil: not counted
	no    *refusal
}

func (g *growing) Read(p []byte) (int, error) {
	if g.n >= smallRequest && g.done == nil {
		if g.done, g.no = g.large(); g.no != nil {
			return 0, errors.New(g.no.text)
		}
	}
	n, err := g.r.Read(p)
	g.n += n
	return n, err
}

func (g *growing) end() {
	if g.done != nil {
		g.done()
	}
}

// why is the refusal for a request that could not be read.
func (g *growing) why(text string, cause error) *refusal {
	if g.no != nil {
		return g.no
	}
	return &refusal{text: text, cause: cause}
}

func (c *Copies) growing(ctx context.Context, caller *access.Caller, s *sshRun) *growing {
	return &growing{r: s, large: func() (func(), *refusal) { return c.hold(ctx, caller, s.r, "git_large") }}
}

// prepare is what a fetch needs once before git may make a pack: a place in the
// caller's git_at_once and a slot.
func (c *Copies) prepare(ctx context.Context, caller *access.Caller, s *sshRun, repo *store.Repo) (func(), *refusal) {
	done, no := c.hold(ctx, caller, s.r, "git_at_once")
	if no != nil {
		return nil, no
	}
	release, ok := c.slots.take(ctx, repo.Access.ID)
	if !ok {
		done()
		return nil, busyRefusal(nil)
	}
	return func() { release(); done() }, nil
}

// wanted checks the ids of one section and makes the drafts that are wanted.
func (c *Copies) wanted(ctx context.Context, caller *access.Caller, s *sshRun, repo *store.Repo, dir string, body []byte, ids []asked) *refusal {
	wants, no := c.check(ctx, caller, s.r, repo, body, ids)
	if no != nil || len(wants) == 0 {
		return no
	}
	if err := c.derive(ctx, repo.Access.ID, repo.Pool, dir, wants, haveAll); err != nil {
		return busyRefusal(err)
	}
	return nil
}

func (c *Copies) sshUpload(ctx context.Context, s *sshRun) int {
	const op = "git_upload_pack"
	caller, repo, no := c.sshDoor(ctx, s)
	if no == nil {
		no = c.count(ctx, caller, s.r)
	}
	if no != nil {
		return c.no(ctx, op, caller, s, no)
	}
	ctx, ended := c.running(ctx, repo.Access.ID, false)
	defer ended()
	dir, err := c.ready(ctx, repo)
	if err != nil {
		db.GitRefused.Add(1, "behind")
		return c.no(ctx, op, caller, s, busyRefusal(err))
	}
	// A repack does not prune what this session may still read.
	defer c.Reading(repo.Access.ID)()
	// A removal that begins now ends the session.
	ctx, done := c.Store.Serving(ctx, repo.Access.ID)
	defer done()
	defer context.AfterFunc(ctx, func() {
		if store.Blocked(ctx) {
			s.Cut()
		}
	})()
	var shown []string // of the changes that the last list of refs named
	run := func(ctx context.Context, in io.Reader, mode ...string) error {
		return Run(ctx, Command{Args: uploadArgs(shown, append(mode, dir)...),
			Protocol: s.Protocol, Stdin: in, Loose: true, Stdout: s, Timeout: runLimit})
	}
	if s.Protocol != "version=2" {
		return c.sshUploadOne(ctx, s, caller, repo, dir, run)
	}

	// Protocol 2: one run for the abilities and one for each request.
	if err := run(ctx, nil, "--http-backend-info-refs"); err != nil {
		return c.no(ctx, op, caller, s, busyRefusal(err))
	}
	for {
		s.limit(firstByte)
		in := c.growing(ctx, caller, s)
		body, err := sshSection(in, true, func() { s.limit(quiet) })
		in.end() // what follows counts by itself
		if err == io.EOF || err == nil && string(body) == "0000" {
			c.log(ctx, op, caller, s.r, nil)
			return 0
		}
		if err != nil {
			return c.no(ctx, op, caller, s, in.why("this is not a fetch request", err))
		}
		no := func() *refusal {
			var no *refusal
			if caller, repo, no = c.sshDoor(ctx, s); no != nil {
				return no
			}
			command, ids, err := parseUpload(body, true)
			if err != nil || command == "ls-refs" && len(ids) > 0 {
				return &refusal{text: "this is not a fetch request", cause: err}
			}
			if _, err := c.ready(ctx, repo); err != nil {
				return busyRefusal(err)
			}
			if command != "ls-refs" {
				release, no := c.prepare(ctx, caller, s, repo)
				if no != nil {
					return no
				}
				defer release()
			}
			if no := c.wanted(ctx, caller, s, repo, dir, body, ids); no != nil {
				return no
			}
			shown = nil
			if command == "ls-refs" {
				if shown, err = c.showChanges(ctx, repo, dir, body); err != nil {
					return busyRefusal(err)
				}
			}
			if err := run(ctx, bytes.NewReader(body), "--stateless-rpc"); err != nil {
				return busyRefusal(err)
			}
			return nil
		}()
		if no != nil {
			return c.no(ctx, op, caller, s, no)
		}
	}
}

// checkedInput is the input of upload-pack for protocols 0 and 1: each section
// is held back until its ids are checked.
type checkedInput struct {
	next func() ([]byte, error)
	rest []byte
}

func (in *checkedInput) Read(p []byte) (int, error) {
	if len(in.rest) == 0 {
		var err error
		if in.rest, err = in.next(); err != nil {
			return 0, err
		}
	}
	n := copy(p, in.rest)
	in.rest = in.rest[n:]
	return n, nil
}

// sshUploadOne is protocol 0 and 1, where git needs one process for the session.
func (c *Copies) sshUploadOne(ctx context.Context, s *sshRun, caller *access.Caller, repo *store.Repo, dir string,
	run func(context.Context, io.Reader, ...string) error) int {
	const op = "git_upload_pack"
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex // for refused and release
	var refused *refusal
	var release func()
	ended := false
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		ended = true
		if release != nil {
			release()
		}
	}()
	s.limit(firstByte)
	in := &checkedInput{next: func() ([]byte, error) {
		large := c.growing(ctx, caller, s)
		body, err := sshSection(large, false, func() { s.limit(quiet) })
		large.end()
		if err != nil {
			if err == io.EOF {
				return nil, err
			}
			mu.Lock()
			refused = large.why("this is not a fetch request", err)
			mu.Unlock()
			io.WriteString(s, pkt("ERR "+refused.text+"\n"))
			cancel()
			return nil, err
		}
		// After "done" the client says nothing while the pack comes.
		if bytes.HasSuffix(bytes.TrimSuffix(body, []byte("\n")), []byte("done")) {
			s.limit(runLimit)
		} else {
			s.limit(firstByte)
		}
		no := func() *refusal {
			_, ids, err := parseUpload(body, false)
			if err != nil {
				return &refusal{text: "this is not a fetch request", cause: err}
			}
			// Also for "done", which names no id and yet brings the pack.
			who, here, no := c.sshDoor(ctx, s)
			if no != nil || len(ids) == 0 {
				return no
			}
			mu.Lock()
			first := release == nil && !ended
			mu.Unlock()
			if first {
				free, no := c.prepare(ctx, who, s, here)
				if no != nil {
					return no
				}
				mu.Lock()
				if ended {
					free()
				} else {
					release = free
				}
				mu.Unlock()
			}
			return c.wanted(ctx, who, s, here, dir, body, ids)
		}()
		if no != nil {
			mu.Lock()
			refused = no
			mu.Unlock()
			// git waits for this input, so nothing else writes now.
			io.WriteString(s, pkt("ERR "+no.text+"\n"))
			cancel()
			return nil, errors.New("refused")
		}
		return body, nil
	}}
	err := run(ctx, in)
	mu.Lock()
	no := refused
	mu.Unlock()
	switch {
	case no != nil:
		c.log(ctx, op, caller, s.r, no)
		return 1
	case err != nil:
		c.log(ctx, op, caller, s.r, &refusal{text: "cut", cause: err})
		return 1
	}
	c.log(ctx, op, caller, s.r, nil)
	return 0
}

func (c *Copies) sshReceive(ctx context.Context, s *sshRun) int {
	const op = "git_receive_pack"
	door := func() (*access.Caller, *store.Repo, *refusal) {
		caller, repo, no := c.sshDoor(ctx, s)
		if no == nil {
			no = c.mayPush(ctx, caller, repo)
		}
		return caller, repo, no
	}
	caller, repo, no := door()
	if no == nil {
		no = c.count(ctx, caller, s.r)
	}
	if no != nil {
		return c.no(ctx, op, caller, s, no)
	}
	ctx, ended := c.running(ctx, repo.Access.ID, true)
	defer ended()
	// Also while it waits for the client.
	defer context.AfterFunc(ctx, func() {
		if store.Blocked(ctx) {
			s.Cut()
		}
	})()
	dir, err := c.ready(ctx, repo)
	if err != nil {
		db.GitRefused.Add(1, "behind")
		return c.no(ctx, op, caller, s, busyRefusal(err))
	}
	if err := Run(ctx, Command{Args: c.receiveArgs("--http-backend-info-refs", dir), Protocol: s.Protocol,
		Stdout: s, Timeout: runLimit}); err != nil {
		return c.no(ctx, op, caller, s, busyRefusal(err))
	}

	s.begin(firstCommand) // a pre-push hook may run tests now
	large := c.growing(ctx, caller, s)
	head, req, err := readCommands(large, maxCommandBytes)
	large.end()
	if err != nil {
		return c.no(ctx, op, caller, s, large.why("this is not a push request", err))
	}
	if len(req.commands) == 0 {
		return 0
	}
	// The client gets the reason, not a broken pipe: the pack is read and dropped.
	refuse := func(no *refusal) int {
		c.log(ctx, op, caller, s.r, no)
		s.Write(refusedReport(req, no.text))
		if req.sends() {
			s.limit(0)
			defer time.AfterFunc(dropTime, s.Cut).Stop()
			io.Copy(io.Discard, s)
		}
		return 1
	}
	if caller, repo, no = door(); no != nil {
		return refuse(no)
	}
	done, no := c.hold(ctx, caller, s.r, "git_at_once")
	if no != nil {
		return refuse(no)
	}
	defer done()
	release, ok := c.push.slots.take(ctx, repo.Access.ID)
	if !ok {
		return refuse(busyRefusal(nil))
	}
	defer release()
	if dir, err = c.ready(ctx, repo); err != nil {
		return refuse(busyRefusal(err))
	}
	defer c.Reading(repo.Access.ID)()

	run := &pushRun{r: s.r, caller: caller, repo: repo, dir: dir, shallow: req.shallow, state: "new"}
	if req.sends() {
		header := make([]byte, 12)
		s.begin(firstByte)
		if _, err := io.ReadFull(s, header); err != nil {
			return refuse(&refusal{text: "the pack did not come", cause: err})
		}
		run.sent = binary.BigEndian.Uint32(header[8:])
		head = append(head, header...)
	}
	sock, err := filepath.Rel(dir, c.push.sock)
	if err != nil {
		return refuse(busyRefusal(err))
	}
	// A removal that begins now ends the push.
	serving, finished := c.Store.Serving(ctx, repo.Access.ID)
	defer finished()
	gitCtx, cancel := context.WithCancel(serving)
	defer cancel()
	run.ctx = gitCtx
	c.startRun(run)
	failed := true
	defer func() { c.endRun(run, failed) }()

	s.limit(0)
	err = Run(gitCtx, Command{
		Args: c.receiveArgs("--stateless-rpc", dir), Protocol: s.Protocol,
		Env:   []string{"TAL_RUN=" + run.id, "TAL_SOCK=" + sock},
		Stdin: io.MultiReader(bytes.NewReader(head), &packInput{s: s, run: run}), Loose: true,
		Stdout: s, DataLimit: pushMemory, Timeout: runLimit, ExtraFiles: c.held(),
	})
	if failed = err != nil; failed {
		c.log(ctx, op, caller, s.r, &refusal{text: "cut", cause: err})
		return 1
	}
	c.log(ctx, op, caller, s.r, nil)
	return 0
}

// packInput cuts a client that stops within its pack. Once the hooks have
// started the pack is here, and silence is what a client does.
type packInput struct {
	s   *sshRun
	run *pushRun
}

func (p *packInput) Read(b []byte) (int, error) {
	defer time.AfterFunc(quiet, func() {
		p.run.mu.Lock()
		state := p.run.state
		p.run.mu.Unlock()
		if state == "new" {
			p.s.Cut()
		}
	}).Stop()
	return p.s.Read(b)
}
