package server

// land and ref_set between servers (servers.md, "The gRPC service" and the
// tests 9 and 11).

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/api"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/internalpb"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// What a forwarded call carries gives the home the caller that the first server
// had, for every kind of credential.
func TestCallerTravels(t *testing.T) {
	was := access.Host
	access.Host = "tal.example"
	t.Cleanup(func() { access.Host = was })
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d, p := openPeers(t, dsn)
		_, private, err := ed25519.GenerateKey(rand.Reader)
		must(t, err)
		signer, err := ssh.NewSignerFromSigner(private)
		must(t, err)
		var creds []access.Credential
		must(t, d.Tx(ctx, func(tx *sql.Tx) error {
			token, err := access.Init(ctx, tx, "ana", "Ana")
			if err != nil {
				return err
			}
			c, err := access.Resolve(ctx, tx, access.Credential{Token: token}, "http")
			if err != nil {
				return err
			}
			key, err := access.SSHKeyAdd(ctx, tx, c, access.SSHKeyAddInput{
				PublicKey: string(ssh.MarshalAuthorizedKey(signer.PublicKey())), Label: "k", Seconds: 3600,
				Proof: taltest.SSHSign(t, signer, access.KeyNamespace, access.KeyProofMessage("ana", access.Host))})
			creds = []access.Credential{{Token: token}, {KeyID: key.ID}, {Anonymous: true},
				{OAuth: &access.OAuthToken{Principal: c.Principal, Scopes: []string{"read", "land"}, Client: "app"}}}
			return err
		}))
		for i, cr := range creds {
			via := []string{"mcp", "git_ssh", "git_https", "mcp"}[i]
			var want *access.Caller
			must(t, d.Tx(ctx, func(tx *sql.Tx) (err error) {
				want, err = access.Resolve(ctx, tx, cr, via)
				return err
			}))
			got, err := p.fromWire(ctx, toWire(want))
			must(t, err)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%d: %+v is not %+v", i, got, want)
			}
		}
	})
}

// ask calls an operation of a server and waits as long as a write may take.
func ask(t *testing.T, url, token, op, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest("POST", url+"/v1/"+op, strings.NewReader(body))
	must(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	must(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	must(t, err)
	var out map[string]any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&out); err != nil {
		t.Fatal(op, res.StatusCode, string(b))
	}
	return res.StatusCode, out
}

func (c *cluster) ask(i int, op, body string) (int, map[string]any) {
	c.t.Helper()
	return ask(c.t, c.nodes[i].url, c.w.token, op, body)
}

func (c *cluster) ok(i int, op, body string) map[string]any {
	c.t.Helper()
	code, out := c.ask(i, op, body)
	if code != 200 {
		c.t.Fatal(op, body, code, out)
	}
	return out
}

// draft makes a changeset with one file on parent, "" for none.
func (c *cluster) draft(repo, parent, path, text string) string {
	c.t.Helper()
	p := "null"
	if parent != "" {
		p = `"` + parent + `"`
	}
	return c.ok(0, "changeset_create", `{"repo":"`+repo+`","parent_id":`+p+`,"message":"`+path+`","changes":[{"path":"`+
		path+`","text":"`+text+`"}]}`)["changeset_id"].(string)
}

func (c *cluster) land(i int, ref, source, more string) (int, map[string]any) {
	c.t.Helper()
	return c.ask(i, "land", `{"repo":"ana/shop","ref":"`+ref+`","source":"`+source+`"`+more+`}`)
}

func (c *cluster) setRef(i int, ref, expect, to, more string) (int, map[string]any) {
	c.t.Helper()
	q := func(s string) string {
		if s == "" {
			return "null"
		}
		return `"` + s + `"`
	}
	return c.ask(i, "ref_set", `{"repo":"ana/shop","ref":"`+ref+`","expect":`+q(expect)+`,"to":`+q(to)+more+`}`)
}

// mcp calls a tool of server i.
func (c *cluster) mcp(i int, tool, args string) (int, map[string]any) {
	c.t.Helper()
	res, err := c.send("POST", c.nodes[i].url+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+
		tool+`","arguments":`+args+`}}`), "Authorization", "Bearer "+c.w.token, "Content-Type", "application/json",
		"Accept", "application/json, text/event-stream")
	must(c.t, err)
	defer res.Body.Close()
	var out map[string]any
	must(c.t, json.NewDecoder(res.Body).Decode(&out))
	return res.StatusCode, out
}

