package gitcopy

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// removalJob takes the next job of a removal as the runner of this server does:
// a step of a repository whose home it is, or another one. nil: none is due.
func (e *served) removalJob() *store.Job {
	e.t.Helper()
	j, err := e.s.TakeHomeJob(bg, e.server, HomeRemovalKinds...)
	e.must(err)
	if j == nil {
		j, err = e.s.TakeJob(bg, RemovalKinds...)
		e.must(err)
	}
	return j
}

// atHomes runs a phase of removal_run, and the steps that it waits for.
func (e *served) atHomes(id format.RowID, phase func(context.Context, format.RowID, store.RemovalState) error) {
	e.t.Helper()
	for range 10 {
		st, err := e.s.RemovalStateOf(bg, id)
		e.must(err)
		err = phase(bg, id, st)
		if !errors.Is(err, errSteps) {
			e.must(err)
			return
		}
		for {
			j, err := e.s.TakeHomeJob(bg, e.server, HomeRemovalKinds...)
			e.must(err)
			if j == nil {
				break
			}
			e.must(e.s.RunJob(bg, j, e.c.Removal))
		}
	}
	e.t.Fatal("the steps are not done")
}

// removalJobs runs the jobs of removals that are due. A job that waited for
// steps that are done runs at once.
func (e *served) removalJobs() {
	e.t.Helper()
	stepped := false
	for {
		j := e.removalJob()
		if j == nil {
			if !stepped {
				return
			}
			stepped = false
			e.exec(`UPDATE jobs SET run_after=0 WHERE kind='removal_run' AND attempts=0`)
			continue
		}
		e.must(e.s.RunJob(bg, j, e.c.Removal))
		stepped = stepped || j.Kind == "removal_repo"
	}
}

// block is removal_create with a literal, and the scan.
func (e *served) block(literal string) format.RowID {
	e.t.Helper()
	made, err := e.s.RemovalCreate(bg, e.ana, store.RemovalCreateInput{Repo: "ana/app",
		Literals: []store.RemovalLiteral{{Find: literal}}})
	e.must(err)
	e.removalJobs()
	return made.RemovalID
}

func (e *served) startRemoval(id format.RowID) {
	e.t.Helper()
	got, err := e.s.RemovalGet(bg, e.ana, store.RemovalRef{RemovalID: id})
	e.must(err)
	if got.PlanID == nil {
		e.t.Fatalf("no plan: %+v", got)
	}
	_, err = e.s.RemovalStart(bg, e.ana, store.RemovalStartInput{RemovalID: id, PlanID: *got.PlanID})
	e.must(err)
}

func (e *served) removalDone(id format.RowID) {
	e.t.Helper()
	got, err := e.s.RemovalGet(bg, e.ana, store.RemovalRef{RemovalID: id})
	e.must(err)
	if got.State != "done" {
		e.t.Fatalf("the removal is %s %s: %s", got.State, got.Phase, got.LastError)
	}
}

// A land between the repair of the new copy and its check does not fail the
// removal.
func TestRemovalLandWhileOpening(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "leaked-0123456789-abcdefgh"
		repo := e.repo("ana/app")
		tip := e.commit(repo, "one", map[string]string{"s.env": "S=" + secret})
		e.set(repo, "refs/heads/main", format.ID{}, tip)
		trimmed(t, t.TempDir(), "clone", "--quiet", e.url("ana/app"), "was")
		id := e.block(secret)
		e.startRemoval(id)
		next := e.commit(repo, "meanwhile", map[string]string{"s.env": "S=", "l": "x"}, tip)
		landed := false
		// The hook runs in a goroutine of the copy: it must not end it with Fatal.
		fault.Hook = func(point string) {
			if point != "removal.open_repaired" || landed {
				return
			}
			landed = true
			epoch, err := e.s.Epoch(bg, repo, e.server)
			if err == nil {
				_, err = e.s.MoveRefs(bg, store.MoveCall{Repo: repo, Caller: e.ana, Epoch: epoch, Via: "ref_set",
					Moves: []store.Move{move("refs/heads/main", tip, next)}})
			}
			if err != nil {
				t.Error(err)
			}
		}
		defer func() { fault.Hook = nil }()
		e.removalJobs()
		if !landed {
			t.Fatal("the point was not reached")
		}
		e.removalDone(id)
		dir := t.TempDir()
		trimmed(t, dir, "clone", "--quiet", e.url("ana/app"), "now")
		if log := trimmed(t, dir+"/now", "log", "--format=%s", "origin/main"); !strings.HasPrefix(log, "meanwhile") {
			t.Errorf("the log after the removal: %q", log)
		}
	})
}

