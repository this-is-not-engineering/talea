package main

// Push over HTTPS with the stock git client, against the real program
// (git-side.md, "Tests that prove it").

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/server"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// forge is one server with ana/shop, whose main has a.txt and src/b.txt.
type forge struct {
	t     *testing.T
	in    installation
	dsn   string
	p     *process
	admin string
	work  string // a clone of ana/shop by ana

	cut    atomic.Bool // the next download of a large file is cut
	ranges sync.Map    // the Range fields of the downloads
}

func newForge(t *testing.T, dsn string) *forge {
	database := "sqlite"
	if strings.HasPrefix(dsn, "postgres") {
		database = dsn
	}
	f := &forge{t: t, in: install(t, database), dsn: database}
	f.admin = strings.TrimSpace(ok(t, nil, "admin", "init", "--config", f.in.config, "--name", "ana"))
	f.start()
	must200(t, f.p.url, f.admin, "repo_create", `{"repo":"ana/shop"}`, nil)
	f.work = f.clone(f.admin, "ana/shop")
	f.commit(f.work, "start", "a.txt", "a\n", "src/b.txt", "b\n")
	f.push(f.work, "origin", "HEAD:main")
	return f
}

func (f *forge) start(env ...string) { f.p = serve(f.t, f.in.config, env...) }

func (f *forge) url(token, repo string) string {
	u, err := url.Parse(f.p.url)
	must(f.t, err)
	u.User = url.UserPassword("x", token)
	u.Path = "/" + repo + ".git"
	return u.String()
}

// git runs a stock git and gives what it wrote, on both streams.
func (f *forge) git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.t.TempDir(), "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Tal Test", "GIT_AUTHOR_EMAIL=test@tal.invalid",
		"GIT_COMMITTER_NAME=Tal Test", "GIT_COMMITTER_EMAIL=test@tal.invalid"}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// push must succeed; refused must fail, and say each of want.
func (f *forge) push(dir string, args ...string) string {
	f.t.Helper()
	out, err := f.git(dir, append([]string{"push"}, args...)...)
	if err != nil {
		f.t.Fatalf("git push %s: %v\n%s\nserver:\n%s", strings.Join(args, " "), err, out, f.p.logged())
	}
	return out
}

func (f *forge) refused(dir string, want []string, args ...string) {
	f.t.Helper()
	out, err := f.git(dir, append([]string{"push"}, args...)...)
	if err == nil {
		f.t.Errorf("git push %s was taken:\n%s", strings.Join(args, " "), out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			f.t.Errorf("git push %s does not say %q:\n%s\nserver:\n%s", strings.Join(args, " "), w, out, f.p.logged())
		}
	}
}

func (f *forge) clone(token, repo string) string {
	f.t.Helper()
	dir := filepath.Join(f.t.TempDir(), "clone")
	taltest.Git(f.t, f.t.TempDir(), "clone", "--quiet", f.url(token, repo), dir)
	return dir
}

// commit writes pairs of path and content and commits them.
func (f *forge) commit(dir, message string, pairs ...string) string {
	f.t.Helper()
	for i := 0; i < len(pairs); i += 2 {
		path := filepath.Join(dir, pairs[i])
		must(f.t, os.MkdirAll(filepath.Dir(path), 0o755))
		must(f.t, os.WriteFile(path, []byte(pairs[i+1]), 0o644))
	}
	taltest.Git(f.t, dir, "add", "-A")
	taltest.Git(f.t, dir, "commit", "--quiet", "--allow-empty", "-m", message)
	return f.head(dir, "HEAD")
}

func (f *forge) head(dir, rev string) string {
	f.t.Helper()
	return strings.TrimSpace(taltest.Git(f.t, dir, "rev-parse", rev))
}

// refs is what a fetch sees now.
func (f *forge) refs() map[string]string {
	f.t.Helper()
	out := map[string]string{}
	for line := range strings.Lines(taltest.Git(f.t, f.t.TempDir(), "ls-remote", "--refs", f.url(f.admin, "ana/shop"))) {
		id, name, _ := strings.Cut(strings.TrimSpace(line), "\t")
		out[name] = id
	}
	return out
}

func (f *forge) is(ref, id string) {
	f.t.Helper()
	if got := f.refs()[ref]; got != id {
		f.t.Errorf("%s is %q, want %q", ref, got, id)
	}
}

