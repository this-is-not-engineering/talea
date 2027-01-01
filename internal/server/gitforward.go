package server

// Git traffic and bundles run on the home of their repository: a server that is
// not the home passes them on, with HTTP/2 to the port after the gRPC port
// (servers.md, "Git traffic").

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/api"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/internalpb"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// Variables only for the tests.
var (
	findTime   = 2 * time.Second // for all looks for the home of one request
	statusWait = 5 * time.Second // for the status of the home, which may wait 2 s for its copy
)

// errNoAnswer is a connection that broke before the other server said anything.
var errNoAnswer = errors.New("the home did not answer")

// toHome runs here if this server is the home of repo, else there with the
// home. Only "not home" and a break before an answer are tried again, after a
// look at homes. here and there say so only while nothing of the client was
// read.
func (s *instance) toHome(ctx context.Context, call string, repo format.RowID,
	here func() error, there func(store.Home) error) error {
	h := homes{s}
	left := findTime
	var home store.Home
	look := func(f func(context.Context) (store.Home, error)) (err error) {
		ctx, cancel := context.WithTimeout(ctx, left)
		defer cancel()
		defer func(began time.Time) { left -= time.Since(began) }(time.Now())
		home, err = f(ctx)
		return err
	}
	err := look(func(ctx context.Context) (store.Home, error) {
		home, err := h.find(ctx, repo)
		if err != nil || home.Live {
			return home, err
		}
		return h.next(ctx, repo, store.Home{}, 0)
	})
	if err != nil {
		return err
	}
	for try := 1; ; try++ {
		remote := home.Server != s.id
		if remote {
			err = there(home)
		} else {
			err = here()
		}
		broken := errors.Is(err, errNoAnswer)
		// A run that was cut as the home was lost has read the client, and may
		// have moved refs: once more it would answer for its own move.
		if !broken && (!errors.Is(err, store.ErrNotHome) || errors.Is(err, gitcopy.ErrCut)) {
			return err
		}
		if try < tries {
			var after time.Duration
			if broken {
				after = nextAsk
			}
			tried := home
			if look(func(ctx context.Context) (store.Home, error) { return h.next(ctx, repo, tried, after) }) == nil {
				continue
			}
		}
		if remote && ctx.Err() == nil {
			db.ForwardFailures.Add(1, call)
		}
		return err
	}
}

// gitForward is the gitcopy.GitRunner of a server.
type gitForward struct {
	s     *instance
	local gitcopy.GitRunner
}

func (s *instance) forwardGit(local gitcopy.GitRunner) gitcopy.GitRunner {
	return gitForward{s, local}
}

// A fetch goes to the server itself if it has a copy, else to a read copy, else
// to the home (servers.md, "Which server does what").
func (g gitForward) Run(ctx context.Context, r gitcopy.GitRun) (exit int, stderr []byte, err error) {
	if exit, stderr, err = g.s.copies.ReadRun(ctx, &r); !errors.Is(err, gitcopy.ErrToHome) {
		return exit, stderr, err
	}
	if at, ok := g.s.readCopyFor(ctx, r); ok {
		exit, err = g.s.gitAt(ctx, at, r, true)
		if err == nil || errors.Is(err, gitcopy.ErrCut) {
			return exit, nil, err
		}
		// Nothing was read or written: the home takes it.
		g.s.log.Warn("git at a read copy", "repo_id", r.Repo.String(), "cause", err.Error())
	}
	return g.atHome(ctx, r)
}

// atHome makes the run on the home.
func (g gitForward) atHome(ctx context.Context, r gitcopy.GitRun) (exit int, stderr []byte, err error) {
	err = g.s.toHome(ctx, "git", r.Repo,
		func() (err error) {
			exit, stderr, err = g.local.Run(ctx, r)
			return err
		},
		func(home store.Home) (err error) {
			exit, err = g.s.gitAt(ctx, home, r, false)
			return err
		})
	if err == nil || errors.Is(err, gitcopy.ErrCut) {
		return exit, stderr, err
	}
	if _, _, _, refused := gitcopy.Why(err); refused {
		return 1, nil, err
	}
	return 1, nil, gitcopy.Busy(err)
}

