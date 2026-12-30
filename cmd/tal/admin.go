package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// The commands that access.md and events.md name: a repository, an account, a
// grant and the token of a run.

func repoCreate(ctx context.Context, args []string) error {
	f := newCommand("repo create")
	public, branch := f.Bool("public", false, ""), f.String("default-branch", "", "")
	if err := f.parse(args, 1, 1); err != nil {
		return err
	}
	in := store.RepoCreateInput{Repo: f.arg(0), DefaultBranch: *branch}
	if *public {
		in.Visibility = "public"
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	var out store.Repository
	if _, err := c.call(ctx, "repo_create", in, &out); err != nil {
		return err
	}
	url := c.Server() + "/" + out.Repo + ".git"
	_, err = fmt.Printf(`%s %s %s

To begin, clone the empty repository:
  git clone %s
or push a new one:
  git init --object-format=sha1
  git remote add origin %s
  git push origin HEAD:%s
`, out.Repo, out.Visibility, out.DefaultBranch, url, url, out.DefaultBranch)
	return err
}

func principalCreate(ctx context.Context, args []string) error {
	f := newCommand("principal create")
	display := f.String("display", "", "")
	if err := f.parse(args, 2, 2); err != nil {
		return err
	}
	var out access.Account
	return send(ctx, "principal_create", access.PrincipalCreateInput{Kind: f.arg(0), Name: f.arg(1), Display: *display}, &out)
}

func grantSet(ctx context.Context, args []string) error {
	f := newCommand("grant set")
	in, right := f.String("in", "", ""), f.String("right", "", "")
	ref, check := f.String("ref", "", ""), f.String("check", "", "")
	expires, remove := f.String("expires", "", ""), f.Bool("remove", false, "")
	if err := f.parse(args, 1, 1); err != nil {
		return err
	}
	if *in == "" || *right == "" || *ref != "" && *check != "" {
		return fmt.Errorf("%w: grant set wants --in, --right and at most one of --ref and --check", errUsage)
	}
	set := access.GrantSetInput{Principal: f.arg(0), In: *in, Right: *right, Pattern: *ref + *check, Remove: *remove}
	if *expires != "" {
		t, err := time.Parse(time.RFC3339, *expires)
		if err != nil {
			return fmt.Errorf("%w: --expires is a time as in 2030-01-02T15:04:05Z", errUsage)
		}
		set.Expires = &t
	}
	var out access.Grant
	return send(ctx, "grant_set", set, &out)
}

// agentToken is token_create for an agent of the caller, or as a service.
func agentToken(ctx context.Context, args []string) error {
	f := newCommand("agent token")
	var scope access.ScopeItem
	list := func(name string, to *[]string) {
		f.Func(name, "", func(v string) error { *to = append(*to, v); return nil })
	}
	list("in", &scope.In)
	list("right", &scope.Rights)
	list("ref", &scope.Refs)
	list("path", &scope.Paths)
	list("check", &scope.Checks)
	as, label := f.String("as", "", ""), f.String("label", "", "")
	hours := f.Int64("hours", 0, "")
	if err := f.parse(args, 0, 1); err != nil {
		return err
	}
	switch {
	case (f.arg(0) == "") == (*as == ""):
		return fmt.Errorf("%w: agent token wants a name of an agent or --as <service>", errUsage)
	case len(scope.In) == 0 || len(scope.Rights) == 0:
		return fmt.Errorf("%w: agent token wants --in and --right", errUsage)
	case *hours < 0 || *hours > 24*366:
		return fmt.Errorf("%w: --hours", errUsage)
	}
	in := access.TokenCreateInput{As: *as, Scope: []access.ScopeItem{scope}, Label: *label, Seconds: *hours * 3600}
	c, err := newClient()
	if err != nil {
		return err
	}
	if name := f.arg(0); name != "" {
		var me struct {
			Account string `json:"account"`
		}
		if _, err := c.call(ctx, "whoami", access.WhoamiInput{}, &me); err != nil {
			return err
		}
		// "claude" is the agent ana.claude; a full name is taken as it is.
		if in.For = name; !strings.Contains(name, ".") {
			in.For = me.Account + "." + name
		}
	}
	var out struct {
		Token     string `json:"token"`
		Account   string `json:"account"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if _, err := c.call(ctx, "token_create", in, &out); err != nil {
		return err
	}
	// The token alone on stdout, so that a script can take it.
	fmt.Fprintf(os.Stderr, "The token of %s, valid until %s and shown this once:\n", out.Account,
		time.UnixMicro(out.ExpiresAt).UTC().Format("2006-01-02 15:04 UTC"))
	_, err = fmt.Println(out.Token)
	return err
}
