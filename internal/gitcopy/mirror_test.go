package gitcopy

// events.md, "Tests that prove it" 11 and 12: the outgoing mirror and the two
// switches, against git's own server.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// emptyForge is a repository on the forge that takes pushes.
func emptyForge(t *testing.T, r *remote, name string) string {
	t.Helper()
	dir := filepath.Join(r.root, name)
	taltest.Git(t, ".", "init", "-q", "--bare", "--initial-branch=main", dir)
	taltest.Git(t, dir, "config", "http.receivepack", "true")
	return dir
}

func (e *served) mirrorStart(name, url, password string) {
	e.t.Helper()
	in := store.FollowStartInput{Repo: name, Direction: "out", URL: url,
		Credential: &store.ImportCredential{User: "ana", Password: password}}
	e.must(e.s.FollowCheckStart(bg, e.ana, in))
	_, token, err := e.s.FollowStart(bg, e.ana, in, credentialKeyForTest)
	e.must(err)
	if token != "" {
		e.t.Error("a mirror has a hook")
	}
}

// job makes the job of this kind due and runs it once.
func (e *served) job(ctx context.Context, im *Importer, kind string) error {
	e.t.Helper()
	_, err := e.d.Write.ExecContext(bg, `UPDATE jobs SET run_after=0, lease_until=0 WHERE kind='`+kind+`'`)
	e.must(err)
	j, err := e.s.TakeJob(bg, kind)
	e.must(err)
	if j == nil {
		e.t.Fatal("no job of kind " + kind)
	}
	return e.s.RunJob(ctx, j, im.Run)
}

func (e *served) follow(name string) store.Follow {
	e.t.Helper()
	f, err := e.s.FollowGet(bg, e.ana, store.FollowInput{Repo: name})
	e.must(err)
	return f
}

func (e *served) mirrored(im *Importer, name string) store.Follow {
	e.t.Helper()
	e.must(e.job(bg, im, "mirror"))
	return e.follow(name)
}

// switchTo asks for a switch and runs its job.
func (e *served) switchTo(im *Importer, name, direction string) store.Follow {
	e.t.Helper()
	f, _, err := e.s.FollowSwitch(bg, e.ana, store.FollowSwitchInput{Repo: name, Direction: direction}, credentialKeyForTest)
	e.must(err)
	if f.State != "switching" {
		e.t.Fatalf("follow_switch: %+v", f)
	}
	e.must(e.job(bg, im, "follow_switch"))
	return e.follow(name)
}

// move moves a ref here to what another one has, "" deleting it, and shows the
// move as syncCopy does.
func (e *served) move(name, ref, to string) {
	e.t.Helper()
	repo := e.repoNow(name)
	var id format.RowID
	e.must(id.UnmarshalText([]byte(repo.ID.String())))
	now, err := e.s.RefsNow(bg, id)
	e.must(err)
	m := store.Move{Ref: ref, Force: true}
	if old, ok := now[ref]; ok {
		m.Old = &old.ID
	}
	if to != "" {
		next, ok := now[to]
		if !ok {
			e.t.Fatal("no ref " + to)
		}
		m.New = &next.ID
	}
	epoch, err := e.s.Epoch(bg, id, e.server)
	e.must(err)
	_, err = e.s.MoveRefs(bg, store.MoveCall{Repo: id, Caller: e.ana, Epoch: epoch, Via: "ref_set", Atomic: true, Moves: []store.Move{m}})
	e.must(err)
	e.must(e.c.Sync(bg, id, math.MaxInt64))
}

