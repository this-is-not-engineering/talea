// Package api is the one table of operations and the two doors to it: /v1 over
// HTTP and the tools over MCP. The OpenAPI text comes from the same table.
// docs/design/reading.md, writing.md and access.md are the specification.
package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/merge"
	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// maxBody is the limit of a JSON request (writing.md, "Limits"), maxExchange
// that of token_exchange, which needs no credential (access.md).
const (
	maxBody     = 4 << 20
	maxExchange = 16 << 10
)

// sendIdle ends an answer of which the caller takes nothing. Only the tests
// change it.
var sendIdle = time.Minute

// Config is what the handler of one server needs. access.Host and
// access.AnonymousRead are set before the first request.
type Config struct {
	DB      *db.DB
	Store   *store.Store
	Limiter *access.Limiter
	Key     ed25519.PrivateKey // signs the commits that the server writes
	Server  format.RowID       // the home of a new repository
	DataDir string
	Log     *slog.Logger
	Copies  merge.GitCopy // of this server; nil: land brings and shows nothing
	// Of the imports: the key of their credentials, and who takes a bundle.
	CredentialKey []byte
	Importer      *gitcopy.Importer // nil: no bundle is taken
	// Bundles takes a bundle to the home of the repository; nil: this server is it.
	Bundles Bundler
	// Of the follows: who asks a source for the first time, nil: none, and the
	// public_url without a slash at its end, for the address of the hook.
	Probe     func(context.Context, *access.Caller, string, *store.ImportCredential) (string, error)
	PublicURL string
	// The identity providers for sign-in; nil: none.
	Issuers *access.Issuers
	// The one Merger of the server, so that its pushes and lands share the locks
	// of the branches; nil: one made of the fields above. Writes takes land and
	// ref_set to the home of the repository; nil: Merger.
	Merger *merge.Merger
	Writes Writes
}

// Writes are the operations that only the home of a repository runs
// (servers.md, "The gRPC service"). *merge.Merger is one.
type Writes interface {
	Land(ctx context.Context, c *access.Caller, in merge.Land) (merge.LandOutput, error)
	SetRef(ctx context.Context, c *access.Caller, in merge.RefSet) (merge.RefSetOutput, error)
}

type api struct {
	Config
	origin http.CrossOriginProtection
	read   *read.Reader
	merge  *merge.Merger
	ops    map[string]*operation
	mux    *http.ServeMux

	mu      sync.Mutex
	touched map[format.RowID]time.Time // when a token was last noted as used
	blocked map[string]time.Time       // who has used up unknown_ids_per_day, and until when
}

// New gives the handler of /v1/ and /mcp. The address of the caller is
// r.RemoteAddr: behind a trusted proxy the server puts the right one there.
func New(c Config) http.Handler {
	return newAPI(c)
}

func newAPI(c Config) *api {
	if c.Merger == nil {
		c.Merger = merge.New(c.DB, c.Store, c.Limiter, c.Key)
		c.Merger.AtHome(c.Server, c.Copies)
		c.Merger.PublicURL = c.PublicURL
	}
	if c.Writes == nil {
		c.Writes = c.Merger
	}
	if c.Bundles == nil {
		c.Bundles = LocalBundle(c.Importer, c.DataDir)
	}
	a := &api{Config: c, read: read.New(c.Store), merge: c.Merger,
		ops: map[string]*operation{}, mux: http.NewServeMux(),
		touched: map[format.RowID]time.Time{}, blocked: map[string]time.Time{}}
	for _, o := range operations() {
		a.ops[o.name] = o
	}
	a.mux.Handle("/mcp", a.mcpHandler())
	a.mux.HandleFunc("POST /v1/{op}", a.call)
	a.mux.HandleFunc("/v1/{op}", func(w http.ResponseWriter, r *http.Request) {
		a.fail(w, state(r.Context()), invalidError("an operation is called with POST"))
	})
	a.mux.HandleFunc("PUT /v1/repos/{owner}/{name}/blobs", a.upload)
	a.mux.HandleFunc("PUT /v1/repos/{owner}/{name}/import", a.uploadBundle)
	a.mux.HandleFunc("GET /v1/repos/{owner}/{name}/raw/{rev}/{path...}", a.raw)
	a.mux.HandleFunc("GET /v1/repos/{owner}/{name}/archive/{file}", a.archive)
	a.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		a.fail(w, state(r.Context()), a.toError(state(r.Context()), fmt.Errorf("%w: no such path", access.ErrNotFound)))
	})
	return a
}

