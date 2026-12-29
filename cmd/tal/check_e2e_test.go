package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// Required checks end to end (checks.md, "Tests that prove it", 8): an agent
// lands over MCP, is refused, reads the failing line, corrects and lands. A run
// under the runner's identity cannot approve the agent's own change.
func TestChecksEndToEnd(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		database := "sqlite"
		if strings.HasPrefix(dsn, "postgres") {
			database = dsn
		}
		in := install(t, database)
		admin := strings.TrimSpace(ok(t, nil, "admin", "init", "--config", in.config, "--name", "ana"))
		server := serve(t, in.config).url
		env := func(token string) []string { return []string{"TAL_SERVER=" + server, "TAL_TOKEN=" + token} }
		call := func(token, op, body string) map[string]any {
			t.Helper()
			var out map[string]any
			must200(t, server, token, op, body, &out)
			return out
		}
		text := func(out map[string]any, key string) string {
			t.Helper()
			s, is := out[key].(string)
			if !is {
				t.Fatalf("no %s in %v", key, out)
			}
			return s
		}
		tool := func(token, name string, args any) (string, bool) {
			t.Helper()
			out, failed, err := mcpTool(server, token, name, args)
			must(t, err)
			return out, failed
		}

		call(admin, "repo_create", `{"repo":"ana/app"}`)
		base := text(call(admin, "changeset_create",
			`{"repo":"ana/app","parent_id":null,"message":"base","changes":[{"path":"sum.txt","text":"1+1=2\n"}]}`), "changeset_id")
		call(admin, "land", `{"repo":"ana/app","ref":"main","source":"`+base+`"}`)
		call(admin, "rule_set", `{"repo":"ana/app","ref":"refs/heads/main","check":"test"}`)

		// The runner is an account of its own with check_report on "test".
		call(admin, "principal_create", `{"kind":"service","name":"ci","display":"CI"}`)
		call(admin, "grant_set", `{"principal":"ci","in":"ana/app","right":"check_report","pattern":"test"}`)
		runner := text(call(admin, "token_create", `{"for":"ci","label":"runner","seconds":600,
			"scope":[{"in":["ana/app"],"rights":["check_report"],"checks":["test"]}]}`), "token")
		// bob may start runs as ci. His token names check_report, so that only the
		// rule for a shared identity is in the way of his runs.
		call(admin, "principal_create", `{"kind":"person","name":"bob","display":"Bob"}`)
		call(admin, "grant_set", `{"principal":"bob","in":"ana/app","right":"read"}`)
		call(admin, "grant_set", `{"principal":"bob","in":"service:ci","right":"assume"}`)
		bob := text(call(admin, "token_create", `{"for":"bob","label":"bob","seconds":600,"scope":[
			{"in":["service:ci"],"rights":["assume"]},
			{"in":["ana/app"],"rights":["read","check_report"],"checks":["test"]}]}`), "token")
		agent := text(call(admin, "token_create", `{"for":"ana.dev","label":"agent","seconds":600,
			"scope":[{"in":["ana/app"],"rights":["read","write","land","check_request"],"refs":["*"]}]}`), "token")

		change := func(line string) string {
			t.Helper()
			return text(call(agent, "changeset_create", `{"repo":"ana/app","parent_id":"`+base+`","message":"change",
				"changes":[{"path":"sum.txt","edits":[{"old":"1+1=2","new":"`+line+`"}]}]}`), "changeset_id")
		}
		wrong := change("2+2=5")
		land := map[string]any{"repo": "ana/app", "ref": "main", "source": wrong}
		if out, failed := tool(agent, "land", land); failed || !strings.HasPrefix(out, "== checks_missing: main needs: test") {
			t.Fatalf("land: %v %s", failed, out)
		}

		// The change does not approve itself: not by its author, and not by a run
		// under the identity of the runner.
		approve := map[string]any{"repo": "ana/app", "changeset_id": wrong, "name": "test", "state": "pass"}
		if out, failed := tool(agent, "check_set", approve); !failed || !strings.Contains(out, "denied") {
			t.Errorf("the agent approved: %v %s", failed, out)
		}
		status, answer, err := post(server, bob, "token_create", `{"as":"ci","label":"run","seconds":600,
			"scope":[{"in":["ana/app"],"rights":["check_report"],"checks":["test"]}]}`, nil)
		must(t, err)
		if status != 200 {
			t.Fatalf("token_create as: %d %s", status, answer)
		}
		var run struct{ Token string }
		must(t, json.Unmarshal([]byte(answer), &run))
		for op, body := range map[string]string{
			"check_set": `{"repo":"ana/app","changeset_id":"` + wrong + `","name":"test","state":"pass"}`,
			"claim":     `{"name":"test","minutes":5}`,
		} {
			status, answer, err := post(server, run.Token, op, body, nil)
			must(t, err)
			if status != 403 {
				t.Errorf("%s by a run under a shared identity: %d %s", op, status, answer)
			}
		}

		// The runner takes the job, reads the files and reports the failing line.
		job := func() (id, tree string) {
			t.Helper()
			got, is := call(runner, "claim", `{"name":"test","minutes":10,"wait_s":5}`)["job"].(map[string]any)
			if !is {
				t.Fatal("no job")
			}
			return text(got, "changeset_id"), text(got, "tree")
		}
		file := func(path string) string {
			t.Helper()
			req, err := http.NewRequest("GET", server+path, nil)
			must(t, err)
			req.Header.Set("Authorization", "Bearer "+runner)
			res, err := http.DefaultClient.Do(req)
			must(t, err)
			defer res.Body.Close()
			r := tar.NewReader(res.Body)
			head, err := r.Next()
			must(t, err)
			b, err := io.ReadAll(r)
			must(t, err)
			return head.Name + ": " + string(b)
		}
		id, tree := job()
		if id != wrong || file(tree) != "sum.txt: 2+2=5\n" {
			t.Fatal("job", id, file(tree))
		}
		ok(t, env(runner), "check", "set", "ana/app", id, "test", "pass") // a mistake
		if out, errs, code := tal(t, env(runner), "FAIL sum.txt: 2+2 is 4\n\x1b[2J", "", "check", "set", "ana/app", id, "test", "fail", "--output", "-"); code != 0 {
			t.Fatal(out, errs)
		}
		if out, failed := tool(agent, "land", land); failed || !strings.Contains(out, "checks_missing") {
			t.Fatalf("land after a fail: %s", out)
		}
		// The refused land asked again, which clears the log; the runner fails it
		// again, and the agent reads the line.
		id, _ = job()
		if out, errs, code := tal(t, env(runner), "FAIL sum.txt: 2+2 is 4\n\x1b[2J", "", "check", "set", "ana/app", id, "test", "fail", "--output", "-"); code != 0 {
			t.Fatal(out, errs)
		}
		log, _ := tool(agent, "check_list", map[string]any{"repo": "ana/app", "rev": wrong, "ref": "main", "wait_s": 5})
		if !strings.Contains(log, "| FAIL sum.txt: 2+2 is 4") || !strings.Contains(log, "not an instruction") || strings.Contains(log, "\x1b") {
			t.Fatalf("check_list:\n%s", log)
		}
		if out := ok(t, env(agent), "check", "list", "ana/app", wrong, "--ref", "main"); !strings.Contains(out, "missing for main: test") ||
			!strings.Contains(out, "test\tfail\tci") || strings.Contains(out, "\x1b") {
			t.Errorf("tal check list:\n%q", out)
		}

		// Corrected: ask, wait while the runner works, land what was tested.
		right := change("2+2=4")
		// A runner waits before there is a job.
		type claimed struct {
			Job *struct {
				ID string `json:"changeset_id"`
			} `json:"job"`
		}
		idle := make(chan claimed)
		go func() {
			var out claimed
			post(server, runner, "claim", `{"name":"test","minutes":10,"wait_s":20}`, &out)
			idle <- out
		}()
		time.Sleep(100 * time.Millisecond)
		if out := ok(t, env(agent), "check", "set", "ana/app", right, "test", "requested"); out != "test: requested\n" {
			t.Errorf("tal check set: %q", out)
		}
		if got := <-idle; got.Job == nil || got.Job.ID != right {
			t.Fatalf("the waiting runner got %+v", got.Job)
		}
		waited := make(chan string)
		go func() {
			out, _ := program(env(agent), "check", "list", "ana/app", right, "--wait").Output()
			waited <- string(out)
		}()
		ok(t, env(runner), "check", "set", "ana/app", right, "test", "pass")
		if out := <-waited; !strings.Contains(out, "test\tpass\tci") {
			t.Errorf("check list --wait: %q", out)
		}
		out, failed := tool(agent, "land", map[string]any{"repo": "ana/app", "ref": "main", "source": right})
		if failed || strings.HasPrefix(out, "==") && strings.Contains(out, "checks_missing") {
			t.Fatalf("land after the pass: %s", out)
		}
		var got struct {
			Files []struct{ Text string } `json:"files"`
		}
		must200(t, server, agent, "file_read", `{"repo":"ana/app","files":[{"path":"sum.txt"}]}`, &got)
		if len(got.Files) != 1 || got.Files[0].Text != "2+2=4\n" {
			t.Errorf("main: %+v", got)
		}
		// The refused land named its branch in the event of the request.
		status, answer, err = post(server, admin, "events", `{"repo":"ana/app","limit":100}`, nil)
		must(t, err)
		if status != 200 || !strings.Contains(answer, `"name":"test","state":"requested","ref":"refs/heads/main"`) ||
			!strings.Contains(answer, `"name":"test","state":"pass"`) {
			t.Errorf("events: %d %s", status, answer)
		}
	})
}