// refsOf is the branches and tags of a repository on the disk.
func refsOf(t *testing.T, dir string) string {
	t.Helper()
	return taltest.Git(t, dir, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags")
}

// matches says whether the forge has the branches and tags that are here.
func (e *served) matches(forge, name string, but ...string) {
	e.t.Helper()
	clone := filepath.Join(e.t.TempDir(), "clone")
	taltest.Git(e.t, ".", "clone", "-q", "--mirror", e.url(name), clone)
	without := func(refs string) string {
		return strings.Join(slices.DeleteFunc(strings.Split(refs, "\n"), func(line string) bool {
			return slices.ContainsFunc(but, func(ref string) bool { return strings.HasSuffix(line, " "+ref) })
		}), "\n")
	}
	if a, b := without(refsOf(e.t, forge)), without(refsOf(e.t, clone)); a != b {
		e.t.Fatalf("the forge has\n%s\nhere is\n%s", a, b)
	}
}

// foreign writes a commit on a branch of the forge behind the back of this server.
func foreign(t *testing.T, forge, branch string) string {
	t.Helper()
	tree := trimmed(t, forge, "rev-parse", branch+"^{tree}")
	id := trimmed(t, forge, "commit-tree", tree, "-p", branch, "-m", "written on the forge")
	taltest.Git(t, forge, "update-ref", "refs/heads/"+branch, id)
	return id
}

func problemOf(t *testing.T, f store.Follow) (p struct {
	problem
	Switch *problem `json:"switch"`
}) {
	t.Helper()
	if f.Problem != nil {
		if err := json.Unmarshal(f.Problem, &p); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func TestMirror(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		r := newRemote(t)
		r.password = "s3cret-password"
		forge := emptyForge(t, r, "forge.git")
		repo := e.repo("ana/app")
		im := e.importer(r.host())
		e.bundle(im, "ana/app", repo, generated(t))
		e.wantDone(im, "ana/app")

		e.move("ana/app", "refs/heads/back", "refs/heads/trunk")

		// A repository born here: the forge gets every ref.
		e.mirrorStart("ana/app", r.URL+"/forge.git", r.password)
		if now := e.repoNow("ana/app"); now.Mode != "normal" || now.Follow == nil || now.Follow.Direction != "out" {
			t.Fatalf("after follow_start: %+v", now)
		}
		// Without outgoing_hosts the address of this machine is refused.
		f := e.mirrored(e.importer(), "ana/app")
		wantFollow(t, f, "stopped", "address")
		if refsOf(t, forge) != "" {
			t.Fatal("a push to a private address")
		}
		_, err := e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/app"})
		e.must(err)
		f = e.mirrored(im, "ana/app")
		wantFollow(t, f, "running", "")
		if f.LastOKAt == nil {
			t.Error("no last_ok_at")
		}
		e.matches(forge, "ana/app")

		// A move here makes the job due; a branch becomes a directory of names.
		waits := func() (after int64) {
			t.Helper()
			e.must(e.d.Read.QueryRowContext(bg, `SELECT run_after FROM jobs WHERE kind='mirror'`).Scan(&after))
			return after
		}
		later := waits()
		e.move("ana/app", "refs/tags/new", "refs/heads/side")
		if waits() >= later {
			t.Error("a move did not make the mirror due")
		}
		e.move("ana/app", "refs/heads/back", "refs/heads/side") // a ref that moves back
		e.move("ana/app", "refs/heads/side", "")
		e.move("ana/app", "refs/heads/side/y", "refs/heads/trunk")
		taltest.Git(t, forge, "update-ref", "refs/pull/1/head", "refs/heads/trunk")
		wantFollow(t, e.mirrored(im, "ana/app"), "running", "")
		e.matches(forge, "ana/app")
		if taltest.Git(t, forge, "for-each-ref", "refs/pull") == "" {
			t.Error("a ref that was never here is gone")
		}

		// Somebody writes on the forge: the foreign commit stays, the rest arrives.
		theirs := foreign(t, forge, "back")
		e.move("ana/app", "refs/heads/back", "refs/heads/trunk")
		e.move("ana/app", "refs/heads/other", "refs/heads/side/y")
		f = e.mirrored(im, "ana/app")
		wantFollow(t, f, "failing", "diverged")
		p := problemOf(t, f)
		if len(p.Diverged) != 1 || p.Diverged[0].Ref != "refs/heads/back" || p.Diverged[0].Found != theirs || p.Diverged[0].Expected == "" {
			t.Fatalf("diverged: %s", f.Problem)
		}
		if got := trimmed(t, forge, "rev-parse", "back"); got != theirs {
			t.Error("the foreign commit is gone:", got)
		}
		e.matches(forge, "ana/app", "refs/heads/back")

		run := func(overwrite ...store.Overwrite) error {
			_, err := e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/app", Overwrite: overwrite})
			return err
		}
		for _, o := range []store.Overwrite{{Ref: "refs/pull/1/head", Found: theirs}, {Ref: "refs/heads/never", Found: theirs},
			{Ref: "refs/heads/back", Found: "main"}, {Ref: "refs/heads/..", Found: ""}} {
			if err := run(o); !errors.Is(err, format.ErrInvalid) {
				t.Errorf("overwrite %+v: %v", o, err)
			}
		}
		// An old value is no leave to overwrite.
		e.must(run(store.Overwrite{Ref: "refs/heads/back", Found: p.Diverged[0].Expected}))
		wantFollow(t, e.mirrored(im, "ana/app"), "failing", "diverged")
		e.must(run(store.Overwrite{Ref: "refs/heads/back", Found: theirs}))
		wantFollow(t, e.mirrored(im, "ana/app"), "running", "")
		e.matches(forge, "ana/app")

		// The forge refuses a ref: the reason is its own, the other one arrives.
		hook := filepath.Join(forge, "hooks", "update")
		e.must(os.WriteFile(hook, []byte("#!/bin/sh\n[ \"$1\" != refs/heads/protected ]\n"), 0o700))
		e.move("ana/app", "refs/heads/protected", "refs/heads/other")
		e.move("ana/app", "refs/heads/free", "refs/heads/other")
		f = e.mirrored(im, "ana/app")
		wantFollow(t, f, "failing", "refused")
		if p := problemOf(t, f); len(p.Refused) != 1 || p.Refused[0].Ref != "refs/heads/protected" || f.Failures != 1 {
			t.Fatalf("refused: %s %d", f.Problem, f.Failures)
		}
		e.matches(forge, "ana/app", "refs/heads/protected")
		e.must(os.Remove(hook))
		wantFollow(t, e.mirrored(im, "ana/app"), "running", "")
		e.matches(forge, "ana/app")

		e.must(e.s.FollowStop(bg, e.ana, store.FollowInput{Repo: "ana/app"}))
		var left int
		e.must(e.d.Read.QueryRowContext(bg, `SELECT count(*) FROM jobs WHERE kind IN ('mirror','follow','follow_switch')`).Scan(&left))
		if left != 0 {
			t.Error("jobs after follow_stop:", left)
		}
		e.rows()
	})
}

// A removal that closes the repository ends a push that runs.
func TestMirrorRemoval(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		old := watchEvery
		watchEvery = 50 * time.Millisecond
		t.Cleanup(func() { watchEvery = old })
		r := newRemote(t)
		r.password = "s3cret-password"
		forge := emptyForge(t, r, "forge.git")
		repo := e.repo("ana/app")
		im := e.importer(r.host())
		e.bundle(im, "ana/app", repo, generated(t))
		e.wantDone(im, "ana/app")
		e.mirrorStart("ana/app", r.URL+"/forge.git", r.password)

		r.block, r.onlyPush = make(chan struct{}), true
		defer close(r.block)
		done := make(chan error, 1)
		j, err := e.s.TakeJob(bg, "mirror")
		e.must(err)
		go func() { done <- e.s.RunJob(bg, j, im.Run) }()
		select {
		case <-r.asked:
		case err := <-done:
			t.Fatal("the run ended:", err)
		case <-time.After(30 * time.Second):
			t.Fatal("git never pushed")
		}
		_, err = e.s.RemovalCreate(bg, e.ana, store.RemovalCreateInput{Repo: "ana/app",
			Literals: []store.RemovalLiteral{{Find: "a secret of this test"}}})
		e.must(err)
		select {
		case err := <-done:
			e.must(err)
		case <-time.After(20 * time.Second):
			t.Fatal("the push went on")
		}
		if refsOf(t, forge) != "" {
			t.Error("the forge got refs")
		}
		// Nor does the next run push.
		e.must(e.job(bg, im, "mirror"))
		if refsOf(t, forge) != "" || len(r.asked) != 0 {
			t.Error("a push during a removal")
		}
	})
}

