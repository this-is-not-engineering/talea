package gitcopy

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// Clone and fetch over HTTPS (git-side.md). git upload-pack speaks the
// protocol; the server decides before it who may read and which ids it sees.

const (
	listsAtOnce = 100
	maxRequest  = 32 << 20 // of a fetch, after gzip
	// Above this a request counts against git_at_once before it is read further.
	smallRequest = 64 << 10
	runLimit     = time.Hour
)

// Variables only for the tests.
var (
	quiet    = time.Minute // without data within a request or an answer
	slotWait = 10 * time.Second
)

// uploadSettings are the further settings of upload-pack (servers.md). Without
// the check of the ids before it, allowAnySHA1InWant would show everything.
var uploadSettings = []string{
	"-c", "uploadpack.allowFilter=true", "-c", "uploadpack.allowAnySHA1InWant=true",
	"-c", "uploadpack.hideRefs=refs/changes",
	"-c", "uploadpackfilter.allow=false", "-c", "uploadpackfilter.blob:none.allow=true",
	"-c", "uploadpackfilter.blob:limit.allow=true", "-c", "uploadpackfilter.tree.allow=true",
	"upload-pack",
}

// uploadArgs is upload-pack with its settings and, after them, those of shown.
func uploadArgs(shown []string, mode ...string) []string {
	n := len(uploadSettings) - 1 // the name of the command comes last
	return slices.Concat(uploadSettings[:n], shown, uploadSettings[n:], mode)
}

// Register adds the routes of the git protocol to mux. access.Host and
// access.AnonymousRead are set before the first request, and r.RemoteAddr is
// the address of the caller.
func (c *Copies) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /{owner}/{name}/info/refs", measured("git_refs", c.infoRefs))
	mux.HandleFunc("POST /{owner}/{name}/git-upload-pack", measured("git_upload_pack", c.uploadPack))
	mux.HandleFunc("POST /{owner}/{name}/git-receive-pack", measured("git_receive_pack", c.receivePack))
	c.registerLFS(mux)
}

// measured counts the time and the bytes of one git request; log counts its
// result.
func measured(op string, serve http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out := &counted{ResponseWriter: w}
		defer func(start time.Time) {
			db.RequestSeconds.Since(start, op, "git_https")
			db.RequestBytes.Add(float64(max(r.ContentLength, 0)), "git_https", "in")
			db.RequestBytes.Add(float64(out.bytes), "git_https", "out")
		}(time.Now())
		serve(out, r)
	}
}

type counted struct {
	http.ResponseWriter
	bytes int64
}

func (w *counted) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

// Unwrap is for http.ResponseController.
func (w *counted) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// codeOf is the code of a refusal for tal_requests_total. A refusal within a
// git answer has no status.
func codeOf(no *refusal) string {
	switch {
	case no == nil:
		return "ok"
	case no.status == http.StatusUnauthorized || no.status == http.StatusForbidden:
		return "denied"
	case no.status == http.StatusNotFound:
		return "not_found"
	case no.status == http.StatusTooManyRequests:
		return "rate_limited"
	case no.status == http.StatusServiceUnavailable:
		return "unavailable"
	}
	return "invalid"
}

// refusal is an answer without git (git-side.md, "What a person sees").
type refusal struct {
	status int // with the list of refs; later the status is always 200
	text   string
	after  int   // Retry-After in seconds
	cause  error // for the log only
}

const busyText = "the server is busy; try again in a moment"

func busyRefusal(cause error) *refusal {
	return &refusal{status: http.StatusServiceUnavailable, text: busyText, after: 10, cause: cause}
}