// shop starts two servers, of which the first is the home of ana/shop, with a
// default branch.
func shop(t *testing.T, w world, env ...string) (c *cluster, root string) {
	t.Helper()
	c = newCluster(t, w, 2, "", "")
	c.nodes[0].env = env
	c.start(0)
	c.ok(0, "repo_create", `{"repo":"ana/shop"}`)
	root = c.draft("ana/shop", "", "a", "1\\n")
	if code, out := c.land(0, "main", root, ""); code != 200 {
		t.Fatal(code, out)
	}
	c.start(1)
	return c, root
}

// without drops what two calls that are alike cannot share.
func without(m map[string]any, fields ...string) map[string]any {
	for _, f := range fields {
		delete(m, f)
	}
	return m
}

// The server that is not the home forwards, and answers as the home does: the
// same results and the same refusals, with their details.
func TestForwardedAnswers(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c, root := shop(t, w)
		tip := c.draft("ana/shop", root, "c", "ONE\\n")
		if code, out := c.land(1, "main", tip, ""); code != 200 || out["already"] != false {
			t.Fatal("a forwarded land:", code, out)
		}
		clash := c.draft("ana/shop", root, "c", "uno\\n")
		beside := c.draft("ana/shop", root, "b", "b\\n")
		c.ok(0, "repo_fork", `{"repo":"ana/shop","to":"ana/fork"}`)
		forked := c.draft("ana/fork", root, "c", "eins\\n")
		if code, out := c.setRef(0, "checked", "", tip, ""); code != 200 {
			t.Fatal("create the checked branch:", code, out)
		}
		c.ok(0, "rule_set", `{"repo":"ana/shop","ref":"refs/heads/checked","check":"ci"}`)

		// alike sends the same call to the home and to the other server.
		alike := func(want int, what string, f func(i int) (int, map[string]any)) map[string]any {
			t.Helper()
			code, home := f(0)
			code1, other := f(1)
			if code != want || code1 != want {
				t.Error(what, ": status", code, code1, "want", want, home, other)
			}
			if !reflect.DeepEqual(home, other) {
				t.Errorf("%s:\n home  %v\n other %v", what, home, other)
			}
			return other
		}
		land := func(ref, source, more string) func(int) (int, map[string]any) {
			return func(i int) (int, map[string]any) { return c.land(i, ref, source, more) }
		}
		alike(200, "already", land("main", tip, ""))
		alike(200, "dry run", land("main", beside, `,"dry_run":true`))
		// The text for an agent too says that a forwarded dry run moved nothing.
		over := alike(200, "dry run over MCP", func(i int) (int, map[string]any) {
			return c.mcp(i, "land", `{"repo":"ana/shop","ref":"main","source":"`+beside+`","dry_run":true}`)
		})
		if s, _ := json.Marshal(over); !bytes.Contains(s, []byte("== dry run: ")) {
			t.Error("a dry run over MCP:", string(s))
		}
		alike(409, "conflict", land("main", clash, ""))
		alike(409, "conflict of a dry run", land("main", clash, `,"dry_run":true`))
		conflict := alike(409, "conflict from a fork", land("main", forked, `,"source_repo":"ana/fork"`))
		if s, _ := json.Marshal(conflict); !bytes.Contains(s, []byte(`"source_repo":"ana/fork"`)) || !bytes.Contains(s, []byte(`"repo":"ana/shop"`)) {
			t.Error("the next call names no repositories:", string(s))
		}
		alike(409, "behind", land("main", beside, `,"how":"exact"`))
		alike(404, "no branch", land("nothing", beside, ""))
		alike(404, "no source", land("main", strings.Repeat("0", 64), ""))
		alike(400, "no message", land("main", beside, `,"how":"squash"`))
		alike(409, "checks", land("checked", beside, ""))

		set := func(ref, expect, to, more string) func(int) (int, map[string]any) {
			return func(i int) (int, map[string]any) { return c.setRef(i, ref, expect, to, more) }
		}
		alike(409, "not as expected", set("main", root, root, ""))
		alike(409, "not forward", set("main", tip, root, ""))
		alike(403, "delete the default", set("main", tip, "", ""))
		alike(200, "no change", set("main", tip, tip, ""))

		// A branch moves by each server, with expect as a git id and as an id.
		made := c.ok(1, "land", `{"repo":"ana/shop","ref":"main","source":"`+beside+`"}`)
		head, git := made["new"].(string), made["new_git_id"].(string)
		if code, out := c.setRef(1, "work", "", tip, ""); code != 200 || out["new"] != tip || out["old"] != nil {
			t.Fatal("create:", code, out)
		}
		if code, out := c.setRef(1, "work", tip, head, ""); code != 200 || out["old"] != tip || out["new"] != head {
			t.Fatal("move:", code, out)
		}
		if code, out := c.setRef(1, "work", git, tip, `,"force":true`); code != 200 || out["forced"] != true || out["old"] != head {
			t.Fatal("force by the git id:", code, out)
		}
		if code, out := c.setRef(1, "work", tip, "", ""); code != 200 || out["new"] != nil {
			t.Fatal("delete:", code, out)
		}

		// An annotated tag, also with an empty message, and a tag as a value.
		tags := map[int]string{}
		for i := range 2 {
			code, out := c.setRef(i, "refs/tags/v"+strconv.Itoa(i), "", tip, `,"tag":{"message":""}`)
			if code != 200 || out["new"] == tip {
				t.Fatal("no annotated tag:", code, out)
			}
			tags[i] = out["new"].(string)
		}
		if code, out := c.setRef(1, "refs/tags/again", "", "refs/tags/v0", ""); code != 200 || out["new"] != tags[0] {
			t.Error("a tag as a value:", code, out, tags)
		}
		alike(400, "a key of another move", set("other", "", root, `,"request_key":"k","tag":{"message":""}`))

		// The home deletes the file of a merge that another draft holds already.
		lines := c.draft("ana/shop", "", "m", `a\n.\n.\n.\nz\n`)
		if code, out := c.setRef(0, "merged", "", lines, ""); code != 200 {
			t.Fatal(code, out)
		}
		base, _ := format.HashContent([]byte("a\n.\n.\n.\nz\n"))
		change := func(text string) string {
			return c.ok(0, "changeset_create", `{"repo":"ana/shop","parent_id":"`+lines+`","message":"m","changes":[{"path":"m","base_content_id":"`+
				base.String()+`","text":"`+text+`"}]}`)["changeset_id"].(string)
		}
		one, two := change(`A\n.\n.\n.\nz\n`), change(`a\n.\n.\n.\nZ\n`)
		c.draft("ana/shop", "", "both", `A\n.\n.\n.\nZ\n`)
		if code, out := c.land(0, "merged", one, ""); code != 200 {
			t.Fatal(code, out)
		}
		files := len(c.bucket.Keys("cluster"))
		code, merged := c.land(1, "merged", two, "")
		if code != 200 || len(merged["merged_files"].([]any)) != 1 {
			t.Fatal("no merge:", code, merged)
		}
		if now := c.bucket.Keys("cluster"); len(now) != files {
			t.Error("files that no row needs stay:", len(now)-files, now)
		}
	})
}