// A push of many refs over the same commits asks about each commit once.
func TestPushOfManyRefsAfterRemoval(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		pool, err := e.c.pool(bg, repo)
		e.must(err)
		id := format.RowID{5}
		e.exec(`INSERT INTO removals (removal_id, case_id, pool_id, state, phase, whole_repo, reason, created_by, created_at)
			VALUES ($1,$1,$2,'done','',0,'',$3,0)`, id[:], pool[:], e.ana.Principal[:])
		e.exec(`INSERT INTO retired_git_ids (pool_id, git_id, kind, native_id, removal_id) VALUES ($1,$2,'commit',$2,$3)`,
			pool[:], make([]byte, 20), id[:])

		dir := t.TempDir()
		var stream strings.Builder
		for i := range 1000 {
			fmt.Fprintf(&stream, "commit refs/x/tip\nmark :%d\ncommitter a <a@b> %d +0000\ndata 1\nm\n", i+1, i)
		}
		e.must(Run(bg, Command{Args: []string{"init", "--quiet", "--bare", dir}}))
		e.must(Run(bg, Command{GitDir: dir, Args: []string{"fast-import", "--quiet"}, Stdin: strings.NewReader(stream.String())}))
		var tip format.GitID
		e.must(tip.UnmarshalText([]byte(trimmed(t, dir, "--git-dir=.", "rev-parse", "refs/x/tip"))))
		trimmed(t, dir, "--git-dir=.", "update-ref", "-d", "refs/x/tip")

		kept := make([]pushedKept, 100)
		for i := range kept {
			kept[i] = pushedKept{pushCommand: pushCommand{Ref: "refs/heads/b" + strconv.Itoa(i)}, new: tip}
		}
		took := func(n int) time.Duration {
			start := time.Now()
			e.must(e.c.oldHistory(bg, dir, repo, pool, kept[:n], map[format.GitID]format.GitID{tip: tip}))
			return time.Since(start)
		}
		one, many := took(1), took(100)
		if many > 10*one+500*time.Millisecond {
			t.Errorf("100 refs took %v, one takes %v", many, one)
		}
	})
}

// A removal ends a push that is being received from a repository that it closes
// (removal.md, "Step 3: the block").
func TestRemovalCutsRunningPush(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		e.repo("ana/r")
		_, print := e.sshKey()
		e.must(e.c.Hooks())
		// The commands and the head of the pack, then nothing.
		begin := pkt(strings.Repeat("0", 40)+" "+strings.Repeat("1", 40)+" refs/heads/x\x00report-status\n") + "0000PACK\x00\x00\x00\x02\x00\x00\x00\x01"

		// By hand: a client of net/http waits for its own body before it reports.
		conn, err := net.Dial("tcp", e.web.Listener.Addr().String())
		e.must(err)
		defer conn.Close()
		fmt.Fprintf(conn, "POST /ana/r.git/git-receive-pack HTTP/1.1\r\nHost: example.invalid\r\nAuthorization: Basic %s\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n",
			base64.StdEncoding.EncodeToString([]byte("git:"+e.token)), len(begin), begin)
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			io.Copy(io.Discard, conn) // until the server closes
		}()
		ssh := e.sshRun("git-receive-pack", print, 0)
		ssh.until(t, "0000")
		go io.WriteString(ssh.in, begin)

		time.Sleep(time.Second) // until both git processes wait for the pack
		select {
		case <-answered:
			t.Fatal("the push over HTTP ended before the block")
		default:
		}
		_, err = e.s.RemovalCreate(bg, e.ana, store.RemovalCreateInput{Repo: "ana/r", WholeRepo: true,
			Literals: []store.RemovalLiteral{{Find: "not-a-real-secret-text"}}})
		e.must(err)
		e.must(e.s.StopRemoving(bg))
		select {
		case <-answered:
		case <-time.After(10 * time.Second):
			t.Error("the push over HTTP goes on")
		}
		ssh.end(t)
	})
}