// door is steps 1 to 4 of "The door": who asks, and may they read this
// repository.
func (c *Copies) door(r *http.Request) (*access.Caller, *store.Repo, *refusal) {
	ctx := r.Context()
	login := &refusal{status: http.StatusUnauthorized, text: "login needed"}
	caller := &access.Caller{Anonymous: true, Via: "git_https"}
	if header := r.Header.Values("Authorization"); len(header) > 0 {
		bad := &refusal{status: http.StatusUnauthorized, text: "the token is not valid"}
		_, token, ok := r.BasicAuth()
		err := error(access.ErrToken)
		if ok && len(header) == 1 && token != "" {
			err = c.view(ctx, func(tx *sql.Tx) (err error) {
				caller, err = access.Resolve(ctx, tx, access.Credential{Token: token}, "git_https")
				return err
			})
		}
		if errors.Is(err, access.ErrToken) {
			db.AuthFailures.Add(1, "git_https")
			// A bad credential counts for its address (access.md, "Limits").
			bad.cause = err
			if no := c.count(ctx, &access.Caller{Anonymous: true}, r); no != nil {
				return nil, nil, no
			}
			return nil, nil, bad
		}
		if err != nil {
			return nil, nil, busyRefusal(err)
		}
		c.touch(ctx, caller.TokenID)
	} else if !access.AnonymousRead {
		return nil, nil, login
	}
	name := r.PathValue("owner") + "/" + strings.TrimSuffix(strings.ToLower(r.PathValue("name")), ".git")
	repo, no := c.openRepo(ctx, caller, name)
	return caller, repo, no
}

// open is steps 2 and 4 of the door.
func (c *Copies) openRepo(ctx context.Context, caller *access.Caller, name string) (*store.Repo, *refusal) {
	repo, err := c.Store.OpenRepo(ctx, caller, name, "read")
	switch {
	case err == nil:
	case !errors.Is(err, access.ErrNotFound) && !errors.Is(err, access.ErrDenied):
		return nil, busyRefusal(err)
	case caller.Anonymous:
		return nil, &refusal{status: http.StatusUnauthorized, text: "login needed"}
	case errors.Is(err, access.ErrNotFound):
		return nil, &refusal{status: http.StatusNotFound, text: "no such repository, or you may not read it"}
	default:
		return nil, &refusal{status: http.StatusForbidden, text: err.Error()}
	}
	if repo.Mode == "removing" {
		db.GitRefused.Add(1, "removal")
		return nil, &refusal{status: http.StatusServiceUnavailable, after: 600,
			text: "data is being removed from this repository; try again in 10 minutes"}
	}
	return repo, nil
}

func (c *Copies) view(ctx context.Context, f func(*sql.Tx) error) error {
	return c.DB.Retry(ctx, func() error {
		tx, err := c.DB.Read.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return f(tx)
	})
}

func (c *Copies) budgets(ctx context.Context, caller *access.Caller, r *http.Request, name string) (out []access.Budget, err error) {
	addr, _ := netip.ParseAddrPort(r.RemoteAddr)
	err = c.view(ctx, func(tx *sql.Tx) (err error) {
		out, err = access.Budgets(ctx, tx, caller, name, addr.Addr())
		return err
	})
	return out, err
}

// count counts one list of refs, or one bad login, against calls_per_minute.
func (c *Copies) count(ctx context.Context, caller *access.Caller, r *http.Request) *refusal {
	budgets, err := c.budgets(ctx, caller, r, "calls_per_minute")
	if err != nil {
		return busyRefusal(err)
	}
	if wait, ok := c.Limiter.Take("calls_per_minute", budgets, 1); !ok {
		return &refusal{status: http.StatusTooManyRequests, text: "too many calls", after: int(math.Ceil(wait.Seconds()))}
	}
	return nil
}

// touch notes the use of a token. access.Touch writes at most once an hour; the
// map keeps the other calls from taking the write lock.
func (c *Copies) touch(ctx context.Context, token format.RowID) {
	c.mu.Lock()
	seen := time.Since(c.touched[token]) < time.Hour
	if !seen {
		if len(c.touched) >= 100_000 {
			clear(c.touched)
		}
		c.touched[token] = time.Now()
	}
	c.mu.Unlock()
	if seen {
		return
	}
	if err := c.DB.Retry(ctx, func() error {
		return c.DB.Tx(ctx, func(tx *sql.Tx) error { return access.Touch(ctx, tx, token) })
	}); err != nil {
		c.Log.WarnContext(ctx, "note the use of a token", "cause", err.Error())
	}
}

