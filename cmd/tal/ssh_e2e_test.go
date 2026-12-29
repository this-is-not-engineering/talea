package main

// Git over SSH with the stock git client, against the real program
// (git-side.md, "SSH details"). This machine may have no ssh, so git starts the
// test program as its ssh: a small client on golang.org/x/crypto/ssh.

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// sshClient takes what git gives its ssh: [-o SendEnv=GIT_PROTOCOL] -p port
// user@host command. The key and the fingerprint of the host are in variables.
func sshClient(args []string) int {
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "ssh:", err)
		return 255
	}
	port := "22"
	for len(args) > 1 && strings.HasPrefix(args[0], "-") {
		if args[0] == "--" { // git-lfs ends its options so
			args = args[1:]
			continue
		}
		if args[0] == "-p" {
			port = args[1]
		}
		args = args[2:]
	}
	if len(args) != 2 {
		return fail(errors.New("unknown arguments"))
	}
	user, host, _ := strings.Cut(args[0], "@")
	client, err := dialSSH(net.JoinHostPort(host, port), user, os.Getenv("TAL_TEST_KEY"), os.Getenv("TAL_TEST_HOST_KEY"))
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
	err = session.Run(args[1])
	var exit *ssh.ExitError
	switch {
	case errors.As(err, &exit):
		return exit.ExitStatus()
	case err != nil:
		return fail(err)
	}
	return 0
}

func dialSSH(addr, user, keyFile, hostKey string) (*ssh.Client, error) {
	b, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(b)
	if err != nil {
		return nil, err
	}
	return ssh.Dial("tcp", addr, &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if got := ssh.FingerprintSHA256(key); got != hostKey {
				return fmt.Errorf("the host key is %s, not %s", got, hostKey)
			}
			return nil
		}})
}

type sshForge struct {
	*forge
	addr, host string // of the SSH listener
}

// key makes a key pair and registers it with the token; it returns the file and
// the id of the key. With token "" it is not registered.
func (f *sshForge) key(token, scope string) (file, id string) {
	f.t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	must(f.t, err)
	block, err := ssh.MarshalPrivateKey(private, "test")
	must(f.t, err)
	file = filepath.Join(f.t.TempDir(), "key")
	must(f.t, os.WriteFile(file, pem.EncodeToMemory(block), 0o600))
	if token == "" {
		return file, ""
	}
	p, err := ssh.NewPublicKey(public)
	must(f.t, err)
	signer, err := ssh.NewSignerFromSigner(private)
	must(f.t, err)
	var me struct{ Account string }
	must200(f.t, f.p.url, token, "whoami", "{}", &me)
	in := map[string]any{"public_key": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(p))), "label": "test", "seconds": 3600,
		"proof": taltest.SSHSign(f.t, signer, access.KeyNamespace, access.KeyProofMessage(me.Account, publicHost(f.t, f.in.config)))}
	if scope != "" {
		in["scope"] = json.RawMessage("[" + scope + "]")
	}
	body, err := json.Marshal(in)
	must(f.t, err)
	var out struct {
		ID string `json:"key_id"`
	}
	must200(f.t, f.p.url, token, "ssh_key_add", string(body), &out)
	return file, out.ID
}

func (f *sshForge) url(repo string) string { return "ssh://git@" + f.addr + "/" + repo + ".git" }

// publicHost is the host of public_url, which the proof of a key names.
func publicHost(t *testing.T, config string) string {
	t.Helper()
	b, err := os.ReadFile(config)
	must(t, err)
	var c struct {
		PublicURL string `json:"public_url"`
	}
	must(t, json.Unmarshal(b, &c))
	u, err := url.Parse(c.PublicURL)
	must(t, err)
	return u.Hostname()
}

// ssh runs git with this key.
func (f *sshForge) ssh(key, dir string, args ...string) (string, error) {
	f.t.Helper()
	exe, err := os.Executable()
	must(f.t, err)
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.t.TempDir(), "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Tal Test", "GIT_AUTHOR_EMAIL=test@tal.invalid",
		"GIT_COMMITTER_NAME=Tal Test", "GIT_COMMITTER_EMAIL=test@tal.invalid",
		"GIT_SSH_COMMAND=env TAL_TEST_AS=ssh '" + exe + "'", "GIT_SSH_VARIANT=ssh",
		"TAL_TEST_KEY=" + key, "TAL_TEST_HOST_KEY=" + f.host}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (f *sshForge) must(key, dir string, args ...string) string {
	f.t.Helper()
	out, err := f.ssh(key, dir, args...)
	if err != nil {
		f.t.Fatalf("git %s: %v\n%s\nserver:\n%s", strings.Join(args, " "), err, out, f.p.logged())
	}
	return out
}