// holding gives the files below dir that hold text, also inside a compressed one.
func holding(t *testing.T, dir, text string) (found []string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(path)
		if z, e := gzip.NewReader(bytes.NewReader(b)); strings.HasSuffix(path, ".gz") && e == nil {
			b, err = io.ReadAll(z)
		}
		if bytes.Contains(b, []byte(text)) {
			found = append(found, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// A removal ends whose path takes a file that is gone: the new git copy and the
// purge need none of its bytes.
func TestRemovalOfLostFile(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		tip := e.commit(repo, "one", map[string]string{".env": "a template", "f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, tip)
		trimmed(t, t.TempDir(), "clone", "--quiet", e.url("ana/app"), "was")
		lost := format.ID(sha256.Sum256([]byte("a template")))
		files, err := filepath.Glob(filepath.Join(e.c.DataDir, "contents", "*", "*", lost.String()+".*"))
		e.must(err)
		if len(files) != 1 {
			t.Fatal(files)
		}
		e.must(os.Remove(files[0]))
		made, err := e.s.RemovalCreate(bg, e.ana, store.RemovalCreateInput{Repo: "ana/app",
			Files: []store.RemovalFile{{Path: ".env"}}})
		e.must(err)
		e.removalJobs()
		e.startRemoval(made.RemovalID)
		e.removalJobs()
		e.removalDone(made.RemovalID)
		dir := t.TempDir()
		trimmed(t, dir, "clone", "--quiet", e.url("ana/app"), "now")
		if got := trimmed(t, dir+"/now", "show", "origin/main:.env"); !strings.HasPrefix(got, "erased ") {
			t.Errorf(".env is %q", got)
		}
	})
}

// What the collector dropped, an upload and an LFS object with the same bytes
// are gone after the removal (removal.md, test 11).
func TestRemovalLeftovers(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		tip := e.commit(repo, "clean", map[string]string{"f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, tip)
		const secret = "leaked-0123456789-abcdefgh"
		e.commit(repo, "dropped, its bytes nowhere else", map[string]string{"old": "old=" + secret + "\n"}, tip)
		e.exec(`UPDATE drafts SET expires_at=1 WHERE changeset_id<>$1`, tip[:])
		_, err := e.s.Expire(bg)
		e.must(err)

		data := []byte("key=" + secret + "\n")
		up, err := e.s.Upload(bg, repo, e.ana.Principal, bytes.NewReader(data), int64(len(data)))
		e.must(err)
		_, err = e.s.PutObject(bg, repo, e.ana.Principal, up.ID, bytes.NewReader(data), int64(len(data)))
		e.must(err)
		if n := len(holding(t, e.c.DataDir, secret)); n < 2 {
			t.Fatalf("the test finds the text in %d files", n)
		}

		id := e.block(secret)
		e.startRemoval(id)
		e.removalJobs()
		e.removalDone(id)
		if found := holding(t, e.c.DataDir, secret); len(found) > 0 {
			t.Error("the text is still in", found)
		}
	})
}

// forkOfClean is ana/app and ana/fork, made before the secret came to app: the
// scan has nothing to do with the fork.
func (e *served) forkOfClean(secret string) (app, fork format.RowID, clean format.ID) {
	e.t.Helper()
	app = e.repo("ana/app")
	clean = e.commit(app, "clean", map[string]string{"f": "1\n"})
	e.set(app, "refs/heads/main", format.ID{}, clean)
	made, err := e.s.RepoFork(bg, e.ana, e.server, store.RepoForkInput{Repo: "ana/app", To: "ana/fork"})
	e.must(err)
	e.forkJobs("base", "git_copy")
	e.set(app, "refs/heads/main", clean, e.commit(app, "secret", map[string]string{"s.env": "S=" + secret}, clean))
	return app, made.ID, clean
}

// A fork that the scan opened and that gets the text before the start is closed
// again and rewritten.
func TestRemovalForkOpenedByScan(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "pw-4711-abc"
		e.forkOfClean(secret)
		e.must(e.c.Hooks())
		was := t.TempDir()
		trimmed(t, was, "clone", "--quiet", e.url("ana/fork"), "was")
		id := e.block(secret)
		if mode := e.repoNow("ana/fork").Mode; mode != "normal" {
			t.Fatal("the scan did not open the fork:", mode)
		}
		e.must(os.WriteFile(filepath.Join(was, "was", "t.env"), []byte("T="+secret+"\n"), 0o600))
		trimmed(t, was+"/was", "add", "t.env")
		trimmed(t, was+"/was", "-c", "user.name=ana", "-c", "user.email=ana@example.com", "commit", "--quiet", "-m", "in the fork")
		trimmed(t, was+"/was", "push", "--quiet", "origin", "HEAD:main")
		e.startRemoval(id)
		e.removalJobs()
		e.removalDone(id)
		dir := t.TempDir()
		trimmed(t, dir, "clone", "--quiet", e.url("ana/fork"), "now")
		if log := trimmed(t, dir+"/now", "log", "--all", "-p"); strings.Contains(log, secret) || !strings.Contains(log, "in the fork") {
			t.Error("the clone of the fork:", log)
		}
		faults, err := NoRetired(bg, e.s, e.c.DataDir, func(f store.Fault) { t.Error(f) })
		e.must(err)
		if faults != 0 {
			t.Error(faults, "faults")
		}
		// The fork borrows from the base: both copies are sound.
		if found, sum := e.checkCopies(true); len(found) != 0 || sum.Copies != 2 {
			t.Error("tal verify:", found, sum.Copies)
		}
	})
}

// A damaged copy of one unchanged fork leaves that one closed and does not stop
// the removal.
func TestRemovalDamagedForkCopy(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "leaked-0123456789-abcdefgh"
		_, fork, _ := e.forkOfClean(secret)
		trimmed(t, t.TempDir(), "clone", "--quiet", e.url("ana/fork"), "was")
		heads, err := filepath.Glob(filepath.Join(e.c.DataDir, "git", fork.String(), "*", "r.git", "HEAD"))
		e.must(err)
		if len(heads) != 1 {
			t.Fatal("no copy of the fork:", heads)
		}
		e.must(os.Remove(heads[0]))
		id := e.block(secret)
		if mode := e.repoNow("ana/fork").Mode; mode != "removing" {
			t.Error("the fork with the damaged copy is", mode)
		}
		e.startRemoval(id)
		e.removalJobs()
		e.removalDone(id)
		trimmed(t, t.TempDir(), "clone", "--quiet", e.url("ana/fork"), "now")
	})
}

