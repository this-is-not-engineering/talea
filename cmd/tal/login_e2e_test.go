package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// openPage is the browser of the tests: it follows the sign-in of the fake
// identity provider back to tal.
func openPage(page string) int {
	res, err := http.Get(page)
	if err != nil {
		return 1
	}
	res.Body.Close()
	return 0
}

// signInSetup is a server with a fake identity provider, and what a command
// needs to sign in there: a keychain, a browser and a home of its own.
type signInSetup struct {
	t      *testing.T
	idp    *taltest.Issuer
	p      *process
	in     installation
	keys   string // the entries of the fake keychain
	env    []string
	gitEnv []string
	admin  string // the token of admin init, of the person ana
}

func signInServer(t *testing.T, dsn string, secure bool) *signInSetup {
	t.Helper()
	database := "sqlite"
	if strings.HasPrefix(dsn, "postgres") {
		database = dsn
	}
	s := &signInSetup{t: t, idp: taltest.NewIssuer(t), in: install(t, database), keys: t.TempDir()}
	dir, bin := t.TempDir(), t.TempDir()
	cert := filepath.Join(dir, "idp.pem")
	trusted := s.idp.Certificate()
	settings := map[string]any{"data_dir": s.in.dataDir, "public_url": "https://tal.example",
		"http_addr": "127.0.0.1:0", "database": database, "anonymous_read": true,
		"issuers": []any{
			map[string]any{"url": s.idp.URL, "mcp_audience": "https://tal.example/mcp",
				"people": map[string]any{"client_id": "tal", "web_clients": []string{"forge"}, "sign_up": true}},
		}}
	if secure {
		own, key := selfSigned(t)
		trusted = append(trusted, own...)
		files := map[string]any{"cert": filepath.Join(dir, "server.pem"), "key": filepath.Join(dir, "server.key")}
		must(t, os.WriteFile(files["cert"].(string), own, 0o600))
		must(t, os.WriteFile(files["key"].(string), key, 0o600))
		settings["tls"] = files
	}
	must(t, os.WriteFile(cert, trusted, 0o600))
	config, err := json.Marshal(settings)
	must(t, err)
	must(t, os.WriteFile(s.in.config, config, 0o600))
	// secret-tool keeps each entry in a file named by the last argument.
	for name, script := range map[string]string{
		"secret-tool": `#!/bin/sh
verb=$1
for last; do :; done
f="$TAL_TEST_KEYS/$(printf %s "$last" | tr -c 'a-zA-Z0-9.' '_')"
case $verb in
store) cat >"$f";;
lookup) [ -f "$f" ] && cat "$f";;
clear) rm -f "$f";;
esac
`,
		"xdg-open": "#!/bin/sh\nTAL_TEST_AS=browser exec '" + os.Args[0] + "' \"$1\"\n",
	} {
		must(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700))
	}
	s.admin = strings.TrimSpace(ok(t, nil, "admin", "init", "--config", s.in.config, "--name", "ana"))
	s.p = serve(t, s.in.config, "SSL_CERT_FILE="+cert)
	if secure {
		// The name in capitals: tal keeps the sign-in for the server, however it
		// is written, and git asks with the name of its remote.
		_, port, err := net.SplitHostPort(strings.TrimPrefix(s.p.url, "http://"))
		must(t, err)
		s.p.url = "https://LOCALHOST:" + port
	}
	s.env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir,
		"GIT_CONFIG_GLOBAL=" + filepath.Join(dir, "gitconfig"), "GIT_CONFIG_NOSYSTEM=1", "TAL_TEST_KEYS=" + s.keys,
		"SSL_CERT_FILE=" + cert, "TAL_SERVER=" + s.p.url, "TAL_TOKEN=", "DISPLAY=:0"}
	// git starts tal as its credential helper: the test program, as tal.
	s.gitEnv = append(append(os.Environ(), s.env...), "TAL_TEST_AS=tal", "GIT_TERMINAL_PROMPT=0", "GIT_SSL_CAINFO="+cert,
		"GIT_AUTHOR_NAME=Eve", "GIT_AUTHOR_EMAIL=eve@users.tal.example",
		"GIT_COMMITTER_NAME=Eve", "GIT_COMMITTER_EMAIL=eve@users.tal.example")
	return s
}