// A server that is not the home says so to a server that forwards, and does not
// forward.
func TestWriteServiceRefuses(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		w.cfg.InternalAddr, w.cfg.AnonymousRead = freePorts(t), true
		t.Cleanup(func() { access.AnonymousRead = false })
		r := start(t, w.cfg)
		if code, out := ask(t, r.url, w.token, "repo_create", `{"repo":"ana/shop","visibility":"public"}`); code != 200 {
			t.Fatal(out)
		}
		code, out := ask(t, r.url, w.token, "changeset_create",
			`{"repo":"ana/shop","parent_id":null,"message":"m","changes":[{"path":"a","text":"a"}]}`)
		if code != 200 {
			t.Fatal(out)
		}
		source := unhex(out["changeset_id"].(string))

		d, home, repo := asServer(t, w)

		var ana *access.Caller
		var revoked access.NewToken
		var bob access.Account
		must(t, d.Tx(ctx, func(tx *sql.Tx) (err error) {
			if ana, err = access.Resolve(ctx, tx, access.Credential{Token: w.token}, "http"); err != nil {
				return err
			}
			if revoked, err = access.TokenCreate(ctx, tx, ana, access.TokenCreateInput{Label: "r", Seconds: 3600}); err != nil {
				return err
			}
			if _, err = access.TokenRevoke(ctx, tx, ana, access.TokenRevokeInput{TokenID: revoked.ID}); err != nil {
				return err
			}
			bob, err = access.PrincipalCreate(ctx, tx, ana, access.PrincipalCreateInput{Kind: "person", Name: "bob"})
			return err
		}))
		caller := func(change func(*internalpb.Caller)) *internalpb.Caller {
			c := toWire(ana)
			change(c)
			return c
		}
		refused := map[string]*internalpb.Caller{
			"a token that only reads": caller(func(c *internalpb.Caller) {
				c.Credential = &internalpb.Caller_Oauth{Oauth: &internalpb.OAuthToken{Scopes: []string{"read"}}}
			}),
			"no credential":   caller(func(c *internalpb.Caller) { c.Credential = nil }),
			"no interface":    caller(func(c *internalpb.Caller) { c.Via = internalpb.Via_VIA_UNSPECIFIED }),
			"a revoked token": caller(func(c *internalpb.Caller) { c.Credential = &internalpb.Caller_TokenId{TokenId: revoked.ID[:]} }),
			"another account": caller(func(c *internalpb.Caller) { c.PrincipalId = bob.ID[:] }),
			"anonymous": caller(func(c *internalpb.Caller) {
				c.PrincipalId, c.Credential = nil, &internalpb.Caller_Anonymous{Anonymous: true}
			}),
		}
		move := func(c *internalpb.Caller) (*internalpb.MoveRefResponse, error) {
			return home.MoveRef(ctx, &internalpb.MoveRefRequest{Caller: c, RepoId: repo, Ref: "refs/heads/x", ToId: source})
		}
		moves := func() (n int) {
			must(t, d.Read.QueryRowContext(ctx, `SELECT count(*) FROM ref_moves`).Scan(&n))
			return n
		}
		for name, c := range refused {
			a, err := move(c)
			must(t, err)
			b, err := home.Land(ctx, &internalpb.LandRequest{Caller: c, RepoId: repo, Ref: "refs/heads/main", SourceId: source})
			must(t, err)
			for _, no := range []*internalpb.ErrorDetail{a.GetRefused(), b.GetRefused()} {
				if no.GetCode() != "denied" {
					t.Error(name, ":", no.GetCode(), no.GetMessage(), a.GetMoved(), b.GetLanded())
				}
			}
		}
		if n := moves(); n != 0 {
			t.Fatal("a refused caller moved a ref", n)
		}

		// Another server is the home.
		other := serverRow(t, w.cfg, "b", "b.example.com:7443", db.Release, time.Hour)
		var self []byte
		must(t, d.Read.QueryRowContext(ctx, `SELECT server_id FROM homes`).Scan(&self))
		execute(t, w.cfg, `UPDATE homes SET server_id = $1`, other[:])
		if _, err := move(toWire(ana)); status.Code(err) != codes.FailedPrecondition {
			t.Error("not the home:", err)
		}
		if _, err := home.Land(ctx, &internalpb.LandRequest{Caller: toWire(ana), RepoId: repo, Ref: "refs/heads/main", SourceId: source}); status.Code(err) != codes.FailedPrecondition {
			t.Error("not the home:", err)
		}
		execute(t, w.cfg, `UPDATE homes SET server_id = $1`, self)
		if a, err := move(toWire(ana)); err != nil || a.GetMoved() == nil || moves() != 1 {
			t.Error("the caller itself:", a, err)
		}
		r.stop()
		must(t, r.wait(t))
	})
}