// A fork that the scan opened and that gets the text before the start keeps
// nothing of it on disk: also when it drops it again, when the move is refused
// or when the draft ends.
func TestRemovalForkDropsBeforeStart(t *testing.T) {
	const secret = "pw-4711-abc"
	commit := []string{"commit", "--quiet", "--allow-empty", "-m", secret}
	for _, c := range []struct{ name, ref string }{
		{"branch", "refs/heads/more"},
		{"tag", "refs/tags/more"},
		{"refused tag", "refs/tags/more"},
		{"ended draft", "refs/heads/more"},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachServed(t, func(t *testing.T, e *served) {
				_, fork, _ := e.forkOfClean(secret)
				e.must(e.c.Hooks())
				dir := t.TempDir()
				trimmed(t, dir, "clone", "--quiet", e.url("ana/fork"), "was")
				was := dir + "/was"
				if c.name == "refused tag" {
					trimmed(t, was, "tag", "-m", "clean", "more")
					trimmed(t, was, "push", "--quiet", "origin", c.ref)
				}
				id := e.block(secret)
				if mode := e.repoNow("ana/fork").Mode; mode != "normal" {
					t.Fatal("the scan did not open the fork:", mode)
				}
				if c.ref == "refs/tags/more" {
					trimmed(t, was, "tag", "--force", "-m", secret, "more")
				} else {
					trimmed(t, was, commit...)
					trimmed(t, was, "update-ref", c.ref, "HEAD")
				}
				var pushed format.GitID
				e.must(pushed.UnmarshalText([]byte(trimmed(t, was, "rev-parse", c.ref))))
				if c.name == "refused tag" {
					// git exits with 1 for a refused ref.
					out := trimmed(t, was, "-c", "alias.try=!git push --force origin "+c.ref+" 2>&1 || true", "try")
					if !strings.Contains(out, "a tag is never moved") {
						t.Fatal("the push:", out)
					}
				} else {
					trimmed(t, was, "push", "--quiet", "origin", c.ref)
					trimmed(t, was, "push", "--quiet", "origin", ":"+c.ref)
				}
				if c.name == "ended draft" {
					e.exec(`UPDATE drafts SET expires_at=1 WHERE repo_id=$1`, fork[:])
					_, err := e.s.Expire(bg)
					e.must(err)
				}
				e.startRemoval(id)
				e.removalJobs()
				e.removalDone(id)
				has, err := e.c.holds(bg, fork, []format.GitID{pushed})
				e.must(err)
				if has {
					t.Error("the fork still has the object")
				}
				faults, err := NoRetired(bg, e.s, e.c.DataDir, func(f store.Fault) { t.Error(f) })
				e.must(err)
				if faults != 0 {
					t.Error(faults, "faults")
				}
				trimmed(t, t.TempDir(), "clone", "--quiet", e.url("ana/fork"), "now")
			})
		})
	}
}

