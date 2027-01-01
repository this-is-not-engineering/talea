package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func TestRepoLifecycle(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		made, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/app"})
		must(t, err)
		repo := made.ID
		_, err = s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/other"})
		must(t, err)
		lastEvent := func() string {
			t.Helper()
			return one[string](t, s, `SELECT data FROM events WHERE repo_id=$1 ORDER BY event_no DESC LIMIT 1`, repo[:])
		}
		is := func(what string, err, want error) {
			t.Helper()
			if !errors.Is(err, want) {
				t.Errorf("%s: got %v, want %v", what, err, want)
			}
		}
		bob := &access.Caller{Principal: format.RowID{5}, For: format.RowID{5}}
		account(t, s, bob.Principal, "person", "bob", format.RowID{})

		// Rename.
		for to, want := range map[string]error{"ana/app": access.ErrConflict, "ana/other": access.ErrConflict,
			"bob/app": access.ErrDenied, "ana/a.git": format.ErrInvalid} {
			_, err := s.RepoRename(ctx, ana, RepoRenameInput{Repo: "ana/app", To: to})
			is("rename to "+to, err, want)
		}
		_, err = s.RepoRename(ctx, bob, RepoRenameInput{Repo: "ana/app", To: "bob/app"})
		is("rename by a stranger", err, access.ErrNotFound)
		moved, err := s.RepoRename(ctx, ana, RepoRenameInput{Repo: "ana/app", To: "Ana/Site"})
		must(t, err)
		if moved.Repo != "ana/site" || moved.RenamedFrom != "ana/app" || moved.ID != repo {
			t.Errorf("renamed = %+v", moved)
		}
		if got := lastEvent(); got != `{"change":"renamed","from":"ana/app","to":"ana/site"}` {
			t.Errorf("event = %s", got)
		}
		_, err = s.RepoGet(ctx, ana, RepoGetInput{Repo: "ana/app"})
		is("the old name", err, access.ErrNotFound)

		// Default branch and archive.
		trunk, yes, no := "refs/heads/trunk", true, false
		got, err := s.RepoSet(ctx, ana, RepoSetInput{Repo: "ana/site", DefaultBranch: &trunk, Archived: &yes})
		must(t, err)
		if got.DefaultBranch != trunk || got.Mode != "archived" {
			t.Errorf("set = %+v", got)
		}
		if n := one[int](t, s, `SELECT count(*) FROM ref_rules WHERE repo_id=$1 AND pattern=$2`, repo[:], trunk); n != 1 {
			t.Error("no rule for the new default branch")
		}
		bad := "trunk"
		_, err = s.RepoSet(ctx, ana, RepoSetInput{Repo: "ana/site", DefaultBranch: &bad})
		is("a bad branch", err, format.ErrInvalid)
		_, err = s.RepoSet(ctx, ana, RepoSetInput{Repo: "ana/site", ForkedFrom: []byte(`"x"`)})
		is("forked_from with a value", err, format.ErrInvalid)
		_, err = s.RepoSet(ctx, ana, RepoSetInput{Repo: "ana/site", ForkedFrom: []byte(`null`)})
		is("forked_from without server_admin", err, access.ErrDenied)
		exec(t, s, `UPDATE repos SET mode='following' WHERE repo_id=$1`, repo[:])
		_, err = s.RepoSet(ctx, ana, RepoSetInput{Repo: "ana/site", Archived: &no})
		is("archive of a follower", err, access.ErrConflict)
		exec(t, s, `UPDATE repos SET mode='archived' WHERE repo_id=$1`, repo[:])

		// Delete and restore: the mode comes back, the follow stays stopped.
		exec(t, s, `INSERT INTO follows (repo_id, direction, url, principal_id, state, skipped, failures, pushed_move,
			last_try_at, created_at) VALUES ($1,'in','https://example.com/a.git',$2,'running','[]',0,0,0,1)`, repo[:], ana.Principal[:])
		gone, err := s.RepoDelete(ctx, ana, RepoGetInput{Repo: "ana/site"})
		must(t, err)
		shown, err := s.RepoGet(ctx, ana, RepoGetInput{Repo: "ana/site"})
		must(t, err)
		if shown.Mode != "deleted" || shown.PurgeAt != gone.PurgeAt || gone.PurgeAt < now()+29*24*3600*1e6 {
			t.Errorf("deleted = %+v, purge_at %d", shown, gone.PurgeAt)
		}
		if state := one[string](t, s, `SELECT state FROM follows WHERE repo_id=$1`, repo[:]); state != "stopped" {
			t.Error("follow is", state)
		}
		_, err = s.RepoDelete(ctx, ana, RepoGetInput{Repo: "ana/site"})
		is("delete twice", err, access.ErrNotFound)
		_, err = s.RepoRename(ctx, ana, RepoRenameInput{Repo: "ana/site", To: "ana/new"})
		is("rename a deleted one", err, access.ErrNotFound)
		is("follow of a deleted one", s.FollowStop(ctx, ana, FollowInput{Repo: "ana/site"}), access.ErrNotFound)
		_, err = s.RepoRestore(ctx, ana, RepoGetInput{Repo: "ana/other"})
		is("restore one that is there", err, access.ErrNotFound)

		// A removal that has the repository closed keeps every mode change out.
		exec(t, s, `INSERT INTO removals (removal_id, case_id, pool_id, state, phase, whole_repo, reason, created_by, created_at)
			VALUES ($1,$1,$1,'running','rewrite',0,'test',$2,1)`, repo[:], ana.Principal[:])
		exec(t, s, `INSERT INTO removal_repos (removal_id, repo_id, old_mode, state) VALUES ($1,$1,'deleted','closed')`, repo[:])
		_, err = s.RepoRestore(ctx, ana, RepoGetInput{Repo: "ana/site"})
		is("restore during a removal", err, db.ErrUnavailable)
		exec(t, s, `UPDATE removals SET state='done'`)

		back, err := s.RepoRestore(ctx, ana, RepoGetInput{Repo: "ana/site"})
		must(t, err)
		if back.Mode != "archived" || lastEvent() != `{"change":"restored","mode":"archived"}` {
			t.Errorf("restored = %+v, event %s", back, lastEvent())
		}
		if n := one[int](t, s, `SELECT count(*) FROM jobs WHERE kind='purge_repo'`); n != 0 {
			t.Error("the purge job stays")
		}
		exec(t, s, `UPDATE removals SET state='blocked'`)
		_, err = s.RepoSet(ctx, ana, RepoSetInput{Repo: "ana/site", Archived: &no})
		is("archive during a removal", err, db.ErrUnavailable)
		_, err = s.RepoDelete(ctx, ana, RepoGetInput{Repo: "ana/site"})
		is("delete during a removal", err, db.ErrUnavailable)
		exec(t, s, `DELETE FROM removal_repos`)
		exec(t, s, `DELETE FROM removals`)

		if n := one[int](t, s, `SELECT count(*) FROM access_changes WHERE operation LIKE 'repo_%'`); n != 4 {
			t.Error("changes of access:", n)
		}
		faults, err := s.CheckRows(ctx)
		must(t, err)
		if len(faults) > 0 {
			t.Error(faults)
		}
	})
}

