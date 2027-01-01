package server

// Git and bundles through a server that is not the home (servers.md, "Git
// traffic").

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/internalpb"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// sshAs is the test program as the ssh of git: [-o SendEnv=GIT_PROTOCOL] -p port
// git@host command, with the key in TAL_TEST_KEY.
func sshAs(args []string) int {
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "ssh:", err)
		return 255
	}
	port := "22"
	for len(args) > 2 {
		if args[0] == "-p" {
			port = args[1]
		}
		args = args[2:]
	}
	b, err := os.ReadFile(os.Getenv("TAL_TEST_KEY"))
	if err != nil {
		return fail(err)
	}
	signer, err := ssh.ParsePrivateKey(b)
	if err != nil {
		return fail(err)
	}
	user, host, _ := strings.Cut(args[0], "@")
	client, err := ssh.Dial("tcp", net.JoinHostPort(host, port), &ssh.ClientConfig{User: user,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.InsecureIgnoreHostKey()})
	if err != nil {
		return fail(err)
	}
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return fail(err)
	}
	if v := os.Getenv("GIT_PROTOCOL"); v != "" {
		if err := session.Setenv("GIT_PROTOCOL", v); err != nil {
			return fail(err)
		}
	}
	session.Stdin, session.Stdout, session.Stderr = os.Stdin, os.Stdout, os.Stderr
	var exit *ssh.ExitError
	switch err := session.Run(args[1]); {
	case errors.As(err, &exit):
		return exit.ExitStatus()
	case err != nil:
		return fail(err)
	}
	return 0
}

// gitAs runs git, with the key file for SSH; "" without one.
func gitAs(t *testing.T, key, dir string, args ...string) (string, error) {
	t.Helper()
	exe, err := os.Executable()
	must(t, err)
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=ana", "GIT_AUTHOR_EMAIL=ana@example.com",
		"GIT_COMMITTER_NAME=ana", "GIT_COMMITTER_EMAIL=ana@example.com",
		"GIT_SSH_COMMAND=env TAL_TEST_AS=ssh '" + exe + "'", "GIT_SSH_VARIANT=ssh", "TAL_TEST_KEY=" + key}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// keyOfAna registers a new SSH key for ana and gives its file.
func keyOfAna(t *testing.T, w world) string {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	block, err := ssh.MarshalPrivateKey(private, "test")
	must(t, err)
	file := filepath.Join(t.TempDir(), "key")
	must(t, os.WriteFile(file, pem.EncodeToMemory(block), 0o600))
	signer, err := ssh.NewSignerFromSigner(private)
	must(t, err)
	p, err := ssh.NewPublicKey(public)
	must(t, err)
	was := access.Host
	access.Host = "tal.example"
	defer func() { access.Host = was }()
	d, err := db.Open(ctx, w.cfg.DSN())
	must(t, err)
	defer d.Close()
	must(t, d.Tx(ctx, func(tx *sql.Tx) error {
		ana, err := access.Resolve(ctx, tx, access.Credential{Token: w.token}, "http")
		if err != nil {
			return err
		}
		_, err = access.SSHKeyAdd(ctx, tx, ana, access.SSHKeyAddInput{PublicKey: string(ssh.MarshalAuthorizedKey(p)),
			Label: "k", Seconds: 3600, Proof: taltest.SSHSign(t, signer, access.KeyNamespace, access.KeyProofMessage("ana", access.Host))})
		return err
	}))
	return file
}

// gitURL is the address of repo at server i with a token.
func (c *cluster) gitURL(i int, token, repo string) string {
	return strings.Replace(c.nodes[i].url, "://", "://git:"+token+"@", 1) + "/" + repo + ".git"
}

