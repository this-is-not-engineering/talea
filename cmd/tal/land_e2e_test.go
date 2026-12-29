package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// Step 2 end to end: many agents create and land over MCP at once, and a stock
// git sees the same history, also after kill -9.

const agents = 8

// mcpTool calls one tool over /mcp. An error is a broken connection.
func mcpTool(server, token, name string, args any) (text string, failed bool, err error) {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		return "", false, err
	}
	req, err := http.NewRequest("POST", server+"/mcp", strings.NewReader(string(body)))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", false, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return "", false, err
	}
	var out struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if res.StatusCode != 200 || json.Unmarshal(raw, &out) != nil || len(out.Result.Content) != 1 {
		return "", false, fmt.Errorf("%s: %s %s", name, res.Status, raw)
	}
	return out.Result.Content[0].Text, out.Result.IsError, nil
}

var (
	draftLine  = regexp.MustCompile(`^== draft ([0-9a-f]{64}),`)
	landedLine = regexp.MustCompile(`^== (?:landed: main is now|already on main as) ([0-9a-f]{64})`)
)

// addFile is one unit of work of an agent: a file on top of base, then land.
// Each call is safe to repeat, so it is done again until the server answers it.
// server gives the present address, and "" when the test has given up.
func addFile(t *testing.T, server func() string, token, base, path string) (ok bool) {
	call := func(name string, args map[string]any, want *regexp.Regexp) (string, bool) {
		for {
			at := server()
			if at == "" {
				return "", false
			}
			text, failed, err := mcpTool(at, token, name, args)
			// The server is gone, or says that it cannot answer now.
			if err != nil || failed && (strings.HasPrefix(text, "== unavailable") || strings.HasPrefix(text, "== rate_limited")) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			m := want.FindStringSubmatch(text)
			if failed || m == nil {
				t.Errorf("%s %s: %s", name, path, text)
				return "", false
			}
			return m[1], true
		}
	}
	draft, ok := call("changeset_create", map[string]any{"repo": "ana/shop", "parent_id": base, "message": "add " + path,
		"time": commitTime, "changes": []map[string]any{{"path": path, "text": path + "\n"}}}, draftLine)
	if !ok {
		return false
	}
	_, ok = call("land", map[string]any{"repo": "ana/shop", "ref": "main", "source": draft}, landedLine)
	return ok
}

// reader follows the events of the repository, over restarts, and fails on a
// gap in their numbers.
func reader(t *testing.T, server func() string, token string, stop <-chan struct{}) (last func() int64, done <-chan struct{}) {
	var mu sync.Mutex
	var after int64
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			select {
			case <-stop:
				return
			default:
			}
			at := server()
			if at == "" {
				return
			}
			mu.Lock()
			from := after
			mu.Unlock()
			var out struct {
				Events []struct {
					EventNo int64 `json:"event_no"`
				}
			}
			status, answer, err := post(at, token, "events", fmt.Sprintf(`{"repo":"ana/shop","after":%d,"wait_s":1}`, from), &out)
			if err != nil || status == http.StatusServiceUnavailable {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			if status != 200 {
				t.Error("events:", status, answer)
				return
			}
			for _, e := range out.Events {
				if e.EventNo != from+1 {
					t.Errorf("events: %d follows %d", e.EventNo, from)
					return
				}
				from = e.EventNo
			}
			mu.Lock()
			after = from
			mu.Unlock()
		}
	}()
	return func() int64 { mu.Lock(); defer mu.Unlock(); return after }, ended
}