// ready is step 6 of the door: the copy has every move so far, and HEAD names
// the default branch. It waits at most 2 seconds.
func (c *Copies) ready(ctx context.Context, repo *store.Repo) (string, error) {
	if c.Leased != nil && !c.Leased() {
		return "", busy("the lease of this server has ended")
	}
	ctx, cancel := context.WithTimeout(ctx, copyWait)
	defer cancel()
	id, branch := repo.Access.ID, repo.DefaultBranch
	err := c.with(ctx, id, func(ctx context.Context, g *gitCopy) error {
		if err := c.open(ctx, g, id); err != nil {
			return err
		}
		if err := c.sync(ctx, g, id, math.MaxInt64); err != nil {
			return err
		}
		return c.setHead(ctx, g, branch)
	})
	if err != nil {
		return "", err
	}
	dir, _ := c.copyOf(id).opened()
	if dir == "" {
		return "", busy("the git copy is being built")
	}
	return dir, nil
}

func (c *Copies) log(ctx context.Context, operation string, caller *access.Caller, r *http.Request, no *refusal) {
	attrs := []any{"operation", operation, "repo", r.PathValue("owner") + "/" + r.PathValue("name"), "result", "ok"}
	if caller != nil && !caller.Anonymous {
		attrs = append(attrs, "principal", caller.Principal.String())
	}
	if no != nil {
		attrs[5] = no.text
		if no.cause != nil {
			attrs = append(attrs, "cause", no.cause.Error())
		}
	}
	c.Log.InfoContext(ctx, "git", attrs...)
	via := "git_https"
	if caller != nil && caller.Via != "" {
		via = caller.Via
	}
	db.Requests.Add(1, operation, via, codeOf(no))
}