func (f *sshForge) fails(want, key, dir string, args ...string) {
	f.t.Helper()
	out, err := f.ssh(key, dir, args...)
	if err == nil || !strings.Contains(out, want) {
		f.t.Errorf("git %s: %v, want %q:\n%s\nserver:\n%s", strings.Join(args, " "), err, want, out, f.p.logged())
	}
}

// stop ends the server in order.
func (f *forge) stop() {
	f.t.Helper()
	must(f.t, f.p.cmd.Process.Signal(syscall.SIGTERM))
	if status := f.p.wait(f.t); status.ExitStatus() != 0 {
		f.t.Fatal(status, f.p.logged())
	}
}

func newSSHForge(t *testing.T, f *forge) *sshForge {
	t.Helper()
	f.stop()
	b, err := os.ReadFile(f.in.config)
	must(t, err)
	must(t, os.WriteFile(f.in.config, []byte(strings.Replace(string(b), "{", `{"ssh_addr":"127.0.0.1:0",`, 1)), 0o600))
	f.start()
	s := &sshForge{forge: f}
	for line := range strings.Lines(f.p.logged()) {
		var l struct {
			Msg, Addr string
			HostKey   string `json:"host_key"`
		}
		if json.Unmarshal([]byte(line), &l) == nil && l.Msg == "listening for SSH" {
			s.addr, s.host = l.Addr, l.HostKey
		}
	}
	if s.addr == "" || s.host == "" {
		t.Fatal(f.p.logged())
	}
	return s
}

func TestSSHEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, plain *forge) {
		f := newSSHForge(t, plain)
		key, keyID := f.key(f.admin, "")
		main := f.head(f.work, "HEAD")

		// Clone, ls-remote, push, fetch and a shallow clone, with each protocol.
		for _, v := range []string{"0", "1", "2"} {
			version := "protocol.version=" + v
			dir := filepath.Join(t.TempDir(), "clone")
			f.must(key, t.TempDir(), "-c", version, "clone", "--quiet", f.url("ana/shop"), dir)
			if out := f.must(key, dir, "-c", version, "ls-remote", "origin", "refs/heads/main"); !strings.HasPrefix(out, main) {
				t.Fatal(v, out)
			}
			main = f.commit(dir, "by "+v, "v"+v+".txt", v+"\n")
			f.must(key, dir, "-c", version, "push", "origin", "HEAD:main")
			f.is("refs/heads/main", main)

			shallow := filepath.Join(t.TempDir(), "shallow")
			f.must(key, t.TempDir(), "-c", version, "clone", "--quiet", "--depth", "1", f.url("ana/shop"), shallow)
			if n := strings.TrimSpace(taltest.Git(t, shallow, "rev-list", "--count", "HEAD")); n != "1" {
				t.Fatal(v, "shallow", n)
			}
			// A fetch with history of its own: several rounds.
			f.commit(f.work, "local "+v, "local"+v, v)
			f.must(key, f.work, "-c", version, "fetch", f.url("ana/shop"), "main")
			if got := f.head(f.work, "FETCH_HEAD"); got != main {
				t.Fatal(v, "fetch", got, main)
			}
			f.must(key, shallow, "-c", version, "fetch", "--unshallow", "origin")
			taltest.Git(t, shallow, "fsck")
			partial := filepath.Join(t.TempDir(), "partial")
			f.must(key, t.TempDir(), "-c", version, "clone", "--quiet", "--filter=blob:none", f.url("ana/shop"), partial)
		}

		// Refused pushes: not a fast-forward, a new branch and its deletion.
		dir := filepath.Join(t.TempDir(), "clone")
		f.must(key, t.TempDir(), "clone", "--quiet", f.url("ana/shop"), dir)
		taltest.Git(t, dir, "reset", "--quiet", "--hard", "HEAD~1")
		f.commit(dir, "behind", "behind", "x")
		f.fails("[rejected]", key, dir, "push", "origin", "HEAD:main")
		f.must(key, dir, "push", "origin", "HEAD:side")
		f.must(key, dir, "push", "origin", ":side")
		if _, ok := f.refs()["refs/heads/side"]; ok {
			t.Error("side is still there")
		}
		must200(t, f.p.url, f.admin, "rule_set", `{"repo":"ana/shop","ref":"refs/heads/main","protect":true}`, nil)
		f.fails("protected branch: no force push", key, dir, "push", "--force", "origin", "HEAD:main")
		f.is("refs/heads/main", main)

		// A key with a narrow scope.
		reader, _ := f.key(f.admin, `{"in":["ana/shop"],"rights":["read"]}`)
		f.must(reader, dir, "fetch", "origin")

		// A draft is fetched by the name of its change, and listed nowhere.
		var draft struct {
			ID  string `json:"changeset_id"`
			Git string `json:"git_id"`
		}
		var tip struct {
			ID string `json:"changeset_id"`
		}
		must200(t, f.p.url, f.admin, "changeset_get", `{"repo":"ana/shop","rev":"main"}`, &tip)
		must200(t, f.p.url, f.admin, "changeset_create",
			fmt.Sprintf(`{"repo":"ana/shop","parent_id":%q,"message":"named","changes":[{"path":"named","text":"x"}]}`, tip.ID), &draft)
		var change struct {
			ID string `json:"change_id"`
		}
		must200(t, f.p.url, f.admin, "change_get", fmt.Sprintf(`{"repo":"ana/shop","changeset_id":%q}`, draft.ID), &change)
		f.must(reader, dir, "fetch", "origin", "refs/changes/"+change.ID+"/1")
		if got := f.head(dir, "FETCH_HEAD"); got != draft.Git {
			t.Errorf("fetched %s, want %s", got, draft.Git)
		}
		f.fails("denied: you may read ana/shop, but not push to it", reader, dir, "push", "origin", "HEAD:no")
		agent, _ := f.key(f.admin, `{"in":["ana/shop"],"rights":["read","write","land"],"refs":["refs/heads/agent/*"]}`)
		f.must(agent, dir, "push", "origin", "HEAD:agent/a")
		f.fails("denied: you have no right to land on topic", agent, dir, "push", "origin", "HEAD:topic")

		// A private repository of somebody else is as one that is not there.
		must200(t, f.p.url, f.admin, "principal_create", `{"kind":"service","name":"ana.other","display":"Other"}`, nil)
		var token struct{ Token string }
		must200(t, f.p.url, f.admin, "token_create", `{"for":"ana.other","label":"t","seconds":3600,"scope":null}`, &token)
		other, _ := f.key(token.Token, "")
		for _, repo := range []string{"ana/shop", "ana/nothing"} {
			f.fails("no such repository, or you may not read it", other, t.TempDir(), "ls-remote", f.url(repo))
			f.fails("no such repository, or you may not read it", other, dir, "push", f.url(repo), "HEAD:x")
		}

		// A want of an id that this repository may not show.
		must200(t, f.p.url, f.admin, "repo_create", `{"repo":"ana/secret"}`, nil)
		secretDir := filepath.Join(t.TempDir(), "secret")
		taltest.Git(t, t.TempDir(), "init", "--quiet", "--initial-branch=main", secretDir)
		secret := f.commit(secretDir, "secret", "s", "secret\n")
		f.must(key, secretDir, "push", f.url("ana/secret"), "HEAD:main")
		for _, v := range []string{"0", "2"} {
			f.fails("not our ref "+secret, key, dir, "-c", "protocol.version="+v, "fetch", "origin", secret)
		}

		// A key that no account has, and one that was revoked.
		stranger, _ := f.key("", "")
		f.fails("unable to authenticate", stranger, t.TempDir(), "ls-remote", f.url("ana/shop"))
		must200(t, f.p.url, f.admin, "ssh_key_revoke", fmt.Sprintf(`{"key_id":%q}`, keyID), nil)
		f.fails("unable to authenticate", key, t.TempDir(), "ls-remote", f.url("ana/shop"))

		f.refusals(reader, main, secret)
		// An idle connection does not hold up the stop.
		// The silent connections of refusals count against the limit for this
		// address until the server has seen them end.
		idle, err := dialSSH(f.addr, "git", reader, f.host)
		for deadline := time.Now().Add(10 * time.Second); err != nil && time.Now().Before(deadline); {
			time.Sleep(50 * time.Millisecond)
			idle, err = dialSSH(f.addr, "git", reader, f.host)
		}
		must(t, err)
		defer idle.Close()
		f.stop()
		verify(t, f.in.config)
	})
}

