package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// checks.md, "Tests that prove it", 6: a push to the branch, a push to
// refs/for, ref_set and a new branch are refused with what is missing, and a
// stock git pushes once the check has passed.
func TestChecksAtEveryDoor(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		f := newForge(t, dsn)
		call := func(body, op string) (out map[string]any) {
			t.Helper()
			must200(t, f.p.url, f.admin, op, body, &out)
			return out
		}
		call(`{"repo":"ana/shop","ref":"refs/heads/main","check":"test"}`, "rule_set")
		call(`{"kind":"service","name":"ci","display":"CI"}`, "principal_create")
		call(`{"principal":"ci","in":"ana/shop","right":"check_report","pattern":"test"}`, "grant_set")
		runner := call(`{"for":"ci","label":"runner","seconds":600,
			"scope":[{"in":["ana/shop"],"rights":["check_report"],"checks":["test"]}]}`, "token_create")["token"].(string)

		main := f.refs()["refs/heads/main"]
		head := f.commit(f.work, "change", "a.txt", "2\n")
		f.refused(f.work, []string{"checks_missing", `main needs the check "test". It was not requested before; it is now.`,
			"Your commits are kept for 14 days."}, "origin", "HEAD:main")
		f.refused(f.work, []string{`main needs the check "test". It is requested.`}, "origin", "HEAD:main")

		log := filepath.Join(t.TempDir(), "log")
		must(t, os.WriteFile(log, []byte("\x1b[31mred\x1b[0m line\n"), 0o600))
		ok(t, []string{"TAL_SERVER=" + f.p.url, "TAL_TOKEN=" + runner}, "check", "set", "ana/shop", head, "test", "fail", "--output", log)
		var job struct {
			Job *struct{ Name string } `json:"job"`
		}
		// The log of a program reaches a terminal without its escape sequences.
		out, err := f.git(f.work, "push", "origin", "HEAD:refs/for/main")
		if err == nil || !strings.Contains(out, "It failed, and is requested again. Its log ends:") ||
			!strings.Contains(out, "red") || strings.Contains(out, "\x1b[31m") {
			t.Errorf("refs/for after a fail: %v\n%q", err, out)
		}
		must200(t, f.p.url, runner, "claim", `{"name":"test","minutes":5}`, &job)
		if job.Job == nil {
			t.Fatal("no job after a refused push")
		}

		status, answer, err := post(f.p.url, f.admin, "ref_set",
			`{"repo":"ana/shop","ref":"refs/heads/main","expect":"`+main+`","to":"`+head+`"}`, nil)
		must(t, err)
		if status != 409 || !strings.Contains(answer, "checks_missing") || !strings.Contains(answer, "then call ref_set again") {
			t.Errorf("ref_set: %d %s", status, answer)
		}
		call(`{"repo":"ana/shop","ref":"refs/heads/rel/*","check":"test"}`, "rule_set")
		f.refused(f.work, []string{"checks_missing", "rel/1 needs the check"}, "origin", "HEAD:refs/heads/rel/1")
		f.is("refs/heads/main", main)

		ok(t, []string{"TAL_SERVER=" + f.p.url, "TAL_TOKEN=" + runner}, "check", "set", "ana/shop", head, "test", "pass")
		f.push(f.work, "origin", "HEAD:main")
		f.is("refs/heads/main", head)
	})
}
