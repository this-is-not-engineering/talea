package gitcopy

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/internalpb"
)

func TestPackArguments(t *testing.T) {
	// As git 2.43 gives them to the hook.
	shallow := []string{"--shallow-file", "", "pack-objects", "--revs", "--thin", "--stdout", "--shallow", "--progress", "--delta-base-offset", "--include-tag"}
	plain := []string{"pack-objects", "--revs", "--thin", "--stdout", "--progress", "--delta-base-offset", "--include-tag"}
	filtered := func(f string) []string { return append(slices.Clone(plain), "--filter="+f) }
	for _, args := range [][]string{shallow, filtered("blob:none"), filtered("blob:limit=1024"), filtered("tree:0"),
		append(slices.Clone(shallow), "--filter=blob:none"), {"pack-objects", "--revs", "--stdout", "--filter=tree:1"}} {
		if !worthCaching(args) {
			t.Error("not cached:", args)
		}
	}
	for _, args := range [][]string{plain, nil, shallow[:2], {"pack-objects"},
		append(slices.Clone(shallow), "--all"), append(slices.Clone(shallow), "--output=x"), append(slices.Clone(shallow), ""),
		append(slices.Clone(shallow), "--uri-protocol=https"), filtered("sparse:oid=main"), filtered("combine:blob:none+tree:0"),
		filtered("blob:none\n"), {"--shallow-file", "/tmp/x", "pack-objects", "--revs", "--stdout", "--shallow"},
		{"pack-objects", "--revs", "--shallow"}, {"pack-objects", "--revs", "--stdout", "--shallow", "--stdout"},
		{"-c", "a=b", "pack-objects", "--revs", "--stdout", "--shallow"}, {"upload-pack", "--revs", "--stdout", "--shallow"}} {
		if worthCaching(args) {
			t.Errorf("cached: %q", args)
		}
	}
}

// A part left out of the key would mix packs of two repositories or requests.
func TestPackKey(t *testing.T) {
	one, two := format.RowID{1}, format.RowID{2}
	seen := map[[32]byte]int{}
	for i, k := range [][32]byte{
		packKey(one, 0, []string{"a", "b"}, []byte("in")),
		packKey(two, 0, []string{"a", "b"}, []byte("in")),
		packKey(one, 1, []string{"a", "b"}, []byte("in")),
		packKey(one, 0, []string{"ab"}, []byte("in")),
		packKey(one, 0, []string{"a", "b", "in"}, nil),
		packKey(one, 0, []string{"a", "b"}, []byte("on")),
	} {
		if j, ok := seen[k]; ok {
			t.Errorf("keys %d and %d are equal", j, i)
		}
		seen[k] = i
	}
}

// The lists of the installed git, as its upload-pack gives them to a hook.
func TestPackArgumentsOfThisGit(t *testing.T) {
	dir := t.TempDir()
	hook, log := filepath.Join(dir, "hook"), filepath.Join(dir, "args")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nfor a; do echo \"$a\"; done > "+log+"\nexec \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "src")
	run := func(args ...string) {
		t.Helper()
		if out, err := stock(t, dir, args...); err != nil {
			t.Fatal(err, out)
		}
	}
	run("init", "-q", src)
	run("-C", src, "-c", "user.name=ana", "-c", "user.email=ana@example.com", "commit", "-q", "--allow-empty", "-m", "a")
	server := "git -c uploadpack.packObjectsHook=" + hook + " -c uploadpack.allowFilter=true upload-pack"
	for i, how := range []struct {
		flag   string
		cached bool
	}{{"--depth=1", true}, {"--filter=blob:none", true}, {"--filter=blob:limit=1k", true}, {"--filter=tree:0", true}, {"--no-tags", false}} {
		run("clone", "-q", "--bare", "--upload-pack", server, how.flag, "file://"+src, filepath.Join(dir, "to", string(rune('a'+i))))
		b, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
		if len(args) < 2 || args[0] != "git" || worthCaching(args[1:]) != how.cached {
			t.Errorf("%s: %q, cached %v", how.flag, args, !how.cached)
		}
		os.Remove(log)
	}
}

// packs is a server whose git notes each pack-objects that the server starts.
// A file "hold" holds that git back, "fail" lets it fail and "fake" lets it
// write its own bytes. The git that a hook starts itself is not seen.
type packs struct {
	*served
	dir  string
	repo format.RowID
}