// gitAt makes the run r on the server of home, or with asCopy on one that has a
// read copy.
func (s *instance) gitAt(ctx context.Context, home store.Home, r gitcopy.GitRun, asCopy bool) (int, error) {
	header := http.Header{}
	if asCopy {
		header.Set("Tal-Copy", "1")
	}
	if r.Protocol != "" {
		header.Set("Git-Protocol", r.Protocol)
	}
	if r.Advertise {
		header.Set("Tal-Advertise", "1")
	}
	if !r.Stateless {
		header.Set("Tal-Session", "1")
	}
	res, body, err := s.send(ctx, home, http.MethodPost, "/git/"+r.Repo.String()+"/"+r.Service, header,
		r.Caller, r.Addr, r.In, -1)
	if err != nil {
		return 1, err
	}
	defer body.end()
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusMisdirectedRequest:
		return 1, store.ErrNotHome
	default:
		text, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
		after, _ := strconv.Atoi(res.Header.Get("Retry-After"))
		return 1, gitcopy.NotRun(res.StatusCode, strings.TrimSpace(string(text)), after)
	}
	// Not before: a home that says 421 leaves the run to this server.
	gitcopy.Relayed(r)
	body.start()
	// From here on nothing is tried again: the client is cut off.
	if n, err := io.Copy(r.Out, res.Body); err != nil {
		// A fetch request that the client broke off gets the words of the home,
		// whose answer is lost with the request.
		if r.Service == "upload-pack" && r.Stateless && !r.Advertise && n == 0 {
			if broke := body.broke.Load(); broke != nil {
				gitcopy.SayUnread(r.Out, *broke)
				return 1, nil
			}
		}
		return 1, fmt.Errorf("%w: %w", gitcopy.ErrCut, err)
	}
	exit, err := strconv.ParseUint(res.Trailer.Get("Tal-Exit"), 10, 8)
	if err != nil {
		return 1, fmt.Errorf("%w: the home did not say how git ended", gitcopy.ErrCut)
	}
	return int(exit), nil
}

// send asks the server of home. in is not read before start of the body that is
// given back is called, which the caller does after status 200: the home has then
// said that it is the home. errNoAnswer comes without a byte of in read.
func (s *instance) send(ctx context.Context, home store.Home, method, path string, header http.Header,
	c *access.Caller, addr netip.Addr, in io.Reader, size int64) (*http.Response, *held, error) {
	none := func(err error) (*http.Response, *held, error) {
		if ctx.Err() != nil {
			return nil, nil, context.Cause(ctx)
		}
		return nil, nil, fmt.Errorf("%w: %v", errNoAnswer, err)
	}
	if s.peers == nil {
		return none(errors.New("this server has no internal_addr"))
	}
	to, err := gitAddr(home.Addr)
	if err != nil {
		return none(err)
	}
	wire := toWire(c)
	if addr.IsValid() {
		wire.ClientAddr = addr.String()
	}
	b, err := proto.Marshal(wire)
	if err != nil {
		return nil, nil, err
	}
	header.Set("Tal-Caller", base64.StdEncoding.EncodeToString(b))
	body := hold(in)
	// The deadline is for the status alone: the answer may go on for an hour.
	run, cancel := context.WithCancel(ctx)
	wait := time.AfterFunc(statusWait, cancel)
	req, err := http.NewRequestWithContext(run, method, "https://"+to+path, nil)
	if err != nil {
		cancel()
		body.Close()
		return none(err)
	}
	req.Header = header
	if in != nil {
		req.Body, req.ContentLength = body, size
	}
	res, err := s.peers.web(to, home.Cert).RoundTrip(req)
	if !wait.Stop() && err == nil {
		res.Body.Close()
		err = errors.New("no status in time")
	}
	if err != nil {
		cancel()
		body.Close()
		return none(err)
	}
	body.cancel = cancel
	return res, body, nil
}

// gitAddr is the port after the gRPC port.
func gitAddr(internal string) (string, error) {
	host, port, err := net.SplitHostPort(internal)
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(n+1)), nil
}

// held is a request body that waits for start. A pipe stands between, so that
// Close frees the transport also while a read of the client waits: that of an
// SSH client may last as long as its connection.
type held struct {
	*io.PipeReader
	open, shut, over chan struct{} // over: nothing reads the client any more
	cancel           context.CancelFunc
	once             sync.Once
	broke            atomic.Pointer[error] // of a read of the client
}