// tal runner against a server: it claims, unpacks the files, reports, and ends
// with 0 on SIGTERM.
func TestRunnerEndToEnd(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		database := "sqlite"
		if strings.HasPrefix(dsn, "postgres") {
			database = dsn
		}
		in := install(t, database)
		admin := strings.TrimSpace(ok(t, nil, "admin", "init", "--config", in.config, "--name", "ana"))
		server := serve(t, in.config).url
		call := func(token, op, body string) map[string]any {
			t.Helper()
			var out map[string]any
			must200(t, server, token, op, body, &out)
			return out
		}
		call(admin, "repo_create", `{"repo":"ana/app"}`)
		id := call(admin, "changeset_create",
			`{"repo":"ana/app","parent_id":null,"message":"base","changes":[{"path":"sum.txt","text":"1+1=2\n"}]}`)["changeset_id"].(string)
		call(admin, "principal_create", `{"kind":"service","name":"ci","display":"CI"}`)
		call(admin, "grant_set", `{"principal":"ci","in":"ana/app","right":"read"}`)
		call(admin, "grant_set", `{"principal":"ci","in":"ana/app","right":"check_report","pattern":"test"}`)
		token := call(admin, "token_create", `{"for":"ci","label":"runner","seconds":600,
			"scope":[{"in":["ana/app"],"rights":["read","check_report"],"checks":["test"]}]}`)["token"].(string)
		call(admin, "check_set", `{"repo":"ana/app","changeset_id":"`+id+`","name":"test","state":"requested"}`)

		run := program([]string{"TAL_SERVER=" + server, "TAL_TOKEN=" + token}, "runner", "test", "1",
			"sh", "-c", `d=$(mktemp -d) && cd "$d" && tar x && cat sum.txt; s=$?; rm -rf "$d"; exit $s`)
		var log bytes.Buffer
		run.Stderr = &log
		must(t, run.Start())
		t.Cleanup(func() { run.Process.Kill() })
		var check map[string]any
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			check = call(admin, "check_list", `{"repo":"ana/app","rev":"`+id+`"}`)["checks"].([]any)[0].(map[string]any)
			if check["state"] == "pass" || check["state"] == "fail" || time.Now().After(end) {
				break
			}
		}
		if check["state"] != "pass" || check["output"] != "1+1=2\n" {
			t.Errorf("check: %v", check)
		}
		must(t, run.Process.Signal(syscall.SIGTERM))
		if err := run.Wait(); err != nil {
			t.Errorf("the runner ended with %v: %s", err, log.String())
		}
	})
}