// Everything that git does over HTTPS and SSH works through a server that is not
// the home, and is refused there with the same words.
func TestGitThroughAnotherServer(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 2, "", `"anonymous_read":true`)
		overSSH := make([]string, 2)
		for i, n := range c.nodes {
			overSSH[i] = freePorts(t)
			b, err := os.ReadFile(n.config)
			must(t, err)
			must(t, os.WriteFile(n.config, []byte(`{"ssh_addr":"`+overSSH[i]+`",`+string(b[1:])), 0o600))
			// Calls between servers go to their address, whatever the environment says.
			n.env = []string{"HTTPS_PROXY=http://127.0.0.1:1"}
		}
		c.start(0)
		c.must200(0, "repo_create", `{"repo":"ana/shop","visibility":"public"}`)
		c.must200(0, "repo_create", `{"repo":"ana/from"}`)
		c.must200(0, "repo_create", `{"repo":"ana/other"}`)
		c.start(1)
		key := keyOfAna(t, w)
		url := c.gitURL(1, w.token, "ana/shop")
		work := t.TempDir()
		run := func(dir string, args ...string) string {
			t.Helper()
			out, err := gitAs(t, key, dir, args...)
			if err != nil {
				t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
			}
			return out
		}
		head := func(dir, rev string) string { return strings.TrimSpace(run(dir, "rev-parse", rev)) }
		commit := func(name string, size int) {
			t.Helper()
			data := make([]byte, size)
			rand.Read(data)
			must(t, os.WriteFile(filepath.Join(work, name), data, 0o600))
			run(work, "add", name)
			run(work, "commit", "--quiet", "-m", name)
		}

		run(work, "init", "--quiet", "-b", "main")
		commit("big", 3<<20)
		commit("two", 100)
		run(work, "push", "--quiet", url, "main", "main:refs/heads/side", "main:refs/heads/more")
		run(work, "tag", "v1")
		run(work, "push", "--quiet", "--atomic", url, "v1", "main:refs/heads/atomic")
		run(work, "push", "--quiet", url, ":refs/heads/atomic")

		// Many refs: the commands of the push and the wants of the clone are larger
		// than 64 KiB, and git sends the latter compressed.
		var stream strings.Builder
		for i := range 1500 {
			fmt.Fprintf(&stream, "commit refs/tags/n%d\ncommitter ana <ana@example.com> %d +0000\ndata 1\nm\nfrom refs/heads/main^0\n\n", i, 1700000000+i)
		}
		must(t, os.WriteFile(filepath.Join(work, ".git", "stream"), []byte(stream.String()), 0o600))
		cmd := exec.Command("git", "-C", work, "fast-import", "--quiet")
		cmd.Stdin = strings.NewReader(stream.String())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
		run(work, "push", "--quiet", url, "refs/tags/*:refs/tags/*")

		for name, args := range map[string][]string{
			"protocol 2": {}, "protocol 0": {"-c", "protocol.version=0"},
		} {
			into := filepath.Join(t.TempDir(), "clone")
			run(work, append(args, "clone", "--quiet", url, into)...)
			if head(into, "HEAD") != head(work, "main") || head(into, "n1499") != head(work, "n1499") {
				t.Error(name, ": not the same")
			}
			into = filepath.Join(t.TempDir(), "ssh")
			run(work, append(args, "clone", "--quiet", "ssh://git@"+overSSH[1]+"/ana/shop.git", into)...)
			if head(into, "HEAD") != head(work, "main") || head(into, "n1499") != head(work, "n1499") {
				t.Error(name, "over SSH: not the same")
			}
		}
		shallow := filepath.Join(t.TempDir(), "shallow")
		run(work, "clone", "--quiet", "--depth", "1", url, shallow)
		partial := filepath.Join(t.TempDir(), "partial")
		run(work, "clone", "--quiet", "--no-checkout", "--filter=blob:none", url, partial)
		run(partial, "checkout", "--quiet", "main") // fetches blobs by their ids
		anonymous := filepath.Join(t.TempDir(), "anonymous")
		run(work, "clone", "--quiet", c.nodes[1].url+"/ana/shop.git", anonymous)

		// A push over SSH, and a fetch of it over both, of clones that were made
		// before.
		over := "ssh://git@" + overSSH[1] + "/ana/shop.git"
		commit("three", 100)
		run(work, "push", "--quiet", over, "main", "main:refs/heads/gone")
		run(work, "push", "--quiet", over, ":refs/heads/gone")
		for _, from := range []string{over, url} {
			run(shallow, "fetch", "--quiet", from, "main")
			if head(shallow, "FETCH_HEAD") != head(work, "main") {
				t.Error(from, ": the push did not come back")
			}
		}
		run(work, "-c", "protocol.version=0", "push", "--quiet", over, "main:refs/heads/v0")

		// The same refusals at both servers.
		var read struct {
			Token string `json:"token"`
		}
		must(t, json.Unmarshal([]byte(c.must200(0, "token_create", `{"label":"read","scope":[{"in":["ana/shop"],"rights":["read"]}],"seconds":3600}`)), &read))
		run(work, "reset", "--quiet", "--hard", "HEAD~1")
		commit("fork", 100)
		for name, args := range map[string]func(i int) []string{
			"not forward":      func(i int) []string { return []string{"push", c.gitURL(i, w.token, "ana/shop"), "main"} },
			"not forward, SSH": func(i int) []string { return []string{"push", "ssh://git@" + overSSH[i] + "/ana/shop.git", "main"} },
			"a token that reads": func(i int) []string {
				return []string{"push", c.gitURL(i, read.Token, "ana/shop"), "main:refs/heads/no"}
			},
			"anonymous push": func(i int) []string {
				return []string{"push", c.nodes[i].url + "/ana/shop.git", "main:refs/heads/no"}
			},
			"a bad token":   func(i int) []string { return []string{"ls-remote", c.gitURL(i, "tal_no", "ana/from")} },
			"no repository": func(i int) []string { return []string{"ls-remote", c.gitURL(i, w.token, "ana/none")} },
			"no repository, SSH": func(i int) []string {
				return []string{"ls-remote", "ssh://git@" + overSSH[i] + "/ana/none.git"}
			},
			"a want of nothing": func(i int) []string {
				return []string{"-C", shallow, "fetch", c.gitURL(i, w.token, "ana/shop"), strings.Repeat("1", 40)}
			},
		} {
			var said [2]string
			for i := range said {
				out, err := gitAs(t, key, work, args(i)...)
				if err == nil {
					t.Error(name, "at server", i, "was not refused:", out)
				}
				said[i] = strings.NewReplacer(c.nodes[i].url[len("http://"):], "server", overSSH[i], "server").Replace(out)
			}
			if said[0] != said[1] {
				t.Errorf("%s:\nat the home: %s\nelsewhere: %s", name, said[0], said[1])
			}
		}

		// A request that cannot be read gets the same text at both.
		var said [2]string
		for i := range said {
			res := c.slow("POST", c.nodes[i].url+"/ana/shop.git/git-upload-pack", "no gzip",
				"Git-Protocol", "version=2", "Content-Encoding", "gzip")
			b, err := io.ReadAll(res.Body)
			if err != nil {
				t.Error("bad gzip at server", i, "was cut:", err)
			}
			said[i] = string(b)
		}
		if said[0] != pktLine("ERR the request cannot be read\n") || said[1] != said[0] {
			t.Errorf("bad gzip:\nat the home: %q\nelsewhere: %q", said[0], said[1])
		}

		// A bundle of the wrong server goes to the home.
		bundle := filepath.Join(t.TempDir(), "b")
		run(work, "bundle", "create", bundle, "main", "v1")
		data, err := os.ReadFile(bundle)
		must(t, err)
		put := func(i int, repo string, data []byte) (int, string) {
			t.Helper()
			res, err := c.send("PUT", c.nodes[i].url+"/v1/repos/"+repo+"/import", bytes.NewReader(data))
			must(t, err)
			defer res.Body.Close()
			b, err := io.ReadAll(res.Body)
			must(t, err)
			return res.StatusCode, string(b)
		}
		if status, body := put(1, "ana/from", data); status != 200 {
			t.Fatal(status, body)
		}
		c.until(30*time.Second, "the import is done", func() bool {
			return strings.Contains(c.must200(1, "import_get", `{"repo":"ana/from"}`), `"state":"done"`)
		})
		into := filepath.Join(t.TempDir(), "from")
		run(work, "clone", "--quiet", c.gitURL(1, w.token, "ana/from"), into)
		if head(into, "v1") != head(work, "v1") {
			t.Error("the bundle is not there")
		}
		// A refusal of the home itself comes back as it is.
		if status, body := put(0, "ana/other", []byte("not a bundle")); status != 200 {
			t.Fatal(status, body)
		}
		c.until(30*time.Second, "the import of no bundle has ended", func() bool {
			return strings.Contains(c.must200(0, "import_get", `{"repo":"ana/other"}`), `"state":"failed"`)
		})
		execute(t, w.cfg, `UPDATE imports SET state = 'running', finished_at = NULL WHERE state = 'failed'`)
		status0, body0 := put(0, "ana/other", data)
		status1, body1 := put(1, "ana/other", data)
		if status0 != 409 || status1 != 409 || body0 != body1 {
			t.Errorf("another import: at the home %d %s, elsewhere %d %s", status0, body0, status1, body1)
		}

		if copies := c.copiesOn(1); len(copies) != 0 || c.homesOf(1) != 0 {
			t.Error("the other server did the work itself:", copies, c.homesOf(1))
		}
	})
}