// A purge leaves nothing of the repository, and the row rules hold after each
// batch.
func TestPurgeRepo(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		made, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/r"})
		must(t, err)
		repo := made.ID
		pool := one[[]byte](t, s, `SELECT pool_id FROM repos WHERE repo_id=$1`, repo[:])
		first := commit(t, s, repo, "one", map[string]string{"a": "1"})
		two := commit(t, s, repo, "two", map[string]string{"a": "2"}, first)
		moveAll(t, s, callOf(repo, to("refs/heads/topic", format.ID{}, first)))
		moveAll(t, s, callOf(repo, to("refs/heads/topic", first, two)))
		commit(t, s, repo, "a draft", map[string]string{"b": "3"}, two)
		clean := func(when string) {
			t.Helper()
			faults, err := s.CheckRows(ctx)
			must(t, err)
			if len(faults) > 0 {
				t.Fatal(when, faults)
			}
		}
		// The step of a removal that was cancelled: it would wait for a home for ever.
		must(t, s.AddRemovalSteps(ctx, format.RowID{4}, "clean", []format.RowID{repo}))
		clean("before")
		_, err = s.RepoDelete(ctx, ana, RepoGetInput{Repo: "ana/r"})
		must(t, err)
		if j, err := s.TakeJob(ctx, "purge_repo"); j != nil || err != nil {
			t.Fatal("the purge is due at once", err)
		}
		exec(t, s, `UPDATE jobs SET run_after=0`)
		j, err := s.TakeJob(ctx, "purge_repo")
		must(t, err)

		// A removal holds it.
		exec(t, s, `INSERT INTO removals (removal_id, case_id, pool_id, repo_id, state, phase, whole_repo, reason, created_by, created_at)
			VALUES ($1,$1,$2,$1,'blocked','scan',0,'test',$3,1)`, repo[:], pool, ana.Principal[:])
		if state, err := s.purgeStep(ctx, j, 1); state != purgeLater || err != nil {
			t.Fatal("during a removal:", state, err)
		}
		exec(t, s, `DELETE FROM removals`)

		for i := 0; ; i++ {
			state, err := s.purgeStep(ctx, j, 1)
			must(t, err)
			clean(fmt.Sprint("after batch ", i))
			if state == purgeDone {
				break
			}
			if state != purgeMore || i > 100 {
				t.Fatal("state", state, i)
			}
			if _, err := s.RepoRestore(ctx, ana, RepoGetInput{Repo: "ana/r"}); !errors.Is(err, access.ErrNotFound) {
				t.Fatal("restore of a purging one:", err)
			}
		}
		for _, table := range []string{"repos", "homes", "events", "ref_moves", "refs", "drafts", "ref_rules"} {
			if n := one[int](t, s, `SELECT count(*) FROM `+table+` WHERE repo_id=$1`, repo[:]); n != 0 {
				t.Error(table, "keeps", n)
			}
		}
		if n := one[int](t, s, `SELECT count(*) FROM jobs WHERE repo_id=$1 AND kind='removal_repo'`, repo[:]); n != 0 {
			t.Error("steps of a removal stay:", n)
		}
		runJobs(t, s, "collect")
		clean("after the collector")
		if n := one[int](t, s, `SELECT (SELECT count(*) FROM pools) + (SELECT count(*) FROM changesets)`); n != 0 {
			t.Error("pool or changesets stay:", n)
		}
	})
}