// An old copy that is damaged beyond its HEAD does not stop the removal: the
// repository gets a copy from the rows.
func TestRemovalDamagedOldCopy(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "leaked-0123456789-abcdefgh"
		repo := e.repo("ana/app")
		clean := e.commit(repo, "clean", map[string]string{"f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, clean)
		e.set(repo, "refs/heads/main", clean, e.commit(repo, "secret", map[string]string{"s.env": "S=" + secret}, clean))
		trimmed(t, t.TempDir(), "clone", "--quiet", e.url("ana/app"), "was")
		// A blob that the removal does not change is lost: the objects are
		// unpacked, so that this one can be taken out.
		dir := e.copyDir(repo)
		packs, err := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.pack"))
		e.must(err)
		for i, p := range packs {
			aside := filepath.Join(t.TempDir(), strconv.Itoa(i))
			e.must(os.Rename(p, aside))
			e.must(os.Remove(strings.TrimSuffix(p, "pack") + "idx"))
			f, err := os.Open(aside)
			e.must(err)
			e.must(Run(bg, Command{GitDir: dir, Args: []string{"unpack-objects", "-q"}, Stdin: f}))
			e.must(f.Close())
		}
		e.must(os.Remove(filepath.Join(dir, "objects", "d0", "0491fd7e5bb6fa28c517a0bb32b8b506539d4d")))
		id := e.block(secret)
		e.startRemoval(id)
		// A clone works before the purge too.
		e.must(e.s.RemovalRewrite(bg, id))
		e.atHomes(id, e.c.removalCopies)
		e.atHomes(id, e.c.removalOpen)
		trimmed(t, t.TempDir(), "clone", "--quiet", e.url("ana/app"), "before-purge")
		e.removalJobs()
		e.removalDone(id)
		now := t.TempDir()
		trimmed(t, now, "clone", "--quiet", e.url("ana/app"), "now")
		if log := trimmed(t, now+"/now", "log", "-p"); strings.Contains(log, secret) || !strings.Contains(log, "+1") {
			t.Error("the clone:", log)
		}
	})
}

// forkJobs runs the jobs of new forks, also those that wait.
func (e *served) forkJobs(kinds ...string) {
	e.t.Helper()
	work := map[string]func(context.Context, *store.Job) (time.Duration, error){"base": e.c.Base, "git_copy": e.c.ForkCopy}
	for _, kind := range kinds {
		e.exec(`UPDATE jobs SET run_after=0 WHERE kind=$1`, kind)
		for {
			j, err := e.s.TakeJob(bg, kind)
			e.must(err)
			if j == nil {
				break
			}
			e.must(e.s.RunJob(bg, j, work[kind]))
		}
	}
}

// A fork without a copy, which the scan opens, borrows no base with the text:
// neither one that is built during the removal, also just before the switch, nor
// one from before it.
func TestRemovalForkWithoutCopy(t *testing.T) {
	const secret = "leaked-0123456789-abcdefgh"
	for _, c := range []struct {
		name                   string
		before, then, atSwitch []string
	}{
		{"base during the removal", nil, []string{"base", "git_copy"}, nil},
		{"base from before", []string{"base"}, []string{"git_copy"}, nil},
		{"base during the switch", nil, nil, []string{"base"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachServed(t, func(t *testing.T, e *served) {
				app := e.repo("ana/app")
				clean := e.commit(app, "clean", map[string]string{"f": "1\n"})
				e.set(app, "refs/heads/main", format.ID{}, clean)
				_, err := e.s.RepoFork(bg, e.ana, e.server, store.RepoForkInput{Repo: "ana/app", To: "ana/fork"})
				e.must(err)
				e.set(app, "refs/heads/main", clean, e.commit(app, "secret", map[string]string{"s.env": "S=" + secret}, clean))
				e.forkJobs(c.before...)
				id := e.block(secret)
				e.forkJobs(c.then...)
				e.startRemoval(id)
				fault.Hook = func(point string) {
					if point == "removal.switch_round" {
						e.forkJobs(c.atSwitch...)
					}
				}
				defer func() { fault.Hook = nil }()
				e.removalJobs()
				fault.Hook = nil
				e.removalDone(id)
				e.forkJobs("base", "git_copy")
				trimmed(t, t.TempDir(), "clone", "--quiet", e.url("ana/fork"), "now")
				faults, err := NoRetired(bg, e.s, e.c.DataDir, func(f store.Fault) { t.Error(f) })
				e.must(err)
				if faults != 0 {
					t.Error(faults, "faults")
				}
				if found := holding(t, e.c.DataDir, secret); len(found) > 0 {
					t.Error("the text is still in", found)
				}
			})
		})
	}
}