func eachPacked(t *testing.T, f func(t *testing.T, p *packs)) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// All clones here are of one account and one repository.
	wait := slotWait
	slotWait = time.Minute
	t.Cleanup(func() { slotWait = wait })
	eachServed(t, func(t *testing.T, e *served) {
		dir := t.TempDir()
		script := `#!/bin/sh
case " $* " in *" pack-objects --revs "*)
	echo $$ >> D/log
	if [ -e D/fake ]; then printf 0123456789; fi
	while [ -e D/hold ]; do sleep 0.05; done
	[ -e D/fail ] && exit 1
	if [ -e D/fake ]; then exec head -c 8000000 /dev/zero; fi
;; esac
exec ` + real + ` "$@"
`
		e.must(os.WriteFile(filepath.Join(dir, "git"), []byte(strings.ReplaceAll(script, "D/", dir+"/")), 0o700))
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		// The link is in a path that a shell would take apart.
		e.data = filepath.Join(e.data, "a 'b $c")
		e.must(os.MkdirAll(e.data, 0o700))
		e.connect()
		e.must(e.c.Hooks())
		p := &packs{served: e, dir: dir, repo: e.repo("ana/app")}
		e.tx(func(tx *sql.Tx) error {
			many := int64(100)
			return access.LimitSet(bg, tx, e.ana, access.LimitSetInput{Principal: "ana", Name: "git_at_once", Value: &many})
		})
		tip := e.commit(p.repo, "one", map[string]string{"f": "1\n"})
		e.set(p.repo, "refs/heads/main", format.ID{}, tip)
		_, err := e.c.Open(bg, p.repo)
		e.must(err)
		f(t, p)
	})
}

func (p *packs) flag(name string, on bool) {
	p.t.Helper()
	path := filepath.Join(p.dir, name)
	if !on {
		p.must(os.Remove(path))
		return
	}
	p.must(os.WriteFile(path, nil, 0o600))
}

// made is the processes that the server started.
func (p *packs) made() []string {
	b, _ := os.ReadFile(filepath.Join(p.dir, "log"))
	return strings.Fields(string(b))
}

func (p *packs) files() int {
	p.t.Helper()
	all, err := os.ReadDir(filepath.Join(p.data, "cache", "packs"))
	p.must(err)
	return len(all)
}

// entries is the number of entries, and of those who wait for one.
func (p *packs) entries() (n, waiters int) {
	c := &p.c.packs
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.entries {
		waiters += e.waiters
	}
	return len(c.entries), waiters
}

func (p *packs) until(what string, ok func() bool) {
	p.t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			p.t.Fatal("never:", what)
		}
	}
}

type cloning struct {
	cmd *exec.Cmd
	dir string
	out bytes.Buffer
}

// clone starts a shallow clone by a stock git.
func (p *packs) clone(url string, more ...string) *cloning {
	p.t.Helper()
	x := &cloning{dir: filepath.Join(p.t.TempDir(), "to")}
	x.cmd = exec.Command("git", append(append([]string{"clone", "--quiet", "--depth=1"}, more...), url, x.dir)...)
	x.cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	x.cmd.Stdout, x.cmd.Stderr = &x.out, &x.out
	x.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // with its git-remote-http
	p.must(x.cmd.Start())
	return x
}

// ok waits for a clone that ends well and has the file.
func (p *packs) ok(x *cloning) {
	p.t.Helper()
	if err := x.cmd.Wait(); err != nil {
		p.t.Error("clone:", err, x.out.String())
		return
	}
	if b, err := os.ReadFile(filepath.Join(x.dir, "f")); err != nil || len(b) == 0 {
		p.t.Error("the clone lacks its file:", err)
	}
	fsck(p.t, filepath.Join(x.dir, ".git"))
}

