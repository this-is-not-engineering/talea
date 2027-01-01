package gitcopy

// The git processes of a home behind one interface, which HTTPS and SSH use,
// here and from another server (servers.md, "Git traffic").

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// GitRun is one git process for a caller who has passed the door.
type GitRun struct {
	Caller    *access.Caller
	Addr      netip.Addr // of the client: the key of the limits of an anonymous reader
	Repo      format.RowID
	Service   string // "upload-pack" or "receive-pack"
	Advertise bool   // only the list of refs
	Stateless bool   // one request; false only for a fetch with protocol 0 over SSH
	Protocol  string // "version=2" or ""
	// In may have the method Wait(time.Duration), as HTTPStream has.
	In  io.Reader
	Out io.Writer
	Cut func() // ends a read of In and a write to Out that wait
}

// GitRunner runs git for one request. err is a refusal (Why) or
// store.ErrNotHome only while nothing was read from In or written to Out, and
// ErrCut if the answer broke off. Every later refusal is in Out, in git's own
// form, with exit 1. stderr is for the log.
type GitRunner interface {
	Run(ctx context.Context, r GitRun) (exit int, stderr []byte, err error)
}

// ErrCut is an answer that broke off: the client must be cut off.
var ErrCut = errors.New("git failed within its answer")

// Local runs git here, if this server is the home.
func (c *Copies) Local() GitRunner { return local{c} }

// RouteTo makes r run the git processes of HTTPS and SSH; else Local does. It
// is called once, before the first request.
func (c *Copies) RouteTo(r GitRunner) { c.route = r }

func (c *Copies) git() GitRunner {
	if c.route != nil {
		return c.route
	}
	return c.Local()
}

func (no *refusal) Error() string { return no.text }

func (no *refusal) Unwrap() error { return no.cause }

// NotRun is a refusal as the list of refs gives it: a status of HTTP, a line of
// text and Retry-After in seconds.
func NotRun(status int, text string, after int) error {
	return &refusal{status: status, text: text, after: after}
}

// Busy is the refusal for what may pass by itself.
func Busy(cause error) error { return busyRefusal(cause) }

// Why gives what NotRun took, if err is a refusal.
func Why(err error) (status int, text string, after int, ok bool) {
	var no *refusal
	if !errors.As(err, &no) {
		return 0, "", 0, false
	}
	return no.status, no.text, no.after, true
}

// whyNot is the refusal behind the error of a run that has answered nothing.
func whyNot(err error) *refusal {
	// No home is a copy that cannot be served (events.md, "Metrics").
	if errors.Is(err, store.ErrNotHome) {
		db.GitRefused.Add(1, "behind")
	}
	var no *refusal
	if errors.As(err, &no) {
		return no
	}
	return busyRefusal(err)
}

// requestOf is what the helpers of the door take, for a run of any front.
func requestOf(ctx context.Context, addr netip.Addr, repo string) (*http.Request, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
	if err != nil {
		return nil, err
	}
	owner, name, _ := strings.Cut(repo, "/")
	r.SetPathValue("owner", owner)
	r.SetPathValue("name", name)
	r.RemoteAddr = netip.AddrPortFrom(addr, 0).String()
	return r, nil
}

// Relayed is for a run that another server makes. Only that one knows when the
// client may be silent, and it cuts the answer then: this one must not be first.
func Relayed(r GitRun) {
	if p, ok := r.In.(interface{ Patience(time.Duration) }); ok {
		p.Patience(runLimit)
	}
}

// wait tells In how long the client may be silent now.
func wait(in io.Reader, d time.Duration) {
	if w, ok := in.(interface{ Wait(time.Duration) }); ok {
		w.Wait(d)
	}
}

// answered is Out of a run: it notes that git has answered, and stops git when
// the client takes nothing more.
type answered struct {
	w      io.Writer
	cancel context.CancelFunc
	any    bool
}

func (a *answered) Write(p []byte) (int, error) {
	a.any = true
	n, err := a.w.Write(p)
	if err != nil && a.cancel != nil {
		a.cancel()
	}
	return n, err
}

// one is one run of the home.
type one struct {
	*Copies
	GitRun
	q    *http.Request
	repo *store.Repo
	dir  string
	op   string
	read bool // dir is the read copy of a server that is not the home
}

type local struct{ c *Copies }

// Run is steps 1 to 4 and 6 to 8 of "The door", for a caller and a repository
// that came with the run.
func (l local) Run(ctx context.Context, r GitRun) (int, []byte, error) {
	return l.c.run(ctx, &r, false)
}