// agent makes an agent of ana with a token of this scope. It has the rights of
// ana, as far as the scope goes.
func (f *forge) agent(name, scope string) string {
	f.t.Helper()
	must200(f.t, f.p.url, f.admin, "principal_create", fmt.Sprintf(`{"kind":"agent","name":%q,"display":"Agent"}`, name), nil)
	var token struct{ Token string }
	must200(f.t, f.p.url, f.admin, "token_create", fmt.Sprintf(`{"for":%q,"label":"run","seconds":3600,"scope":[%s]}`, name, scope), &token)
	return token.Token
}

const agentScope = `{"in":["ana/shop"],"rights":["read","write","land"],"refs":["refs/heads/*","refs/tags/*"]}`

func databases(t *testing.T, run func(t *testing.T, f *forge)) {
	taltest.EachDB(t, func(t *testing.T, dsn string) { run(t, newForge(t, dsn)) })
}

func TestPushEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		main := f.head(f.work, "HEAD")
		f.is("refs/heads/main", main)

		// A new branch, a fast-forward, a forced push and a refused one.
		f.push(f.work, "origin", "HEAD:feature")
		one := f.commit(f.work, "one", "c.txt", "1\n")
		f.push(f.work, "origin", "HEAD:feature")
		f.is("refs/heads/feature", one)
		taltest.Git(t, f.work, "commit", "--quiet", "--amend", "-m", "one again")
		again := f.head(f.work, "HEAD")
		f.refused(f.work, []string{"[rejected]"}, "origin", "HEAD:feature")
		f.is("refs/heads/feature", one)
		f.push(f.work, "--force", "origin", "HEAD:feature")
		f.is("refs/heads/feature", again)

		// A protected branch: no force, no delete; a fast-forward is fine.
		f.push(f.work, "origin", "HEAD:main")
		must200(t, f.p.url, f.admin, "rule_set", `{"repo":"ana/shop","ref":"refs/heads/main","protect":true}`, nil)
		must200(t, f.p.url, f.admin, "rule_set", `{"repo":"ana/shop","ref":"refs/heads/feature","protect":true}`, nil)
		taltest.Git(t, f.work, "reset", "--quiet", "--hard", "HEAD~1")
		f.commit(f.work, "aside", "d.txt", "d\n")
		f.refused(f.work, []string{"protected branch: no force push"}, "--force", "origin", "HEAD:main")
		f.refused(f.work, []string{"the default branch cannot be deleted"}, "origin", ":main")
		f.refused(f.work, []string{"protected branch: it cannot be deleted"}, "origin", ":feature")
		f.is("refs/heads/main", again)

		// Delete, and names that are not taken. The rest of such a push goes on.
		f.push(f.work, "origin", "HEAD:gone")
		f.push(f.work, "origin", ":gone")
		f.is("refs/heads/gone", "")
		tip := f.head(f.work, "HEAD")
		f.refused(f.work, []string{"only branches, tags and refs/for/<branch> can be pushed"}, "origin", "HEAD:refs/notes/x", "HEAD:side")
		f.is("refs/heads/side", tip)

		// Tags: lightweight, annotated, never moved, of a commit only.
		taltest.Git(t, f.work, "tag", "v1")
		taltest.Git(t, f.work, "tag", "-a", "-m", "two", "v2")
		f.push(f.work, "origin", "v1", "v2")
		f.is("refs/tags/v1", tip)
		f.is("refs/tags/v2", f.head(f.work, "v2"))
		f.commit(f.work, "later", "e.txt", "e\n")
		taltest.Git(t, f.work, "tag", "--force", "v1")
		f.refused(f.work, []string{"a tag is never moved"}, "--force", "origin", "v1")
		f.refused(f.work, []string{"a tag must lead to a commit"}, "origin", f.head(f.work, "HEAD:a.txt")+":refs/tags/blob")
		f.refused(f.work, []string{"a branch cannot point to a tag object"}, "origin", "refs/tags/v2:refs/heads/tagged")
		f.push(f.work, "origin", ":refs/tags/v2")
		f.is("refs/tags/v2", "")

		// Several refs with one refused: each for itself, or all in one.
		before := f.refs()
		later := f.head(f.work, "HEAD")
		f.refused(f.work, []string{"atomic push: refs/heads/main was refused", "protected branch: no force push"},
			"--atomic", "--force", "origin", "HEAD:main", "HEAD:side", "HEAD:new")
		if got := f.refs(); fmt.Sprint(got) != fmt.Sprint(before) {
			t.Errorf("an atomic push that was refused moved refs: %v, were %v", got, before)
		}
		f.refused(f.work, []string{"atomic push:"}, "--atomic", "origin", "HEAD:new", "HEAD:refs/changes/1/1")
		f.is("refs/heads/new", "")
		f.refused(f.work, []string{"protected branch: no force push"}, "--force", "origin", "HEAD:main", "HEAD:side", "HEAD:new")
		f.is("refs/heads/side", later)
		f.is("refs/heads/new", later)
		f.is("refs/heads/main", again)

		// A push that only deletes, and a new branch on an existing commit.
		f.push(f.work, "--atomic", "origin", ":side", ":new")
		f.push(f.work, "origin", "origin/main:refs/heads/same")
		f.is("refs/heads/same", again)

		// The clone of somebody else has everything, and git finds no fault.
		taltest.Git(t, f.clone(f.admin, "ana/shop"), "fsck", "--full", "--strict")
		verify(t, f.in.config)
	})
}

func TestPushRightsEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		main := f.head(f.work, "HEAD")

		// The committer of a new commit is the account that pushes.
		bot := f.agent("ana.bot", agentScope)
		dir := f.clone(bot, "ana/shop")
		f.commit(dir, "by the bot", "bot.txt", "1\n")
		f.refused(dir, []string{"has the committer test@tal.invalid, which is not an address of ana.bot.",
			"git config user.email"}, "origin", "HEAD:main")
		f.is("refs/heads/main", main)
		// For an agent, the addresses of its owner count as well.
		must200(t, f.p.url, f.admin, "email_set", `{"principal":"ana","email":"test@tal.invalid","primary":true,"remove":false}`, nil)
		f.push(dir, "origin", "HEAD:main")
		main = f.head(dir, "HEAD")

		// A path of the token.
		docs := f.agent("ana.docs", `{"in":["ana/shop"],"rights":["read","write","land"],"refs":["refs/heads/*"],"paths":["docs"]}`)
		dir = f.clone(docs, "ana/shop")
		f.commit(dir, "outside", "src/b.txt", "changed\n")
		f.refused(dir, []string{"Your token may not change src/b.txt. It allows: docs."}, "origin", "HEAD:outside")
		taltest.Git(t, dir, "reset", "--quiet", "--hard", "origin/main")
		f.commit(dir, "inside", "docs/x.md", "x\n")
		f.push(dir, "origin", "HEAD:main")
		main = f.head(dir, "HEAD")

		// A path rule of a protected branch.
		must200(t, f.p.url, f.admin, "rule_set", `{"repo":"ana/shop","ref":"refs/heads/main","protect":true}`, nil)
		must200(t, f.p.url, f.admin, "principal_create", `{"kind":"person","name":"eve","display":"Eve"}`, nil)
		must200(t, f.p.url, f.admin, "rule_set", `{"repo":"ana/shop","ref":"refs/heads/main","path":"src","principal":"eve"}`, nil)
		dir = f.clone(bot, "ana/shop")
		f.commit(dir, "src", "src/b.txt", "by the bot\n")
		f.refused(dir, []string{"denied: src/b.txt on main needs one of: eve"}, "origin", "HEAD:main")
		f.refused(dir, []string{"denied: src/b.txt on main needs one of: eve"}, "origin", "HEAD:refs/for/main")
		f.push(dir, "origin", "HEAD:topic")
		f.is("refs/heads/main", main)

		// No right on the branch, no write at all, no login.
		narrow := f.agent("ana.narrow", `{"in":["ana/shop"],"rights":["read","write","land"],"refs":["refs/heads/agent/*"]}`)
		dir = f.clone(narrow, "ana/shop")
		f.commit(dir, "narrow", "n.txt", "n\n")
		f.refused(dir, []string{"denied: you have no right to land on main"}, "origin", "HEAD:main")
		f.push(dir, "origin", "HEAD:agent/n")
		// The other rows of "What a person sees" (git-side.md). bot has no
		// repo_admin; main has no required check yet.
		dir = f.clone(bot, "ana/shop")
		taltest.Git(t, dir, "tag", "v1")
		f.push(dir, "origin", "v1")
		f.refused(dir, []string{"denied: only repo_admin deletes a tag"}, "origin", ":v1")
		f.commit(dir, "side", "side.txt", "s\n")
		taltest.Git(t, dir, "checkout", "--quiet", "-b", "merge", "origin/main~1")
		taltest.Git(t, dir, "merge", "--quiet", "--no-edit", "--no-ff", "main")
		f.refused(dir, []string{"protected branch: your merge hides its history"}, "origin", "HEAD:main")
		must200(t, f.p.url, f.admin, "rule_set", `{"repo":"ana/shop","ref":"refs/heads/main","check":"test"}`, nil)
		taltest.Git(t, dir, "checkout", "--quiet", "--detach", "origin/main")
		f.commit(dir, "unchecked", "u.txt", "u\n")
		f.refused(dir, []string{"checks_missing"}, "origin", "HEAD:main")
		f.refused(dir, []string{"checks_missing"}, "origin", "HEAD:refs/for/main")
		f.is("refs/heads/main", main)

		reader := f.agent("ana.reader", `{"in":["ana/shop"],"rights":["read"]}`)
		dir = f.clone(reader, "ana/shop")
		f.commit(dir, "no", "no.txt", "no\n")
		f.refused(dir, []string{"denied: you may read ana/shop, but not push to it"}, "origin", "HEAD:no")
		f.refused(dir, []string{"terminal prompts disabled"}, strings.Replace(f.url(reader, "ana/shop"), "x:"+reader+"@", "", 1), "HEAD:no")
		verify(t, f.in.config)
	})
}

func TestPushForBranchEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		other := f.clone(f.admin, "ana/shop")

		// On the tip: the ids stay, and git moves origin/main.
		one := f.commit(f.work, "one", "one.txt", "1\n")
		out := f.push(f.work, "origin", "HEAD:refs/for/main")
		f.is("refs/heads/main", one)
		if f.head(f.work, "origin/main") != one || strings.Contains(out, "rebased") {
			t.Errorf("origin/main did not follow:\n%s", out)
		}
		// Behind: rebased, and the person is told.
		f.commit(other, "two", "two.txt", "2\n")
		out = f.push(other, "origin", "HEAD:refs/for/main")
		if !strings.Contains(out, "Landed on main as ") || !strings.Contains(out, "git pull --rebase") || strings.Contains(out, "error:") {
			t.Errorf("a rebased land:\n%s", out)
		}
		taltest.Git(t, other, "pull", "--quiet", "--rebase")
		f.is("refs/heads/main", f.head(other, "origin/main"))
		// A conflict names the path.
		f.commit(f.work, "mine", "two.txt", "mine\n")
		f.refused(f.work, []string{"conflict: two.txt changed on main too"}, "origin", "HEAD:refs/for/main")
		f.refused(f.work, []string{"refs/for cannot create one"}, "origin", "HEAD:refs/for/nowhere")

		// A merge in the chain, behind the tip: the server merges it in.
		merger := f.clone(f.admin, "ana/shop")
		f.commit(merger, "side", "side.txt", "s\n")
		taltest.Git(t, merger, "checkout", "--quiet", "-b", "feature", "HEAD~1")
		f.commit(merger, "feature", "feature.txt", "f\n")
		taltest.Git(t, merger, "merge", "--quiet", "--no-ff", "-m", "both", "main")
		pushed := f.head(merger, "HEAD")
		taltest.Git(t, other, "pull", "--quiet", "--rebase")
		f.commit(other, "later", "later.txt", "l\n")
		f.push(other, "origin", "HEAD:refs/for/main")
		out = f.push(merger, "origin", "HEAD:refs/for/main")
		if !strings.Contains(out, ", merged.") || strings.Contains(out, "error:") {
			t.Errorf("a merged land:\n%s", out)
		}
		// The same push once more: nothing lands, and the ids did not change.
		out = f.push(merger, "origin", "HEAD:refs/for/main")
		if !strings.Contains(out, ", merged.") || strings.Contains(out, "rebased") {
			t.Errorf("a merged land, again:\n%s", out)
		}
		taltest.Git(t, merger, "fetch", "--quiet")
		if f.head(merger, "origin/main^2") != pushed {
			t.Errorf("the second parent is %s, pushed %s", f.head(merger, "origin/main^2"), pushed)
		}

		// A refused push stays as a change; the amended commit is its next
		// version, by the trailer.
		taltest.Git(t, other, "pull", "--quiet", "--rebase")
		f.commit(other, "ours", "clash.txt", "ours\n")
		f.push(other, "origin", "HEAD:refs/for/main")
		f.commit(merger, "theirs\n\nChange-Id: Ie2e", "clash.txt", "theirs\n")
		for _, subject := range []string{"theirs", "theirs, said better"} {
			taltest.Git(t, merger, "commit", "--quiet", "--amend", "-m", subject+"\n\nChange-Id: Ie2e")
			f.refused(merger, []string{"conflict"}, "origin", "HEAD:refs/for/main")
		}
		var open struct {
			Changes []struct {
				ID    string `json:"change_id"`
				Label string
			}
		}
		must200(t, f.p.url, f.admin, "change_list", `{"repo":"ana/shop"}`, &open)
		var got struct {
			Target   string
			Versions []struct{ Version int }
		}
		for _, c := range open.Changes {
			if c.Label == "Ie2e" {
				must200(t, f.p.url, f.admin, "change_get", fmt.Sprintf(`{"repo":"ana/shop","change_id":%q}`, c.ID), &got)
			}
		}
		if got.Target != "refs/heads/main" || len(got.Versions) != 2 {
			t.Errorf("the change of the trailer: %+v of %+v", got, open)
		}
		// Its drafts are fetched by name and listed nowhere.
		for _, c := range open.Changes {
			if c.Label != "Ie2e" {
				continue
			}
			taltest.Git(t, other, "fetch", "--quiet", "origin", "refs/changes/"+c.ID+"/2")
			if got := f.head(other, "FETCH_HEAD"); got != f.head(merger, "HEAD") {
				t.Errorf("fetched %s, pushed %s", got, f.head(merger, "HEAD"))
			}
			taltest.Git(t, other, "fetch", "--quiet", "origin", "refs/changes/"+c.ID+"/*:refs/remotes/named/*")
			if got := f.head(other, "named/2"); got != f.head(merger, "HEAD") {
				t.Errorf("named/2 is %s", got)
			}
			f.head(other, "named/1")
			// Any read token does, and no token does not.
			reader := f.clone(f.agent("ana.fetcher", `{"in":["ana/shop"],"rights":["read"]}`), "ana/shop")
			taltest.Git(t, reader, "fetch", "--quiet", "origin", "refs/changes/"+c.ID+"/1")
			bare := strings.Replace(f.url(f.admin, "ana/shop"), "x:"+f.admin+"@", "", 1)
			if out, err := f.git(reader, "fetch", bare, "refs/changes/"+c.ID+"/1"); err == nil || !strings.Contains(out, "terminal prompts disabled") {
				t.Errorf("a fetch without a token: %v\n%s", err, out)
			}
		}
		for _, ask := range [][]string{{"ls-remote", "origin"}, {"ls-remote", "origin", "refs/changes/*"}} {
			if out := taltest.Git(t, other, ask...); strings.Contains(out, "refs/changes") {
				t.Errorf("%v lists a draft:\n%s", ask, out)
			}
		}
		// A mirror of the clone asks to delete nothing.
		mirror := filepath.Join(t.TempDir(), "mirror.git")
		taltest.Git(t, t.TempDir(), "clone", "--quiet", "--bare", f.url(f.admin, "ana/shop"), mirror)
		if out := f.push(mirror, "--mirror"); !strings.Contains(out, "Everything up-to-date") {
			t.Errorf("push --mirror:\n%s", out)
		}

		// A change-id header names the change through an amend, not through a
		// rebase of git, which drops it.
		named := f.clone(f.admin, "ana/shop")
		taltest.Git(t, named, "reset", "--quiet", "--hard", "HEAD~1")
		f.commit(named, "header", "clash.txt", "header\n")
		raw := taltest.Git(t, named, "cat-file", "commit", "HEAD")
		file := filepath.Join(t.TempDir(), "commit")
		must(t, os.WriteFile(file, []byte(strings.Replace(raw, "\n\n", "\nchange-id zzheader\n\n", 1)), 0o600))
		taltest.Git(t, named, "reset", "--quiet", "--hard",
			strings.TrimSpace(taltest.Git(t, named, "hash-object", "-t", "commit", "-w", file)))
		versions := func() (header, all int) {
			must200(t, f.p.url, f.admin, "change_list", `{"repo":"ana/shop"}`, &open)
			for _, c := range open.Changes {
				if c.Label == "zzheader" {
					must200(t, f.p.url, f.admin, "change_get", fmt.Sprintf(`{"repo":"ana/shop","change_id":%q}`, c.ID), &got)
					header = len(got.Versions)
				}
			}
			return header, len(open.Changes)
		}
		f.refused(named, []string{"conflict"}, "origin", "HEAD:refs/for/main")
		_, before := versions()
		taltest.Git(t, named, "commit", "--quiet", "--amend", "-m", "header, amended")
		f.refused(named, []string{"conflict"}, "origin", "HEAD:refs/for/main")
		if header, all := versions(); header != 2 || all != before {
			t.Errorf("after an amend: %d versions, %d changes, %d before", header, all, before)
		}
		taltest.Git(t, named, "rebase", "--quiet", "--force-rebase", "HEAD~1")
		f.refused(named, []string{"conflict"}, "origin", "HEAD:refs/for/main")
		if header, all := versions(); header != 2 || all != before+1 {
			t.Errorf("after a rebase: %d versions, %d changes, %d before", header, all, before)
		}
		verify(t, f.in.config)
	})
}

