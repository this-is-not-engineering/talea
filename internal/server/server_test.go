package server

import (
	"context"
	"crypto/ed25519"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

var ctx = context.Background()

func TestMain(m *testing.M) {
	// Run links this binary as the hooks of git: run one, not the tests.
	if gitcopy.IsHook(os.Args[0]) {
		os.Exit(gitcopy.RunHook(os.Args[0], os.Stdin, os.Stdout, os.Stderr))
	}
	// These tests run on any disk, child servers too. TestFullDisk sets its own.
	HomeShare, gitcopy.LeastFreeImport = 0, 0
	if os.Getenv("TAL_TEST_AS") == "ssh" { // of the git that a test runs
		os.Exit(sshAs(os.Args[1:]))
	}
	if config := os.Getenv("TAL_TEST_SERVE"); config != "" {
		serveChild(config)
	}
	drainTime, lockWait, leaseEvery = 300*time.Millisecond, 200*time.Millisecond, 100*time.Millisecond
	code := m.Run()
	taltest.StopPostgres()
	os.Exit(code)
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func load(t *testing.T, text string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tal.json")
	must(t, os.WriteFile(path, []byte(text), 0o600))
	return Load(path)
}

func TestConfig(t *testing.T) {
	c, err := load(t, `{"data_dir":"/d","public_url":"https://Tal.Example:8443"}`)
	must(t, err)
	if c.HTTPAddr != "127.0.0.1:8080" || c.Database != "sqlite" || c.DSN() != "/d/tal.db" || c.Host() != "tal.example" {
		t.Error("defaults", c.HTTPAddr, c.Database, c.DSN(), c.Host())
	}
	// The complete file of servers.md, with its default values.
	if _, err := load(t, `{"data_dir":"/var/lib/talea","public_url":"https://tal.example","http_addr":"127.0.0.1:8080",
		"tls":{"cert":"","key":""},"trusted_proxies":["127.0.0.1/32"],"ssh_addr":"","metrics_addr":"127.0.0.1:9464",
		"database":"sqlite","contents":"disk","internal_addr":"","outgoing_hosts":[],"anonymous_read":false,"issuers":[{"url":"https://login.example","mcp_audience":"https://tal.example/mcp",
		"people":{"client_id":"tal","web_clients":["forge"],"sign_up":true}}]}`); err != nil {
		t.Error(err)
	}
	const base = `"data_dir":"/d","public_url":"https://tal.example"`
	for _, text := range []string{
		``, `{}`, `{"data_dir":"/d"}`, `{"public_url":"https://tal.example"}`,
		`{"data_dir":"/d","public_url":"tal.example"}`,
		`{` + base + `,"surprise":1}`, `{` + base + `}{}`, `{` + base + `,"tls":{"cert":"a"}}`,
		`{` + base + `,"tls":{"ca":"a"}}`, `{` + base + `,"database":"mysql://x"}`, `{` + base + `,"trusted_proxies":["x"]}`,
		`{` + base + `,"contents":{"bucket":"b"}}`, `{` + base + `,"internal_addr":"10.0.0.1:7443"}`,
		`{` + base + `,"issuers":[{"url":"http://login.example"}]}`,
		`{` + base + `,"issuers":[{"url":"https://login.example","people":{}}]}`,
		`{` + base + `,"issuers":[{"url":"https://login.example","secret":"x"}]}`,
	} {
		if _, err := load(t, text); err == nil {
			t.Error("accepted", text)
		}
	}
	// Several servers: PostgreSQL, a bucket, and an address that others can reach.
	const shape = base + `,"database":"postgres://tal@db.example.com/tal?sslmode=verify-full","contents":{"endpoint":"https://objects.example.com","region":"r","bucket":"b"}`
	for addr, ok := range map[string]bool{"10.0.0.1:7443": true, "tal-1.example.com:1": true, "[fd00::1]:65534": true,
		"10.0.0.1": false, ":7443": false, "0.0.0.0:7443": false, "[::]:7443": false, "10.0.0.1:0": false,
		"10.0.0.1:65535": false, "10.0.0.1:70000": false, "10.0.0.1:https": false,
		"[::ffff:0.0.0.0]:7443": false, "[::%lo]:7443": false, "0:7443": false, "0x0:7443": false, "10.0.0.300:7443": false,
		"224.0.0.1:7443": false, "[ff02::1]:7443": false, "255.255.255.255:7443": false, "tal 1:7443": false,
		"tal/1:7443": false, "ana@tal:7443": false, "3f2a9c1b:7443": true, "[fe80::1%eth0]:7443": true} {
		if _, err := load(t, `{`+shape+`,"internal_addr":"`+addr+`"}`); (err == nil) != ok {
			t.Error(addr, err)
		}
	}
}

func TestCallerAddr(t *testing.T) {
	c, err := load(t, `{"data_dir":"/d","public_url":"https://tal.example","trusted_proxies":["10.0.0.0/8","::1"]}`)
	must(t, err)
	for _, row := range []struct{ peer, header, want string }{
		{"192.0.2.1:5", "203.0.113.9", "192.0.2.1"}, // not a proxy: the header is a claim
		{"10.0.0.1:5", "", "10.0.0.1"},
		{"10.0.0.1:5", "203.0.113.9", "203.0.113.9"},
		{"10.0.0.1:5", "198.51.100.7, 203.0.113.9, 10.0.0.2", "203.0.113.9"},
		{"[::1]:5", "203.0.113.9", "203.0.113.9"},
		{"[::ffff:10.0.0.1]:5", "203.0.113.9", "203.0.113.9"},
		{"10.0.0.1:5", "203.0.113.9, nonsense", "10.0.0.1"},
		{"10.0.0.1:5", "10.0.0.2", "10.0.0.1"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = row.peer
		if row.header != "" {
			r.Header.Set("X-Forwarded-For", row.header)
		}
		if got := c.callerAddr(r).String(); got != row.want {
			t.Error(row, got)
		}
	}
}

// Without TLS a connection that is not of a trusted proxy is closed.
func TestOnlyTrusted(t *testing.T) {
	for _, trusted := range []string{"127.0.0.1/32", "192.0.2.0/24"} {
		c, err := load(t, `{"data_dir":"/d","public_url":"https://tal.example","trusted_proxies":["`+trusted+`"]}`)
		must(t, err)
		l, err := net.Listen("tcp", "127.0.0.1:0")
		must(t, err)
		web := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})}
		go web.Serve(onlyTrusted{l, c})
		res, err := http.Get("http://" + l.Addr().String())
		if err == nil {
			res.Body.Close()
		}
		if (err == nil) != (trusted == "127.0.0.1/32") {
			t.Error(trusted, err)
		}
		web.Close()
	}
}