// Test 12 of servers.md.
func TestPackCache(t *testing.T) {
	eachPacked(t, func(t *testing.T, p *packs) {
		p.flag("hold", true)
		first := p.clone(p.url("ana/app"))
		p.until("the first waits", func() bool { _, w := p.entries(); return w == 1 })
		var others []*cloning
		for range 15 {
			others = append(others, p.clone(p.url("ana/app")))
		}
		p.until("others wait for the entry", func() bool { _, w := p.entries(); return w >= 2 })
		// The first client leaves: the others have their pack all the same.
		p.must(syscall.Kill(-first.cmd.Process.Pid, syscall.SIGKILL))
		first.cmd.Wait()
		p.flag("hold", false)
		for _, x := range others {
			p.ok(x)
		}
		if n := len(p.made()); n != 1 || p.files() != 1 {
			t.Error("pack-objects ran", n, "times, files:", p.files())
		}

		// A caller without read gets nothing from a warm cache.
		var bob access.NewToken
		p.tx(func(tx *sql.Tx) (err error) {
			if _, err := access.PrincipalCreate(bg, tx, p.ana, access.PrincipalCreateInput{Kind: "person", Name: "bob"}); err != nil {
				return err
			}
			bob, err = access.TokenCreate(bg, tx, p.ana, access.TokenCreateInput{For: "bob", Label: "bob", Seconds: 3600})
			return err
		})
		for _, url := range []string{p.web.URL + "/ana/app.git", strings.Replace(p.url("ana/app"), p.token, bob.Token, 1)} {
			if x := p.clone(url); x.cmd.Wait() == nil {
				t.Error("a clone without read:", x.out.String())
			}
		}
		if len(p.made()) != 1 {
			t.Error("pack-objects ran for them")
		}

		// A full clone is not worth an entry.
		trimmed(t, t.TempDir(), "clone", "--quiet", p.url("ana/app"), "full")
		if n, _ := p.entries(); len(p.made()) != 1 || n != 1 {
			t.Error("a full clone used the cache:", n)
		}

		// An entry ends: 5 minutes, here 100 ms, after it is complete.
		p.c.packs.forget(p.repo)
		p.c.packs.life = 100 * time.Millisecond
		p.ok(p.clone(p.url("ana/app")))
		p.until("the entry expires", func() bool { n, _ := p.entries(); return n == 0 })
		if p.files() != 0 || p.c.packs.used != 0 {
			t.Error("left behind:", p.files(), p.c.packs.used)
		}
		p.ok(p.clone(p.url("ana/app")))
		if n := len(p.made()); n != 3 {
			t.Error("after expiry:", n)
		}
	})
}

// A git that fails is the error of all who wait, and is not kept. A process
// that nobody waits for is stopped.
func TestPackCacheFailure(t *testing.T) {
	eachPacked(t, func(t *testing.T, p *packs) {
		p.flag("hold", true)
		p.flag("fail", true)
		var all []*cloning
		for range 2 {
			all = append(all, p.clone(p.url("ana/app")))
		}
		p.until("both wait", func() bool { _, w := p.entries(); return w == 2 })
		p.flag("hold", false)
		for _, x := range all {
			if x.cmd.Wait() == nil {
				t.Error("a clone of a failed pack:", x.out.String())
			}
		}
		if n, _ := p.entries(); n != 0 || p.files() != 0 || len(p.made()) != 1 {
			t.Error("kept:", n, p.files(), p.made())
		}
		p.flag("fail", false)
		p.ok(p.clone(p.url("ana/app")))

		p.c.packs.forget(p.repo)
		p.flag("hold", true)
		alone := p.clone(p.url("ana/app"))
		p.until("it waits", func() bool { _, w := p.entries(); return w == 1 && len(p.made()) == 3 })
		p.must(syscall.Kill(-alone.cmd.Process.Pid, syscall.SIGKILL))
		alone.cmd.Wait()
		p.until("the entry goes", func() bool { n, _ := p.entries(); return n == 0 })
		if !gone(p.made()[2]) {
			t.Error("the git runs on")
		}
	})
}

// call is what the hook of a new run of upload-pack sends, and the answer.
func (p *packs) call(ctx context.Context, args ...string) (grpc.ServerStreamingClient[internalpb.PackObjectsResponse], string) {
	p.t.Helper()
	dir, _ := p.c.copyOf(p.repo).opened()
	_, env, done := p.c.packing(bg, p.repo, dir)
	p.t.Cleanup(done)
	id := strings.TrimPrefix(env[0], "TAL_RUN=")
	return p.send(ctx, id, args...), id
}

func (p *packs) send(ctx context.Context, id string, args ...string) grpc.ServerStreamingClient[internalpb.PackObjectsResponse] {
	p.t.Helper()
	// The address of a unix socket is short: dial from the directory of this one.
	p.t.Chdir(filepath.Dir(p.c.push.sock))
	conn, err := grpc.NewClient("unix:hook.sock", grpc.WithTransportCredentials(insecure.NewCredentials()))
	p.must(err)
	p.t.Cleanup(func() { conn.Close() })
	tip := p.commitOf(p.repo, "refs/heads/main")
	stream, err := internalpb.NewGitHookServiceClient(conn).PackObjects(ctx,
		&internalpb.PackObjectsRequest{RunId: id, Args: args, Input: []byte(p.git(tip, p.repo) + "\n\n")})
	p.must(err)
	return stream
}

var shallowList = []string{"pack-objects", "--revs", "--stdout", "--shallow"}

// drain reads a stream to its end.
func drain(stream grpc.ServerStreamingClient[internalpb.PackObjectsResponse]) (n int, own bool, err error) {
	for {
		res, err := stream.Recv()
		switch {
		case err == io.EOF:
			return n, own, nil
		case err != nil:
			return n, own, err
		}
		n += len(res.GetData())
		own = own || res.GetRunYourself()
	}
}

