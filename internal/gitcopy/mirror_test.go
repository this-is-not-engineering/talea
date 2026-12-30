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
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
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
		same := store.Overwrite{Ref: "refs/heads/back", Found: theirs}
		for _, many := range [][]store.Overwrite{slices.Repeat([]store.Overwrite{same}, 2), slices.Repeat([]store.Overwrite{same}, 1001)} {
			if err := run(many...); !errors.Is(err, format.ErrInvalid) {
				t.Errorf("overwrite of %d equal refs: %v", len(many), err)
			}
		}
		// An old value is no leave to overwrite.
		old := store.Overwrite{Ref: "refs/heads/back", Found: p.Diverged[0].Expected}
		e.must(run(old))
		// Until its run, only the same list again is taken.
		if err := run(same); !errors.Is(err, access.ErrConflict) {
			t.Fatal("a second list before the run:", err)
		}
		e.must(run(old))
		e.must(run())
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

// removed runs the removal of a text from a repository to its end; during runs
// while the repository is blocked and nothing is rewritten yet.
func (e *served) removed(name, text string, during ...func()) {
	e.t.Helper()
	r, err := e.s.RemovalCreate(bg, e.ana, store.RemovalCreateInput{Repo: name,
		Literals: []store.RemovalLiteral{{Find: text}}})
	e.must(err)
	jobs := func(until string) store.RemovalGetOutput {
		e.t.Helper()
		for range 100 {
			out, err := e.s.RemovalGet(bg, e.ana, store.RemovalRef{RemovalID: r.RemovalID})
			e.must(err)
			if out.State == until || out.Phase == until {
				return out
			}
			e.exec(`UPDATE jobs SET run_after=0, lease_until=0 WHERE kind IN ('removal_scan','removal_run')`)
			j, err := e.s.TakeJob(bg, RemovalKinds...)
			e.must(err)
			if j == nil {
				e.t.Fatalf("no job of a removal: %+v", out.Removal)
			}
			e.must(e.s.RunJob(bg, j, e.c.Removal))
		}
		e.t.Fatal("the removal does not end")
		return store.RemovalGetOutput{}
	}
	plan := jobs("ready")
	for _, f := range during {
		f()
	}
	_, err = e.s.RemovalStart(bg, e.ana, store.RemovalStartInput{RemovalID: r.RemovalID, PlanID: *plan.PlanID})
	e.must(err)
	jobs("done")
}

// A removal gives the commits new ids and writes no move: the mirror has to say
// that the forge still has the old ones, and overwrite replaces them.
func TestMirrorAfterRemoval(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		secret := "not-a-secret " + oidOf("of this test")
		r := newRemote(t)
		r.password = "s3cret-password"
		forge := emptyForge(t, r, "forge.git")
		source := t.TempDir()
		taltest.Git(t, source, "init", "-q", "-b", "main")
		e.must(os.WriteFile(filepath.Join(source, "key"), []byte(secret+"\n"), 0o600))
		taltest.Git(t, source, "add", "-A")
		taltest.Git(t, source, "commit", "-q", "-m", "a key")
		repo := e.repo("ana/app")
		im := e.importer(r.host())
		e.bundle(im, "ana/app", repo, source)
		e.wantDone(im, "ana/app")
		e.mirrorStart("ana/app", r.URL+"/forge.git", r.password)
		wantFollow(t, e.mirrored(im, "ana/app"), "running", "")
		old := trimmed(t, forge, "rev-parse", "main")

		e.removed("ana/app", secret)
		wantFollow(t, e.follow("ana/app"), "stopped", "removal")
		_, err := e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/app"})
		e.must(err)
		f := e.mirrored(im, "ana/app")
		wantFollow(t, f, "failing", "diverged")
		p := problemOf(t, f)
		if len(p.Diverged) != 1 || p.Diverged[0].Ref != "refs/heads/main" || p.Diverged[0].Found != old {
			t.Fatalf("diverged: %s", f.Problem)
		}
		_, err = e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/app",
			Overwrite: []store.Overwrite{{Ref: "refs/heads/main", Found: old}}})
		e.must(err)
		wantFollow(t, e.mirrored(im, "ana/app"), "running", "")
		e.matches(forge, "ana/app")
		if trimmed(t, forge, "rev-parse", "main") == old {
			t.Error("the forge still has the old commit")
		}
	})
}