// asServer calls the WriteService of the only server as another server does, and
// gives its repository.
func asServer(t *testing.T, w world) (*db.DB, internalpb.WriteServiceClient, []byte) {
	t.Helper()
	d, err := db.Open(ctx, w.cfg.DSN())
	must(t, err)
	t.Cleanup(func() { d.Close() })
	var hash, repo []byte
	must(t, d.Read.QueryRowContext(ctx, `SELECT cert_sha256 FROM servers`).Scan(&hash))
	must(t, d.Read.QueryRowContext(ctx, `SELECT repo_id FROM repos`).Scan(&repo))
	p, err := newPeers(d)
	must(t, err)
	row(t, d, p, time.Minute)
	conn, err := p.dial(w.cfg.InternalAddr, [32]byte(hash))
	must(t, err)
	t.Cleanup(func() { conn.Close() })
	return d, internalpb.NewWriteServiceClient(conn), repo
}

// A stop waits for the call of another server that runs.
func TestStopAnswersAServer(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		w.cfg.InternalAddr = freePorts(t)
		var armed atomic.Bool
		held, release := make(chan struct{}), make(chan struct{})
		fault.Hook = func(name string) {
			if name == "move.committed" && armed.CompareAndSwap(true, false) {
				close(held)
				<-release
			}
		}
		t.Cleanup(func() { fault.Hook = nil })
		r := start(t, w.cfg)
		let := sync.OnceFunc(func() { close(release) })
		t.Cleanup(let) // a failed test must not leave the call held
		if code, out := ask(t, r.url, w.token, "repo_create", `{"repo":"ana/shop"}`); code != 200 {
			t.Fatal(out)
		}
		code, out := ask(t, r.url, w.token, "changeset_create",
			`{"repo":"ana/shop","parent_id":null,"message":"m","changes":[{"path":"a","text":"a"}]}`)
		if code != 200 {
			t.Fatal(out)
		}
		source := unhex(out["changeset_id"].(string))
		d, home, repo := asServer(t, w)
		var ana *access.Caller
		must(t, d.Tx(ctx, func(tx *sql.Tx) (err error) {
			ana, err = access.Resolve(ctx, tx, access.Credential{Token: w.token}, "http")
			return err
		}))

		type answered struct {
			res *internalpb.MoveRefResponse
			err error
		}
		got := make(chan answered, 1)
		armed.Store(true)
		go func() {
			res, err := home.MoveRef(ctx, &internalpb.MoveRefRequest{Caller: toWire(ana), RepoId: repo, Ref: "refs/heads/x", ToId: source})
			got <- answered{res, err}
		}()
		select {
		case <-held:
		case a := <-got:
			t.Fatal("the call was not held:", a.res, a.err)
		}
		r.stop()
		// The public port closes first, the internal one right after it.
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			res, err := quick.Get(r.url + "/healthz")
			if err != nil {
				break
			}
			res.Body.Close()
			if time.Now().After(deadline) {
				t.Fatal("the public port stays open")
			}
		}
		time.Sleep(time.Second)
		let()
		if a := <-got; a.err != nil || a.res.GetMoved() == nil {
			t.Error("the call of a server at a stop:", a.res, a.err)
		}
		must(t, r.wait(t))
	})
}

