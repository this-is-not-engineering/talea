package gitcopy

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func (e *served) followStart(name, url, password string) string {
	e.t.Helper()
	in := store.FollowStartInput{Repo: name, Direction: "in", URL: url}
	if password != "" {
		in.Credential = &store.ImportCredential{User: "ana", Password: password}
	}
	e.must(e.s.FollowCheckStart(bg, e.ana, in))
	_, token, err := e.s.FollowStart(bg, e.ana, in, credentialKeyForTest)
	e.must(err)
	return token
}

// followed makes the job of the follow due, runs it and gives the row.
func (e *served) followed(im *Importer, name string) store.Follow {
	e.t.Helper()
	_, err := e.d.Write.ExecContext(bg, `UPDATE jobs SET run_after=0 WHERE kind='follow'`)
	e.must(err)
	j, err := e.s.TakeJob(bg, "follow")
	e.must(err)
	if j == nil {
		e.t.Fatal("no follow job")
	}
	e.must(e.s.RunJob(bg, j, im.Run))
	f, err := e.s.FollowGet(bg, e.ana, store.FollowInput{Repo: name})
	e.must(err)
	return f
}

// wantFollow checks the state of a row and the reason of its problem.
func wantFollow(t *testing.T, f store.Follow, state, reason string) {
	t.Helper()
	var p problem
	if f.Problem != nil {
		if err := json.Unmarshal(f.Problem, &p); err != nil {
			t.Fatal(err)
		}
	}
	if f.State != state || p.Reason != reason {
		t.Fatalf("follow: %s %s, want %s %q", f.State, f.Problem, state, reason)
	}
}

func (e *served) repoNow(name string) store.Repository {
	e.t.Helper()
	r, err := e.s.RepoGet(bg, e.ana, store.RepoGetInput{Repo: name})
	e.must(err)
	return r
}

func (e *served) jobs() (n int) {
	e.t.Helper()
	e.must(e.d.Read.QueryRowContext(bg, `SELECT count(*) FROM jobs WHERE kind='follow'`).Scan(&n))
	return n
}