// More refs than one transaction holds, and one of them refused.
func TestPushManyRefsEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		main := f.head(f.work, "HEAD")
		taltest.Git(t, f.work, "tag", "t0007")
		f.push(f.work, "origin", "t0007")
		tip := f.commit(f.work, "more", "m.txt", "m\n")
		var tags strings.Builder
		for i := range 1100 {
			if i != 7 {
				fmt.Fprintf(&tags, "create refs/tags/t%04d %s\n", i, tip)
			}
		}
		cmd := exec.Command("git", "-C", f.work, "update-ref", "--stdin")
		cmd.Stdin = strings.NewReader(tags.String())
		must(t, cmd.Run())
		taltest.Git(t, f.work, "tag", "--force", "t0007")
		f.refused(f.work, []string{"a tag is never moved"}, "--force", "origin", "--tags")
		refs := f.refs()
		if len(refs) != 1101 || refs["refs/tags/t0007"] != main || refs["refs/tags/t1099"] != tip {
			t.Error("after the push there are", len(refs), "refs; t0007 is", refs["refs/tags/t0007"])
		}
		verify(t, f.in.config)
	})
}

// Push and land work on one branch at the same time: no change is lost.
func TestPushAndLandRaceEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		const each = 3
		var wg sync.WaitGroup
		for i := range each {
			dir := f.clone(f.admin, "ana/shop")
			wg.Add(2)
			go func() {
				defer wg.Done()
				f.commit(dir, fmt.Sprint("push ", i), fmt.Sprintf("push%d.txt", i), "p\n")
				for range 40 {
					out, err := f.git(dir, "push", "origin", "HEAD:main")
					if err == nil {
						return
					}
					if !strings.Contains(out, "fetch first") && !strings.Contains(out, "non-fast-forward") {
						t.Errorf("push %d:\n%s", i, out)
						return
					}
					if out, err := f.git(dir, "pull", "--rebase", "--quiet"); err != nil {
						t.Errorf("pull %d:\n%s", i, out)
						return
					}
				}
				t.Errorf("push %d never won", i)
			}()
			go func() {
				defer wg.Done()
				var list struct {
					Refs []struct {
						ChangesetID string `json:"changeset_id"`
					}
				}
				must200(t, f.p.url, f.admin, "ref_list", `{"repo":"ana/shop","prefix":"refs/heads/main"}`, &list)
				server := func() string { return f.p.url }
				if !addFile(t, server, f.admin, list.Refs[0].ChangesetID, fmt.Sprintf("land%d.txt", i)) {
					t.Errorf("land %d failed", i)
				}
			}()
		}
		wg.Wait()
		dir := f.clone(f.admin, "ana/shop")
		for i := range each {
			for _, name := range []string{fmt.Sprintf("push%d.txt", i), fmt.Sprintf("land%d.txt", i)} {
				if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
					t.Error(err)
				}
			}
		}
		taltest.Git(t, dir, "fsck", "--full", "--strict")
		verify(t, f.in.config)
	})
}