// checkClone clones with a stock git and holds it against what the server says
// and against a tree that git builds from the same files.
// extra is the number of commits that changed a file that was there before.
func checkClone(t *testing.T, server, token string, files map[string]string, extra int) {
	t.Helper()
	u, err := url.Parse(server + "/ana/shop")
	must(t, err)
	u.User = url.UserPassword("x", token) // git sends it as Basic credentials
	work := t.TempDir()
	taltest.Git(t, work, "clone", "--quiet", u.String(), "clone")
	clone := filepath.Join(work, "clone")
	taltest.Git(t, clone, "fsck", "--full", "--strict")

	var refs struct {
		Refs []struct {
			Ref   string
			GitID string `json:"git_id"`
		}
	}
	must200(t, server, token, "ref_list", `{"repo":"ana/shop"}`, &refs)
	head := strings.TrimSpace(taltest.Git(t, clone, "rev-parse", "HEAD"))
	if len(refs.Refs) != 1 || refs.Refs[0].Ref != "refs/heads/main" || refs.Refs[0].GitID != head {
		t.Fatal("ref_list:", refs.Refs, "but the clone is at", head)
	}

	// Every commit id, in the order of the first parents, as history has it.
	var want []string
	for cursor := ""; ; {
		var out struct {
			Items []struct {
				GitID string `json:"git_id"`
			}
			Cursor string
		}
		must200(t, server, token, "history", fmt.Sprintf(`{"repo":"ana/shop","limit":1000,"cursor":%q}`, cursor), &out)
		for _, i := range out.Items {
			want = append(want, i.GitID)
		}
		if cursor = out.Cursor; cursor == "" {
			break
		}
	}
	got := strings.Fields(taltest.Git(t, clone, "rev-list", "HEAD"))
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the clone has %d commits, history %d", len(got), len(want))
	}
	// One commit for the start and one for each file: nothing landed twice.
	if len(got) != len(files)+extra {
		t.Errorf("%d commits for %d files", len(got), len(files))
	}

	own := t.TempDir()
	taltest.Git(t, own, "init", "--quiet")
	for path, content := range files {
		must(t, os.MkdirAll(filepath.Dir(filepath.Join(own, path)), 0o755))
		must(t, os.WriteFile(filepath.Join(own, path), []byte(content), 0o644))
	}
	taltest.Git(t, own, "add", "-A")
	tree := taltest.Git(t, own, "write-tree")
	if cloned := taltest.Git(t, clone, "rev-parse", "HEAD^{tree}"); cloned != tree {
		t.Errorf("tree of the clone %s, of the same files %s", cloned, tree)
	}
}

