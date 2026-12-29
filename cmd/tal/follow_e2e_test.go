package main

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	servers "github.com/this-is-not-engineering/talea/internal/server"
	"github.com/this-is-not-engineering/talea/internal/store"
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

	followCommands(t, in, server, env, admin)
	verify(t, in.config)
}

// followCommands drives tal follow. No forge that the program trusts exists, so
// the row of the mirror is written beside the question that follow_start asks
// first; the job of the server then refuses the address.
func followCommands(t *testing.T, in installation, server *process, env []string, admin string) {
	t.Helper()
	const inside = "https://127.0.0.1:1/team/app.git"
	follow := func(args ...string) (string, string, int) {
		return tal(t, env, "", "", append([]string{"follow"}, args...)...)
	}
	if _, errs, code := follow("start", "ana/app", "out", inside); code == 0 || !strings.Contains(errs, "address") {
		t.Errorf("mirror to an address inside: exit %d, %s", code, errs)
	}
	for _, args := range [][]string{{"run", "ana/app", "--overwrite", "main"}, {"start", "ana/app"}, {"sideways", "ana/app"}} {
		if _, _, code := follow(args...); code == 0 {
			t.Error("follow accepted", args)
		}
	}

	// A mirror of an empty repository asks the forge nothing.
	var made struct {
		ChangesetID string `json:"changeset_id"`
	}
	must200(t, server.url, admin, "changeset_create",
		`{"repo":"ana/app","parent_id":null,"message":"m","changes":[{"path":"a","text":"a"}]}`, &made)
	must200(t, server.url, admin, "ref_set", `{"repo":"ana/app","ref":"main","expect":null,"to":"`+made.ChangesetID+`"}`, nil)

	ctx := context.Background()
	cfg, err := servers.Load(in.config)
	must(t, err)
	d, err := db.Open(ctx, cfg.DSN())
	must(t, err)
	defer d.Close()
	var caller *access.Caller
	must(t, d.Retry(ctx, func() error {
		return d.Tx(ctx, func(tx *sql.Tx) (err error) {
			caller, err = access.Resolve(ctx, tx, access.Credential{Token: admin}, "mcp")
			return err
		})
	}))
	_, _, err = store.New(d, in.dataDir).FollowStart(ctx, caller,
		store.FollowStartInput{Repo: "ana/app", Direction: "out", URL: inside}, make([]byte, 32))
	must(t, err)

	deadline := time.Now().Add(20 * time.Second)
	for {
		out, errs, code := follow("get", "ana/app")
		if code != 0 {
			t.Fatal("follow get:", errs)
		}
		if strings.HasPrefix(out, "out "+inside+" stopped\n") && strings.Contains(out, `"reason":"address"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the mirror job did not refuse the address:", out)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if m := metricsOf(t, server); !strings.Contains(m, `tal_follows{direction="out",state="stopped"} 1`) {
		t.Error("no tal_follows:", m)
	}
	if out, errs, code := follow("switch", "ana/app", "out"); code == 0 || !strings.Contains(errs, "conflict") {
		t.Errorf("switch to the direction it has: exit %d, %s%s", code, out, errs)
	}
	for _, c := range []struct {
		args []string
		says string
	}{
		{[]string{"get", "ana/app", "--json"}, `"direction":"out"`},
		{[]string{"run", "ana/app"}, "asked\n"},
		{[]string{"stop", "ana/app"}, "stopped\n"},
	} {
		if out, errs, code := follow(c.args...); code != 0 || !strings.Contains(out, c.says) {
			t.Errorf("follow %v: exit %d, %s%s", c.args, code, out, errs)
		}
	}
}