func TestRepoFork(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		made, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/app", Visibility: "public"})
		must(t, err)
		first := commit(t, s, made.ID, "one", map[string]string{"a": "1"})
		moveAll(t, s, callOf(made.ID, to("refs/heads/topic", format.ID{}, first)))
		draft := commit(t, s, made.ID, "a draft", map[string]string{"b": "2"}, first)

		fork, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "Ana/Copy"})
		must(t, err)
		if fork.Repo != "ana/copy" || fork.Visibility != "public" || fork.ForkedFrom != "ana/app" || fork.Mode != "normal" {
			t.Errorf("fork = %+v", fork)
		}
		// created is shown, the ref waits for the git copy.
		if fork.EventNo != 1 || one[int](t, s, `SELECT event_no FROM repos WHERE repo_id=$1`, fork.ID[:]) != 2 {
			t.Error("events of the fork", fork.EventNo)
		}
		if got := one[string](t, s, `SELECT data FROM events WHERE repo_id=$1 AND event_no=1`, fork.ID[:]); got !=
			`{"change":"created","default_branch":"refs/heads/main","forked":true,"visibility":"public"}` {
			t.Error("event", got)
		}
		got := one[string](t, s, `SELECT data FROM events WHERE repo_id=$1 AND event_no=2`, fork.ID[:])
		if !strings.HasPrefix(got, `{"ref":"refs/heads/topic","move_no":1,"old":null,"new":{"changeset_id":"`+first.String()) ||
			!strings.HasSuffix(got, `"forced":false,"via":"fork"}`) {
			t.Error("event", got)
		}
		if n := one[int](t, s, `SELECT count(*) FROM ref_rules WHERE repo_id=$1`, fork.ID[:]); n != 1 {
			t.Error("rules of the fork:", n)
		}
		if n := one[int](t, s, `SELECT count(*) FROM drafts WHERE repo_id=$1 AND changeset_id=$2`, fork.ID[:], draft[:]); n != 0 {
			t.Error("a draft went along")
		}
		// One base for the pool, one copy for each fork.
		_, err = s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/copy", To: "ana/third"})
		must(t, err)
		if got := one[string](t, s, `SELECT count(CASE kind WHEN 'base' THEN 1 END) || ' ' ||
			count(CASE kind WHEN 'git_copy' THEN 1 END) FROM jobs`); got != "1 2" {
			t.Error("jobs:", got)
		}

		for what, step := range map[string]struct {
			repo, to string
			want     error
		}{
			"exists":    {"ana/app", "ana/copy", access.ErrConflict},
			"name":      {"ana/app", "ana/x.git", format.ErrInvalid},
			"no source": {"ana/none", "ana/x", access.ErrNotFound},
			"no right":  {"ana/app", "nobody/x", access.ErrDenied},
		} {
			_, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: step.repo, To: step.to})
			if !errors.Is(err, step.want) {
				t.Errorf("%s: %v", what, err)
			}
		}
		if _, err := s.RepoFork(ctx, nil, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/x"}); !errors.Is(err, access.ErrDenied) {
			t.Error("not signed in:", err)
		}
		pool := one[[]byte](t, s, `SELECT pool_id FROM repos WHERE repo_id=$1`, made.ID[:])
		exec(t, s, `INSERT INTO removals (removal_id, case_id, pool_id, state, phase, whole_repo, reason, created_by, created_at)
			VALUES ($1,$1,$2,'blocked','scan',0,'test',$3,1)`, made.ID[:], pool, ana.Principal[:])
		if _, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/x"}); !errors.Is(err, db.ErrUnavailable) {
			t.Error("during a removal of the pool:", err)
		}
		exec(t, s, `DELETE FROM removals`)
		faults, err := s.CheckRows(ctx)
		must(t, err)
		if len(faults) > 0 {
			t.Error(faults)
		}
	})
}