// world is an initialized data directory on one database.
type world struct {
	cfg   *Config
	token string
}

func each(t *testing.T, f func(t *testing.T, w world)) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		cfg, err := load(t, `{"data_dir":"`+t.TempDir()+`","public_url":"https://tal.example","http_addr":"127.0.0.1:0","metrics_addr":"127.0.0.1:0"}`)
		must(t, err)
		if strings.HasPrefix(dsn, "postgres") {
			cfg.Database = dsn
		}
		token, noKey, err := Init(ctx, cfg, "ana")
		must(t, err)
		if noKey || !strings.HasPrefix(token, "tal_") {
			t.Fatal("init", noKey, token)
		}
		f(t, world{cfg, token})
	})
}

type running struct {
	url  string
	stop context.CancelFunc
	done chan error
}

func start(t *testing.T, cfg *Config) running {
	t.Helper()
	run, stop := context.WithCancel(ctx)
	r := running{stop: stop, done: make(chan error, 1)}
	addr := make(chan string, 1)
	go func() {
		r.done <- Run(run, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), func(a net.Addr) { addr <- a.String() })
	}()
	select {
	case a := <-addr:
		r.url = "http://" + a
	case err := <-r.done:
		t.Fatal("the server did not start:", err)
	}
	t.Cleanup(stop)
	return r
}

func (r running) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("the server did not stop")
		return nil
	}
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	res, err := http.Get(url)
	must(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	must(t, err)
	return res.StatusCode, string(b)
}

func query[T any](t *testing.T, cfg *Config, stmt string) (out T) {
	t.Helper()
	d, err := db.Open(ctx, cfg.DSN())
	must(t, err)
	defer d.Close()
	must(t, d.Read.QueryRowContext(ctx, stmt).Scan(&out))
	return out
}