// failures reads tal_forward_failures_total of a call.
func failures(t *testing.T, call string) int {
	t.Helper()
	var b strings.Builder
	db.WriteMetrics(&b)
	for line := range strings.Lines(b.String()) {
		if rest, ok := strings.CutPrefix(line, `tal_forward_failures_total{call="`+call+`"} `); ok {
			n, err := strconv.Atoi(strings.TrimSpace(rest))
			must(t, err)
			return n
		}
	}
	return 0
}

// Only "not home" and a broken connection are tried again, at most three times.
func TestAtHome(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		withRepo(t, w)
		execute(t, w.cfg, `DELETE FROM servers`)
		s := member(t, w.cfg, "a")
		var err error
		s.peers, err = newPeers(s.db)
		must(t, err)
		again, wait, life := brokenAgain, nextWait, leaseLife
		brokenAgain, nextWait, leaseLife = 50*time.Millisecond, 600*time.Millisecond, 200*time.Millisecond
		t.Cleanup(func() { brokenAgain, nextWait, leaseLife = again, wait, life })
		repo := rowOf(query[[]byte](t, w.cfg, `SELECT repo_id FROM homes`))
		other := serverRow(t, w.cfg, "b", "b.example.com:7443", db.Release, time.Hour)
		elsewhere := func() { execute(t, w.cfg, `UPDATE homes SET server_id = $1, epoch = epoch + 1`, other[:]) }

		refusal := &api.Remote{Code: "conflict", Message: "moved"}
		for _, row := range []struct {
			name    string
			there   error
			tries   int
			counted bool
		}{
			{"done", nil, 1, false},
			{"a refusal", refusal, 1, false},
			{"a broken connection", status.Error(codes.Unavailable, "cut"), 3, true},
			{"not home, and nothing changes", status.Error(codes.FailedPrecondition, "no"), 1, true},
			{"too late", status.Error(codes.DeadlineExceeded, "late"), 1, true},
			{"a failed call", status.Error(codes.Internal, "panic"), 1, true},
		} {
			elsewhere()
			before, tries := failures(t, "ref_set"), 0
			err := s.atHome(ctx, "ref_set", repo, time.Minute,
				func(context.Context) error { t.Error(row.name, ": ran here"); return nil },
				func(context.Context, internalpb.WriteServiceClient) error { tries++; return row.there })
			if tries != row.tries || failures(t, "ref_set")-before != map[bool]int{true: 1}[row.counted] {
				t.Error(row.name, ": tries", tries, "counted", failures(t, "ref_set")-before)
			}
			switch {
			case !row.counted && err != row.there:
				t.Error(row.name, ":", err)
			case row.counted && !errors.Is(err, db.ErrUnavailable):
				t.Error(row.name, ":", err)
			}
		}

		// The home changes to this server: the next try is a method call.
		elsewhere()
		here := 0
		err = s.atHome(ctx, "land", repo, time.Minute,
			func(context.Context) error { here++; return nil },
			func(context.Context, internalpb.WriteServiceClient) error {
				execute(t, w.cfg, `UPDATE homes SET server_id = $1, epoch = epoch + 1`, s.id[:])
				return status.Error(codes.FailedPrecondition, "given away")
			})
		if err != nil || here != 1 {
			t.Error("to this server:", here, err)
		}
	})
}