func TestFollow(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		r := newRemote(t)
		there := r.add(t, "app.git", source)
		r.password = "s3cret-password"
		git := func(args ...string) string { return strings.TrimSpace(taltest.Git(t, there, args...)) }
		id := e.repo("ana/app")
		im := e.importer(r.host())
		token := e.followStart("ana/app", r.URL+"/app.git", r.password)
		if repo := e.repoNow("ana/app"); repo.Mode != "following" || repo.Follow == nil || repo.Follow.LastOKAt != nil {
			t.Fatalf("after follow_start: %+v", repo)
		}
		var sealed []byte
		e.must(e.d.Read.QueryRowContext(bg, `SELECT credential FROM follows`).Scan(&sealed))
		if len(sealed) == 0 || strings.Contains(string(sealed), r.password) {
			t.Error("the credential in the row")
		}

		// The first run: all that this server can hold, and the rest is listed.
		f := e.followed(im, "ana/app")
		wantFollow(t, f, "running", "")
		if f.LastOKAt == nil || f.LastTryAt == 0 || strings.Count(string(f.Skipped), `"ref"`) != 3 {
			t.Fatalf("after the first run: %+v %s", f, f.Skipped)
		}
		e.same(there, "ana/app", imported)
		if branch := e.repoNow("ana/app").DefaultBranch; branch != "refs/heads/trunk" {
			t.Error("default branch:", branch)
		}
		report, err := e.s.ImportGet(bg, e.ana, store.ImportInput{Repo: "ana/app"})
		e.must(err)
		if report.URL != "" || report.State != "done" || !strings.Contains(string(report.Report), `"created":5`) {
			t.Errorf("report of the first run: %+v %s", report, report.Report)
		}
		// Nothing new: nothing is written where import_get shows it.
		wantFollow(t, e.followed(im, "ana/app"), "running", "")
		again, err := e.s.ImportGet(bg, e.ana, store.ImportInput{Repo: "ana/app"})
		e.must(err)
		if again.StartedAt != report.StartedAt {
			t.Error("a run with nothing new wrote a report")
		}
		// Nobody else writes.
		epoch, err := e.s.Epoch(bg, id, e.server)
		e.must(err)
		_, err = e.s.MoveRefs(bg, store.MoveCall{Repo: id, Caller: e.ana, Epoch: epoch, Via: "http", Atomic: true,
			Moves: []store.Move{move("refs/heads/mine", format.ID{}, format.ID{1})}})
		if !errors.Is(err, access.ErrDenied) {
			t.Error("a write beside a follow:", err)
		}

		// A force push, a deleted branch that becomes a directory of names, a
		// moved tag and a renamed default branch.
		first := git("rev-parse", "refs/heads/trunk~1")
		git("update-ref", "refs/heads/trunk", first)
		side := git("rev-parse", "refs/heads/side")
		git("update-ref", "-d", "refs/heads/side")
		git("update-ref", "refs/heads/side/x", side)
		git("update-ref", "refs/tags/light", first)
		git("symbolic-ref", "HEAD", "refs/heads/side/x")
		wantFollow(t, e.followed(im, "ana/app"), "running", "")
		now := []string{"refs/heads/side/x", "refs/heads/trunk", "refs/tags/light", "refs/tags/v1", "refs/tags/v1-again"}
		e.same(there, "ana/app", now)
		if branch := e.repoNow("ana/app").DefaultBranch; branch != "refs/heads/side/x" {
			t.Error("default branch:", branch)
		}
		// Only new commits travel.
		taltest.Git(t, source, "commit", "-q", "--allow-empty", "-m", "more")
		git("fetch", "-q", source, "+refs/heads/trunk:refs/heads/trunk")
		wantFollow(t, e.followed(im, "ana/app"), "running", "")
		e.same(there, "ana/app", now)

		// The hook brings the next run forward, at most ten seconds after the last.
		e.must(e.s.FollowHook(bg, "no such token"))
		e.must(e.s.FollowHook(bg, token))
		var after, last int64
		e.must(e.d.Read.QueryRowContext(bg, `SELECT j.run_after, f.last_try_at FROM jobs j JOIN follows f ON f.repo_id=j.repo_id
			WHERE j.kind='follow'`).Scan(&after, &last))
		if wait := time.Duration(after-last) * time.Microsecond; wait < 9*time.Second || wait > 15*time.Second {
			t.Error("the hook: the job runs after", wait)
		}

		// An empty source changes nothing here.
		var refs []string
		for _, line := range strings.Split(git("for-each-ref", "--format=%(refname) %(objectname)"), "\n") {
			refs = append(refs, line)
			git("update-ref", "-d", strings.Fields(line)[0])
		}
		wantFollow(t, e.followed(im, "ana/app"), "stopped", "source_empty")
		tips, err := e.s.RefTips(bg, id)
		e.must(err)
		if len(tips) != len(now) {
			t.Error("refs after an empty source:", tips)
		}
		for _, line := range refs {
			git("update-ref", strings.Fields(line)[0], strings.Fields(line)[1])
		}
		_, err = e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/app"})
		e.must(err)
		wantFollow(t, e.followed(im, "ana/app"), "running", "")

		// A stop: the repository takes writes again, and no job is left.
		e.must(e.s.FollowStop(bg, e.ana, store.FollowInput{Repo: "ana/app"}))
		if repo := e.repoNow("ana/app"); repo.Mode != "normal" || repo.Follow != nil || e.jobs() != 0 {
			t.Fatalf("after follow_stop: %+v, %d jobs", repo, e.jobs())
		}
		if err := e.s.FollowStop(bg, e.ana, store.FollowInput{Repo: "ana/app"}); !errors.Is(err, access.ErrNotFound) {
			t.Error("a second stop:", err)
		}
		e.rows()
	})
}