// What arrives during a round, on what that round rewrites, is rewritten by the
// next one.
func TestRemovalArrivesInRound(t *testing.T) {
	const secret = "pw-4711-abc" // short and without keep_out: a commit may have it
	for _, c := range []struct {
		name string
		in   store.RemovalCreateInput
		tag  bool
	}{
		{"file without rev", store.RemovalCreateInput{Files: []store.RemovalFile{{Path: "env"}}}, false},
		{"literal in a file", store.RemovalCreateInput{Literals: []store.RemovalLiteral{{Find: secret}}}, false},
		{"literal in a tag", store.RemovalCreateInput{Literals: []store.RemovalLiteral{{Find: secret}}}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachServed(t, func(t *testing.T, e *served) {
				repo := e.repo("ana/app")
				pool, err := e.c.pool(bg, repo)
				e.must(err)
				tip := e.commit(repo, "one", map[string]string{"env": "K=" + secret})
				e.set(repo, "refs/heads/main", format.ID{}, tip)
				c.in.Repo = "ana/app"
				made, err := e.s.RemovalCreate(bg, e.ana, c.in)
				e.must(err)
				e.removalJobs()
				e.startRemoval(made.RemovalID)
				var tag format.ID
				arrived := false
				fault.Hook = func(point string) {
					if point != "removal.searched" || arrived {
						return
					}
					arrived = true
					if c.tag {
						on, err := e.s.GitCommit(bg, pool, tip)
						e.must(err)
						text := []byte("tag v1\ntagger ana <ana@example.com> 1700000000 +0000\n\n" + secret + "\n")
						git := format.GitHash("tag", format.TagBytes(on.Git, format.TargetChangeset, text))
						b, err := e.s.NewBulk(bg, repo, nil)
						e.must(err)
						ids, _, err := b.Tags(bg, []store.Tag{{Git: git, Target: on.Git, Kind: format.TargetChangeset, Tail: text}})
						e.must(err)
						tag = ids[git]
						return
					}
					next := e.commit(repo, "meanwhile", map[string]string{"env": "K=2 " + secret}, tip)
					epoch, err := e.s.Epoch(bg, repo, e.server)
					e.must(err)
					_, err = e.s.MoveRefs(bg, store.MoveCall{Repo: repo, Caller: e.ana, Epoch: epoch, Via: "ref_set",
						Moves: []store.Move{move("refs/heads/main", tip, next)}})
					e.must(err)
				}
				defer func() { fault.Hook = nil }()
				e.removalJobs()
				if !arrived {
					t.Fatal("the point was not reached")
				}
				e.removalDone(made.RemovalID)
				if c.tag {
					text, err := e.s.ReadTag(bg, repo, pool, tag)
					e.must(err)
					if bytes.Contains(text, []byte(secret)) {
						t.Errorf("the tag still says %q", text)
					}
				}
				if found := holding(t, e.c.DataDir, secret); len(found) > 0 {
					t.Error("the text is still in", found)
				}
			})
		})
	}
}

// A push of the same rewrite, by git, after the new copy is built: the removal
// takes another id and brings the copy to it.
func TestRemovalSameRewritePushed(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "pw-4711-abc"
		app := e.repo("ana/app")
		e.set(app, "refs/heads/main", format.ID{}, e.commit(app, "clean", map[string]string{"f": "1\n"}))
		_, err := e.s.RepoFork(bg, e.ana, e.server, store.RepoForkInput{Repo: "ana/app", To: "ana/fork"})
		e.must(err)
		e.forkJobs("base", "git_copy")
		e.must(e.c.Hooks())
		dir := t.TempDir()
		trimmed(t, dir, "clone", "--quiet", e.url("ana/app"), "was")
		was := dir + "/was"
		// Fixed name and time: the same file and message give the same commit.
		write := func(text string) {
			e.must(os.WriteFile(filepath.Join(was, "s.env"), []byte("S="+text+"\n"), 0o600))
			trimmed(t, was, "add", "s.env")
			trimmed(t, was, "commit", "--quiet", "-m", "settings")
		}
		write(secret)
		trimmed(t, was, "push", "--quiet", "origin", "HEAD:main")
		id := e.block(secret)
		e.startRemoval(id)
		same := ""
		fault.Hook = func(point string) {
			if point != "removal.copies" || same != "" {
				return
			}
			trimmed(t, was, "checkout", "--quiet", "-b", "again", "HEAD^")
			write("***REMOVED***")
			same = trimmed(t, was, "rev-parse", "HEAD")
			trimmed(t, was, "push", "--quiet", e.url("ana/fork"), "HEAD:again")
		}
		defer func() { fault.Hook = nil }()
		e.removalJobs()
		if same == "" {
			t.Fatal("the point was not reached")
		}
		e.removalDone(id)
		trimmed(t, dir, "clone", "--quiet", e.url("ana/app"), "now")
		raw := trimmed(t, dir+"/now", "cat-file", "commit", "origin/main")
		if !strings.Contains(raw, "\nx-duplicate 1\n") || trimmed(t, dir+"/now", "show", "origin/main:s.env") != "S=***REMOVED***" {
			t.Error("the commit of the source:", raw)
		}
		trimmed(t, dir, "clone", "--quiet", e.url("ana/fork"), "fork")
		if got := trimmed(t, dir+"/fork", "rev-parse", "origin/again"); got != same {
			t.Error("the pushed commit:", got, same)
		}
		faults, err := NoRetired(bg, e.s, e.c.DataDir, func(f store.Fault) { t.Error(f) })
		e.must(err)
		if found, _ := e.checkCopies(true); faults != 0 || len(found) != 0 {
			t.Error("tal verify:", faults, found)
		}
		if found := holding(t, e.c.DataDir, secret); len(found) > 0 {
			t.Error("the text is still in", found)
		}
	})
}