func hold(in io.Reader) *held {
	r, w := io.Pipe()
	h := &held{PipeReader: r, open: make(chan struct{}), shut: make(chan struct{}), over: make(chan struct{})}
	go func() {
		defer close(h.over)
		select {
		case <-h.open:
		case <-h.shut:
			return
		}
		if in != nil {
			_, err := io.Copy(w, noted{in, &h.broke})
			w.CloseWithError(err) // nil: the end
		}
	}()
	return h
}

func (h *held) start() { close(h.open) }

// Close is called by the transport, and by the caller of send when it is done.
func (h *held) Close() error {
	h.once.Do(func() { close(h.shut) })
	return h.PipeReader.Close()
}

// end is for the caller of send once it has the whole answer.
func (h *held) end() {
	h.Close()
	h.cancel()
}

// done is end, and waits for a read of the client that still runs.
func (h *held) done() {
	h.end()
	<-h.over
}

// noted keeps the error of a read.
type noted struct {
	io.Reader
	broke *atomic.Pointer[error]
}

func (n noted) Read(p []byte) (int, error) {
	m, err := n.Reader.Read(p)
	if err != nil && err != io.EOF {
		n.broke.Store(&err)
	}
	return m, err
}

// bundleAnswer is the answer to PUT /git/<repo_id>/import.
type bundleAnswer struct {
	Import  *store.Import           `json:"import,omitempty"`
	Refused *internalpb.ErrorDetail `json:"refused,omitempty"`
}

// forwardBundle takes a bundle to the home.
func (s *instance) forwardBundle(local api.Bundler) api.Bundler {
	return func(ctx context.Context, c *access.Caller, name string, repo format.RowID, body io.Reader, size int64) (out store.Import, err error) {
		err = s.toHome(ctx, "import", repo,
			func() (err error) {
				out, err = local(ctx, c, name, repo, body, size)
				return err
			},
			func(home store.Home) (err error) {
				out, err = s.bundleAt(ctx, home, c, repo, body, size)
				return err
			})
		if errors.Is(err, errNoAnswer) || errors.Is(err, store.ErrNotHome) {
			err = fmt.Errorf("%w: %v", db.ErrUnavailable, err)
		}
		return out, err
	}
}

func (s *instance) bundleAt(ctx context.Context, home store.Home, c *access.Caller, repo format.RowID,
	in io.Reader, size int64) (none store.Import, err error) {
	res, body, err := s.send(ctx, home, http.MethodPut, "/git/"+repo.String()+"/import", http.Header{},
		c, netip.Addr{}, in, size)
	if err != nil {
		return none, err
	}
	defer body.done()
	defer res.Body.Close()
	if res.StatusCode == http.StatusMisdirectedRequest {
		return none, store.ErrNotHome
	}
	if res.StatusCode == http.StatusOK {
		body.start()
	}
	var a bundleAnswer
	if err := json.NewDecoder(io.LimitReader(res.Body, maxMessage)).Decode(&a); err != nil {
		return none, fmt.Errorf("%w: the answer of the home broke off: %v", db.ErrUnavailable, err)
	}
	if a.Import == nil {
		return none, remoteError(a.Refused)
	}
	return *a.Import, nil
}

// gitHome answers the git port: it runs git and takes bundles as the home, and
// never passes on.
type gitHome struct {
	s      *instance
	local  gitcopy.GitRunner
	bundle api.Bundler
	log    *slog.Logger
}

func (g gitHome) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /git/{repo}/{service}", g.run)
	mux.HandleFunc("PUT /git/{repo}/import", g.take)
	mux.HandleFunc("POST /git/{repo}/follow", g.follow)
	return mux
}

// asked is the caller of a request, made again from the database, the address of
// its client and the repository.
func (g gitHome) asked(r *http.Request) (c *access.Caller, addr netip.Addr, repo format.RowID, err error) {
	b, err := base64.StdEncoding.DecodeString(r.Header.Get("Tal-Caller"))
	if err != nil {
		return nil, addr, repo, &access.Refused{Reason: "no caller"}
	}
	var wire internalpb.Caller
	if err := proto.Unmarshal(b, &wire); err != nil {
		return nil, addr, repo, &access.Refused{Reason: "no caller"}
	}
	if err := repo.UnmarshalText([]byte(r.PathValue("repo"))); err != nil {
		return nil, addr, repo, access.ErrNotFound
	}
	addr, _ = netip.ParseAddr(wire.GetClientAddr())
	c, err = g.s.peers.fromWire(r.Context(), &wire)
	return c, addr, repo, err
}