func TestFollowStops(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		r := newRemote(t)
		source := generated(t)
		there := r.add(t, "app.git", source)
		im := e.importer(r.host(), "127.0.0.1:1")

		// A repository with work of its own: the first run moves nothing.
		id := e.repo("ana/own")
		_, _, tip := e.history(id)
		e.followStart("ana/own", r.URL+"/app.git", "")
		before, err := e.s.RefTips(bg, id)
		e.must(err)
		f := e.followed(im, "ana/own")
		wantFollow(t, f, "stopped", "not_contained")
		if !strings.Contains(string(f.Problem), "refs/heads/main") || e.repoNow("ana/own").Mode != "normal" {
			t.Fatalf("not contained: %s, mode %s", f.Problem, e.repoNow("ana/own").Mode)
		}
		after, err := e.s.RefTips(bg, id)
		e.must(err)
		if len(after) != len(before) || after["refs/heads/main"] != before["refs/heads/main"] || e.git(tip, id) != after["refs/heads/main"].String() {
			t.Error("refs after not_contained:", after)
		}
		// follow_run sets the mode again, and the first-run check applies again.
		_, err = e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/own"})
		e.must(err)
		if e.repoNow("ana/own").Mode != "following" {
			t.Fatal("follow_run did not set following")
		}
		wantFollow(t, e.followed(im, "ana/own"), "stopped", "not_contained")
		e.must(e.s.FollowStop(bg, e.ana, store.FollowInput{Repo: "ana/own"}))

		// A source that does not answer is tried again.
		e.repo("ana/gone")
		e.followStart("ana/gone", "https://127.0.0.1:1/x.git", "")
		f = e.followed(im, "ana/gone")
		wantFollow(t, f, "failing", "unreachable")
		f = e.followed(im, "ana/gone")
		if f.Failures != 2 {
			t.Error("failures:", f.Failures)
		}
		var wait int64
		e.must(e.d.Read.QueryRowContext(bg, `SELECT run_after - $1 FROM jobs WHERE kind='follow'`, f.LastTryAt).Scan(&wait))
		if d := time.Duration(wait) * time.Microsecond; d < 90*time.Second || d > 4*time.Minute {
			t.Error("pause after two failures:", d)
		}
		e.must(e.s.FollowStop(bg, e.ana, store.FollowInput{Repo: "ana/gone"}))

		// The account that set it up is disabled: the run stops.
		e.repo("ana/late")
		e.followStart("ana/late", r.URL+"/app.git", "")
		wantFollow(t, e.followed(im, "ana/late"), "running", "")
		taltest.Git(t, there, "update-ref", "refs/heads/new", "refs/heads/trunk")
		_, err = e.d.Write.ExecContext(bg, `UPDATE principals SET disabled_at=1 WHERE name='ana'`)
		e.must(err)
		_, err = e.d.Write.ExecContext(bg, `UPDATE jobs SET run_after=0 WHERE kind='follow'`)
		e.must(err)
		j, err := e.s.TakeJob(bg, "follow")
		e.must(err)
		e.must(e.s.RunJob(bg, j, im.Run))
		var state, why string
		e.must(e.d.Read.QueryRowContext(bg, `SELECT state, problem FROM follows`).Scan(&state, &why))
		if state != "stopped" || !strings.Contains(why, `"denied"`) || e.jobs() != 0 {
			t.Error("disabled account:", state, why, e.jobs())
		}
		_, err = e.d.Write.ExecContext(bg, `UPDATE principals SET disabled_at=NULL WHERE name='ana'`)
		e.must(err)
		e.rows()
	})
}

func TestFollowStartRefused(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		r := newRemote(t)
		r.add(t, "app.git", generated(t))
		r.add(t, "moved.git", generated(t))
		r.password = "s3cret-password"
		im := e.importer(r.host(), "127.0.0.1:1")
		good := &store.ImportCredential{User: "ana", Password: r.password}

		address, err := im.Probe(bg, e.ana, r.URL+"/moved", good)
		e.must(err)
		if address != r.URL+"/moved.git" {
			t.Error("address:", address)
		}
		_, err = im.Probe(bg, e.ana, r.URL+"/app.git", &store.ImportCredential{User: "ana", Password: "wrong-password"})
		if !errors.Is(err, format.ErrInvalid) || strings.Contains(err.Error(), "wrong-password") {
			t.Error("wrong password:", err)
		}
		if _, err := im.Probe(bg, e.ana, "https://127.0.0.1:1/x", nil); !errors.Is(err, db.ErrUnavailable) {
			t.Error("no answer:", err)
		}
		if _, err := e.importer().Probe(bg, e.ana, r.URL+"/app.git", good); !errors.Is(err, format.ErrInvalid) {
			t.Error("an internal address:", err)
		}

		e.repo("ana/app")
		for name, in := range map[string]store.FollowStartInput{
			"sideways":  {Repo: "ana/app", Direction: "sideways", URL: r.URL + "/app.git"},
			"no https":  {Repo: "ana/app", Direction: "in", URL: "http://forge.example/app.git"},
			"with user": {Repo: "ana/app", Direction: "in", URL: "https://a@forge.example/app.git"},
		} {
			if err := e.s.FollowCheckStart(bg, e.ana, in); !errors.Is(err, format.ErrInvalid) {
				t.Error(name, err)
			}
		}
		in := store.FollowStartInput{Repo: "ana/app", Direction: "in", URL: r.URL + "/app.git"}
		if err := e.s.FollowCheckStart(bg, &access.Caller{Anonymous: true}, in); !errors.Is(err, access.ErrDenied) {
			t.Error("anonymous:", err)
		}
		e.followStart("ana/app", in.URL, "")
		if _, _, err := e.s.FollowStart(bg, e.ana, in, credentialKeyForTest); !errors.Is(err, access.ErrConflict) {
			t.Error("a second follow:", err)
		}
		if _, err := e.s.FollowRun(bg, e.ana, store.FollowRunInput{Repo: "ana/app", Overwrite: []store.Overwrite{{}}}); !errors.Is(err, format.ErrInvalid) {
			t.Error("overwrite in the direction in:", err)
		}
		_, err = e.d.Write.ExecContext(bg, `UPDATE repos SET mode='archived' WHERE name='app'`)
		e.must(err)
		e.must(e.s.FollowStop(bg, e.ana, store.FollowInput{Repo: "ana/app"}))
		if err := e.s.FollowCheckStart(bg, e.ana, in); !errors.Is(err, access.ErrDenied) {
			t.Error("archived:", err)
		}
	})
}