// A push of the same rewrite when the new copies and base are built: they are
// built again, so they keep their deltas and the base has no tip without a row.
func TestRemovalSameRewritePushedAfterCopies(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "pw-4711-abc"
		app := e.repo("ana/app")
		root := e.commit(app, "clean", map[string]string{"f": "1\n"})
		e.set(app, "refs/heads/main", format.ID{}, root)
		// The open repository that takes the push: it is made before what is
		// removed arrives, and gets no git copy that could borrow it.
		fork := func(to string) format.RowID {
			made, err := e.s.RepoFork(bg, e.ana, e.server, store.RepoForkInput{Repo: "ana/app", To: to})
			e.must(err)
			return made.ID
		}
		fork("ana/other")
		e.exec(`DELETE FROM jobs WHERE kind IN ('base','git_copy')`)
		e.must(e.c.Hooks())
		dir := t.TempDir()
		trimmed(t, dir, "clone", "--quiet", e.url("ana/app"), "was")
		was := dir + "/was"
		commit := func(message, name, text string) string {
			e.must(os.WriteFile(filepath.Join(was, name), []byte(text), 0o600))
			trimmed(t, was, "add", name)
			trimmed(t, was, "commit", "--quiet", "-m", message)
			return trimmed(t, was, "rev-parse", "HEAD")
		}
		// A file that changes a little in each commit: only deltas keep it small.
		settings := commit("settings", "s.env", "S="+secret+"\n")
		random := rand.New(rand.NewPCG(1, 2))
		lines := make([]string, 1000)
		for i := range lines {
			lines[i] = fmt.Sprintf("%016x%016x", random.Uint64(), random.Uint64())
		}
		for i := range 20 {
			lines[i] = "changed"
			commit(fmt.Sprint("change ", i), "data", strings.Join(lines, "\n"))
		}
		commit("later", "l", "l\n")
		trimmed(t, was, "push", "--quiet", "origin", "HEAD:work")
		affected := fork("ana/fork")
		e.forkJobs("base", "git_copy")

		pool, err := e.c.pool(bg, app)
		e.must(err)
		base := func() (dir string, tips []format.GitID) {
			b, _, err := e.s.BaseOf(bg, pool, format.RowID{})
			e.must(err)
			if b == nil {
				t.Fatal("no base")
			}
			return filepath.Join(e.c.baseDir(b.ID), "r.git"), b.Tips
		}
		old, _ := base()
		was1 := packBytes(t, old) // all of the history, with deltas

		id := e.block(secret)
		e.startRemoval(id)
		pushed := false
		fault.Hook = func(point string) {
			if point != "removal.switch_round" || pushed {
				return
			}
			pushed = true
			trimmed(t, was, "checkout", "--quiet", "-b", "again", settings+"^")
			commit("settings", "s.env", "S=***REMOVED***\n")
			trimmed(t, was, "push", "--quiet", e.url("ana/other"), "HEAD:again")
		}
		defer func() { fault.Hook = nil }()
		e.removalJobs()
		if !pushed {
			t.Fatal("the point was not reached")
		}
		e.removalDone(id)
		now, tips := base()
		for name, dir := range map[string]string{"the source": e.copyDir(app), "the fork": e.copyDir(affected), "the base": now} {
			if got := packBytes(t, dir); got > was1+was1/5 {
				t.Errorf("%s has %d bytes, the old base had %d", name, got, was1)
			}
		}
		rows, err := e.s.Reachable(bg, app, tips)
		e.must(err)
		if len(tips) == 0 || slices.Contains(rows, false) {
			t.Error("tips of the base without a row:", tips, rows)
		}
		trimmed(t, dir, "clone", "--quiet", e.url("ana/app"), "now")
		if raw := trimmed(t, dir+"/now", "cat-file", "commit", "origin/work~21"); !strings.Contains(raw, "\nx-duplicate 1\n") {
			t.Error("the commit of the source:", raw)
		}
		faults, err := NoRetired(bg, e.s, e.c.DataDir, func(f store.Fault) { t.Error(f) })
		e.must(err)
		if found, _ := e.checkCopies(true); faults != 0 || len(found) != 0 {
			t.Error("tal verify:", faults, found)
		}
		if found := holding(t, e.c.DataDir, secret); len(found) > 0 {
			t.Error("the text is still in", found)
		}
	})
}