// request is what the server knows about one HTTP request.
type request struct {
	caller *access.Caller
	addr   netip.Addr
	body   []byte
	oauth  *access.OAuthToken // of the identity provider, on /mcp

	mu    sync.Mutex // the tool calls of one request may run at once
	lines []line     // one for each operation, for the log
	after []func()   // to run when the answer is sent
}

// line is one line of the request log (access.md, "Records").
type line struct{ operation, repo, rev, result, cause string }

type requestKey struct{}

func state(ctx context.Context) *request {
	st, _ := ctx.Value(requestKey{}).(*request)
	return st
}

func (st *request) log(l line) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.lines = append(st.lines, l)
}

func (st *request) later(f func()) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.after = append(st.after, f)
}

// done takes what is noted. A tool call that the client gave up may still run.
func (st *request) done() ([]line, []func()) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.lines, st.after
}

// recorder notes the status and the size of an answer.
type recorder struct {
	http.ResponseWriter
	bytes  int64
	status int
}

func (w *recorder) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *recorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	// In pieces, so that the deadline is for a caller that takes nothing and not
	// for one that is slow.
	rc := http.NewResponseController(w.ResponseWriter)
	for n := 0; ; {
		rc.SetWriteDeadline(time.Now().Add(sendIdle)) // no connection, no deadline
		m, err := w.ResponseWriter.Write(b[n:min(n+32<<10, len(b))])
		n += m
		w.bytes += int64(m)
		if err != nil || n == len(b) {
			return n, err
		}
	}
}

func (w *recorder) Flush() { http.NewResponseController(w.ResponseWriter).Flush() }

// Unwrap is for http.ResponseController.
func (w *recorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

var tokenInText = regexp.MustCompile(`tal_[a-z2-7]{58}`)

func redact(s string) string { return tokenInText.ReplaceAllString(s, "tal_…") }

func (a *api) ServeHTTP(out http.ResponseWriter, r *http.Request) {
	start := time.Now()
	w := &recorder{ResponseWriter: out}
	st := &request{}
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		st.addr = ap.Addr()
	}
	r = r.WithContext(context.WithValue(r.Context(), requestKey{}, st))
	defer func() {
		p := recover()
		if p == http.ErrAbortHandler {
			defer panic(p) // the server breaks the connection, after the log
		} else if p != nil {
			e := a.toError(st, fmt.Errorf("panic: %v\n%s", p, debug.Stack()))
			if w.status == 0 {
				a.fail(w, st, e)
			} else {
				st.log(line{result: e.Code, cause: e.cause})
			}
		}
		// The answer goes out before anything that only tidies up.
		w.Flush()
		lines, after := st.done()
		for _, f := range after {
			f()
		}
		a.writeLog(r.Context(), st, lines, w, time.Since(start))
		a.count(st, r, lines, w, time.Since(start))
	}()
	if err := a.admit(w, r, st); err != nil {
		a.fail(w, st, a.challengeMCP(r, a.toError(st, err)))
		return
	}
	a.mux.ServeHTTP(w, r)
}

// challengeMCP makes a 401 of /mcp name the metadata, so that a client that
// speaks OAuth finds the identity provider.
func (a *api) challengeMCP(r *http.Request, e *apiError) *apiError {
	if r.URL.Path == "/mcp" && e.status == http.StatusUnauthorized && len(a.Issuers.MCPServers()) > 0 {
		e.challenge = fmt.Sprintf(`Bearer resource_metadata=%q, scope="read"`, a.PublicURL+access.ResourceMetadataPath)
	}
	return e
}