func TestStartStopHealth(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		r := start(t, w.cfg)
		for _, path := range []string{"/healthz", "/readyz"} {
			if status, body := get(t, r.url+path); status != 200 || body != "ok" {
				t.Error(path, status, body)
			}
		}
		// Two processes never share one directory.
		if err := Run(ctx, w.cfg, slog.New(slog.DiscardHandler), nil); err == nil || !strings.Contains(err.Error(), "lock") {
			t.Error("a second server on the same data_dir:", err)
		}
		// The jobs of the store are there and run.
		deadline := time.Now().Add(10 * time.Second)
		for query[int](t, w.cfg, `SELECT count(*) FROM jobs WHERE lease_until = 0 AND run_after > 0 AND attempts = 0 AND last_error IS NULL`) != 4 ||
			query[int](t, w.cfg, `SELECT count(*) FROM jobs WHERE run_after > (SELECT max(started_at) FROM servers)`) != 4 {
			if time.Now().After(deadline) {
				t.Fatal("the four repeating jobs did not run")
			}
			time.Sleep(50 * time.Millisecond)
		}
		lease := query[int64](t, w.cfg, `SELECT lease_until FROM servers`)
		time.Sleep(300 * time.Millisecond)
		if next := query[int64](t, w.cfg, `SELECT lease_until FROM servers`); next <= lease {
			t.Error("the lease was not renewed", lease, next)
		}

		r.stop()
		// Step 1 of a stop: 503 on /readyz, and all else goes on.
		time.Sleep(100 * time.Millisecond)
		if status, body := get(t, r.url+"/readyz"); status != 503 || body != "no" {
			t.Error("readyz while stopping", status, body)
		}
		if status, _ := get(t, r.url+"/healthz"); status != 200 {
			t.Error("healthz while stopping", status)
		}
		must(t, r.wait(t))
		if res, err := http.Get(r.url + "/healthz"); err == nil {
			res.Body.Close()
			t.Error("the port is still open")
		}

		// A restart is a new process row with the same name.
		r = start(t, w.cfg)
		if n := query[int](t, w.cfg, `SELECT count(DISTINCT name) FROM servers`); n != 1 {
			t.Error("server names", n)
		}
		// Somebody removed the row: the process ends.
		d, err := db.Open(ctx, w.cfg.DSN())
		must(t, err)
		_, err = d.Write.ExecContext(ctx, `DELETE FROM servers`)
		must(t, err)
		must(t, d.Close())
		if err := r.wait(t); err != errNoRow {
			t.Error("without its row:", err)
		}
	})
}

// A restart takes the homes of the server before it.
func TestHomes(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		r := start(t, w.cfg)
		req, err := http.NewRequest("POST", r.url+"/v1/repo_create", strings.NewReader(`{"repo":"ana/shop"}`))
		must(t, err)
		req.Header.Set("Authorization", "Bearer "+w.token)
		res, err := http.DefaultClient.Do(req)
		must(t, err)
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatal(res.Status)
		}
		const home = `SELECT count(*) FROM homes h JOIN servers s ON s.server_id = h.server_id
			WHERE s.started_at = (SELECT max(started_at) FROM servers) AND h.epoch = `
		if query[int](t, w.cfg, home+"1") != 1 {
			t.Fatal("no home")
		}
		r.stop()
		must(t, r.wait(t))
		r = start(t, w.cfg)
		if query[int](t, w.cfg, home+"2") != 1 {
			t.Error("the home was not taken")
		}
		r.stop()
		must(t, r.wait(t))
	})
}