// A fork that dropped a branch of the base does not reach the new tip of it, and
// its new copy still borrows from the new base.
func TestRemovalForkWithoutABaseTip(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "pw-4711-abc"
		app := e.repo("ana/app")
		root := e.commit(app, "clean", map[string]string{"f": "1\n"})
		tip := e.commit(app, "settings", map[string]string{"s.env": "S=" + secret}, root)
		e.set(app, "refs/heads/main", format.ID{}, root)
		e.set(app, "refs/heads/work", format.ID{}, tip)
		made, err := e.s.RepoFork(bg, e.ana, e.server, store.RepoForkInput{Repo: "ana/app", To: "ana/fork"})
		e.must(err)
		e.forkJobs("base", "git_copy")
		e.set(made.ID, "refs/heads/work", tip, format.ID{})
		id := e.block(secret)
		e.startRemoval(id)
		e.removalJobs()
		e.removalDone(id)
		if found := holding(t, e.c.DataDir, secret); len(found) > 0 {
			t.Error("the text is still in", found)
		}
	})
}

// A repository that the removal does not change stays closed while its copy
// holds one of the old objects, whatever brought it there.
func TestRemovalCleanKeepsOldObjectsClosed(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "leaked-0123456789-abcdefgh"
		app, fork, _ := e.forkOfClean(secret)
		trimmed(t, e.copyDir(fork), "fetch", "--quiet", "--no-tags", e.copyDir(app), "refs/heads/main")
		id := e.block(secret)
		if mode := e.repoNow("ana/fork").Mode; mode != "removing" {
			t.Error("the fork with the old objects is", mode)
		}
		e.startRemoval(id)
		e.removalJobs()
		e.removalDone(id)
		now := t.TempDir()
		trimmed(t, now, "clone", "--quiet", e.url("ana/fork"), "now")
		if found := holding(t, filepath.Join(e.data, "git", fork.String()), secret); len(found) > 0 {
			t.Error("the fork still has the text in", found)
		}
	})
}

// A commit of just before the first removal was not searched by it, so its new
// copy gets the commit only as it opens, also while a second removal of the pool
// blocks it. The second builds its own copy afterwards.
func TestRemovalOpensBesideASecondBlock(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const one, two = "first-secret-0123456789", "other-secret-9876543210"
		app := e.repo("ana/app")
		a := e.commit(app, "one", map[string]string{"a": one})
		e.set(app, "refs/heads/main", format.ID{}, a)
		// No child of the first: one would be rewritten, and so be in the view.
		e.set(app, "refs/heads/side", format.ID{}, e.commit(app, "two", map[string]string{"b": two}))
		e.copyDir(app)
		first := e.block(one)
		e.startRemoval(first)
		second := e.block(two) // before the first has run
		e.removalDone(first)
		if _, err := stock(t, t.TempDir(), "clone", "--quiet", e.url("ana/app"), "now"); err == nil {
			t.Error("a clone while the second removal blocks")
		}
		e.startRemoval(second)
		e.removalJobs()
		e.removalDone(second)
		now := t.TempDir()
		trimmed(t, now, "clone", "--quiet", "--mirror", e.url("ana/app"), "now")
		if log := trimmed(t, now+"/now", "log", "--all", "-p"); strings.Contains(log, one) || strings.Contains(log, two) || !strings.Contains(log, "two") {
			t.Error("the clone:", log)
		}
	})
}

// A text that may come again lands between the switch and the opening, and the
// copy is not open, as after a start. The own block of the removal does not stop
// it from opening.
func TestRemovalOpensWithATextThatMayComeAgain(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		app := e.repo("ana/app")
		e.set(app, "refs/heads/main", format.ID{}, e.commit(app, "one", map[string]string{"a": "hunter2\n"}))
		e.copyDir(app)
		no := false
		made, err := e.s.RemovalCreate(bg, e.ana, store.RemovalCreateInput{Repo: "ana/app", Literals: []store.RemovalLiteral{{Find: "hunter2", KeepOut: &no}}})
		e.must(err)
		id := made.RemovalID
		until := func(phase string) {
			for range 50 {
				st, err := e.s.RemovalStateOf(bg, id)
				e.must(err)
				if st.Phase == phase {
					return
				}
				e.exec("UPDATE jobs SET run_after=0, lease_until=0 WHERE kind LIKE 'removal%'")
				if j := e.removalJob(); j != nil {
					e.must(e.s.RunJob(bg, j, e.c.Removal))
				}
			}
			t.Fatal("never", phase)
		}
		until("ready")
		e.startRemoval(id)
		until("open")
		e.c.copyOf(app).set("", 0)
		late := e.commit(app, "two", map[string]string{"b": "the old one was hunter2\n"})
		epoch, err := e.s.Epoch(bg, app, e.server)
		e.must(err)
		out, err := e.s.MoveRefs(bg, store.MoveCall{Repo: app, Caller: e.ana, Epoch: epoch, Via: "ref_set", Moves: []store.Move{move("refs/heads/side", format.ID{}, late)}})
		e.must(err)
		e.must(out[0].Refused)
		e.removalJobs()
		e.removalDone(id)
	})
}