// metricsOf reads /metrics of a server and checks the form of every line.
func metricsOf(t *testing.T, p *process) string {
	t.Helper()
	m := regexp.MustCompile(`"msg":"metrics listening","addr":"([^"]+)"`).FindStringSubmatch(p.logged())
	if m == nil {
		t.Fatal("no metrics address:", p.logged())
	}
	res, err := http.Get("http://" + m[1] + "/metrics")
	must(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	must(t, err)
	line := regexp.MustCompile(`^(# TYPE tal_\w+ (counter|gauge|histogram)|tal_\w+(\{(\w+="[^"]*",?)*\})? -?[0-9.]+(e[+-]\d+)?)$`)
	for l := range strings.Lines(string(b)) {
		if !line.MatchString(strings.TrimSuffix(l, "\n")) {
			t.Error("not a line of metrics:", l)
		}
	}
	if res.StatusCode != 200 || strings.Contains(string(b), "ana") || strings.Contains(string(b), "shop") {
		t.Error("metrics name private things or failed:", res.Status)
	}
	return string(b)
}

func TestLandEndToEnd(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		database := "sqlite"
		if strings.HasPrefix(dsn, "postgres") {
			database = dsn
		}
		in := install(t, database)
		admin := strings.TrimSpace(ok(t, nil, "admin", "init", "--config", in.config, "--name", "ana"))

		var mu sync.Mutex
		var running *process
		given := false // up: the test has failed or ends
		server := func() string {
			mu.Lock()
			defer mu.Unlock()
			if given {
				return ""
			}
			return running.url
		}
		start := func(env ...string) {
			p := serve(t, in.config, env...)
			mu.Lock()
			running = p
			mu.Unlock()
		}
		t.Cleanup(func() { mu.Lock(); given = true; mu.Unlock() })
		start()

		must200(t, server(), admin, "repo_create", `{"repo":"ana/shop"}`, nil)
		var tokens [agents]string
		for i := range tokens {
			name := fmt.Sprintf("ana.a%d", i)
			must200(t, server(), admin, "principal_create", fmt.Sprintf(`{"kind":"agent","name":%q,"display":"Agent"}`, name), nil)
			var token struct{ Token string }
			must200(t, server(), admin, "token_create", fmt.Sprintf(`{"for":%q,"label":"run","seconds":3600,
				"scope":[{"in":["ana/shop"],"rights":["read","write","land"],"refs":["refs/heads/main"]}]}`, name), &token)
			tokens[i] = token.Token
		}

		// The first commit makes main.
		var first struct {
			ID string `json:"changeset_id"`
		}
		must200(t, server(), admin, "changeset_create",
			`{"repo":"ana/shop","parent_id":null,"message":"Start","changes":[{"path":"README.md","text":"shop\n"}]}`, &first)
		must200(t, server(), admin, "land", `{"repo":"ana/shop","ref":"main","source":"`+first.ID+`"}`, nil)
		files := map[string]string{"README.md": "shop\n"}

		stop := make(chan struct{})
		last, readerDone := reader(t, server, admin, stop)
		// work starts all agents with n files each, all on the first commit.
		var landed int
		work := func(round string, n int, after func(landed int)) *sync.WaitGroup {
			wg := &sync.WaitGroup{}
			for a := range agents {
				wg.Go(func() {
					for i := range n {
						path := fmt.Sprintf("%s/a%d-%d", round, a, i)
						if !addFile(t, server, tokens[a], first.ID, path) {
							return
						}
						mu.Lock()
						files[path] = path + "\n"
						landed++
						now := landed
						mu.Unlock()
						if after != nil {
							after(now)
						}
					}
				})
			}
			return wg
		}

		work("together", 3, nil).Wait()
		if t.Failed() {
			return
		}
		checkClone(t, server(), tokens[0], files, 0)
		verify(t, in.config)
		// A second clone has nothing to build: the copy follows each land.
		got := metricsOf(t, running)
		for _, want := range []string{`tal_requests_total\{op="land",via="mcp",code="ok"\} \d`,
			`tal_moves_total\{via="mcp",result="ok"\} \d`, `tal_move_seconds_count\{phase="commit"\} \d`,
			`tal_move_seconds_count\{phase="copy"\} \d`, `tal_changesets_total\{event="landed"\} 2[0-9]`,
			`tal_requests_total\{op="git_upload_pack",via="git_https",code="ok"\} \d`, `tal_event_held_repos 0\n`,
			`tal_disk_free_bytes \d`, `tal_build_info\{version="1",git_version="[^"]+"\} 1`} {
			if !regexp.MustCompile(want).MatchString(got) {
				t.Errorf("no metric %s in\n%s", want, got)
			}
		}

		// kill -9 during lands: inside a move, after it, around the update of the
		// git copy, and at any time.
		must(t, running.cmd.Process.Kill())
		running.wait(t)
		for round, point := range []string{"move.in_tx:3", "move.committed:3", "land.objects_in_copy:3", "copy.refs_set:3",
			"move.shown:3", ""} {
			env := []string{}
			if point != "" {
				env = []string{"TAL_TEST_KILL=" + point}
			}
			start(env...)
			victim := running
			var after func(int)
			if point == "" {
				target := landed + agents
				after = func(now int) {
					if now == target {
						victim.cmd.Process.Kill()
					}
				}
			}
			wg := work(fmt.Sprintf("kill%d", round), 2, after)
			select {
			case <-victim.ended:
			case <-time.After(60 * time.Second):
				t.Error("the server was not killed at", point, victim.logged())
				victim.cmd.Process.Kill()
			}
			if status := victim.wait(t); status.Signal() != syscall.SIGKILL {
				t.Error(point, "ended", status, victim.logged())
			}
			// The agents go on against the next server and repeat what was lost.
			start()
			wg.Wait()
			if t.Failed() {
				return
			}
			checkClone(t, server(), tokens[1], files, 0)
			verify(t, in.config)
			must(t, running.cmd.Process.Kill())
			running.wait(t)
		}

		// The reader saw every event, without a gap, up to the last one.
		start()
		var refs struct {
			EventNo int64 `json:"event_no"`
		}
		must200(t, server(), admin, "ref_list", `{"repo":"ana/shop"}`, &refs)
		for deadline := time.Now().Add(20 * time.Second); last() < refs.EventNo; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the reader is at event %d of %d", last(), refs.EventNo)
			}
		}
		close(stop)
		<-readerDone

		// The commands for a person without a clone.
		env := []string{"TAL_SERVER=" + server(), "TAL_TOKEN=" + admin}
		var tip struct {
			ID string `json:"changeset_id"`
		}
		must200(t, server(), admin, "changeset_get", `{"repo":"ana/shop","rev":"main"}`, &tip)
		draft := strings.Split(strings.TrimSpace(ok(t, env, "changeset", "create", "ana/shop", "--parent", tip.ID,
			"-m", "By hand", "--input", writeFile(t, `[{"path":"README.md","edits":[{"old":"shop","new":"store"}]}]`))), "\n")
		source := draft[len(draft)-1]
		if got := ok(t, env, "land", "ana/shop", source[:16], "--dry-run"); !strings.HasPrefix(got, "dry run: main would move") {
			t.Error("land --dry-run:", got)
		}
		if got := ok(t, env, "land", "ana/shop", source); !strings.HasPrefix(got, "landed on main, git ") || !strings.Contains(got, source) {
			t.Error("land:", got)
		}
		if got := ok(t, env, "land", "ana/shop", source); !strings.HasPrefix(got, "already on main") {
			t.Error("land again:", got)
		}
		if got := ok(t, env, "log", "ana/shop", "-n", "2"); !matches(`^[0-9a-f]{16}  \d{4}-\d\d-\d\d  ana  By hand\n[0-9a-f]{16} [^\n]*add [^\n]*\n$`, got) {
			t.Error("log:", got)
		}
		if got := ok(t, env, "log", "ana/shop", "--path", "README.md"); strings.Count(got, "\n") != 2 {
			t.Error("log --path:", got)
		}
		want := "diff modified README.md\n--- a/README.md\n+++ b/README.md\n@@ -1,1 +1,1 @@\n-shop\n+store\n"
		if got := ok(t, env, "diff", "ana/shop", "main"); got != want {
			t.Errorf("diff: %q", got)
		}
		if got := ok(t, env, "diff", "ana/shop", "main", "--stat"); got != "modified +1 -1  README.md\n" {
			t.Errorf("diff --stat: %q", got)
		}
		if _, errs, code := tal(t, env, "", "", "land", "ana/shop", "main"); code != 1 || !strings.Contains(errs, "id of a changeset") {
			t.Error("land of a branch:", code, errs)
		}
		files["README.md"] = "store\n"
		checkClone(t, server(), tokens[2], files, 1)

		// A stop answers a waiting call at once and ends the server.
		answered := make(chan string, 1)
		mu.Lock()
		at := running.url
		mu.Unlock()
		go func() {
			_, answer, err := post(at, admin, "events", `{"repo":"ana/shop","after":1000,"wait_s":0}`, nil)
			if err == nil {
				_, answer, err = post(at, admin, "events",
					fmt.Sprintf(`{"repo":"ana/shop","after":%d,"wait_s":25}`, refs.EventNo+1), nil)
			}
			answered <- fmt.Sprint(answer, err)
		}()
		time.Sleep(time.Second)
		began := time.Now()
		must(t, running.cmd.Process.Signal(syscall.SIGTERM))
		if status := running.wait(t); status.ExitStatus() != 0 {
			t.Error("stop:", status, running.logged())
		}
		if got := <-answered; !strings.Contains(got, `"events":[]`) || time.Since(began) > 15*time.Second {
			t.Error("the waiting call:", got, time.Since(began))
		}
		verify(t, in.config)
	})
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "f")
	must(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}