// After a removal the old ids of a deleted branch are not known. The forge may
// still hold the secret under its name, or a commit that somebody put back:
// both are reported, and only overwrite deletes them.
func TestMirrorDeletedAcrossRemoval(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		secret := "not-a-secret " + oidOf("of this test")
		r := newRemote(t)
		r.password = "s3cret-password"
		forge := emptyForge(t, r, "forge.git")
		source := t.TempDir()
		taltest.Git(t, source, "init", "-q", "-b", "main")
		write := func(name, text string) {
			t.Helper()
			e.must(os.WriteFile(filepath.Join(source, name), []byte(text+"\n"), 0o600))
			taltest.Git(t, source, "add", "-A")
			taltest.Git(t, source, "commit", "-q", "-m", name)
		}
		write("plain", "plain")
		taltest.Git(t, source, "branch", "gone")
		taltest.Git(t, source, "checkout", "-q", "-b", "leak")
		write("key", secret)
		taltest.Git(t, source, "checkout", "-q", "main")
		repo := e.repo("ana/app")
		im := e.importer(r.host())
		e.bundle(im, "ana/app", repo, source)
		e.wantDone(im, "ana/app")
		e.mirrorStart("ana/app", r.URL+"/forge.git", r.password)
		wantFollow(t, e.mirrored(im, "ana/app"), "running", "")
		leak, plain := trimmed(t, forge, "rev-parse", "leak"), trimmed(t, forge, "rev-parse", "main")

		// Deleted on both sides, then put back on the forge.
		e.move("ana/app", "refs/heads/gone", "")
		wantFollow(t, e.mirrored(im, "ana/app"), "running", "")
		taltest.Git(t, forge, "update-ref", "refs/heads/gone", plain)

		e.removed("ana/app", secret, func() { e.move("ana/app", "refs/heads/leak", "") })
		_, err := e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/app"})
		e.must(err)
		f := e.mirrored(im, "ana/app")
		wantFollow(t, f, "failing", "diverged")
		p := problemOf(t, f)
		slices.SortFunc(p.Diverged, func(a, b divergedRef) int { return strings.Compare(a.Ref, b.Ref) })
		if len(p.Diverged) != 2 || p.Diverged[0].Ref != "refs/heads/gone" || p.Diverged[0].Found != plain ||
			p.Diverged[1].Ref != "refs/heads/leak" || p.Diverged[1].Found != leak {
			t.Fatalf("diverged: %s", f.Problem)
		}
		_, err = e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/app", Overwrite: []store.Overwrite{
			{Ref: "refs/heads/gone", Found: plain}, {Ref: "refs/heads/leak", Found: leak}}})
		e.must(err)
		wantFollow(t, e.mirrored(im, "ana/app"), "running", "")
		e.matches(forge, "ana/app")
	})
}

