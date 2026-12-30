package main

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// The real program as a separate process, on both databases.

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func program(env []string, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(append(os.Environ(), "TAL_TEST_AS=tal", "TAL_TEST_KILL="), env...)
	return cmd
}

// tal runs one command to its end.
func tal(t *testing.T, env []string, stdin, dir string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := program(env, args...)
	var out, errs bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.Dir = strings.NewReader(stdin), &out, &errs, dir
	err := cmd.Run()
	if _, ran := err.(*exec.ExitError); err != nil && !ran {
		t.Fatal(err)
	}
	return out.String(), errs.String(), cmd.ProcessState.ExitCode()
}

func ok(t *testing.T, env []string, args ...string) string {
	t.Helper()
	out, errs, code := tal(t, env, "", "", args...)
	if code != 0 {
		t.Fatalf("tal %s: exit %d\n%s%s", strings.Join(args, " "), code, out, errs)
	}
	return out
}

type process struct {
	cmd   *exec.Cmd
	url   string
	ended chan struct{} // closed when the process is gone

	mu  sync.Mutex
	log bytes.Buffer
}

func (p *process) logged() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.log.String()
}

func serve(t *testing.T, config string, env ...string) *process {
	t.Helper()
	p := &process{cmd: program(env, "serve", "--config", config), ended: make(chan struct{})}
	// The server ends itself when this pipe closes: the test died.
	if _, err := p.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stderr, err := p.cmd.StderrPipe()
	must(t, err)
	must(t, p.cmd.Start())
	addr := make(chan string, 1)
	go func() {
		lines := bufio.NewScanner(stderr)
		lines.Buffer(nil, 1<<20)
		for lines.Scan() {
			p.mu.Lock()
			p.log.Write(append(lines.Bytes(), '\n'))
			p.mu.Unlock()
			var l struct{ Msg, Addr string }
			if json.Unmarshal(lines.Bytes(), &l) == nil && l.Msg == "listening" {
				addr <- l.Addr
			}
		}
		p.cmd.Wait()
		close(p.ended)
	}()
	t.Cleanup(func() {
		p.cmd.Process.Kill()
		<-p.ended
	})
	select {
	case a := <-addr:
		p.url = "http://" + a
	case <-p.ended:
		t.Fatal("the server did not start:\n" + p.logged())
	case <-time.After(30 * time.Second):
		t.Fatal("the server did not start:\n" + p.logged())
	}
	return p
}

// wait waits for the end and tells how it ended.
func (p *process) wait(t *testing.T) syscall.WaitStatus {
	t.Helper()
	select {
	case <-p.ended:
	case <-time.After(20 * time.Second):
		t.Fatal("the server did not end:\n" + p.logged())
	}
	return p.cmd.ProcessState.Sys().(syscall.WaitStatus)
}

// post is one operation over /v1. An error is a broken connection.
func post(server, token, op, body string, out any) (status int, answer string, err error) {
	req, err := http.NewRequest("POST", server+"/v1/"+op, strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, "", err
	}
	if res.StatusCode == 200 && out != nil {
		err = json.Unmarshal(b, out)
	}
	return res.StatusCode, string(b), err
}

func must200(t *testing.T, server, token, op, body string, out any) {
	t.Helper()
	status, answer, err := post(server, token, op, body, out)
	must(t, err)
	if status != 200 {
		t.Fatalf("%s: %d %s", op, status, answer)
	}
}

// installation is the configuration of one server.
type installation struct{ config, dataDir string }

func install(t *testing.T, database string) installation {
	t.Helper()
	dir := t.TempDir()
	in := installation{filepath.Join(dir, "tal.json"), filepath.Join(dir, "data")}
	b, err := json.Marshal(map[string]string{"data_dir": in.dataDir, "public_url": "https://tal.example",
		"http_addr": "127.0.0.1:0", "metrics_addr": "127.0.0.1:0", "database": database})
	must(t, err)
	must(t, os.WriteFile(in.config, b, 0o600))
	return in
}