// admit finds the caller and reads a JSON body.
func (a *api) admit(w http.ResponseWriter, r *http.Request, st *request) error {
	mcp := r.URL.Path == "/mcp"
	via := "http"
	if mcp {
		via = "mcp"
	}
	// The MCP specification asks a server to refuse the requests of a page of
	// another origin.
	if a.origin.Check(r) != nil {
		return coded("denied", "a request from another origin", nil)
	}
	// A URL lands in the logs of proxies.
	if tokenInText.MatchString(r.URL.Path) || tokenInText.MatchString(r.URL.RawQuery) {
		return unauthorized("a token in a URL is refused: send Authorization: Bearer")
	}
	// An operation that needs no credential ignores one that is sent, and counts
	// for the address.
	o := a.ops[strings.TrimPrefix(r.URL.Path, "/v1/")]
	open := o != nil && o.open && r.URL.Path == "/v1/"+o.name
	limit := int64(maxBody)
	if open {
		st.caller, limit = &access.Caller{Anonymous: true, Via: via}, maxExchange
	} else if err := a.authenticate(r, st, via); err != nil {
		return err
	}
	// A name that was rebound to this server makes Origin and Host agree, so the
	// check above passes. Without a token the Origin has to be this server's.
	if st.caller.Anonymous && !ownOrigin(r.Header.Get("Origin")) {
		return coded("denied", "a request from another origin", nil)
	}
	if r.Method != http.MethodPost {
		return nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &large):
		return &apiError{Code: "too_large", Message: fmt.Sprintf("the request body is over %d bytes", limit),
			Details: map[string]any{"limit": "body_bytes", "max": limit}, status: http.StatusRequestEntityTooLarge}
	case err != nil:
		return invalidError("the request body cannot be read")
	// Go's decoder would turn a bad byte into U+FFFD and report nothing (writing.md).
	case !jsontext.Value(body).IsValid():
		return &apiError{Code: "invalid", Message: "the body is not clean JSON: UTF-8, whole surrogate pairs and each name once",
			Details: map[string]any{"field": "body", "reason": "json"}, status: http.StatusBadRequest}
	}
	st.body = body
	r.Body = io.NopCloser(bytes.NewReader(body))
	if mcp && st.caller.Anonymous {
		if err := a.anonymousTool(r.Context(), st.caller, body); err != nil {
			return a.refuse(r.Context(), st, err)
		}
	}
	// The SDK takes a JSON-RPC batch from an old client: one request would get
	// thousands of answers that no limit counts.
	if mcp && bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("[")) {
		return invalidError("send one message: a batch is refused")
	}
	if st.oauth != nil {
		if err := a.stepUp(r, st.oauth.Scopes, body); err != nil {
			return a.refuse(r.Context(), st, err)
		}
	}
	return nil
}

// stepUp tells a client whose access token lacks the scope of a tool to ask for
// it. Only a missing scope: for a missing right a new token would not help, and
// the tool says denied. What passes here is still limited by the scopes, which
// are the token's one layer.
func (a *api) stepUp(r *http.Request, scopes []string, body []byte) error {
	o := a.ops[r.Header.Get("Mcp-Name")]
	if o == nil || o.text == "" { // a client of an older revision sends no header
		var m struct {
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if json.Unmarshal(body, &m) != nil || m.Method != "tools/call" {
			return nil
		}
		o = a.ops[m.Params.Name]
	}
	if o == nil || o.text == "" || access.OAuthAllows(scopes, o.scope) {
		return nil
	}
	return &apiError{Code: "denied", Message: "the access token lacks the scope " + o.scope, status: http.StatusForbidden,
		challenge: fmt.Sprintf(`Bearer error="insufficient_scope", scope=%q, resource_metadata=%q`, o.scope, a.PublicURL+access.ResourceMetadataPath)}
}

// ownOrigin tells whether a browser may send this Origin without a token: none,
// the host of public_url, or one that no DNS name can be rebound to.
func ownOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := u.Hostname()
	_, notIP := netip.ParseAddr(host)
	return strings.EqualFold(host, access.Host) || host == "localhost" || notIP == nil
}