// run is a run on the copy of the home, or on the read copy of this server.
func (c *Copies) run(ctx context.Context, r *GitRun, read bool) (int, []byte, error) {
	push := r.Service == "receive-pack"
	repo, no := c.openRepo(ctx, r.Caller, r.Repo.String())
	if no == nil && push {
		no = c.mayPush(ctx, r.Caller, repo)
	}
	if no != nil {
		return 1, nil, no
	}
	q, err := requestOf(ctx, r.Addr, repo.Name)
	if err != nil {
		return 1, nil, busyRefusal(err)
	}
	x := &one{Copies: c, GitRun: *r, q: q, repo: repo, op: "git_upload_pack", read: read}
	switch {
	case r.Advertise:
		x.op = "git_refs"
		select {
		case c.lists <- struct{}{}:
			defer func() { <-c.lists }()
		default:
			return 1, nil, busyRefusal(nil)
		}
	case push:
		x.op = "git_receive_pack"
	}
	if read {
		// Not registered as a run of the home: this server is not the home, and
		// what ends the runs of a lost home would end this one.
		var ended func()
		if ctx, ended, err = c.readRunning(ctx, repo.Access.ID); err != nil {
			return 1, nil, busyRefusal(err)
		}
		defer ended()
		x.Out = leasedOut{x.Out, ctx, c.Leased}
		if x.dir, err = c.readDir(ctx, repo); errors.Is(err, ErrToHome) {
			return 1, nil, ErrToHome
		} else if err != nil {
			return 1, nil, busyRefusal(err)
		}
	} else {
		var ended func()
		ctx, ended = c.running(ctx, repo.Access.ID, push)
		defer ended()
		if x.dir, err = c.ready(ctx, repo); errors.Is(err, store.ErrNotHome) {
			return 1, nil, store.ErrNotHome
		} else if err != nil {
			db.GitRefused.Add(1, "behind")
			return 1, nil, busyRefusal(err)
		}
	}
	// A home that is lost from now on cuts the client.
	defer x.cutOn(ctx)()
	switch {
	case r.Advertise:
		return x.advertise(ctx)
	case push:
		return x.receive(ctx)
	case r.Stateless:
		exit, stderr, err := x.fetch(ctx)
		r.In = x.In // the request again, if it goes to the home
		return exit, stderr, err
	}
	return x.session(ctx)
}

// cutOn cuts the client when a removal or a lost home ends ctx.
func (x *one) cutOn(ctx context.Context) (stop func() bool) {
	return context.AfterFunc(ctx, func() {
		if store.Blocked(ctx) {
			x.Cut()
		}
	})
}

// say ends the run with a packet, which git prints as "remote error".
func (x *one) say(ctx context.Context, no *refusal) (int, []byte, error) {
	x.log(ctx, x.op, x.Caller, x.q, no)
	io.WriteString(x.Out, pkt("ERR "+no.text+"\n"))
	return 1, nil, nil
}

// cutShort is a git that failed within its answer.
func cutShort(err error) (int, []byte, error) {
	b := []byte(err.Error())
	return 1, b[:min(len(b), 4<<10)], fmt.Errorf("%w: %w", ErrCut, err)
}