// emptyDatabase makes a further empty database beside that of dsn.
func emptyDatabase(t *testing.T, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	must(t, err)
	name := strings.TrimPrefix(u.Path, "/") + "_restored"
	admin, err := sql.Open("pgx", dsn)
	must(t, err)
	_, err = admin.Exec("CREATE DATABASE " + name + " TEMPLATE template0")
	must(t, err)
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE " + name + " WITH (FORCE)"); err != nil {
			t.Error(err)
		}
		admin.Close()
	})
	u.Path = "/" + name
	return u.String()
}

func verify(t *testing.T, config string) {
	t.Helper()
	out := ok(t, nil, "verify", "--config", config)
	if !strings.Contains(out, `"faults":0`) || !strings.Contains(out, `"row_rules":`) {
		t.Fatalf("verify: %s", out)
	}
}

type created struct {
	ChangesetID string `json:"changeset_id"`
	Existed     bool   `json:"existed"`
}

// commitTime is one time for the whole run, so that a call that is repeated gives
// the same changeset.
var commitTime = time.Now().Unix()

// createBody is a changeset_create that brings one new content.
func createBody(parent, text string) string {
	return fmt.Sprintf(`{"repo":"ana/shop","parent_id":%q,"message":%q,"time":%d,
		"changes":[{"path":%q,"text":%q}]}`, parent, "add "+text, commitTime, "f/"+text, text+"\n")
}