// kill -9 at each named point of a push: the next start shows the whole of each
// transaction or none of it, and the same push then finishes the work.
func TestPushKillEndToEnd(t *testing.T) {
	for _, point := range []string{"push.accepted:1", "move.in_tx:1", "move.committed:1", "push.between_refs:1"} {
		t.Run(point, func(t *testing.T) {
			databases(t, func(t *testing.T, f *forge) {
				start := f.head(f.work, "HEAD")
				tip := f.commit(f.work, "more", "more.txt", "m\n")
				f.p.cmd.Process.Kill()
				<-f.p.ended
				f.start("TAL_TEST_KILL=" + point)
				taltest.Git(t, f.work, "remote", "set-url", "origin", f.url(f.admin, "ana/shop"))
				args := []string{"origin", "HEAD:refs/heads/side", "HEAD:refs/for/main"}
				if out, err := f.git(f.work, append([]string{"push"}, args...)...); err == nil {
					t.Fatalf("the push ended well although the server died:\n%s", out)
				}
				if status := f.p.wait(t); status.Signal() != syscall.SIGKILL {
					t.Fatal("the server ended with", status, f.p.logged())
				}
				f.start()
				taltest.Git(t, f.work, "remote", "set-url", "origin", f.url(f.admin, "ana/shop"))
				refs := f.refs()
				side, main := refs["refs/heads/side"], refs["refs/heads/main"]
				want := map[string][2]string{
					"push.accepted:1": {"", start}, "move.in_tx:1": {"", start},
					"move.committed:1": {tip, start}, "push.between_refs:1": {tip, start},
				}[point]
				if side != want[0] || main != want[1] {
					t.Errorf("after the kill side is %q and main %q, want %q and %q", side, main, want[0], want[1])
				}
				f.push(f.work, args...)
				f.is("refs/heads/side", tip)
				f.is("refs/heads/main", tip)
				taltest.Git(t, f.clone(f.admin, "ana/shop"), "fsck", "--full", "--strict")
				verify(t, f.in.config)
			})
		})
	}
}