// A forge that does not take an object holds back the refs that reach it, and
// no other; and nothing counts as uploaded that did not arrive.
func TestMirrorLFSRefused(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		r := newRemote(t)
		r.password = "s3cret-password"
		forge := emptyForge(t, r, "forge.git")
		var mu sync.Mutex
		var mode, got string
		release := make(chan struct{})
		git := r.Config.Handler
		r.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			mu.Lock()
			now := mode
			mu.Unlock()
			switch {
			case strings.HasSuffix(q.URL.Path, "/info/lfs/objects/batch"):
				if code := map[string]int{"batch": 404, "501": 501, "507": 507, "509": 509}[now]; code != 0 {
					w.WriteHeader(code)
					return
				}
				var in struct{ Objects []lfsObject }
				json.NewDecoder(q.Body).Decode(&in)
				out := []lfsAnswer{}
				for _, o := range in.Objects {
					a := lfsAnswer{lfsObject: o, Actions: map[string]lfsAction{"upload": {Href: r.URL + "/lfs/put"}}}
					switch now {
					case "error":
						a.Actions, a.Error = nil, &lfsFault{422, "no"}
					case "wordless":
						a.Actions, a.Error = nil, &lfsFault{422, ""}
					case "silent":
						continue
					case "private":
						a.Actions["upload"] = lfsAction{Href: "https://127.0.0.2/x"}
					case "verify":
						a.Actions["verify"] = lfsAction{Href: r.URL + "/lfs/verify"}
					}
					out = append(out, a)
				}
				json.NewEncoder(w).Encode(map[string]any{"objects": out})
			case q.URL.Path == "/lfs/put":
				switch now {
				case "forbidden":
					w.WriteHeader(403)
				case "full":
					w.WriteHeader(507)
				case "found":
					http.Redirect(w, q, "/lfs/elsewhere", http.StatusFound)
				case "temporary":
					http.Redirect(w, q, "/lfs/again", http.StatusTemporaryRedirect)
				case "slow":
					select {
					case <-release:
					case <-q.Context().Done():
					}
				}
			case q.URL.Path == "/lfs/again":
				body, _ := io.ReadAll(q.Body)
				mu.Lock()
				got = string(body)
				mu.Unlock()
			case q.URL.Path == "/lfs/verify":
				w.WriteHeader(403)
			case strings.HasPrefix(q.URL.Path, "/lfs/"):
			default:
				git.ServeHTTP(w, q)
			}
		})
		defer close(release)

		const data, more = "bytes of a large file", "bytes of another one"
		source := t.TempDir()
		taltest.Git(t, source, "init", "-q", "-b", "main")
		write := func(name, text string) {
			t.Helper()
			e.must(os.WriteFile(filepath.Join(source, name), []byte(text), 0o600))
			taltest.Git(t, source, "add", "-A")
			taltest.Git(t, source, "commit", "-q", "-m", name)
		}
		write("plain", "plain\n")
		taltest.Git(t, source, "checkout", "-q", "-b", "large")
		write("a", pointerFor(data))
		taltest.Git(t, source, "checkout", "-q", "-b", "larger")
		write("b", pointerFor(more))
		repo := e.repo("ana/app")
		im := e.importer(r.host())
		e.bundle(im, "ana/app", repo, source)
		e.wantDone(im, "ana/app")
		for _, d := range []string{data, more} {
			cleanup, err := e.s.PutObject(bg, repo, e.ana.Principal, format.ID(sha256.Sum256([]byte(d))), strings.NewReader(d), int64(len(d)))
			e.must(err)
			cleanup()
		}
		e.mirrorStart("ana/app", r.URL+"/forge.git", r.password)
		set := func(m string) {
			mu.Lock()
			mode = m
			mu.Unlock()
		}
		run := func(m string) store.Follow {
			t.Helper()
			set(m)
			return e.mirrored(im, "ana/app")
		}
		onForge := func() string { return taltest.Git(t, forge, "for-each-ref", "--format=%(refname:short)") }

		for _, m := range []string{"error", "wordless", "silent", "batch", "501", "507", "509", "full", "forbidden", "verify", "found"} {
			f := run(m)
			wantFollow(t, f, "failing", "refused")
			p := problemOf(t, f)
			slices.SortFunc(p.Refused, func(a, b refusedRef) int { return strings.Compare(a.Ref, b.Ref) })
			if len(p.Refused) != 2 || p.Refused[0].Ref != "refs/heads/large" || p.Refused[1].Ref != "refs/heads/larger" {
				t.Fatalf("%s: %s", m, f.Problem)
			}
			if got := onForge(); got != "main\n" {
				t.Fatalf("%s: the forge has %q", m, got)
			}
		}

		short := lfsTotal
		lfsTotal = 300 * time.Millisecond
		t.Cleanup(func() { lfsTotal = short })
		wantFollow(t, run("slow"), "failing", "limit")
		lfsTotal = short

		wantFollow(t, run("private"), "stopped", "address")
		set("temporary")
		_, err := e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/app"})
		e.must(err)
		wantFollow(t, e.mirrored(im, "ana/app"), "running", "")
		if got != data && got != more {
			t.Errorf("after the redirect the forge got %q", got)
		}
		e.matches(forge, "ana/app")

		// Later: what the forge had is not walked again, and a new ref that does
		// not reach the refused object arrives.
		e.move("ana/app", "refs/heads/copy", "refs/heads/large")
		e.move("ana/app", "refs/heads/plain", "refs/heads/main")
		wantFollow(t, run("error"), "running", "")
		e.matches(forge, "ana/app")
	})
}