// The home killed, and stopped, within a push and a clone that go through
// another server: the client is cut off.
func TestGitAsTheHomeStops(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 2, "", "")
		c.start(0)
		head := c.pushed(0)
		c.start(1)
		body := pktLine("command=fetch\n") + pktLine("object-format=sha1\n") + "0001" +
			pktLine("want "+head+"\n") + pktLine("done\n") + "0000"
		cutOff := func(at, home int, fail func()) {
			t.Helper()
			push := c.stalledPush(at, "ana/shop")
			clone := c.slow("POST", c.nodes[at].url+"/ana/shop.git/git-upload-pack", body, "Git-Protocol", "version=2")
			fail()
			read := make(chan error, 1)
			go func() {
				_, err := io.ReadAll(clone.Body)
				read <- err
			}()
			select {
			case err := <-read:
				if err == nil {
					t.Error("the clone was answered completely; home", home)
				}
			case <-time.After(40 * time.Second):
				t.Fatal("the clone goes on; home", home)
			}
			select {
			case got := <-push:
				if strings.Contains(got, "ok refs/") {
					t.Error("the push went through:", got)
				}
			case <-time.After(40 * time.Second):
				t.Fatal("the push goes on; home", home)
			}
		}
		cutOff(1, 0, func() { c.pause(0) })
		c.until(30*time.Second, "the other server takes over", func() bool { return c.homesOf(1) == 1 })
		c.resume(0)
		c.until(30*time.Second, "server 0 is back", func() bool { return c.ready(0) })
		cutOff(0, 1, func() { c.kill(1) })
	})
}