// infoRefs is GET info/refs: the abilities of the server, or the list of refs.
func (c *Copies) infoRefs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var caller *access.Caller
	refuse := func(no *refusal) {
		c.log(ctx, "git_refs", caller, r, no)
		if no.status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Basic realm="Talea"`)
		}
		if no.after > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(no.after))
		}
		http.Error(w, no.text, no.status)
	}
	service := r.URL.Query().Get("service")
	if service != "git-upload-pack" && service != "git-receive-pack" {
		refuse(&refusal{status: http.StatusForbidden, text: "use a git client with the smart HTTP protocol"})
		return
	}
	caller, repo, no := c.door(r)
	if no == nil && service == "git-receive-pack" {
		no = c.mayPush(ctx, caller, repo)
	}
	if no == nil {
		no = c.count(ctx, caller, r)
	}
	if no != nil {
		refuse(no)
		return
	}
	select {
	case c.lists <- struct{}{}:
		defer func() { <-c.lists }()
	default:
		refuse(busyRefusal(nil))
		return
	}
	r, w, ended := c.request(w, r, repo.Access.ID, service == "git-receive-pack")
	defer ended()
	ctx = r.Context()
	dir, err := c.ready(ctx, repo)
	if err != nil {
		db.GitRefused.Add(1, "behind")
		refuse(busyRefusal(err))
		return
	}
	if service == "git-receive-pack" {
		err = c.advertisePush(w, r, dir)
	} else {
		protocol := r.Header.Get("Git-Protocol")
		var first []byte
		if protocol != "version=2" {
			first = []byte(pkt("# service=git-upload-pack\n") + "0000")
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		w.Header().Set("Cache-Control", "no-cache")
		err = c.serve(w, r, first, protocol, nil, "--http-backend-info-refs", dir)
	}
	switch {
	case errors.Is(err, errAnswered):
		panic(http.ErrAbortHandler)
	case err != nil:
		refuse(busyRefusal(err))
	default:
		c.log(ctx, "git_refs", caller, r, nil)
	}
}

// uploadPack is POST git-upload-pack: one request, one pack.
func (c *Copies) uploadPack(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var caller *access.Caller
	w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	w.Header().Set("Cache-Control", "no-cache")
	// After the list of refs a refusal is a normal git answer: with an HTTP
	// error git hides the text.
	refuse := func(no *refusal) {
		c.log(ctx, "git_upload_pack", caller, r, no)
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(quiet))
		io.WriteString(w, pkt("ERR "+no.text+"\n"))
	}
	// Before it answers, net/http reads what is left of a request: not for ever.
	http.NewResponseController(w).SetReadDeadline(time.Now().Add(quiet))
	caller, repo, no := c.door(r)
	if no != nil {
		refuse(no)
		return
	}
	done := func() {}
	defer func() { done() }()
	body, no := readRequest(w, r, func() (no *refusal) {
		// A count of its own: a running clone does not hold back a list of refs.
		done, no = c.hold(ctx, caller, r, "git_large")
		return no
	})
	if no != nil {
		refuse(no)
		return
	}
	if string(body) == "0000" { // git tries the way before it sends a large request
		return
	}
	protocol := r.Header.Get("Git-Protocol")
	command, asked, err := parseUpload(body, protocol == "version=2")
	if err != nil {
		refuse(&refusal{text: "this is not a fetch request", cause: err})
		return
	}
	// git takes no id in a list of refs, and none is looked up without a slot.
	if command == "ls-refs" && len(asked) > 0 {
		refuse(&refusal{text: "this is not a fetch request"})
		return
	}
	r, w, ended := c.request(w, r, repo.Access.ID, false)
	defer ended()
	ctx = r.Context()
	dir, err := c.ready(ctx, repo)
	if err != nil {
		db.GitRefused.Add(1, "behind")
		refuse(busyRefusal(err))
		return
	}
	// A list of refs needs no slot; what makes a pack does. It is taken before the
	// ids are looked up, so that few requests cost the database at once.
	if command != "ls-refs" {
		done, no := c.hold(ctx, caller, r, "git_at_once")
		if no != nil {
			refuse(no)
			return
		}
		defer done()
		release, ok := c.slots.take(ctx, repo.Access.ID)
		if !ok {
			refuse(busyRefusal(nil))
			return
		}
		defer release()
	}
	// A repack does not prune what this run may still read.
	defer c.Reading(repo.Access.ID)()
	wants, no := c.check(ctx, caller, r, repo, body, asked)
	if no != nil {
		refuse(no)
		return
	}
	// A draft that somebody wants may exist only in the rows.
	if len(wants) > 0 {
		if err := c.derive(ctx, repo.Access.ID, repo.Pool, dir, wants, haveAll); err != nil {
			refuse(busyRefusal(err))
			return
		}
	}
	var shown []string
	if command == "ls-refs" {
		if shown, err = c.showChanges(ctx, repo, dir, body); err != nil {
			refuse(busyRefusal(err))
			return
		}
	}
	// A removal that begins now ends the answer.
	serving, done := c.Store.Serving(r.Context(), repo.Access.ID)
	defer done()
	out, stop := store.Cuttable(serving, w)
	defer stop()
	err = c.serve(out, r.WithContext(serving), nil, protocol, body, "--stateless-rpc", dir, shown...)
	switch {
	case errors.Is(err, errAnswered):
		c.log(ctx, "git_upload_pack", caller, r, &refusal{text: "cut", cause: err})
		panic(http.ErrAbortHandler)
	case err != nil:
		refuse(busyRefusal(err))
	default:
		c.log(ctx, "git_upload_pack", caller, r, nil)
	}
}

// hold counts one run, as name, against the caller's git_at_once.
func (c *Copies) hold(ctx context.Context, caller *access.Caller, r *http.Request, name string) (done func(), no *refusal) {
	budgets, err := c.budgets(ctx, caller, r, "git_at_once")
	if err != nil {
		return func() {}, busyRefusal(err)
	}
	done, ok := c.Limiter.Hold(name, budgets)
	if !ok {
		db.GitRefused.Add(1, "limit")
		return func() {}, &refusal{text: "too many git operations at once for this account"}
	}
	return done, nil
}

// readRequest reads the whole request into memory and undoes gzip. large is
// asked before more than smallRequest bytes are kept. After a
// failure the time limit stays, so that the rest of the request cannot hold the
// connection.
func readRequest(w http.ResponseWriter, r *http.Request, large func() *refusal) ([]byte, *refusal) {
	rc := http.NewResponseController(w)
	// The limit on the compressed bytes too: empty gzip members give no output.
	var in io.Reader = &patient{r: http.MaxBytesReader(w, r.Body, maxRequest), rc: rc}
	bad := func(err error) *refusal {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			return &refusal{text: "the request is too large", cause: err}
		}
		return &refusal{text: "the request cannot be read", cause: err}
	}
	switch r.Header.Get("Content-Encoding") {
	case "":
	case "gzip", "x-gzip":
		z, err := gzip.NewReader(in)
		if err != nil {
			return nil, bad(err)
		}
		in = z
	default:
		return nil, bad(errors.New("unknown encoding"))
	}
	var buf bytes.Buffer
	_, err := buf.ReadFrom(io.LimitReader(in, smallRequest))
	if err == nil && buf.Len() == smallRequest {
		if no := large(); no != nil {
			return nil, no
		}
		_, err = buf.ReadFrom(io.LimitReader(in, maxRequest+1-smallRequest))
	}
	if err != nil {
		return nil, bad(err)
	}
	body := buf.Bytes()
	if len(body) > maxRequest {
		return nil, &refusal{text: "the request is too large"}
	}
	rc.SetReadDeadline(time.Time{})
	return body, nil
}

// patient gives the client a new time limit for each block.
type patient struct {
	r  io.Reader
	rc *http.ResponseController
	// cut, if set, ends the wait for the client: a removal or a lost home. It
	// is looked at after the new limit, which would else replace the one of the
	// cut.
	cut context.Context
}

func (p *patient) Read(b []byte) (int, error) {
	p.rc.SetReadDeadline(time.Now().Add(quiet)) // no connection, no deadline
	if p.cut != nil && store.Blocked(p.cut) {
		p.rc.SetReadDeadline(time.Now())
	}
	return p.r.Read(b)
}

func pkt(s string) string {
	s = s[:min(len(s), 65516)]
	return fmt.Sprintf("%04x%s", len(s)+4, s)
}

// asked is an id that a request names, at this place in it.
type asked struct {
	at   int
	want bool // else have or shallow
	id   format.GitID
}

// parseUpload reads the packets of a request of upload-pack. command is that of
// protocol 2, else "". Everything that git would read as an id is returned.
func parseUpload(body []byte, v2 bool) (command string, ids []asked, err error) {
	for at := 0; at < len(body); {
		if len(body)-at < 4 {
			return "", nil, errors.New("a packet is cut short")
		}
		n, err := strconv.ParseUint(string(body[at:at+4]), 16, 32)
		if err != nil || n == 3 || n > uint64(len(body)-at) && n > 2 {
			return "", nil, errors.New("a packet has no length")
		}
		if n <= 2 { // flush, delimiter, end
			at += 4
			if v2 && n == 0 && at != len(body) {
				return "", nil, errors.New("something follows the request")
			}
			if v2 && command == "" {
				return "", nil, errors.New("no command")
			}
			continue
		}
		line := body[at+4 : at+int(n)]
		if v2 && command == "" {
			switch string(bytes.TrimSuffix(line, []byte("\n"))) {
			case "command=ls-refs":
				command = "ls-refs"
			case "command=fetch":
				command = "fetch"
			default:
				return "", nil, errors.New("unknown command")
			}
		}
		for _, word := range []string{"want ", "have ", "shallow "} {
			rest, ok := bytes.CutPrefix(line, []byte(word))
			if !ok {
				continue
			}
			a := asked{at: at + 4 + len(word), want: word == "want "}
			if len(rest) < 40 {
				return "", nil, errors.New("a line without an id")
			}
			if _, err := hex.Decode(a.id[:], rest[:40]); err != nil {
				return "", nil, errors.New("a line without an id")
			}
			ids = append(ids, a)
		}
		at += int(n)
	}
	return command, ids, nil
}

// check asks the rows about every id of a request. A refused want ends the
// request. A refused have or shallow becomes 40 zeros in body: git ignores an
// id that it does not have, and the line must stay.
func (c *Copies) check(ctx context.Context, caller *access.Caller, r *http.Request, repo *store.Repo, body []byte, ids []asked) (wants []format.GitID, no *refusal) {
	if len(ids) == 0 {
		return nil, nil
	}
	const name = "unknown_ids_per_day"
	budgets, err := c.budgets(ctx, caller, r, name)
	if err != nil {
		return nil, busyRefusal(err)
	}
	limited := &refusal{text: "too many unknown ids; try again tomorrow"}
	c.mu.Lock()
	for _, b := range budgets {
		if time.Now().Before(c.blocked[b.Key]) {
			c.mu.Unlock()
			db.GitRefused.Add(1, "limit")
			return nil, limited
		}
	}
	c.mu.Unlock()
	list := make([]format.GitID, len(ids))
	for i, a := range ids {
		list[i] = a.id
	}
	allowed, err := c.Store.Reachable(ctx, repo.Access.ID, list)
	if err != nil {
		return nil, busyRefusal(err)
	}
	var unknown []format.GitID
	for i, a := range ids {
		switch {
		case a.want && allowed[i]:
			wants = append(wants, a.id)
		case a.want:
			unknown = append(unknown, a.id)
		case !allowed[i]:
			copy(body[a.at:a.at+40], strings.Repeat("0", 40))
		}
	}
	if len(unknown) == 0 {
		return wants, nil
	}
	// Whoever has used them up gets no answer about any id until one is free.
	if wait, ok := c.Limiter.Take(name, budgets, int64(len(unknown))); !ok {
		c.mu.Lock()
		if len(c.blocked) >= 100_000 {
			clear(c.blocked)
		}
		for _, b := range budgets {
			c.blocked[b.Key] = time.Now().Add(wait)
		}
		c.mu.Unlock()
		db.GitRefused.Add(1, "limit")
		return nil, limited
	}
	db.GitRefused.Add(1, "unreachable_id")
	// These are git's own words, the same for an id that does not exist.
	return nil, &refusal{text: "upload-pack: not our ref " + unknown[0].String()}
}

// errAnswered is a git that failed after the first byte of its answer: the
// connection must be cut.
var errAnswered = errors.New("git failed within its answer")

// serve runs upload-pack and sends what it writes, after first.
func (c *Copies) serve(w http.ResponseWriter, r *http.Request, first []byte, protocol string, input []byte, mode, dir string,
	shown ...string) error {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out := &reply{w: w, rc: http.NewResponseController(w), first: first, cancel: cancel}
	command := Command{Args: uploadArgs(shown, mode, dir),
		Protocol: protocol, Stdout: out, Timeout: runLimit}
	if input != nil {
		command.Stdin = bytes.NewReader(input)
	}
	err := Run(ctx, command)
	if out.end() && err != nil {
		return fmt.Errorf("%w: %w", errAnswered, err)
	}
	return err
}

// reply sends each block at once and cuts a client that takes nothing.
type reply struct {
	mu     sync.Mutex
	w      http.ResponseWriter
	rc     *http.ResponseController
	first  []byte
	sent   bool
	closed bool // the handler has returned from git: w is not ours any more
	cancel func()
}

func (a *reply) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, io.ErrClosedPipe
	}
	a.rc.SetWriteDeadline(time.Now().Add(quiet)) // no connection, no deadline
	// HTTP/2 ends a stream whose deadline passes, also while git computes.
	defer a.rc.SetWriteDeadline(time.Time{})
	if !a.sent {
		a.sent = true
		if _, err := a.w.Write(a.first); err != nil {
			a.cancel()
			return 0, err
		}
	}
	n, err := a.w.Write(p)
	if err == nil {
		if err = a.rc.Flush(); errors.Is(err, http.ErrNotSupported) {
			err = nil
		}
	}
	if err != nil {
		a.cancel()
	}
	return n, err
}

// end stops further writes and says whether anything was sent.
func (a *reply) end() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	return a.sent
}

// runSlots are the runs that make a pack: 2 for each processor, and one
// repository gets at most half.
type runSlots struct {
	all  chan struct{}
	half int

	mu    sync.Mutex
	repos map[format.RowID]chan struct{}
}

func newSlots() runSlots {
	n := 2 * runtime.NumCPU()
	return runSlots{all: make(chan struct{}, n), half: max(1, n/2), repos: map[format.RowID]chan struct{}{}}
}

// take waits at most 10 seconds for a slot.
func (s *runSlots) take(ctx context.Context, repo format.RowID) (release func(), ok bool) {
	s.mu.Lock()
	one := s.repos[repo]
	if one == nil {
		one = make(chan struct{}, s.half)
		s.repos[repo] = one
	}
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, slotWait)
	defer cancel()
	select {
	case one <- struct{}{}:
	case <-ctx.Done():
		return nil, false
	}
	select {
	case s.all <- struct{}{}:
		return func() { <-s.all; <-one }, true
	case <-ctx.Done():
		<-one
		return nil, false
	}
}