// repo_set archived is accepted during a switch: the switch gives up, and the
// follow can be stopped.
func TestSwitchArchived(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		r := newRemote(t)
		r.password = "s3cret-password"
		emptyForge(t, r, "forge.git")
		e.repo("ana/app")
		im := e.importer(r.host())
		e.mirrorStart("ana/app", r.URL+"/forge.git", r.password)
		_, _, err := e.s.FollowSwitch(bg, e.ana, store.FollowSwitchInput{Repo: "ana/app", Direction: "in"}, credentialKeyForTest)
		e.must(err)
		yes := true
		_, err = e.s.RepoSet(bg, e.ana, store.RepoSetInput{Repo: "ana/app", Archived: &yes})
		e.must(err)
		e.must(e.job(bg, im, "follow_switch"))
		f := e.follow("ana/app")
		if p := problemOf(t, f); f.State != "running" || f.Direction != "out" || p.Switch == nil || p.Switch.Reason != "denied" {
			t.Fatalf("got %s %s %s", f.Direction, f.State, f.Problem)
		}
		e.must(e.s.FollowStop(bg, e.ana, store.FollowInput{Repo: "ana/app"}))
	})
}

// A job whose repository has another one running goes back at once: waiting, it
// would hold a worker.
func TestRunBusy(t *testing.T) {
	im := &Importer{}
	repo := format.RowID{1}
	mu := &sync.Mutex{}
	mu.Lock()
	im.runs.Store(repo, mu)
	done := make(chan time.Duration, 1)
	go func() {
		again, _ := im.Run(bg, &store.Job{Repo: repo, Kind: "import"})
		done <- again
	}()
	select {
	case again := <-done:
		if again != busyPause {
			t.Error("the job is not put back:", again)
		}
	case <-time.After(10 * time.Second):
		t.Error("the job waits")
		mu.Unlock()
	}
}