// pack builds a pack by hand, so that a test can say what no git would send.
type pack struct {
	n    uint32
	body bytes.Buffer
}

func (p *pack) add(kind byte, base []byte, data []byte) {
	size := len(data)
	b := kind<<4 | byte(size&15)
	for size >>= 4; size > 0; size >>= 7 {
		p.body.WriteByte(b | 0x80)
		b = byte(size & 127)
	}
	p.body.WriteByte(b)
	p.body.Write(base)
	z := zlib.NewWriter(&p.body)
	z.Write(data)
	z.Close()
	p.n++
}

func (p *pack) bytes() []byte {
	out := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32([]byte("PACK"), 2), p.n)
	out = append(out, p.body.Bytes()...)
	sum := sha1.Sum(out)
	return append(out, sum[:]...)
}

// send is a push that no git client makes: one new branch and these bytes.
func (f *forge) send(tip string, pack []byte) string {
	f.t.Helper()
	line := strings.Repeat("0", 40) + " " + tip + " refs/heads/steal\x00 report-status side-band-64k\n"
	body := append([]byte(fmt.Sprintf("%04x%s0000", len(line)+4, line)), pack...)
	req, err := http.NewRequest("POST", f.p.url+"/ana/shop.git/git-receive-pack", bytes.NewReader(body))
	must(f.t, err)
	req.SetBasicAuth("x", f.admin)
	res, err := http.DefaultClient.Do(req)
	must(f.t, err)
	defer res.Body.Close()
	answer, err := io.ReadAll(res.Body)
	must(f.t, err)
	return string(answer)
}

func object(kind string, data []byte) []byte {
	id := sha1.Sum(append(fmt.Appendf(nil, "%s %d\x00", kind, len(data)), data...))
	return id[:]
}