// Follow, switch out, land, switch in: one side writes at each step, and the
// ids stay.
func TestSwitch(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		r := newRemote(t)
		r.password = "s3cret-password"
		forge := r.add(t, "app.git", generated(t))
		e.repo("ana/app")
		im := e.importer(r.host())
		e.followStart("ana/app", r.URL+"/app.git", r.password)
		wantFollow(t, e.followed(im, "ana/app"), "running", "")

		state := func(direction, mode string, f store.Follow) {
			t.Helper()
			if now := e.repoNow("ana/app"); f.Direction != direction || now.Mode != mode || f.State != "running" {
				t.Fatalf("got %s %s %s %s, want %s %s", f.Direction, now.Mode, f.State, f.Problem, direction, mode)
			}
		}
		refused := func(err, want error) {
			t.Helper()
			if !errors.Is(err, want) {
				t.Errorf("got %v, want %v", err, want)
			}
		}
		ask := func(direction string) error {
			_, _, err := e.s.FollowSwitch(bg, e.ana, store.FollowSwitchInput{Repo: "ana/app", Direction: direction}, credentialKeyForTest)
			return err
		}
		refused(ask("in"), access.ErrConflict) // that is the direction already
		refused(ask("sideways"), format.ErrInvalid)

		// While it switches, the follow does nothing and takes no other order.
		e.must(ask("out"))
		refused(ask("out"), access.ErrConflict)
		_, err := e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/app"})
		refused(err, access.ErrConflict)
		refused(e.s.FollowStop(bg, e.ana, store.FollowInput{Repo: "ana/app"}), access.ErrConflict)
		e.must(e.job(bg, im, "follow"))

		// The credential may not write: the switch gives up.
		taltest.Git(t, forge, "config", "http.receivepack", "false")
		e.must(e.job(bg, im, "follow_switch"))
		f := e.follow("ana/app")
		state("in", "following", f)
		if p := problemOf(t, f); p.Switch == nil || p.Switch.Reason != "credential" {
			t.Fatalf("switch without the right to write: %s", f.Problem)
		}
		// Later runs keep why.
		if p := problemOf(t, e.followed(im, "ana/app")); p.Switch == nil {
			t.Error("a run dropped problem.switch")
		}
		taltest.Git(t, forge, "config", "http.receivepack", "true")

		// Somebody still writes on the forge: behind.
		// One hook for the whole test: a sync of the copy may still run in the
		// background and read fault.Hook.
		var at atomic.Pointer[func(string)]
		on := func(point string, do func()) {
			f := func(p string) {
				if p == point {
					do()
				}
			}
			at.Store(&f)
		}
		fault.Hook = func(p string) {
			if f := at.Load(); f != nil {
				(*f)(p)
			}
		}
		t.Cleanup(func() { fault.Hook = nil })
		var once sync.Once
		on("follow.moves_done", func() { once.Do(func() { foreign(t, forge, "trunk") }) })
		foreign(t, forge, "trunk")
		f = e.switchTo(im, "ana/app", "out")
		state("in", "following", f)
		if p := problemOf(t, f); p.Switch == nil || p.Switch.Reason != "behind" || !slices.Equal(p.Switch.Refs, []string{"refs/heads/trunk"}) {
			t.Fatalf("switch while somebody writes: %s", f.Problem)
		}

		// The server stops after the refs moved: the next try goes on from step 1.
		foreign(t, forge, "trunk")
		ctx, stop := context.WithCancel(bg)
		on("follow.moves_done", stop)
		e.must(ask("out"))
		if err := e.job(ctx, im, "follow_switch"); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		at.Store(nil)
		if f := e.follow("ana/app"); f.State != "switching" || f.Direction != "in" || e.repoNow("ana/app").Mode != "following" {
			t.Fatalf("after the stop: %+v", f)
		}
		e.must(e.job(bg, im, "follow_switch"))
		f = e.follow("ana/app")
		state("out", "normal", f)
		if f.Problem != nil {
			t.Errorf("problem after a switch: %s", f.Problem)
		}
		e.matches(forge, "ana/app", "refs/heads/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "refs/notes/x", "refs/tags/onfile", "refs/tags/ontree")

		// Phase B: what lands here arrives there.
		e.move("ana/app", "refs/heads/landed", "refs/heads/trunk")
		wantFollow(t, e.mirrored(im, "ana/app"), "running", "")
		if trimmed(t, forge, "rev-parse", "landed") != trimmed(t, forge, "rev-parse", "trunk") {
			t.Error("the forge did not get the branch")
		}

		// Back, with a foreign commit on a branch that moved here: diverged.
		theirs := foreign(t, forge, "landed")
		e.move("ana/app", "refs/heads/landed", "refs/heads/side")
		f = e.switchTo(im, "ana/app", "in")
		state("out", "normal", f)
		if p := problemOf(t, f); p.Switch == nil || p.Switch.Reason != "diverged" {
			t.Fatalf("switch back past a foreign commit: %s", f.Problem)
		}
		_, err = e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/app",
			Overwrite: []store.Overwrite{{Ref: "refs/heads/landed", Found: theirs}}})
		e.must(err)
		wantFollow(t, e.mirrored(im, "ana/app"), "running", "")

		// The server stops after the mode is following: nobody writes, and the
		// next try ends it.
		ctx, stop = context.WithCancel(bg)
		on("follow.mode_set", stop)
		_, token, err := e.s.FollowSwitch(bg, e.ana, store.FollowSwitchInput{Repo: "ana/app", Direction: "in"}, credentialKeyForTest)
		e.must(err)
		if err := e.job(ctx, im, "follow_switch"); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		at.Store(nil)
		if f := e.follow("ana/app"); f.State != "switching" || f.Direction != "out" || e.repoNow("ana/app").Mode != "following" {
			t.Fatalf("after the stop: %+v", f)
		}
		e.must(e.job(bg, im, "follow_switch"))
		state("in", "following", e.follow("ana/app"))
		var hooks int
		e.must(e.d.Read.QueryRowContext(bg, `SELECT count(*) FROM follows WHERE hook_hash IS NOT NULL`).Scan(&hooks))
		if token == "" || hooks != 1 {
			t.Error("no hook:", hooks)
		}
		wantFollow(t, e.followed(im, "ana/app"), "running", "")
		e.rows()
	})
}