func (x *one) advertise(ctx context.Context) (int, []byte, error) {
	args := uploadArgs(nil, "--http-backend-info-refs", x.dir)
	if x.Service == "receive-pack" {
		args = x.receiveArgs("--http-backend-info-refs", x.dir)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out := &answered{w: x.Out, cancel: cancel}
	switch err := Run(ctx, Command{Args: args, Protocol: x.Protocol, Stdout: out, Timeout: runLimit}); {
	case err == nil:
		return 0, nil, nil
	case out.any:
		return cutShort(err)
	default:
		return 1, nil, busyRefusal(err)
	}
}

// fetch is one request of upload-pack, one answer.
func (x *one) fetch(ctx context.Context) (int, []byte, error) {
	done := func() {}
	defer func() { done() }()
	body, no := readRequest(x.In, func() (no *refusal) {
		// A count of its own: a running clone does not hold back a list of refs.
		done, no = x.hold(ctx, x.Caller, x.q, "git_large")
		return no
	})
	if no != nil {
		return x.say(ctx, no)
	}
	if string(body) == "0000" { // git tries the way before it sends a large request
		return 0, nil, nil
	}
	command, asked, err := parseUpload(body, x.Protocol == "version=2")
	// git takes no id in a list of refs, and none is looked up without a slot.
	if err != nil || command == "ls-refs" && len(asked) > 0 {
		return x.say(ctx, &refusal{text: "this is not a fetch request", cause: err})
	}
	// A list of refs needs no slot; what makes a pack does. It is taken before the
	// ids are looked up, so that few requests cost the database at once.
	if command != "ls-refs" {
		release, no := x.prepare(ctx, x.Caller, x.q, x.repo)
		if no != nil {
			return x.say(ctx, no)
		}
		defer release()
	}
	if x.read && forHome(ctx, x.dir, command, body, asked) {
		x.In = replayed{io.MultiReader(bytes.NewReader(body), x.In), x.In}
		return 1, nil, ErrToHome
	}
	// A repack does not prune what this run may still read.
	defer x.Reading(x.repo.Access.ID)()
	if no := x.wanted(ctx, x.Caller, x.q, x.repo, x.dir, body, asked); no != nil {
		return x.say(ctx, no)
	}
	var shown []string
	if command == "ls-refs" {
		if shown, err = x.showChanges(ctx, x.repo, x.dir, body); err != nil {
			return x.say(ctx, busyRefusal(err))
		}
	}
	// A removal that begins now ends the answer.
	serving, finished := x.Store.Serving(ctx, x.repo.Access.ID)
	defer finished()
	defer x.cutOn(serving)()
	serving, cancel := context.WithCancel(serving)
	defer cancel()
	out := &answered{w: x.Out, cancel: cancel}
	var cache, env []string
	if command != "ls-refs" {
		var ended func()
		cache, env, ended = x.packing(serving, x.repo.Access.ID, x.dir)
		defer ended()
	}
	err = Run(serving, Command{Args: uploadArgs(append(shown, cache...), "--stateless-rpc", x.dir), Protocol: x.Protocol,
		Env: env, Stdin: bytes.NewReader(body), Stdout: out, Timeout: runLimit})
	switch {
	case err == nil:
		return 0, nil, nil
	case out.any:
		return cutShort(err)
	default:
		return x.say(ctx, busyRefusal(err))
	}
}

// session is a fetch with protocol 0 or 1, where git needs one process that
// reads and writes for the whole of it.
func (x *one) session(ctx context.Context) (int, []byte, error) {
	// A repack does not prune what this session may still read.
	defer x.Reading(x.repo.Access.ID)()
	// A removal that begins now ends the session.
	ctx, finished := x.Store.Serving(ctx, x.repo.Access.ID)
	defer finished()
	defer x.cutOn(ctx)()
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
	// refuse is called while git waits for its input, so nothing else writes then.
	refuse := func(no *refusal) error {
		mu.Lock()
		refused = no
		mu.Unlock()
		io.WriteString(x.Out, pkt("ERR "+no.text+"\n"))
		cancel()
		return errors.New("refused")
	}
	wait(x.In, firstByte)
	in := &checkedInput{next: func() ([]byte, error) {
		large := x.growing(ctx, x.Caller, x.In, x.q)
		body, err := sshSection(large, false, func() { wait(x.In, quiet) })
		large.end()
		if err == io.EOF {
			return nil, err
		}
		if err != nil {
			return nil, refuse(large.why("this is not a fetch request", err))
		}
		// After "done" the client says nothing while the pack comes.
		if bytes.HasSuffix(bytes.TrimSuffix(body, []byte("\n")), []byte("done")) {
			wait(x.In, runLimit)
		} else {
			wait(x.In, firstByte)
		}
		no := func() *refusal {
			_, ids, err := parseUpload(body, false)
			if err != nil {
				return &refusal{text: "this is not a fetch request", cause: err}
			}
			// Also for "done", which names no id and yet brings the pack.
			who, here, no := x.again(ctx)
			if no != nil || len(ids) == 0 {
				return no
			}
			mu.Lock()
			first := release == nil && !ended
			mu.Unlock()
			if first {
				free, no := x.prepare(ctx, who, x.q, here)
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
			return x.wanted(ctx, who, x.q, here, x.dir, body, ids)
		}()
		if no != nil {
			return nil, refuse(no)
		}
		return body, nil
	}}
	out := &answered{w: x.Out, cancel: cancel}
	cache, env, ran := x.packing(ctx, x.repo.Access.ID, x.dir)
	defer ran()
	err := Run(ctx, Command{Args: uploadArgs(cache, x.dir), Protocol: x.Protocol, Env: env, Stdin: in, Loose: true,
		Stdout: out, Timeout: runLimit})
	mu.Lock()
	no := refused
	mu.Unlock()
	switch {
	case no != nil:
		x.log(ctx, x.op, x.Caller, x.q, no)
		return 1, nil, nil
	case err != nil:
		return cutShort(err)
	}
	return 0, nil, nil
}

// again is the door once more within a session: a revoked key or a lost right
// stops it there.
func (x *one) again(ctx context.Context) (*access.Caller, *store.Repo, *refusal) {
	cr := access.Credential{Anonymous: x.Caller.Anonymous}
	switch {
	case x.Caller.TokenID != (format.RowID{}):
		cr.TokenID = x.Caller.TokenID
	case x.Caller.KeyID != (format.RowID{}):
		cr.KeyID = x.Caller.KeyID
	}
	var caller *access.Caller
	err := x.view(ctx, func(tx *sql.Tx) (err error) {
		caller, err = access.Resolve(ctx, tx, cr, x.Caller.Via)
		return err
	})
	switch {
	case errors.Is(err, access.ErrToken):
		db.AuthFailures.Add(1, x.Caller.Via)
		return nil, nil, &refusal{status: http.StatusUnauthorized, text: "the key is not valid", cause: err}
	case err != nil:
		return nil, nil, busyRefusal(err)
	}
	repo, no := x.openRepo(ctx, caller, x.Repo.String())
	return caller, repo, no
}

// receive is one push: the commands, then the pack, and the answer of git.
func (x *one) receive(ctx context.Context) (int, []byte, error) {
	var req pushRequest
	// The client gets the reason, not a broken pipe: the rest is read and dropped.
	refuse := func(no *refusal) (int, []byte, error) {
		x.log(ctx, x.op, x.Caller, x.q, no)
		x.Out.Write(refusedReport(req, no.text))
		x.dropPack(req)
		return 1, nil, nil
	}
	// The commands are kept in memory, up to 16 MiB of them: only for a caller
	// who counts against git_at_once.
	done, no := x.hold(ctx, x.Caller, x.q, "git_at_once")
	defer done()
	limit := maxCommandBytes
	if no != nil {
		limit = smallRequest
	}
	wait(x.In, quiet)
	head, req, err := readCommands(x.In, limit)
	if err != nil {
		req = pushRequest{}
		if no == nil {
			no = &refusal{text: "this is not a push request", cause: err}
		}
		return refuse(no)
	}
	if len(req.commands) == 0 {
		return 0, nil, nil // git tries the way before it sends a large request
	}
	if no != nil {
		return refuse(no)
	}
	release, ok := x.push.slots.take(ctx, x.repo.Access.ID)
	if !ok {
		return refuse(busyRefusal(nil))
	}
	defer release()
	// A repack does not prune what this run may still read.
	defer x.Reading(x.repo.Access.ID)()

	run := &pushRun{r: x.q, caller: x.Caller, repo: x.repo, dir: x.dir, shallow: req.shallow, state: "new"}
	if req.sends() {
		header := make([]byte, 12)
		wait(x.In, firstByte)
		if _, err := io.ReadFull(x.In, header); err != nil {
			return refuse(&refusal{text: "the pack did not come", cause: err})
		}
		run.sent = binary.BigEndian.Uint32(header[8:])
		wait(x.In, quiet)
		head = append(head, header...)
	}
	sock, err := filepath.Rel(x.dir, x.push.sock) // short, whatever data_dir is called
	if err != nil {
		return refuse(busyRefusal(err))
	}
	// A removal that begins now ends the push.
	serving, finished := x.Store.Serving(ctx, x.repo.Access.ID)
	defer finished()
	defer x.cutOn(serving)()
	gitCtx, cancel := context.WithCancel(serving)
	defer cancel()
	// A check stops with git, also one whose git was killed.
	run.ctx = gitCtx
	x.startRun(run)
	failed := true
	defer func() { x.endRun(run, failed) }()

	in := x.In
	if s, ok := in.(*sshRun); ok { // over HTTP each read has its limit
		s.limit(0)
		in = &packInput{s: s, run: run}
	}
	out := &answered{w: x.Out, cancel: cancel}
	err = Run(gitCtx, Command{
		Args: x.receiveArgs("--stateless-rpc", x.dir), Protocol: x.Protocol,
		Env:   []string{"TAL_RUN=" + run.id, "TAL_SOCK=" + sock},
		Stdin: io.MultiReader(bytes.NewReader(head), in), Loose: true,
		Stdout: out, DataLimit: pushMemory, Timeout: runLimit, ExtraFiles: x.held(),
	})
	failed = err != nil && !errors.Is(err, exec.ErrWaitDelay)
	switch {
	case failed && (out.any || store.Blocked(serving)):
		return cutShort(err)
	case failed:
		return refuse(busyRefusal(err))
	}
	return 0, nil, nil
}

// dropPack reads and drops the pack of a push that was refused.
func (x *one) dropPack(req pushRequest) {
	if d, ok := x.In.(interface{ Drain() }); ok && req.sends() {
		d.Drain()
	}
}
