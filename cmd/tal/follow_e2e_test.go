package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// The real program refuses a follow of an address inside, and its hook answers
// 202 to any caller. A follow of a source that answers is in internal/gitcopy:
// the program trusts only the certificates of the machine.
func TestFollowEndToEnd(t *testing.T) {
	in := install(t, "sqlite")
	admin := strings.TrimSpace(ok(t, nil, "admin", "init", "--config", in.config, "--name", "ana"))
	server := serve(t, in.config)
	env := []string{"TAL_SERVER=" + server.url, "TAL_TOKEN=" + admin}

	_, errs, code := tal(t, env, "", "", "import", "--follow", "https://127.0.0.1:1/team/app.git", "ana/app")
	if code == 0 || !strings.Contains(errs, "address") {
		t.Errorf("follow of an address inside: exit %d, %s", code, errs)
	}
	var repo struct{ Mode string }
	must200(t, server.url, admin, "repo_get", `{"repo":"ana/app"}`, &repo)
	if repo.Mode != "normal" {
		t.Error("mode after a refused follow:", repo.Mode)
	}
	if status, answer, err := post(server.url, admin, "follow_get", `{"repo":"ana/app"}`, nil); err != nil || status != 404 {
		t.Error("follow_get:", status, answer, err)
	}
	res, err := http.Post(server.url+"/hooks/follow/no-such-token", "application/json", strings.NewReader(`{"ref":"x"}`))
	must(t, err)
	defer res.Body.Close()
	if body, err := io.ReadAll(res.Body); err != nil || res.StatusCode != http.StatusAccepted || len(body) != 0 {
		t.Error("hook:", res.Status, string(body), err)
	}
	if strings.Contains(server.logged(), "no-such-token") {
		t.Error("the log holds the token of the hook")
	}
	verify(t, in.config)
}