// TestSwitchKillChild is the server that TestSwitchKill kills.
func TestSwitchKillChild(t *testing.T) {
	point := os.Getenv("TAL_CRASH")
	if point == "" {
		return
	}
	os.Setenv("TAL_TEST_KILL", point+":1")
	taltest.SetHook()
	importCA = os.Getenv("TAL_CRASH_CA")
	d, err := db.Open(bg, os.Getenv("TAL_CRASH_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	data := os.Getenv("TAL_CRASH_DIR")
	s := store.New(d, data)
	c := New(bg, Config{DB: d, Store: s, Limiter: access.NewLimiter(), DataDir: data, Server: format.RowID{9}})
	im, err := NewImporter(bg, c, credentialKeyForTest, []string{os.Getenv("TAL_CRASH_HOST")})
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.TakeJob(bg, "follow_switch")
	if err != nil || j == nil {
		t.Fatal("no job:", err)
	}
	t.Fatal("not killed:", s.RunJob(bg, j, im.Run))
}

// events.md, "Tests that prove it" 12: the home is killed at each step of both
// switches. In between nobody or one side writes, and the next start ends it.
func TestSwitchKill(t *testing.T) {
	for direction, points := range map[string][]string{
		"out": {"follow.moves_done", "follow.compared", "job.done"},
		"in":  {"follow.mode_set", "follow.compared", "job.done"},
	} {
		for _, point := range points {
			t.Run(direction+" "+point, func(t *testing.T) {
				eachServed(t, func(t *testing.T, e *served) {
					r := newRemote(t)
					r.password = "s3cret-password"
					forge := r.add(t, "app.git", generated(t))
					taltest.Git(t, forge, "config", "http.receivepack", "true")
					e.repo("ana/app")
					im := e.importer(r.host())
					e.followStart("ana/app", r.URL+"/app.git", r.password)
					wantFollow(t, e.followed(im, "ana/app"), "running", "")
					if direction == "in" {
						e.switchTo(im, "ana/app", "out")
					} else {
						foreign(t, forge, "trunk") // something for step 1 to move
					}
					_, _, err := e.s.FollowSwitch(bg, e.ana, store.FollowSwitchInput{Repo: "ana/app", Direction: direction}, credentialKeyForTest)
					e.must(err)
					e.c.Close()

					ctx, cancel := context.WithTimeout(bg, 90*time.Second)
					defer cancel()
					cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSwitchKillChild$")
					cmd.Env = append(os.Environ(), "TAL_CRASH="+point, "TAL_CRASH_DSN="+e.dsn, "TAL_CRASH_DIR="+e.data,
						"TAL_CRASH_CA="+importCA, "TAL_CRASH_HOST="+r.host())
					out, err := cmd.CombinedOutput()
					var exit *exec.ExitError
					if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
						t.Fatalf("the child did not die at %s: %v\n%s", point, err, out)
					}

					e.exec(`UPDATE homes SET epoch = epoch + 1`)
					e.exec(`UPDATE jobs SET lease_until = 0, run_after = 0`)
					e.connect()
					im = e.importer(r.host())
					// Never both: the forge writes only while this server refuses to.
					f := e.follow("ana/app")
					if mode := e.repoNow("ana/app").Mode; f.Direction == "in" && mode != "following" {
						t.Fatalf("after the kill: %s %s %s", f.Direction, mode, f.State)
					}
					j, err := e.s.TakeJob(bg, "follow_switch")
					e.must(err)
					if j != nil { // nil: the job had ended
						e.must(e.s.RunJob(bg, j, im.Run))
					}
					f = e.follow("ana/app")
					want := map[string]string{"out": "normal", "in": "following"}[direction]
					if mode := e.repoNow("ana/app").Mode; f.Direction != direction || f.State != "running" || mode != want || f.Problem != nil {
						t.Fatalf("at the end: %s %s %s %s", f.Direction, mode, f.State, f.Problem)
					}
					e.rows()
				})
			})
		}
	}
}

// A ref that the forge refuses for good keeps pushed_move at 0. A branch that
// the mirror pushed and that is deleted here after that is still deleted there,
// and a foreign branch under a name that was here before the first run is not.
func TestMirrorDeletesWhileOneRefIsRefused(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		r := newRemote(t)
		r.password = "s3cret-password"
		forge := emptyForge(t, r, "forge.git")
		repo := e.repo("ana/app")
		im := e.importer(r.host())
		e.bundle(im, "ana/app", repo, generated(t))
		e.wantDone(im, "ana/app")
		// The forge has a commit under a name that is made and deleted here.
		taltest.Git(t, forge, "fetch", "-q", e.copyDir(repo), "refs/heads/trunk:refs/heads/theirs")
		theirs := foreign(t, forge, "theirs")
		e.move("ana/app", "refs/heads/theirs", "refs/heads/trunk")
		e.move("ana/app", "refs/heads/theirs", "")
		e.must(os.WriteFile(filepath.Join(forge, "hooks", "update"), []byte("#!/bin/sh\n[ \"$1\" != refs/heads/side ]\n"), 0o700))
		e.mirrorStart("ana/app", r.URL+"/forge.git", r.password)
		wantFollow(t, e.mirrored(im, "ana/app"), "failing", "diverged")

		e.move("ana/app", "refs/heads/feat", "refs/heads/trunk")
		e.mirrored(im, "ana/app")
		trimmed(t, forge, "rev-parse", "--verify", "refs/heads/feat")
		e.move("ana/app", "refs/heads/feat", "")
		p := problemOf(t, e.mirrored(im, "ana/app"))
		if len(p.Diverged) != 1 || p.Diverged[0].Ref != "refs/heads/theirs" {
			t.Errorf("diverged: %+v", p.Diverged)
		}
		if got := refsOf(t, forge); strings.Contains(got, "refs/heads/feat") || !strings.Contains(got, theirs) {
			t.Error("the forge after the delete:", got)
		}
	})
}