// The objects that a new pointer names reach the forge before the push.
func TestMirrorLFS(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const data = "bytes of a large file"
		r := newRemote(t)
		r.password = "s3cret-password"
		forge := emptyForge(t, r, "forge.git")
		var mu sync.Mutex
		var got, verified string
		var pushedFirst bool
		git := r.Config.Handler
		r.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if user, password, ok := q.BasicAuth(); strings.Contains(q.URL.Path, "lfs") && (!ok || user != "ana" || password != r.password) {
				w.WriteHeader(401)
				return
			}
			switch {
			case strings.HasSuffix(q.URL.Path, "/info/lfs/objects/batch"):
				var in struct {
					Operation string
					Objects   []lfsObject
				}
				json.NewDecoder(q.Body).Decode(&in)
				var out []lfsAnswer
				for _, o := range in.Objects {
					a := lfsAnswer{lfsObject: o}
					if in.Operation == "upload" && got == "" {
						a.Actions = map[string]lfsAction{"upload": {Href: r.URL + "/lfs/put"}, "verify": {Href: r.URL + "/lfs/verify"}}
					}
					out = append(out, a)
				}
				json.NewEncoder(w).Encode(map[string]any{"objects": out})
			case q.URL.Path == "/lfs/put":
				body, _ := io.ReadAll(q.Body)
				got = string(body)
				pushedFirst = refsOf(t, forge) != ""
			case q.URL.Path == "/lfs/verify":
				var o lfsObject
				json.NewDecoder(q.Body).Decode(&o)
				verified = o.OID
			default:
				git.ServeHTTP(w, q)
			}
		})
		source := t.TempDir()
		taltest.Git(t, source, "init", "-q", "-b", "main")
		e.must(os.WriteFile(filepath.Join(source, "a"), []byte(pointerFor(data)), 0o600))
		taltest.Git(t, source, "add", "-A")
		taltest.Git(t, source, "commit", "-q", "-m", "pointer")
		repo := e.repo("ana/app")
		im := e.importer(r.host())
		e.bundle(im, "ana/app", repo, source)
		e.wantDone(im, "ana/app")
		cleanup, err := e.s.PutObject(bg, repo, e.ana.Principal, format.ID(sha256.Sum256([]byte(data))), strings.NewReader(data), int64(len(data)))
		e.must(err)
		cleanup()

		e.mirrorStart("ana/app", r.URL+"/forge.git", r.password)
		wantFollow(t, e.mirrored(im, "ana/app"), "running", "")
		if got != data || verified != oidOf(data) || pushedFirst {
			t.Errorf("uploaded %q, verified %q, after the push: %v", got, verified, pushedFirst)
		}
		e.matches(forge, "ana/app")
	})
}