// refusals is what the server does not do, asked for without git.
func (f *sshForge) refusals(key, main, secret string) {
	t := f.t
	t.Helper()
	if _, err := dialSSH(f.addr, "ana", key, f.host); err == nil {
		t.Error("another user name than git logs in")
	}
	client, err := dialSSH(f.addr, "git", key, f.host)
	must(t, err)
	defer client.Close()
	open := func() *ssh.Session {
		s, err := client.NewSession()
		must(t, err)
		return s
	}
	s := open()
	if s.RequestPty("xterm", 24, 80, nil) == nil {
		t.Error("a terminal is given")
	}
	for name, value := range map[string]string{"LD_PRELOAD": "x", "GIT_DIR": "/", "GIT_PROTOCOL": "version=3"} {
		if s.Setenv(name, value) == nil {
			t.Error("the variable is taken:", name)
		}
	}
	if s.RequestSubsystem("sftp") == nil {
		t.Error("a subsystem starts")
	}
	s.Close()
	for command, want := range map[string]int{
		"id": 127, "git-upload-pack 'ana/shop.git'; id": 127, "git-upload-pack '../../etc/passwd'": 127,
		"git-upload-archive 'ana/shop'": 127, "git-lfs-transfer ana/shop upload": 127,
		"git-lfs-authenticate ana/shop upload": 1, "git-lfs-authenticate ana/shop delete": 127,
	} {
		var exit *ssh.ExitError
		if err := open().Run(command); !errors.As(err, &exit) || exit.ExitStatus() != want {
			t.Error(command, err)
		}
	}
	s = open()
	var said strings.Builder
	s.Stderr = &said
	must(t, s.Shell())
	var exit *ssh.ExitError
	if err := s.Wait(); !errors.As(err, &exit) || exit.ExitStatus() != 1 || !strings.HasPrefix(said.String(), "Hello ana.") {
		t.Error("shell:", err, said.String())
	}
	if c, err := client.Dial("tcp", f.addr); err == nil {
		c.Close()
		t.Error("a port is forwarded")
	}
	if l, err := client.Listen("tcp", "127.0.0.1:0"); err == nil {
		l.Close()
		t.Error("a port is opened")
	}
	// The command without quotes and the leading slash, as some clients send it.
	s = open()
	out, err := s.StdoutPipe()
	must(t, err)
	in, err := s.StdinPipe()
	must(t, err)
	must(t, s.Start("git-upload-pack ANA/Shop"))
	_, err = io.WriteString(in, "0000")
	must(t, err)
	list, err := io.ReadAll(out)
	must(t, err)
	if err := s.Wait(); err != nil || !strings.Contains(string(list), "refs/heads/main") {
		t.Errorf("upload-pack: %v %q", err, list)
	}

	// Protocol 2 is what the server speaks when it is asked to.
	out2 := f.talk(client, "version=2", "0000")
	if !strings.HasPrefix(out2, "000eversion 2\n") {
		t.Errorf("version 2: %q", out2)
	}
	// A request without end is refused.
	endless, err := client.NewSession()
	must(t, err)
	must(t, endless.Setenv("GIT_PROTOCOL", "version=2"))
	endless.Stdin = strings.NewReader(strings.Repeat("0001", 9<<20))
	reply, err := endless.Output("git-upload-pack 'ana/shop'")
	if err == nil || !strings.Contains(string(reply), "ERR this is not a fetch request") {
		t.Errorf("an endless request: %v", err)
	}
	// Protocol 0, a have in the second group: a hidden id is as an unknown one.
	packet := func(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }
	answer := func(have string) string {
		all := f.talk(client, "", packet("want "+main+" multi_ack_detailed\n")+"0000"+
			packet("have "+strings.Repeat("1", 40)+"\n")+"0000"+packet("have "+have+"\n")+"0000"+"0009done\n")
		_, after, found := strings.Cut(all, "0008NAK\n")
		if !found || !strings.Contains(after, "PACK") {
			t.Fatalf("no pack: %q", all)
		}
		return after[:strings.Index(after, "PACK")]
	}
	if hidden, unknown := answer(secret), answer(strings.Repeat("2", 40)); hidden != unknown || strings.Contains(hidden, "ACK "+secret) {
		t.Errorf("a hidden have: %q, an unknown one: %q", hidden, unknown)
	}

	// Silent connections from one address do not stop a login from another.
	for range 200 {
		c, err := net.Dial("tcp", f.addr)
		must(t, err)
		defer c.Close()
	}
	from := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 2)}, Timeout: 10 * time.Second}
	c, err := from.Dial("tcp", f.addr)
	must(t, err)
	defer c.Close()
	must(t, c.SetDeadline(time.Now().Add(10*time.Second)))
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || line != "SSH-2.0-talea\r\n" {
		t.Errorf("login from another address: %q %v", line, err)
	}
}

// talk runs upload-pack on ana/shop, sends input and gives all of the answer.
func (f *sshForge) talk(client *ssh.Client, protocol, input string) string {
	f.t.Helper()
	s, err := client.NewSession()
	must(f.t, err)
	defer s.Close()
	if protocol != "" {
		must(f.t, s.Setenv("GIT_PROTOCOL", protocol))
	}
	s.Stdin = strings.NewReader(input)
	out, err := s.Output("git-upload-pack 'ana/shop'")
	if err != nil {
		f.t.Errorf("upload-pack: %v %q", err, out)
	}
	return string(out)
}