// authenticate sets st.caller. A call that brings no good token counts for its
// address (access.md, "Limits").
func (a *api) authenticate(r *http.Request, st *request, via string) error {
	ctx := r.Context()
	header := r.Header.Values("Authorization")
	if len(header) == 0 && access.AnonymousRead {
		st.caller = &access.Caller{Anonymous: true, Via: via}
		return nil
	}
	refusal := unauthorized("send Authorization: Bearer with a token")
	var reason string
	if len(header) > 0 {
		refusal = unauthorized(access.ErrToken.Error())
		scheme, token, _ := strings.Cut(header[0], " ")
		if len(header) == 1 && strings.EqualFold(scheme, "Bearer") && token != "" {
			cred, err := access.Credential{Token: token}, error(nil)
			outside := via == "mcp" && !strings.HasPrefix(token, "tal_") && len(a.Issuers.MCPServers()) > 0
			if outside {
				st.oauth, err = a.Issuers.AccessToken(ctx, a.DB, token)
				cred = access.Credential{OAuth: st.oauth}
			}
			if err == nil {
				err = a.view(ctx, func(tx *sql.Tx) (err error) {
					st.caller, err = access.Resolve(ctx, tx, cred, via)
					return err
				})
			}
			var refused *access.Refused
			switch {
			case err == nil:
				if st.oauth == nil { // else there is no row
					a.touch(ctx, st.caller.TokenID)
				}
				return nil
			case errors.As(err, &refused):
				reason = refused.Reason
			case !errors.Is(err, access.ErrToken):
				// A provider that does not answer brings no good credential either.
				if outside {
					st.caller = nil
					return a.refuse(ctx, st, err)
				}
				return err
			}
		}
	}
	st.caller = nil
	if len(header) > 0 {
		db.AuthFailures.Add(1, via)
	}
	if reason != "" {
		refusal.cause = reason
	}
	return a.refuse(ctx, st, refusal)
}

// refuse counts a call that brought no good credential for its address.
func (a *api) refuse(ctx context.Context, st *request, refusal error) error {
	budgets, err := a.budgets(ctx, st, "calls_per_minute")
	if err != nil {
		return err
	}
	if wait, ok := a.Limiter.Take("calls_per_minute", budgets, 1); !ok {
		return limited("calls_per_minute", budgets, wait)
	}
	return refusal
}

// touch notes the use of a token. access.Touch writes at most once an hour; the
// map keeps the other calls from taking the write lock.
func (a *api) touch(ctx context.Context, token format.RowID) {
	a.mu.Lock()
	seen := time.Since(a.touched[token]) < time.Hour
	if len(a.touched) >= 100_000 {
		clear(a.touched)
	}
	a.touched[token] = time.Now()
	a.mu.Unlock()
	if seen {
		return
	}
	if err := a.write(ctx, func(tx *sql.Tx) error { return access.Touch(ctx, tx, token) }); err != nil {
		a.Log.WarnContext(ctx, "note the use of a token", "cause", redact(err.Error()))
	}
}

func (a *api) write(ctx context.Context, f func(*sql.Tx) error) error {
	return a.DB.Retry(ctx, func() error { return a.DB.Tx(ctx, f) })
}

// view runs f in a transaction that only reads.
func (a *api) view(ctx context.Context, f func(*sql.Tx) error) error {
	return a.DB.Retry(ctx, func() error {
		tx, err := a.DB.Read.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return f(tx)
	})
}

func (a *api) budgets(ctx context.Context, st *request, name string) (out []access.Budget, err error) {
	err = a.view(ctx, func(tx *sql.Tx) (err error) {
		out, err = access.Budgets(ctx, tx, st.caller, name, st.addr)
		return err
	})
	return out, err
}