// cutter is a TCP proxy in front of an internal port. While armed it keeps back
// what the server sends until done says so, and then cuts the connection.
type cutter struct {
	addr string
	done atomic.Pointer[func() bool]
	cuts atomic.Int64
}

func newCutter(t *testing.T, to string) *cutter {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	p := &cutter{addr: l.Addr().String()}
	over := make(chan struct{})
	t.Cleanup(func() { close(over); l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", to)
			if err != nil {
				in.Close()
				continue
			}
			go func() { io.Copy(out, in); out.Close() }()
			go func() {
				defer in.Close()
				defer out.Close()
				b := make([]byte, 32<<10)
				for {
					n, err := out.Read(b)
					if done := p.done.Load(); done != nil && n > 0 {
						for !(*done)() {
							select {
							case <-over:
								return
							case <-time.After(20 * time.Millisecond):
							}
						}
						p.done.Store(nil)
						p.cuts.Add(1)
						return
					}
					if _, werr := in.Write(b[:n]); err != nil || werr != nil {
						return
					}
				}
			}()
		}
	}()
	return p
}

// servers.md, test 9: the connection breaks after the commit. The answer is that
// of a call that nobody disturbed.
func TestLostAnswer(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c, root := shop(t, w)
		tip := c.draft("ana/shop", root, "c", "ONE\\n")
		beside := c.draft("ana/shop", root, "b", "b\\n")
		if code, out := c.land(0, "main", tip, ""); code != 200 {
			t.Fatal(out)
		}
		p := newCutter(t, c.nodes[0].internal)
		c.count(`WITH moved AS (UPDATE servers SET addr = $1 WHERE addr = $2 RETURNING 1) SELECT count(*) FROM moved`,
			p.addr, c.nodes[0].internal)
		// Two branches alike, made through the proxy: the connection is there.
		for _, ref := range []string{"calm", "cut"} {
			if code, out := c.setRef(1, ref, "", tip, ""); code != 200 {
				t.Fatal(out)
			}
		}
		d, err := db.Open(ctx, w.cfg.DSN())
		must(t, err)
		t.Cleanup(func() { d.Close() })
		rows := func(ref string) (n int) {
			if err := d.Read.QueryRowContext(ctx, `SELECT count(*) FROM ref_moves WHERE ref = $1`, ref).Scan(&n); err != nil {
				return -1
			}
			return n
		}
		// disturbed calls f with the answer held until ref has n moves, and for
		// pause more: a second try then writes another annotated tag.
		disturbed := func(ref string, n int, pause time.Duration, f func() (int, map[string]any)) map[string]any {
			t.Helper()
			cuts := p.cuts.Load()
			var seen time.Time
			done := func() bool {
				if rows(ref) < n {
					return false
				}
				if seen.IsZero() {
					seen = time.Now()
				}
				return time.Since(seen) >= pause
			}
			p.done.Store(&done)
			began := time.Now()
			code, out := f()
			if code != 200 || p.cuts.Load() != cuts+1 || rows(ref) != n {
				t.Fatal(ref, ": status", code, out, "cuts", p.cuts.Load()-cuts, "moves", rows(ref))
			}
			if took := time.Since(began); took > pause+10*time.Second {
				t.Error(ref, ": the same home was tried again only after", took)
			}
			return out
		}

		code, calm := c.land(0, "calm", beside, "")
		if code != 200 {
			t.Fatal(calm)
		}
		cut := disturbed("refs/heads/cut", 2, 0, func() (int, map[string]any) { return c.land(1, "cut", beside, "") })
		if cut["already"] != false || cut["mapping"] == nil {
			t.Error("the lost land:", cut)
		}
		// The ids of a rebase hold the time, so those of the two can differ.
		alike := func(m map[string]any) map[string]any {
			return without(maps.Clone(m), "ref", "move_no", "event_no", "merged_files", "new", "new_git_id", "mapping")
		}
		if !reflect.DeepEqual(alike(calm), alike(cut)) {
			t.Errorf("land:\n undisturbed %v\n lost answer %v", calm, cut)
		}
		has := c.ok(0, "ref_list", `{"repo":"ana/shop","prefix":"refs/heads/cut"}`)["refs"].([]any)[0].(map[string]any)
		if git, _ := cut["new_git_id"].(string); git == "" || cut["new"] != has["changeset_id"] ||
			!reflect.DeepEqual(cut["mapping"], []any{map[string]any{"from": beside, "to": cut["new"]}}) {
			t.Error("the lost land:", cut, "and the ref has", has)
		}

		tag := func(i int, name string) func() (int, map[string]any) {
			return func() (int, map[string]any) {
				return c.setRef(i, "refs/tags/"+name, "", tip, `,"tag":{"message":"v"}`)
			}
		}
		out := disturbed("refs/tags/cut", 1, 1100*time.Millisecond, tag(1, "cut"))
		var tagged string
		for _, r := range c.ok(0, "ref_list", `{"repo":"ana/shop","prefix":"refs/tags/"}`)["refs"].([]any) {
			tagged, _ = r.(map[string]any)["tag_id"].(string)
		}
		if out["new"] != tagged || out["old"] != nil {
			t.Error("the lost tag answers", out, "and the ref has", tagged)
		}

		gone := disturbed("refs/heads/cut", 3, 0, func() (int, map[string]any) { return c.setRef(1, "cut", cut["new"].(string), "", "") })
		if gone["new"] != nil || gone["old"] != cut["new"] {
			t.Error("the lost deletion:", gone)
		}

		// Somebody deletes the new branch before the second try. The caller sent
		// no key, so the answer must not ask for another one.
		cuts := p.cuts.Load()
		deleted := func() bool {
			if rows("refs/heads/undone") < 1 {
				return false
			}
			code, _ := c.post(0, "ref_set", `{"repo":"ana/shop","ref":"refs/heads/undone","expect":"`+tip+`","to":null}`)
			return code == 200
		}
		p.done.Store(&deleted)
		code, undone := c.setRef(1, "undone", "", tip, "")
		if s := fmt.Sprint(undone); code != 400 || p.cuts.Load() != cuts+1 || rows("refs/heads/undone") != 2 ||
			strings.Contains(s, "new key") || !strings.Contains(s, "call again") {
			t.Error("a branch deleted between the tries:", code, undone, "cuts", p.cuts.Load()-cuts)
		}

		// The same for a land: somebody forces the branch back before the second
		// try.
		if code, out := c.setRef(1, "back", "", tip, ""); code != 200 {
			t.Fatal(out)
		}
		cuts = p.cuts.Load()
		forced := func() bool {
			if rows("refs/heads/back") < 2 {
				return false
			}
			has := c.ok(0, "ref_list", `{"repo":"ana/shop","prefix":"refs/heads/back"}`)["refs"].([]any)[0].(map[string]any)
			code, _ := c.post(0, "ref_set", `{"repo":"ana/shop","ref":"refs/heads/back","expect":"`+
				has["changeset_id"].(string)+`","to":"`+tip+`","force":true}`)
			return code == 200
		}
		p.done.Store(&forced)
		code, undone = c.land(1, "back", beside, "")
		if s := fmt.Sprint(undone); code != 400 || p.cuts.Load() != cuts+1 || rows("refs/heads/back") != 3 ||
			strings.Contains(s, "new key") || !strings.Contains(s, "call again") {
			t.Error("a branch forced back between the tries:", code, undone, "cuts", p.cuts.Load()-cuts)
		}
	})
}

// One land outlives a home that is killed.
func TestLandAsTheHomeDies(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c, root := shop(t, w)
		tip := c.draft("ana/shop", root, "b", "b\\n")
		c.kill(0)
		code, out := c.land(1, "main", tip, "")
		if code != 200 || out["new"] != tip {
			t.Fatal(code, out)
		}
		if c.homesOf(1) != 1 {
			t.Error("the home did not move")
		}
	})
}

// The home stops after the commit and before its answer. The other server takes
// over and answers with the move that was made.
func TestLandAsTheHomeStops(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		flag := filepath.Join(t.TempDir(), "stop")
		c, root := shop(t, w, "TAL_TEST_STOP_AT=move.committed", "TAL_TEST_FLAG="+flag)
		tip := c.draft("ana/shop", root, "b", "b\\n")
		must(t, os.WriteFile(flag, nil, 0o600))
		code, out := c.land(1, "main", tip, "")
		if code != 200 || out["new"] != tip || out["already"] != false {
			t.Fatal(code, out)
		}
		if _, err := os.Stat(flag); err == nil {
			t.Error("the home did not stop")
		}
		if n := c.count(`SELECT count(*) FROM ref_moves`); n != 2 {
			t.Error("moves", n)
		}
		c.resume(0)
	})
}