// The git port takes a caller as ids and makes every check again.
func TestGitPortCallers(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		w.cfg.InternalAddr = freePorts(t)
		r := start(t, w.cfg)
		if code, out := ask(t, r.url, w.token, "repo_create", `{"repo":"ana/shop"}`); code != 200 {
			t.Fatal(out)
		}
		d, err := db.Open(ctx, w.cfg.DSN())
		must(t, err)
		t.Cleanup(func() { d.Close() })
		var hash, repo []byte
		must(t, d.Read.QueryRowContext(ctx, `SELECT cert_sha256 FROM servers`).Scan(&hash))
		must(t, d.Read.QueryRowContext(ctx, `SELECT repo_id FROM repos`).Scan(&repo))
		member, err := newPeers(d)
		must(t, err)
		row(t, d, member, time.Minute)
		stranger, err := newPeers(d)
		must(t, err)
		to, err := gitAddr(w.cfg.InternalAddr)
		must(t, err)
		ask := func(p *peers, c *internalpb.Caller, service string) (*http.Response, string, error) {
			t.Helper()
			b, err := proto.Marshal(c)
			must(t, err)
			path := "/git/" + rowOf(repo).String() + "/" + service
			method := "POST"
			if service == "import" {
				method = "PUT"
			}
			req, err := http.NewRequest(method, "https://"+to+path, nil)
			must(t, err)
			req.Header.Set("Tal-Caller", base64.StdEncoding.EncodeToString(b))
			req.Header.Set("Tal-Advertise", "1")
			transport := p.web(to, [32]byte(hash))
			t.Cleanup(transport.CloseIdleConnections)
			res, err := transport.RoundTrip(req)
			if err != nil {
				return nil, "", err
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			must(t, err)
			return res, string(body), nil
		}

		var ana *access.Caller
		var revoked access.NewToken
		var bob access.Account
		must(t, d.Tx(ctx, func(tx *sql.Tx) (err error) {
			if ana, err = access.Resolve(ctx, tx, access.Credential{Token: w.token}, "git_https"); err != nil {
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
		reads := caller(func(c *internalpb.Caller) {
			c.Credential = &internalpb.Caller_Oauth{Oauth: &internalpb.OAuthToken{Scopes: []string{"read"}}}
		})
		anonymous := caller(func(c *internalpb.Caller) {
			c.PrincipalId, c.Credential = nil, &internalpb.Caller_Anonymous{Anonymous: true}
		})
		for _, x := range []struct {
			name        string
			c           *internalpb.Caller
			fetch, push int
		}{
			{"ana", toWire(ana), 200, 200},
			{"a token that only reads", reads, 200, 403},
			{"no credential", caller(func(c *internalpb.Caller) { c.Credential = nil }), 401, 401},
			{"no interface", caller(func(c *internalpb.Caller) { c.Via = internalpb.Via_VIA_UNSPECIFIED }), 401, 401},
			{"a revoked token", caller(func(c *internalpb.Caller) { c.Credential = &internalpb.Caller_TokenId{TokenId: revoked.ID[:]} }), 401, 401},
			{"another account", caller(func(c *internalpb.Caller) { c.PrincipalId = bob.ID[:] }), 401, 401},
			{"anonymous", anonymous, 401, 401},
		} {
			for service, want := range map[string]int{"upload-pack": x.fetch, "receive-pack": x.push} {
				res, body, err := ask(member, x.c, service)
				must(t, err)
				if res.StatusCode != want || want == 200 && res.Trailer.Get("Tal-Exit") != "0" {
					t.Error(x.name, service, res.StatusCode, body, res.Trailer)
				}
			}
		}

		// A bundle needs the right import, not only read.
		res, body, err := ask(member, reads, "import")
		must(t, err)
		if res.StatusCode != http.StatusForbidden || !strings.Contains(body, "refused") {
			t.Error("a bundle of a token that only reads:", res.Status, body)
		}

		// The status of a bundle does not wait for the home to take it: its copy
		// may need long to open.
		var home []byte
		must(t, d.Read.QueryRowContext(ctx, `SELECT server_id FROM homes`).Scan(&home))
		release := make(chan struct{})
		slow := member.gitServer(gitHome{s: &instance{db: d, id: rowOf(home), peers: member, store: store.New(d, w.cfg.DataDir)}, log: testLog(),
			bundle: func(context.Context, *access.Caller, string, format.RowID, io.Reader, int64) (store.Import, error) {
				<-release
				return store.Import{}, nil
			}}.handler(), testLog())
		l, err := net.Listen("tcp", "127.0.0.1:0")
		must(t, err)
		go slow.ServeTLS(l, "", "")
		t.Cleanup(func() { slow.Close() })
		b, err := proto.Marshal(toWire(ana))
		must(t, err)
		within, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		put, err := http.NewRequestWithContext(within, "PUT", "https://"+l.Addr().String()+"/git/"+rowOf(repo).String()+"/import", nil)
		must(t, err)
		put.Header.Set("Tal-Caller", base64.StdEncoding.EncodeToString(b))
		early, err := member.web(l.Addr().String(), member.hash()).RoundTrip(put)
		if err != nil {
			t.Error("no status while the home takes the bundle:", err)
		} else {
			defer early.Body.Close()
		}
		close(release)

		if res, body, err := ask(stranger, toWire(ana), "upload-pack"); err == nil {
			t.Error("a certificate that no server has:", res.Status, body)
		}
		other := serverRow(t, w.cfg, "b", "b.example.com:7443", db.Release, time.Hour)
		execute(t, w.cfg, `UPDATE homes SET server_id = $1`, other[:])
		for _, service := range []string{"receive-pack", "import"} {
			res, body, err = ask(member, toWire(ana), service)
			must(t, err)
			if res.StatusCode != http.StatusMisdirectedRequest {
				t.Error("not the home:", service, res.Status, body)
			}
		}

		// The address of the client travels: the key of an anonymous reader's limits.
		from := anonymous
		from.ClientAddr = "192.0.2.7"
		b, err = proto.Marshal(from)
		must(t, err)
		req, err := http.NewRequest("POST", "/", nil)
		must(t, err)
		req.Header.Set("Tal-Caller", base64.StdEncoding.EncodeToString(b))
		req.SetPathValue("repo", rowOf(repo).String())
		c, addr, id, err := gitHome{s: &instance{peers: member}}.asked(req)
		if err != nil || !c.Anonymous || addr != netip.MustParseAddr("192.0.2.7") || id != rowOf(repo) {
			t.Error("asked:", c, addr, id, err)
		}
		r.stop()
		must(t, r.wait(t))
	})
}

type counting struct {
	left, read atomic.Int64
	patience   atomic.Int64 // what gitcopy.Relayed set
	broken     error        // at the end, in place of io.EOF
}

func (c *counting) Patience(d time.Duration) { c.patience.Store(int64(d)) }

func (c *counting) Read(p []byte) (int, error) {
	left := c.left.Load()
	if left == 0 {
		return 0, cmp.Or(c.broken, io.EOF)
	}
	n := int(min(left, int64(len(p))))
	c.left.Add(int64(-n))
	c.read.Add(int64(n))
	return n, nil
}

// Not a byte of the client's body is read before the home has said that it is
// the home, and none after it said that it is not.
func TestGitBodyWaitsForTheHome(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
		d, err := db.Open(ctx, w.cfg.DSN())
		must(t, err)
		t.Cleanup(func() { d.Close() })
		home, err := newPeers(d)
		must(t, err)
		first, err := newPeers(d)
		must(t, err)
		row(t, d, first, time.Minute)
		t.Cleanup(first.close)

		const size = 50 << 20
		var status atomic.Int64
		var early, got atomic.Int64
		var caller atomic.Value // the last Tal-Caller
		body := &counting{}
		server := home.gitServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(300 * time.Millisecond) // the home looks at its rows
			early.Store(body.read.Load())
			caller.Store(r.Header.Get("Tal-Caller"))
			if s := status.Load(); s != http.StatusOK {
				w.WriteHeader(int(s))
				return
			}
			w.WriteHeader(http.StatusOK)
			http.NewResponseController(w).Flush()
			n, err := io.Copy(io.Discard, r.Body)
			if err != nil {
				return
			}
			got.Store(n)
			w.Header().Set(http.TrailerPrefix+"Tal-Exit", "7")
		}), testLog())
		l, err := net.Listen("tcp", "127.0.0.1:0")
		must(t, err)
		go server.ServeTLS(l, "", "")
		t.Cleanup(func() { server.Close() })
		port := l.Addr().(*net.TCPAddr).Port
		s := &instance{db: d, peers: first}
		to := store.Home{Addr: "127.0.0.1:" + strconv.Itoa(port-1), Cert: home.hash(), Live: true}
		if first.web(l.Addr().String(), home.hash()).Proxy != nil {
			t.Error("calls between servers may go through a proxy")
		}
		run := gitcopy.GitRun{Caller: &access.Caller{Anonymous: true, Via: "git_https"}, Repo: format.RowID{1},
			Service: "receive-pack", Stateless: true, In: body, Out: io.Discard, Cut: func() {},
			Addr: netip.MustParseAddr("192.0.2.7")}

		for _, code := range []int{http.StatusMisdirectedRequest, http.StatusServiceUnavailable} {
			status.Store(int64(code))
			body.left.Store(size)
			_, err := s.gitAt(ctx, to, run, false)
			if _, text, _, refused := gitcopy.Why(err); code == http.StatusMisdirectedRequest && !errors.Is(err, store.ErrNotHome) ||
				code != http.StatusMisdirectedRequest && (!refused || text != "") {
				t.Error(code, err)
			}
			time.Sleep(100 * time.Millisecond)
			if n := body.read.Load(); n != 0 {
				t.Error(code, ": bytes read:", n)
			}
			// A run that may still be made here keeps the limits of a client.
			if body.patience.Load() != 0 {
				t.Error(code, ": patient before the home took the run")
			}
		}

		status.Store(http.StatusOK)
		body.left.Store(size)
		exit, err := s.gitAt(ctx, to, run, false)
		if err != nil || exit != 7 || got.Load() != size || early.Load() != 0 {
			t.Error("exit", exit, err, "sent", got.Load(), "read before the status", early.Load())
		}
		if body.patience.Load() != int64(time.Hour) {
			t.Error("the home took the run, and this server is not patient")
		}
		// The address of the client is the key of the limits of an anonymous reader.
		b, err := base64.StdEncoding.DecodeString(caller.Load().(string))
		must(t, err)
		var wire internalpb.Caller
		must(t, proto.Unmarshal(b, &wire))
		if wire.GetClientAddr() != "192.0.2.7" {
			t.Error("the address of the client:", wire.GetClientAddr())
		}

		// A fetch request that the client breaks off is answered with the words
		// of the home.
		var said bytes.Buffer
		broken := run
		broken.Service, broken.Out = "upload-pack", &said
		// Also for a fetch the home alone says when a client is too quiet: a limit
		// here would cut its answer off.
		body.patience.Store(0)
		body.broken = errors.New("the client is gone")
		body.left.Store(1 << 10)
		if exit, err := s.gitAt(ctx, to, broken, false); err != nil || exit != 1 || said.String() != pktLine("ERR the request cannot be read\n") {
			t.Errorf("a request that broke off: exit %d, %v, %q", exit, err, said.String())
		}
		if body.patience.Load() != int64(time.Hour) {
			t.Error("this server limits a quiet client of a fetch itself")
		}
		body.broken = nil

		// A home that says nothing is one that did not answer.
		was := statusWait
		statusWait = 100 * time.Millisecond
		t.Cleanup(func() { statusWait = was })
		body.left.Store(size)
		body.read.Store(0)
		if _, err := s.gitAt(ctx, to, run, false); !errors.Is(err, errNoAnswer) || body.read.Load() != 0 {
			t.Error("a silent home:", err, body.read.Load())
		}
	})
}

func testLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// Pushes that wait for a slot at the home, which does not read them meanwhile,
// do not stop the running ones, which come over the same connection.
func TestPushesAtOnceThroughAnotherServer(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 2, "", "")
		c.start(0)
		c.must200(0, "repo_create", `{"repo":"ana/shop"}`)
		c.start(1)
		work := t.TempDir()
		taltest.Git(t, work, "init", "--quiet", "-b", "main")
		data := make([]byte, 6<<20)                      // more than the window of the connection, and soon through
		branches := make([]string, runtime.NumCPU()/2+4) // more than one repository has slots
		for i := range branches {
			branches[i] = "b" + strconv.Itoa(i)
			_, err := rand.Read(data)
			must(t, err)
			must(t, os.WriteFile(filepath.Join(work, "big"), data, 0o600))
			taltest.Git(t, work, "checkout", "--quiet", "--orphan", branches[i])
			taltest.Git(t, work, "add", "big")
			taltest.Git(t, work, "commit", "--quiet", "-m", branches[i])
		}
		url := c.gitURL(1, w.token, "ana/shop")
		var all sync.WaitGroup
		for _, branch := range branches {
			all.Go(func() {
				if out, err := gitAs(t, "", work, "push", "--quiet", url, branch); err != nil {
					t.Error(branch, err, out)
				}
			})
		}
		all.Wait()
	})
}