// begin counts one operation. perMinute is false for an upload.
func (a *api) begin(ctx context.Context, st *request, perMinute bool) (release func(), err error) {
	if perMinute {
		budgets, err := a.budgets(ctx, st, "calls_per_minute")
		if err != nil {
			return nil, err
		}
		if wait, ok := a.Limiter.Take("calls_per_minute", budgets, 1); !ok {
			return nil, limited("calls_per_minute", budgets, wait)
		}
	}
	budgets, err := a.budgets(ctx, st, "calls_at_once")
	if err != nil {
		return nil, err
	}
	release, ok := a.Limiter.Hold("calls_at_once", budgets)
	if !ok {
		return nil, limited("calls_at_once", budgets, time.Second)
	}
	return release, nil
}

// anonymous refuses what needs a credential: everything but a read of a public
// repository (access.md, "Where each credential is accepted"). repo is empty if
// the call names none.
func (a *api) anonymous(ctx context.Context, c *access.Caller, reads bool, repo string) error {
	needs := unauthorized("this needs a credential: send Authorization: Bearer with a token")
	if !reads {
		return needs
	}
	if repo == "" {
		return nil
	}
	_, err := a.Store.OpenRepo(ctx, c, repo, "read")
	if errors.Is(err, access.ErrNotFound) || errors.Is(err, access.ErrDenied) {
		return needs
	}
	return err
}

// invoke is the wrapper around every operation of the table.
func (a *api) invoke(ctx context.Context, st *request, o *operation, input func() (any, error)) (out any, failure *apiError) {
	l := line{operation: o.name, result: "ok"}
	defer func() {
		if p := recover(); p != nil {
			out, failure = nil, a.toError(st, fmt.Errorf("panic: %v\n%s", p, debug.Stack()))
		}
		if failure != nil {
			l.result, l.cause = failure.Code, failure.cause
		}
		st.log(l)
	}()
	var mask *store.Mask
	err := func() error {
		release, err := a.begin(ctx, st, true)
		if err != nil {
			return err
		}
		defer release()
		in, err := input()
		if err != nil {
			return err
		}
		var repo string
		var revs []string
		if o.at != nil {
			repo, revs = o.at(in)
		}
		l.repo, l.rev = repo, strings.Join(revs, " ")
		if st.caller.Anonymous && !o.open {
			if err := a.anonymous(ctx, st.caller, o.reads, repo); err != nil {
				return err
			}
		}
		// A removal hides or masks what an operation reads of the repository.
		if repo != "" && !unmasked(o.name) {
			if mask, err = a.Store.MaskOf(ctx, st.caller, repo); err != nil {
				return err
			}
			if mask != nil && mask.Hidden != nil && o.reads {
				return mask.Hidden
			}
		}
		err = a.guarded(ctx, st, repo, revs, func() (err error) {
			out, err = o.run(ctx, a, st.caller, in)
			return err
		})
		if err == nil && mask != nil {
			if c, ok := out.(interface{ Cleanup() }); ok {
				st.later(c.Cleanup)
			}
			out = masked{out, mask}
		}
		return err
	}()
	if err != nil {
		failure := a.toError(st, err)
		if mask != nil {
			failure = maskedError(failure, mask)
		}
		return nil, failure
	}
	if c, ok := out.(interface{ Cleanup() }); ok {
		st.later(c.Cleanup)
	}
	return out, nil
}

var gitID = regexp.MustCompile(`^[0-9a-f]{40}$`)