func (g gitHome) run(w http.ResponseWriter, r *http.Request) {
	service := r.PathValue("service")
	if service != "upload-pack" && service != "receive-pack" {
		http.NotFound(w, r)
		return
	}
	c, addr, repo, err := g.asked(r)
	if err != nil {
		g.log.Warn("git for a server", "cause", err.Error())
		if api.Describe(err).Code == "unavailable" {
			w.Header().Set("Retry-After", "10")
			http.Error(w, "the server is busy; try again in a moment", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "login needed", http.StatusUnauthorized)
		return
	}
	h := gitcopy.NewHTTPStream(w, r.Body)
	h.Early = true
	defer h.End()
	advertise := r.Header.Get("Tal-Advertise") != ""
	run := gitcopy.GitRun{Caller: c, Addr: addr, Repo: repo, Service: service, Advertise: advertise,
		Stateless: r.Header.Get("Tal-Session") == "", Protocol: r.Header.Get("Git-Protocol"), Out: h, Cut: h.Cut}
	if !advertise {
		run.In = h
	}
	local := g.local
	if r.Header.Get("Tal-Copy") != "" {
		local = asReadCopy{g.s, g.local}
	}
	exit, stderr, err := local.Run(r.Context(), run)
	switch {
	case errors.Is(err, gitcopy.ErrCut) || h.Broken():
		g.log.Info("git for a server", "repo_id", repo.String(), "result", "cut",
			"cause", fmt.Sprint(err), "stderr", string(stderr))
		panic(http.ErrAbortHandler)
	case errors.Is(err, store.ErrNotHome):
		http.Error(w, "this server is not the home", http.StatusMisdirectedRequest)
	case err != nil:
		status, text, after, ok := gitcopy.Why(err)
		if !ok {
			status, text, after, _ = gitcopy.Why(gitcopy.Busy(err))
		}
		if after > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(after))
		}
		http.Error(w, text, status)
	default:
		// The client of HTTPS sends to the end; that of SSH waits for this one.
		if c.Via == "git_https" && !advertise {
			h.Drain()
		}
		h.Open()
		w.Header().Set(http.TrailerPrefix+"Tal-Exit", strconv.Itoa(exit))
	}
}

func (g gitHome) take(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	answer := func(a bundleAnswer) {
		if err := json.NewEncoder(w).Encode(a); err != nil {
			g.log.Warn("answer a server", "cause", err.Error())
		}
	}
	refuse := func(err error) {
		d, cause := errorDetail(err)
		if cause != "" {
			g.log.Error("bundle of a server", "cause", cause)
		}
		answer(bundleAnswer{Refused: d})
	}
	// Before a byte of the body: a server that is not the home says so.
	c, _, id, err := g.asked(r)
	if err == nil {
		_, err = g.s.store.Epoch(ctx, id, g.s.id)
	}
	var repo *store.Repo
	if err == nil {
		repo, err = g.s.store.OpenRepo(ctx, c, id.String(), "import")
	}
	if err == nil && (repo.Mode == "following" || repo.Mode == "archived") {
		err = &api.Remote{Code: "denied", Message: repo.Name + " is " + repo.Mode, Details: map[string]any{"reason": repo.Mode}}
	}
	switch {
	case errors.Is(err, store.ErrNotHome):
		http.Error(w, "this server is not the home", http.StatusMisdirectedRequest)
	case err != nil:
		w.WriteHeader(http.StatusForbidden) // any status but 200 and 421
		refuse(err)
	default:
		h := gitcopy.NewHTTPStream(w, r.Body)
		h.Early = true
		defer h.End()
		// The status now, not at the first read: the copy may take long to open.
		h.Open()
		out, err := g.bundle(ctx, c, repo.Name, repo.Access.ID, h, r.ContentLength)
		if err != nil {
			refuse(err)
			return
		}
		answer(bundleAnswer{Import: &out})
	}
}
