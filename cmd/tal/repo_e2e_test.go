package main

import (
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func TestRepoCommandsEndToEnd(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		database := "sqlite"
		if strings.HasPrefix(dsn, "postgres") {
			database = dsn
		}
		in := install(t, database)
		admin := strings.TrimSpace(ok(t, nil, "admin", "init", "--config", in.config, "--name", "ana"))
		server := serve(t, in.config)
		env := []string{"TAL_SERVER=" + server.url, "TAL_TOKEN=" + admin}
		if got := ok(t, env, "repo", "create", "ana/app"); !strings.Contains(got, "git clone "+server.url+"/ana/app.git") {
			t.Error("repo create:", got)
		}
		ok(t, env, "principal", "create", "group", "team")
		ok(t, env, "principal", "create", "service", "ana.release")
		ok(t, env, "grant", "set", "ana.release", "--in", "ana/app", "--right", "land", "--ref", "refs/heads/release/*")
		ok(t, env, "grant", "set", "ana", "--in", "service:ana.release", "--right", "assume")
		got := ok(t, env, "agent", "token", "claude", "--in", "ana/app", "--right", "write", "--right", "land",
			"--ref", "refs/heads/agent/*", "--path", "docs", "--hours", "2", "--label", "run 812")
		// The token works and is no more than the list.
		run := []string{"TAL_SERVER=" + server.url, "TAL_TOKEN=" + strings.TrimSpace(got)}
		if _, _, code := tal(t, run, "", "", "repo", "delete", "ana/app"); code != 1 {
			t.Error("the run deleted the repository: code", code)
		}
		// The list of the first token does not name assume.
		_, errs, code := tal(t, env, "", "", "agent", "token", "--as", "ana.release", "--in", "ana/app",
			"--right", "land", "--ref", "refs/heads/release/*")
		if code != 1 || !strings.Contains(errs, "assume on service:ana.release") {
			t.Error("--as:", code, errs)
		}
		for _, args := range [][]string{
			{"agent", "token", "--in", "ana/app", "--right", "read"},
			{"agent", "token", "claude", "--right", "read"},
			{"grant", "set", "ana", "--right", "read"},
			{"grant", "set", "ana", "--in", "ana/app", "--right", "read", "--expires", "tomorrow"},
		} {
			if _, _, code := tal(t, env, "", "", args...); code != 2 {
				t.Errorf("%v: code %d", args, code)
			}
		}

		for _, step := range []struct {
			want string
			args []string
		}{
			{"The old name ana/app works no more", []string{"repo", "rename", "ana/app", "ana/site"}},
			{"ana/site private archived refs/heads/trunk", []string{"repo", "set", "ana/site", "--default-branch", "refs/heads/trunk", "--archive"}},
			{"ana/site private normal", []string{"repo", "set", "ana/site", "--unarchive"}},
			{"ana/copy private normal", []string{"repo", "fork", "ana/site", "ana/copy"}},
			{"brings it back until", []string{"repo", "delete", "ana/site"}},
			{"ana/site private normal", []string{"repo", "restore", "ana/site"}},
			{"", []string{"member", "set", "team", "ana"}},
			{"", []string{"member", "set", "team", "ana", "--remove"}},
		} {
			if got := ok(t, env, step.args...); !strings.Contains(got, step.want) {
				t.Errorf("%v: %q, want %q", step.args, got, step.want)
			}
		}
		// ana/copy shares the objects of ana/site.
		if _, errs, code := tal(t, env, "", "", "repo", "set", "ana/site", "--public"); code == 0 || !strings.Contains(errs, `"forks"`) {
			t.Error("without --confirm-forks:", code, errs)
		}
		var fork struct {
			ID string `json:"repo_id"`
		}
		must200(t, server.url, admin, "repo_get", `{"repo":"ana/copy"}`, &fork)
		got = ok(t, env, "repo", "set", "ana/site", "--public", "--confirm-forks", fork.ID)
		if !strings.Contains(got, "pool of its own") {
			t.Error("--public:", got)
		}
		// The job of the server ends the split.
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			var repo struct {
				Visibility string `json:"visibility"`
			}
			must200(t, server.url, admin, "repo_get", `{"repo":"ana/site"}`, &repo)
			if repo.Visibility == "public" {
				break
			}
			if time.Now().After(end) {
				t.Fatal("the split did not end")
			}
		}
		if _, _, code := tal(t, env, "", "", "repo", "set", "ana/site", "--archive", "--unarchive"); code != 2 {
			t.Error("both flags: code", code)
		}
	})
}