// guarded runs a call and counts its git ids that were never here
// (unknown_ids_per_day; removal.md says why). Whoever has used them up gets no
// answer about any git id until the next one is free.
func (a *api) guarded(ctx context.Context, st *request, repo string, revs []string, run func() error) error {
	var ids []string
	for _, rev := range revs {
		if gitID.MatchString(rev) {
			ids = append(ids, rev)
		}
	}
	if len(ids) == 0 {
		return run()
	}
	budgets, err := a.mayAskIDs(ctx, st)
	if err != nil {
		return err
	}
	failed := run()
	var replaced *store.ReplacedError
	if !errors.Is(failed, access.ErrNotFound) || errors.As(failed, &replaced) {
		return failed
	}
	found, err := a.Store.OpenRepo(ctx, st.caller, repo, "read")
	if err != nil {
		return failed // the answer is about the repository, not about an id
	}
	for _, id := range ids {
		if _, err := a.Store.Resolve(ctx, found, id); !errors.Is(err, access.ErrNotFound) {
			continue
		}
		if err := a.countUnknown(budgets, 1); err != nil {
			return err
		}
	}
	return failed
}

const unknownIDs = "unknown_ids_per_day"

// mayAskIDs gives the budgets of unknown_ids_per_day, or says that they are
// used up.
func (a *api) mayAskIDs(ctx context.Context, st *request) ([]access.Budget, error) {
	budgets, err := a.budgets(ctx, st, unknownIDs)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	var wait time.Duration
	for _, b := range budgets {
		wait = max(wait, time.Until(a.blocked[b.Key]))
	}
	a.mu.Unlock()
	if wait > 0 {
		return nil, limited(unknownIDs, budgets, wait)
	}
	return budgets, nil
}

func (a *api) countUnknown(budgets []access.Budget, n int) error {
	wait, ok := a.Limiter.Take(unknownIDs, budgets, int64(n))
	if ok {
		return nil
	}
	a.mu.Lock()
	if len(a.blocked) >= 100_000 {
		clear(a.blocked)
	}
	for _, b := range budgets {
		a.blocked[b.Key] = time.Now().Add(wait)
	}
	a.mu.Unlock()
	return limited(unknownIDs, budgets, wait)
}

// call is POST /v1/<operation>.
func (a *api) call(w http.ResponseWriter, r *http.Request) {
	st := state(r.Context())
	o := a.ops[r.PathValue("op")]
	if o == nil {
		a.fail(w, st, a.toError(st, fmt.Errorf("%w: no such operation", access.ErrNotFound)))
		return
	}
	out, failure := a.invoke(r.Context(), st, o, func() (any, error) { return o.decode(st.body) })
	if failure != nil {
		writeError(w, failure)
		return
	}
	data, err := json.Marshal(out)
	if err != nil {
		a.fail(w, st, a.toError(st, err))
		return
	}
	writeJSON(w, http.StatusOK, data)
}

// fail answers a request that no operation of the table has logged.
func (a *api) fail(w http.ResponseWriter, st *request, e *apiError) {
	st.log(line{result: e.Code, cause: e.cause})
	writeError(w, e)
}

func writeJSON(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	w.Write(append(data, '\n'))
}

func (a *api) writeLog(ctx context.Context, st *request, lines []line, w *recorder, took time.Duration) {
	var account, launcher, token string
	if c := st.caller; c != nil && !c.Anonymous {
		account, token = c.Principal.String(), c.TokenID.String()
		if c.Launcher != (format.RowID{}) {
			launcher = c.Launcher.String()
		}
	}
	// A request that ran no operation has a line too.
	if len(lines) == 0 {
		lines = []line{{result: "ok"}}
		if w.status >= 400 {
			lines[0].result = "invalid"
		}
	}
	// Redacted before it is cut: a part of a token must not stay.
	short := func(s string, n int) string { return cut(redact(s), n) }
	for _, l := range lines {
		a.Log.LogAttrs(ctx, slog.LevelInfo, "request",
			slog.String("account", account), slog.String("launched_by", launcher), slog.String("token_id", token),
			slog.String("operation", short(l.operation, 100)), slog.String("repo", short(l.repo, maxMessage)), slog.String("revision", short(l.rev, maxMessage)),
			slog.String("result", l.result), slog.String("cause", redact(l.cause)), slog.Int64("bytes", w.bytes),
			slog.Int64("duration_ms", took.Milliseconds()), slog.String("address", st.addr.String()))
	}
}