func (s *signInSetup) git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, s.gitEnv
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (s *signInSetup) mustGit(dir string, args ...string) string {
	s.t.Helper()
	out, err := s.git(dir, args...)
	if err != nil {
		s.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// entry is what the keychain holds for the server, decoded.
func (s *signInSetup) entry() string {
	s.t.Helper()
	files, err := os.ReadDir(s.keys)
	must(s.t, err)
	if len(files) == 0 {
		return ""
	}
	if len(files) != 1 {
		s.t.Fatal("entries:", len(files))
	}
	b, err := os.ReadFile(filepath.Join(s.keys, files[0].Name()))
	must(s.t, err)
	text, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	must(s.t, err)
	return string(text)
}

var secrets = regexp.MustCompile(`tal_[a-z2-7]{58}|eyJ[A-Za-z0-9_-]{20,}\.`)

// Tests 8, 10 and 20 of access.md, and a trust for a CI job from end to end.
func TestLoginEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("the fake keychain and browser are shell scripts")
	}
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		s := signInServer(t, dsn, false)
		s.idp.SetPerson(map[string]any{"sub": "1", "preferred_username": "eve", "email": "eve@example.com", "email_verified": true})

		// The verifier of PKCE has to fit the challenge of the request.
		s.idp.SetChallenge("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
		if _, errs, code := tal(t, s.env, "", "", "login"); code == 0 || !strings.Contains(errs, "invalid_grant") {
			t.Fatal("a wrong verifier:", code, errs)
		}
		if s.entry() != "" {
			t.Fatal("a failed sign-in left an entry")
		}
		s.idp.SetChallenge("")

		// With a browser, and without one.
		for _, args := range [][]string{{"login"}, {"login", "--device"}} {
			out, errs, code := tal(t, s.env, "", "", args...)
			if code != 0 || !strings.Contains(errs, "as eve.") || secrets.MatchString(out+errs) {
				t.Fatal(args, code, out, errs)
			}
			if device := strings.Contains(errs, "ABCD-EFGH"); device != (len(args) == 2) {
				t.Error("device flow:", args, errs)
			}
		}
		// Only our token is kept.
		entry := s.entry()
		var k kept
		must(t, json.Unmarshal([]byte(entry), &k))
		if !secrets.MatchString(k.Token) || strings.Contains(entry, "eyJ") || k.Account != "eve" {
			t.Fatal("the entry is not our token alone")
		}

		// The commands use it, and tal mcp does not.
		ok(t, s.env, "repo", "create", "eve/app", "--public")
		if _, errs, code := tal(t, s.env, "", "", "mcp"); code == 0 || !strings.Contains(errs, "TAL_TOKEN") {
			t.Error("tal mcp read the keychain:", code, errs)
		}

		// Stock git: a clone of a public repository asks nothing, and a push asks
		// the helper, which is tal.
		work := filepath.Join(t.TempDir(), "app")
		s.mustGit(".", "clone", "--quiet", s.p.url+"/eve/app.git", work)
		must(t, os.WriteFile(filepath.Join(work, "a.txt"), []byte("a\n"), 0o600))
		s.mustGit(work, "add", "a.txt")
		s.mustGit(work, "commit", "--quiet", "-m", "one")
		s.mustGit(work, "push", "--quiet", "origin", "HEAD:main")
		if out := ok(t, s.env, "cat", "eve/app", "a.txt"); out != "a\n" {
			t.Errorf("the push did not land: %q", out)
		}
		// It answers for this server only.
		out, errs, code := tal(t, s.env, "protocol=https\nhost=elsewhere.example\n\n", "", "credential", "get")
		if code != 0 || out != "" {
			t.Error("a password for another host:", code, out, errs)
		}
		host := strings.TrimPrefix(s.p.url, "http://")
		if out, _, _ := tal(t, s.env, "protocol=http\nhost="+host+"\n\n", "", "credential", "get"); out != "username=eve\npassword="+k.Token+"\n" {
			t.Error("the helper does not answer")
		}

		// A trust: a CI job acts as a service without a stored secret.
		ok(t, s.env, "principal", "create", "service", "eve.deploy")
		ok(t, s.env, "trust", "add", "eve.deploy", "--issuer", s.idp.URL, "--claim", "repository_id=7",
			"--claim", "ref=refs/heads/main", "--in", "eve/app", "--right", "read")
		if out := ok(t, s.env, "trust", "list", "eve.deploy"); !strings.Contains(out, `"repository_id":"7"`) {
			t.Error(out)
		}
		job := s.idp.Token(map[string]any{"sub": "job", "aud": "https://tal.example", "repository_id": "7", "ref": "refs/heads/main"})
		var made struct{ Token, Account string }
		must200(t, s.p.url, "", "token_exchange", `{"token":"`+job+`","as":"eve.deploy"}`, &made)
		if made.Account != "eve.deploy" {
			t.Error(made.Account)
		}
		ok(t, s.env, "trust", "remove", "eve.deploy", "--issuer", s.idp.URL, "--claim", "repository_id=7",
			"--claim", "ref=refs/heads/main")
		if status, _, err := post(s.p.url, "", "token_exchange", `{"token":"`+job+`","as":"eve.deploy"}`, nil); err != nil || status != 403 {
			t.Error("a removed trust:", status, err)
		}

		// What a client asks before it has a token.
		for path, want := range map[string]string{
			"/v1/sign_in": `{"issuers":[{"url":"` + s.idp.URL + `","client_id":"tal"}]}`,
			"/.well-known/oauth-protected-resource/mcp": `{"resource":"https://tal.example/mcp","authorization_servers":["` + s.idp.URL +
				`"],"scopes_supported":["read"],"bearer_methods_supported":["header"]}`,
		} {
			res, err := http.Get(s.p.url + path)
			must(t, err)
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			must(t, err)
			if res.StatusCode != 200 || strings.TrimSpace(string(body)) != want {
				t.Error(path, res.StatusCode, string(body))
			}
		}

		ok(t, s.env, "logout")
		if s.entry() != "" {
			t.Error("the entry stays")
		}
		// The operator links an identity to the first account: it signs in as
		// ana, not as ana-2.
		ok(t, append(s.env, "TAL_TOKEN="+s.admin), "identity", "set", "ana", "--issuer", s.idp.URL, "--subject", "2")
		s.idp.SetPerson(map[string]any{"sub": "2", "preferred_username": "ana"})
		if _, errs, code := tal(t, s.env, "", "", "login"); code != 0 || !strings.Contains(errs, "as ana.") {
			t.Error("the linked identity:", code, errs)
		}
		ok(t, s.env, "logout")
		if status, _, err := post(s.p.url, k.Token, "repo_list", `{}`, nil); err != nil || status != 401 {
			t.Error("the token lives:", status, err)
		}
		if _, err := s.git(work, "push", "--quiet", "origin", "HEAD:other"); err == nil {
			t.Error("a push after logout")
		}

		// No line of the log holds a token of ours or of the provider.
		if found := secrets.FindString(s.p.logged()); found != "" {
			t.Error("the log holds a token")
		}
		s.p.cmd.Process.Kill()
		<-s.p.ended
		verify(t, s.in.config)
	})
}