func TestKeys(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		dir := w.cfg.DataDir
		quiet := slog.New(slog.DiscardHandler)
		refused := func(part string) {
			t.Helper()
			run, stop := context.WithTimeout(ctx, 10*time.Second)
			defer stop()
			if err := Run(run, w.cfg, quiet, nil); err == nil || !strings.Contains(err.Error(), part) {
				t.Error("want a refusal about", part, "got", err)
			}
		}
		for _, name := range []string{signingKey, credentialKey, hostKey} {
			path := keyPath(dir, name)
			must(t, os.Chmod(path, 0o640))
			refused(name)
			must(t, os.Chmod(path, 0o600))
			must(t, os.Rename(path, path+".away"))
			refused(name)
			must(t, os.Rename(path+".away", path))
		}
		for _, name := range []string{signingKey, credentialKey, hostKey} {
			if info, err := os.Stat(keyPath(dir, name)); err != nil || info.Mode().Perm() != 0o600 {
				t.Error(name, err)
			}
		}

		r := start(t, w.cfg)
		_, first := get(t, r.url+"/v1/signing_keys")
		r.stop()
		must(t, r.wait(t))
		if strings.Count(first, "\n") != 1 || !strings.HasPrefix(first, `tal@tal.example valid-after="`) ||
			!strings.Contains(first, `",namespaces="git" ssh-ed25519 AAAA`) {
			t.Fatalf("allowed signers: %q", first)
		}
		t.Run("git verifies", func(t *testing.T) {
			_, err := exec.LookPath("ssh-keygen")
			taltest.Need(t, err == nil, "ssh-keygen")
			verifyWithGit(t, dir, first)
		})

		// Init again keeps the keys, and makes no signing key that the database knows.
		old, err := checkKeys(dir)
		must(t, err)
		_, noKey, err := Init(ctx, w.cfg, "ana")
		must(t, err)
		same, err := checkKeys(dir)
		must(t, err)
		if noKey || !old.Equal(same) {
			t.Error("init replaced a key")
		}
		must(t, os.Remove(keyPath(dir, signingKey)))
		if _, noKey, err = Init(ctx, w.cfg, "ana"); err != nil || !noKey {
			t.Error("init with a lost key:", noKey, err)
		}
		if _, err := os.Stat(keyPath(dir, signingKey)); err == nil {
			t.Error("init made a signing key that would break verification")
		}

		// key-new ends the old key one day later; key-revoke removes it.
		must(t, KeyNew(w.cfg))
		r = start(t, w.cfg)
		_, both := get(t, r.url+"/v1/signing_keys")
		r.stop()
		must(t, r.wait(t))
		if strings.Count(both, "\n") != 2 || strings.Count(both, "valid-before=") != 1 {
			t.Fatalf("after key-new: %q", both)
		}
		line := func(key ed25519.PrivateKey) string {
			l, err := publicLine(key)
			must(t, err)
			return l
		}
		current, err := checkKeys(dir)
		must(t, err)
		if KeyRevoke(ctx, w.cfg, line(current)) == nil {
			t.Error("the key in use was revoked")
		}
		if KeyRevoke(ctx, w.cfg, "SHA256:nothing") == nil {
			t.Error("an unknown key was revoked")
		}
		must(t, KeyRevoke(ctx, w.cfg, line(old)))
		if n := query[int](t, w.cfg, `SELECT count(*) FROM signing_keys`); n != 1 {
			t.Error("keys after revoke:", n)
		}
	})
}

// verifyWithGit signs a commit as the server does and lets git check it with the
// file that the server gives.
func verifyWithGit(t *testing.T, dir, signers string) {
	t.Helper()
	key, err := checkKeys(dir)
	must(t, err)
	repo := t.TempDir()
	taltest.Git(t, repo, "init", "-q")
	tree := strings.TrimSpace(taltest.Git(t, repo, "write-tree"))
	at := time.Now().Unix()
	head := "tree " + tree + "\nauthor a <a@tal.example> " + strconv.FormatInt(at, 10) + " +0000\ncommitter a <a@tal.example> " + strconv.FormatInt(at, 10) + " +0000\n"
	signature, err := access.Sign(key, []byte(head+"\nsigned\n"))
	must(t, err)
	commit := head + "gpgsig " + strings.ReplaceAll(strings.TrimSuffix(string(signature), "\n"), "\n", "\n ") + "\n\nsigned\n"
	file := filepath.Join(repo, "commit")
	must(t, os.WriteFile(file, []byte(commit), 0o600))
	id := strings.TrimSpace(taltest.Git(t, repo, "hash-object", "-t", "commit", "-w", file))
	allowed := filepath.Join(repo, "signers")
	must(t, os.WriteFile(allowed, []byte(signers), 0o600))
	// Git exits with an error if the key is not in the file.
	taltest.Git(t, repo, "-c", "gpg.ssh.allowedSignersFile="+allowed, "verify-commit", id)
}

func TestSigningKeysLimit(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d, err := db.Open(ctx, dsn)
		must(t, err)
		defer d.Close()
		h := signingKeys(d, access.NewLimiter(), "tal.example", slog.New(slog.DiscardHandler))
		status := 0
		for range 61 { // calls_per_minute without a token is 60
			w := httptest.NewRecorder()
			h(w, httptest.NewRequest("GET", "/v1/signing_keys", nil))
			status = w.Code
		}
		if status != 429 {
			t.Error("call 61:", status)
		}
	})
}

// A job that panics is put back with its cause, and the server goes on.
func TestJobPanic(t *testing.T) {
	work := guarded(func(context.Context, *store.Job) (time.Duration, error) { panic("boom") })
	if _, err := work(ctx, &store.Job{Key: "k"}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Error(err)
	}
}