func TestEndToEnd(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		postgres := strings.HasPrefix(dsn, "postgres")
		database := "sqlite" // and admin init makes the schema
		if postgres {
			database = dsn
		}
		in := install(t, database)

		// First start.
		early := program(nil, "serve", "--config", in.config)
		_, err := early.StdinPipe() // open, as in serve
		must(t, err)
		must(t, os.Mkdir(in.dataDir, 0o700))
		if out, err := early.CombinedOutput(); early.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), "signing_key") {
			t.Fatal("serve without keys:", err, string(out))
		}
		admin := strings.TrimSpace(ok(t, nil, "admin", "init", "--config", in.config, "--name", "ana"))
		server := serve(t, in.config)
		for _, path := range []string{"/healthz", "/readyz"} {
			res, err := http.Get(server.url + path)
			must(t, err)
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != 200 || string(b) != "ok" {
				t.Fatal(path, res.Status, string(b))
			}
		}

		// A repository and a token for an agent of ana.
		must200(t, server.url, admin, "repo_create", `{"repo":"ana/shop"}`, nil)
		must200(t, server.url, admin, "principal_create", `{"kind":"agent","name":"ana.claude","display":"Claude"}`, nil)
		var token struct{ Token string }
		must200(t, server.url, admin, "token_create", `{"for":"ana.claude","label":"run","seconds":3600,
			"scope":[{"in":["ana/shop"],"rights":["read","write"]}]}`, &token)
		agent := []string{"TAL_SERVER=" + server.url, "TAL_TOKEN=" + token.Token}

		// Over MCP, through tal mcp: create a changeset and read it back.
		messages := []string{
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"changeset_create","arguments":{"repo":"ana/shop","parent_id":null,"message":"Start","changes":[{"path":"README.md","text":"hello\n"}]}}}`,
		}
		mcp := func(messages ...string) []string {
			t.Helper()
			out, errs, code := tal(t, agent, strings.Join(messages, "\n")+"\n", "", "mcp")
			if code != 0 {
				t.Fatal("tal mcp:", code, errs)
			}
			return strings.Split(strings.TrimSpace(out), "\n")
		}
		text := func(line string) string {
			t.Helper()
			var res struct {
				Result struct {
					IsError bool
					Content []struct{ Text string }
				}
			}
			if err := json.Unmarshal([]byte(line), &res); err != nil || res.Result.IsError || len(res.Result.Content) != 1 {
				t.Fatal("tool answer:", line)
			}
			return res.Result.Content[0].Text
		}
		answers := mcp(messages...)
		if len(answers) != 2 || !strings.Contains(answers[0], `"protocolVersion"`) {
			t.Fatal("mcp answers:", answers)
		}
		draft, found := strings.CutPrefix(text(answers[1]), "== draft ")
		first, _, _ := strings.Cut(draft, ",")
		if !found || len(first) != 64 {
			t.Fatal("changeset_create:", answers[1])
		}
		call := func(id int, name, args string) string {
			return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args)
		}
		read := mcp(messages[0], call(3, "changeset_get", `{"repo":"ana/shop","rev":"`+first+`"}`),
			call(4, "file_read", `{"repo":"ana/shop","rev":"`+first+`","files":[{"path":"README.md"}]}`))
		if got := text(read[1]); !strings.Contains(got, "by ana.claude, verified") || !strings.Contains(got, "Start") {
			t.Error("changeset_get:", got)
		}
		if got := text(read[2]); !strings.Contains(got, "1\thello") {
			t.Error("file_read:", got)
		}
		// A refused token is answered on the same id.
		bad, _, _ := tal(t, []string{agent[0], "TAL_TOKEN=tal_wrong"}, messages[0]+"\n", "", "mcp")
		if !strings.Contains(bad, `"id":1`) || !strings.Contains(bad, "denied") {
			t.Error("tal mcp with a bad token:", bad)
		}
		if _, errs, code := tal(t, []string{"TAL_SERVER=http://tal.example", agent[1]}, "", "", "mcp"); code == 0 {
			t.Error("a token over http to another machine:", errs)
		}

		// The commands for scripts without a clone.
		work := t.TempDir()
		must(t, os.WriteFile(filepath.Join(work, "run.sh"), []byte("#!/bin/sh\n"), 0o755))
		must(t, os.WriteFile(filepath.Join(work, "readme"), []byte("hello, world\n"), 0o644))
		must(t, os.WriteFile(filepath.Join(work, "empty"), nil, 0o644))
		must(t, os.Symlink("run.sh", filepath.Join(work, "start")))
		if id := ok(t, agent, "upload", "ana/shop", filepath.Join(work, "empty")); len(id) != 65 {
			t.Error("upload:", id)
		}
		create := func(args ...string) string {
			t.Helper()
			out, errs, code := tal(t, agent, `[{"path":"docs/a.md","text":"a\n"}]`, work, append([]string{"changeset", "create", "ana/shop"}, args...)...)
			if code != 0 {
				t.Fatal("changeset create:", code, errs)
			}
			lines := strings.Split(strings.TrimSpace(out), "\n")
			return lines[len(lines)-1]
		}
		// Without a parent, as before the first changeset of a repository.
		root := create("--parent", "none", "-m", "A new root", "--input", "-")
		if got := ok(t, agent, "ls", "ana/shop", "--rev", root); strings.Contains(got, "README.md") {
			t.Error("--parent none has a parent:", got)
		}
		// A short parent id, a file that the parent has, an executable, a link
		// and an empty file.
		second := create("--parent", first[:16], "-m", "More", "--put", "README.md=readme", "--put", "run.sh", "--put", "start",
			"--put", "empty", "--input", "-")
		if got := ok(t, agent, "cat", "ana/shop", "README.md", "--rev", second); got != "hello, world\n" {
			t.Errorf("cat: %q", got)
		}
		list := ok(t, agent, "ls", "ana/shop", "--rev", second)
		for _, line := range []string{`exec +10 +run\.sh`, `link +6 +start`, `file +13 +README\.md`, `file +0 +empty`, `dir +docs`} {
			if !matches(line, list) {
				t.Errorf("ls has no %q:\n%s", line, list)
			}
		}
		third := create("--parent", second, "-m", "Less", "--delete", "empty")
		if got := ok(t, agent, "show", "ana/shop", third); !strings.Contains(got, "parent    "+second) ||
			!strings.Contains(got, "by        ana.claude, verified") || !strings.Contains(got, "\n    Less\n") || !strings.Contains(got, "draft     ") {
			t.Error("show:", got)
		}
		if _, errs, code := tal(t, agent, "", work, "changeset", "create", "ana/shop", "--parent", "main", "-m", "x"); code != 1 || !strings.Contains(errs, "id of a changeset") {
			t.Error("a branch as parent:", code, errs)
		}
		if _, errs, code := tal(t, agent, "", "", "cat", "ana/shop", "nothing", "--rev", third); code != 1 || !strings.Contains(errs, "not_found") {
			t.Error("cat of a missing file:", code, errs)
		}

		// Backup beside the server, then a stop by SIGTERM.
		backup := strings.TrimSpace(ok(t, nil, "backup", "--config", in.config, t.TempDir()))
		verify(t, in.config)

		// kill -9 during creates: at each point of a create, then at any time.
		must(t, server.cmd.Process.Signal(syscall.SIGTERM))
		if status := server.wait(t); status.ExitStatus() != 0 {
			t.Fatal("stop:", status, server.logged())
		}
		known := []string{first, second, third}
		for _, point := range []string{"content.temp_written", "content.renamed", "changeset.in_tx", "changeset.committed"} {
			server = serve(t, in.config, "TAL_TEST_KILL="+point+":3")
			var lost string
			for i := 0; lost == ""; i++ {
				body := createBody(first, fmt.Sprintf("%s-%d", point, i))
				var c created
				status, answer, err := post(server.url, token.Token, "changeset_create", body, &c)
				switch {
				case err != nil:
					lost = body
				case status != 200 || i > 20:
					t.Fatal("the load never reached", point, status, answer)
				default:
					known = append(known, c.ChangesetID)
				}
			}
			if status := server.wait(t); status.Signal() != syscall.SIGKILL {
				t.Fatal(point, "the server did not kill itself:", status, server.logged())
			}
			server = serve(t, in.config)
			verify(t, in.config)
			// The same call again gives the changeset, whether it was stored or not.
			var c created
			must200(t, server.url, token.Token, "changeset_create", lost, &c)
			if c.Existed != (point == "changeset.committed") {
				t.Error(point, "existed:", c.Existed)
			}
			known = append(known, c.ChangesetID)
			must(t, server.cmd.Process.Kill())
			server.wait(t)
		}

		server = serve(t, in.config)
		var mu sync.Mutex
		var wg sync.WaitGroup
		done := 0
		for caller := range 4 {
			wg.Go(func() {
				for i := 0; ; i++ {
					var c created
					status, answer, err := post(server.url, token.Token, "changeset_create", createBody(first, fmt.Sprintf("c%d-%d", caller, i)), &c)
					if err != nil {
						return // killed
					}
					mu.Lock()
					if status != 200 {
						t.Error(status, answer)
						mu.Unlock()
						return
					}
					known = append(known, c.ChangesetID)
					if done++; done == 40 {
						server.cmd.Process.Kill()
					}
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		server.wait(t)
		server = serve(t, in.config)
		verify(t, in.config)
		for _, id := range known {
			must200(t, server.url, admin, "changeset_get", `{"repo":"ana/shop","rev":"`+id+`"}`, nil)
		}
		must(t, server.cmd.Process.Kill())
		server.wait(t)

		// Restore the backup on another "machine": the keys come from elsewhere.
		database = "sqlite"
		if postgres {
			database = emptyDatabase(t, dsn)
		}
		other := install(t, database)
		if out := ok(t, nil, "restore", "--config", other.config, backup); !strings.Contains(out, `"faults":0`) {
			t.Fatal("restore:", out)
		}
		must(t, os.MkdirAll(filepath.Join(other.dataDir, "keys"), 0o700))
		for _, key := range []string{"signing_key", "credential_key", "ssh_host_ed25519_key"} {
			b, err := os.ReadFile(filepath.Join(in.dataDir, "keys", key))
			must(t, err)
			must(t, os.WriteFile(filepath.Join(other.dataDir, "keys", key), b, 0o600))
		}
		if _, _, code := tal(t, nil, "", "", "restore", "--config", other.config, backup); code == 0 {
			t.Error("restore over a database was taken")
		}
		ok(t, nil, "db", "restored", "--config", other.config)
		verify(t, other.config)
		server = serve(t, other.config)
		must200(t, server.url, admin, "changeset_get", `{"repo":"ana/shop","rev":"`+third+`"}`, nil)

		// A fault is one line and the exit code 1.
		var removed bool
		must(t, filepath.WalkDir(filepath.Join(other.dataDir, "contents"), func(path string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() || removed {
				return err
			}
			removed = true
			return os.Remove(path)
		}))
		out, _, code := tal(t, nil, "", "", "verify", "--config", other.config)
		if code != 1 || !strings.Contains(out, `"rule":`) {
			t.Error("verify of a damaged store:", code, out)
		}
	})
}

func matches(pattern, text string) bool { return regexp.MustCompile(pattern).MatchString(text) }