// selfSigned makes a certificate for localhost and its key.
func selfSigned(t *testing.T) (cert, key []byte) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"localhost"},
		Subject:   pkix.Name{CommonName: "test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	must(t, err)
	b, err := x509.MarshalPKCS8PrivateKey(private)
	must(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b})
}

// Test 10 of access.md, over HTTPS.
func TestPushOverHTTPS(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("the fake keychain and browser are shell scripts")
	}
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		s := signInServer(t, dsn, true)
		s.idp.SetPerson(map[string]any{"sub": "1", "preferred_username": "eve"})
		if _, errs, code := tal(t, s.env, "", "", "login"); code != 0 {
			t.Fatal(code, errs)
		}
		ok(t, s.env, "repo", "create", "eve/app", "--public")
		url := strings.ToLower(s.p.url) + "/eve/app.git"
		work := filepath.Join(t.TempDir(), "app")
		s.mustGit(".", "clone", "--quiet", url, work)
		must(t, os.WriteFile(filepath.Join(work, "a.txt"), []byte("a\n"), 0o600))
		s.mustGit(work, "add", "a.txt")
		s.mustGit(work, "commit", "--quiet", "-m", "one")
		s.mustGit(work, "push", "--quiet", "origin", "HEAD:main")
		if out := ok(t, s.env, "cat", "eve/app", "a.txt"); out != "a\n" {
			t.Errorf("the push did not land: %q", out)
		}
		// Without a sign-in a clone still asks for nothing.
		ok(t, s.env, "logout")
		s.mustGit(".", "clone", "--quiet", url, filepath.Join(t.TempDir(), "again"))
	})
}

// A token of a sign-in has credentials for 10 minutes: then tal signs in again
// by itself, once.
func TestSignInAgain(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer new" {
			w.WriteHeader(403)
			io.WriteString(w, `{"error":{"code":"denied","message":"a new SSH key needs a token that allows credentials"}}`)
			return
		}
		io.WriteString(w, `{}`)
	}))
	defer server.Close()
	for token, want := range map[string]int{"new": 1, "useless": 1} {
		c, err := clientFor(server.URL, "old")
		must(t, err)
		asked := 0
		c.signInAgain = func(context.Context) error { asked++; c.Token = token; return nil }
		var out struct{}
		_, err = c.call(context.Background(), "ssh_key_add", struct{}{}, &out)
		if asked != want || (err == nil) != (token == "new") {
			t.Error(token, asked, err)
		}
	}
	c, err := clientFor(server.URL, "old") // a token of the environment
	must(t, err)
	if _, err := c.call(context.Background(), "ssh_key_add", struct{}{}, nil); err == nil {
		t.Error("accepted")
	}
}