// A push cannot take a file of a private fork of the same pool, even when the
// object store that git reads holds it.
func TestPushHostilePackEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		ctx := context.Background()
		main := f.head(f.work, "HEAD")
		cfg, err := server.Load(f.in.config)
		must(t, err)
		d, err := db.Open(ctx, cfg.DSN())
		must(t, err)
		defer d.Close()
		var shop, home []byte
		must(t, d.Read.QueryRowContext(ctx, `SELECT r.repo_id, h.server_id FROM repos r
			JOIN homes h ON h.repo_id=r.repo_id WHERE r.name='shop'`).Scan(&shop, &home))
		st := store.New(d, f.in.dataDir)
		must(t, d.Retry(ctx, func() error {
			return d.Tx(ctx, func(tx *sql.Tx) error {
				c, err := access.Resolve(ctx, tx, access.Credential{Token: f.admin}, "mcp")
				if err != nil {
					return err
				}
				_, err = st.ForkRepo(ctx, tx, c, format.RowID(shop), store.RepoRow{Owner: "ana", Name: "secret", Server: format.RowID(home)})
				return err
			})
		}))
		private := f.clone(f.admin, "ana/secret")
		content := []byte("the private file of the fork\n")
		f.commit(private, "secret", "secret.txt", string(content))
		f.push(private, "origin", "HEAD:main")
		f.is("refs/heads/main", main) // of the source

		// As a pool with a shared object store would have it.
		copies, err := filepath.Glob(filepath.Join(f.in.dataDir, "git", format.RowID(shop).String(), "*", "r.git"))
		must(t, err)
		plant := exec.Command("git", "--git-dir="+copies[0], "hash-object", "-w", "--stdin")
		plant.Stdin = bytes.NewReader(content)
		out, err := plant.Output()
		if err != nil {
			t.Fatal(err, copies, string(err.(*exec.ExitError).Stderr))
		}
		secret, err := hex.DecodeString(strings.TrimSpace(string(out)))
		must(t, err)

		commit := func(tree []byte) []byte {
			return fmt.Appendf(nil, "tree %x\nparent %s\nauthor a <test@tal.invalid> 1700000000 +0000\n"+
				"committer a <test@tal.invalid> 1700000000 +0000\n\nsteal\n", tree, main)
		}
		// A tree that names the private file, which is not sent.
		tree := append([]byte("100644 stolen.txt\x00"), secret...)
		c := commit(object("tree", tree))
		var named pack
		named.add(1, nil, c)
		named.add(2, nil, tree)
		missing := fmt.Sprintf("missing object %x", secret)
		if answer := f.send(hex.EncodeToString(object("commit", c)), named.bytes()); !strings.Contains(answer, missing) {
			t.Errorf("a tree that names a private file: %q", answer)
		}
		// A file sent as a difference against the private one, which git would
		// complete from its store.
		stolen := append(bytes.Clone(content), '!')
		delta := []byte{byte(len(content)), byte(len(stolen)), 0x90, byte(len(content)), 1, '!'}
		tree = append([]byte("100644 stolen.txt\x00"), object("blob", stolen)...)
		c = commit(object("tree", tree))
		var thin pack
		thin.add(1, nil, c)
		thin.add(2, nil, tree)
		thin.add(7, secret, delta)
		if answer := f.send(hex.EncodeToString(object("commit", c)), thin.bytes()); !strings.Contains(answer, missing) {
			t.Errorf("a difference against a private file: %q", answer)
		}
		// A ref to a commit of the fork that the copy holds: the pusher sends
		// nothing and learns nothing, not even who made it.
		plantCommit := func(rev string) string {
			t.Helper()
			for _, kind := range []string{"tree", "commit"} {
				name := rev + "^{" + kind + "}"
				data := taltest.Git(t, private, "cat-file", kind, name)
				cmd := exec.Command("git", "--git-dir="+copies[0], "hash-object", "-w", "-t", kind, "--stdin")
				cmd.Stdin = strings.NewReader(data)
				if kind == "tree" { // cat-file gives the bytes of a tree, hash-object takes them
					cmd.Args = append(cmd.Args, "--literally")
				}
				must(t, cmd.Run())
			}
			return f.head(private, rev)
		}
		theirs := plantCommit("HEAD")
		bot := f.agent("ana.bot", agentScope)
		var empty pack
		admin := f.admin
		f.admin = bot
		answer := f.send(theirs, empty.bytes())
		f.admin = admin
		if !strings.Contains(answer, "missing object "+theirs) || strings.Contains(answer, "tal.invalid") {
			t.Errorf("a ref to a private commit: %q", answer)
		}
		// Noise.
		if answer := f.send(hex.EncodeToString(object("commit", c)), []byte("PACK\x00\x00\x00\x02\x00\x00\x00\x01noise")); !strings.Contains(answer, "unpack") || strings.Contains(answer, "unpack ok") {
			t.Errorf("a broken pack: %q", answer)
		}
		f.is("refs/heads/steal", "")
		left, err := filepath.Glob(filepath.Join(copies[0], "objects", "tmp_objdir-incoming-*"))
		must(t, err)
		staged, err := filepath.Glob(filepath.Join(f.in.dataDir, "tmp", "push-*"))
		must(t, err)
		if len(left)+len(staged) > 0 {
			t.Error("files of a refused push stayed:", left, staged)
		}
		// The same pusher goes on as before.
		f.commit(f.work, "honest", "h.txt", "h\n")
		f.push(f.work, "origin", "HEAD:main")
		verify(t, f.in.config)
	})
}