func TestPackObjectsCall(t *testing.T) {
	eachPacked(t, func(t *testing.T, p *packs) {
		// An unknown argument is never run by the server.
		stream, id := p.call(bg, append(slices.Clone(shallowList), "--all")...)
		if n, own, err := drain(stream); err != nil || !own || n != 0 || len(p.made()) != 0 {
			t.Error("unknown argument:", n, own, err, p.made())
		}
		// The name of a run works once, and an unknown one not at all.
		for _, id := range []string{id, "x", ""} {
			if _, _, err := drain(p.send(bg, id, shallowList...)); status.Code(err) != codes.NotFound {
				t.Errorf("run %q: %v", id, err)
			}
		}

		// A reader that does not read holds up nobody.
		p.flag("fake", true)
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		slow, _ := p.call(ctx, shallowList...)
		fast, _ := p.call(ctx, shallowList...)
		if n, own, err := drain(fast); err != nil || own || n != 8000010 {
			t.Error("the fast one:", n, own, err)
		}
		if n, _, err := drain(slow); err != nil || n != 8000010 {
			t.Error("the slow one:", n, err)
		}
		p.c.packs.forget(p.repo)

		// No room in the middle of a pack: no part of it was sent, so who
		// asked runs git itself.
		p.c.packs.room = 1000
		p.flag("hold", true)
		stream, _ = p.call(bg, shallowList...)
		first := make(chan *internalpb.PackObjectsResponse, 1)
		go func() {
			res, _ := stream.Recv()
			first <- res
		}()
		p.until("git has written a part", func() bool {
			c := &p.c.packs
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.used == 10
		})
		select {
		case res := <-first:
			t.Fatal("a part of a pack that may not fit:", res)
		case <-time.After(time.Second):
		}
		p.flag("hold", false)
		if res := <-first; !res.GetRunYourself() {
			t.Fatal("no room within a pack:", res)
		}
		if n, _, err := drain(stream); err != nil || n != 0 {
			t.Error("after it:", n, err)
		}
		p.until("the entry goes", func() bool { n, _ := p.entries(); return n == 0 })
		if p.files() != 0 || p.c.packs.used != 0 {
			t.Error("left behind:", p.files(), p.c.packs.used)
		}
		p.flag("fake", false)

		// No room for any byte: the clone works.
		p.c.packs.room = 1
		before := len(p.made())
		p.ok(p.clone(p.url("ana/app")))
		if len(p.made()) != before+1 || p.files() != 0 {
			t.Error("no room:", p.made(), p.files())
		}
		// A cache that is full starts nothing, and nor does one without a
		// directory.
		p.c.packs.room = 0
		p.ok(p.clone(p.url("ana/app")))
		p.c.packs.room = 1 << 30
		p.must(os.Remove(filepath.Join(p.data, "cache", "packs")))
		p.ok(p.clone(p.url("ana/app")))
		if len(p.made()) != before+1 {
			t.Error("without room:", p.made())
		}
	})
}

// A removal empties the entries of its repository: one that is being made, and
// one that is complete.
func TestPackCacheRemoval(t *testing.T) {
	eachPacked(t, func(t *testing.T, p *packs) {
		const secret = "leaked-0123456789-abcdefgh"
		tip := p.commitOf(p.repo, "refs/heads/main")
		p.set(p.repo, "refs/heads/main", tip, p.commit(p.repo, "secret", map[string]string{"s.env": "S=" + secret}, tip))
		p.ok(p.clone(p.url("ana/app")))
		// A second entry, of another request, that is still being made.
		p.set(p.repo, "refs/heads/other", format.ID{}, tip)
		p.flag("hold", true)
		running := p.clone(p.url("ana/app"), "--branch=other")
		p.until("it waits", func() bool { n, w := p.entries(); return n == 2 && w == 1 && len(p.made()) == 2 })

		id := p.block(secret)
		p.must(p.s.StopRemoving(bg)) // as a server does all the time
		if running.cmd.Wait() == nil {
			t.Error("a clone went on through a removal")
		}
		if !gone(p.made()[len(p.made())-1]) {
			t.Error("the git runs on")
		}
		p.flag("hold", false)
		p.startRemoval(id)
		p.removalJobs()
		p.removalDone(id)
		if n, _ := p.entries(); n != 0 || p.files() != 0 {
			t.Error("after the removal:", n, p.files())
		}
		before := len(p.made())
		p.ok(p.clone(p.url("ana/app")))
		if len(p.made()) != before+1 {
			t.Error("no new pack after a removal:", p.made())
		}
	})
}
