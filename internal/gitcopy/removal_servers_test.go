package gitcopy

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// pair makes a second server beside e, with its own disk, on the same database
// and bucket.
func pair(t *testing.T, e *served) (*served, *taltest.S3) {
	t.Helper()
	fake := taltest.NewS3(t)
	e.s.UseBucket(fakeBucket(e, fake))
	other := &served{t: t, dsn: e.dsn, data: t.TempDir(), server: format.RowID{8}, ana: e.ana, token: e.token}
	other.connect()
	other.s.UseBucket(fakeBucket(other, fake))
	return other, fake
}

// pooled makes ana/app with the text and a fork of it, from before the text or
// with it, both with e as their home, and blocks and starts the removal.
func (e *served) pooled(secret string, forkHasText bool) (app, fork, id format.RowID) {
	e.t.Helper()
	app = e.repo("ana/app")
	clean := e.commit(app, "clean", map[string]string{"f": "1\n"})
	e.set(app, "refs/heads/main", format.ID{}, clean)
	text := func() {
		e.set(app, "refs/heads/main", clean, e.commit(app, "secret", map[string]string{"s.env": "S=" + secret}, clean))
	}
	if forkHasText {
		text()
	}
	made, err := e.s.RepoFork(bg, e.ana, e.server, store.RepoForkInput{Repo: "ana/app", To: "ana/fork"})
	e.must(err)
	e.forkJobs("base", "git_copy")
	if !forkHasText {
		text()
	}
	e.copyDir(app)
	id = e.block(secret)
	e.startRemoval(id)
	e.must(e.s.RemovalRewrite(bg, id))
	return app, made.ID, id
}

// A server dies after it stored the new base: the next one fetches that base and
// builds no second one.
func TestRemovalBaseFromAnotherServer(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		other, _ := pair(t, e)
		_, _, id := e.pooled("leaked-0123456789-abcdefgh", false)
		st, err := e.s.RemovalStateOf(bg, id)
		e.must(err)
		built, err := e.c.removalNewBase(bg, id, st.Pool)
		e.must(err)
		if built == nil {
			t.Fatal("no new base")
		}
		got, err := other.c.removalNewBase(bg, id, st.Pool)
		e.must(err)
		if got == nil || got.ID != built.ID {
			t.Fatal("another base:", got, built.ID)
		}
		// Without a row, and nobody borrows it here: the removal keeps it.
		other.c.dropBases(bg)
		if _, err := os.Stat(filepath.Join(other.c.baseDir(built.ID), "r.git")); err != nil {
			t.Error("the base is not there:", err)
		}
	})
}

// The home of a repository changes after its new copy is built: the new home
// builds from the rows, and the old one drops what it had.
func TestRemovalHomeChangesBeforeOpen(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "leaked-0123456789-abcdefgh"
		other, fake := pair(t, e)
		app, _, id := e.pooled(secret, false)
		e.atHomes(id, e.c.removalCopies)
		if _, err := os.Stat(e.c.work(app, id)); err != nil {
			t.Fatal("no new copy at the home:", err)
		}
		e.exec(`UPDATE homes SET server_id = $1, epoch = epoch + 1`, other.server[:])
		other.removalJobs()
		e.removalDone(id)
		// What the minute rounds of the old home do.
		e.must(e.c.DropForeign(bg))
		e.c.dropBases(bg)
		for name, server := range map[string]*served{"old": e, "new": other} {
			dir := filepath.Join(server.data, "git")
			if absent(dir) {
				continue
			}
			if found := holding(t, dir, secret); len(found) > 0 {
				t.Error("the", name, "home still has the text in", found)
			}
		}
		if fake.Contains(secret) {
			t.Error("the text is still in the bucket")
		}
		dir := t.TempDir()
		trimmed(t, dir, "clone", "--quiet", other.url("ana/app"), "now")
		if log := trimmed(t, dir+"/now", "log", "--all", "-p"); strings.Contains(log, secret) || !strings.Contains(log, "clean") {
			t.Error("the clone:", log)
		}
	})
}

// Two repositories of one pool have two homes and both are at the step "copy":
// each new copy has every parent of its commits.
func TestRemovalTwoHomesOfOnePool(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "leaked-0123456789-abcdefgh"
		other, _ := pair(t, e)
		_, fork, id := e.pooled(secret, true)
		e.exec(`UPDATE homes SET server_id = $1, epoch = epoch + 1 WHERE repo_id = $2`, other.server[:], fork[:])
		both := false
		for range 10 {
			e.exec(`UPDATE jobs SET run_after=0 WHERE kind LIKE 'removal%' AND attempts=0`)
			e.removalJobs()
			// The step on the fork is left to its home.
			var steps int
			e.tx(func(tx *sql.Tx) error {
				return tx.QueryRow(`SELECT count(*) FROM jobs WHERE kind='removal_repo' AND job_key LIKE '% copy'`).Scan(&steps)
			})
			both = both || steps > 0
			other.removalJobs()
		}
		if !both {
			t.Error("the home of the fork had no step copy")
		}
		e.removalDone(id)
		for name, home := range map[string]*served{"ana/app": e, "ana/fork": other} {
			dir := t.TempDir()
			trimmed(t, dir, "clone", "--quiet", "--mirror", home.url(name), "now")
			trimmed(t, dir+"/now", "fsck", "--full")
			if log := trimmed(t, dir+"/now", "log", "--all", "-p"); strings.Contains(log, secret) || !strings.Contains(log, "clean") {
				t.Error("the clone of", name, log)
			}
		}
	})
}

// A fork whose home is another server borrows in its new copy from a base that
// this server does not have: the new one of the pool, or the old one if the pool
// keeps it and the copy here does not need it.
func TestRemovalForkFetchesBase(t *testing.T) {
	for _, when := range []string{"new base", "old base"} {
		t.Run(when, func(t *testing.T) {
			eachServed(t, func(t *testing.T, e *served) {
				const secret = "leaked-0123456789-abcdefgh"
				other, _ := pair(t, e)
				app := e.repo("ana/app")
				clean := e.commit(app, "clean", map[string]string{"f": "1\n"})
				e.set(app, "refs/heads/main", format.ID{}, clean)
				text := func(at *served, repo format.RowID) {
					at.set(repo, "refs/heads/main", clean, at.commit(repo, "secret", map[string]string{"s.env": "S=" + secret}, clean))
				}
				if when == "new base" {
					text(e, app)
				}
				made, err := e.s.RepoFork(bg, e.ana, e.server, store.RepoForkInput{Repo: "ana/app", To: "ana/fork"})
				e.must(err)
				e.forkJobs("base", "git_copy")
				e.exec(`UPDATE homes SET server_id = $1, epoch = epoch + 1 WHERE repo_id = $2`, other.server[:], made.ID[:])
				dir := other.copyDir(made.ID)
				if when == "old base" {
					text(other, made.ID)
					// Old rows: the view knows the tips of the base, so the base stays.
					e.exec(`UPDATE changesets SET created_at = 1`)
					// A copy that is complete by itself, so the base may be gone here.
					trimmed(t, dir, "repack", "-a", "-d", "-q")
					e.must(os.Remove(filepath.Join(dir, "objects", "info", "alternates")))
					e.must(os.RemoveAll(filepath.Join(other.data, "git", "base")))
				}
				id := e.block(secret)
				e.startRemoval(id)
				for range 10 {
					e.exec(`UPDATE jobs SET run_after=0 WHERE kind LIKE 'removal%' AND attempts=0`)
					e.removalJobs()
					other.removalJobs()
				}
				e.removalDone(id)
				now := t.TempDir()
				trimmed(t, now, "clone", "--quiet", "--mirror", other.url("ana/fork"), "now")
				trimmed(t, now+"/now", "fsck", "--full")
				if log := trimmed(t, now+"/now", "log", "--all", "-p"); strings.Contains(log, secret) || !strings.Contains(log, "clean") {
					t.Error("the clone:", log)
				}
			})
		})
	}
}

// removal_run never works beside a step: with one left at a home it does not
// rewrite.
func TestRemovalRunWaitsForSteps(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		_, fork, id := e.pooled("leaked-0123456789-abcdefgh", false)
		// From the rewrite that pooled ran back to before it.
		e.exec(`UPDATE removals SET phase='rewrite'`)
		e.must(e.s.AddRemovalSteps(bg, id, "clean", []format.RowID{fork}))
		if err := e.c.removalRun(bg, id); !errors.Is(err, errSteps) {
			t.Error("beside a step:", err)
		}
		st, err := e.s.RemovalStateOf(bg, id)
		e.must(err)
		if st.Phase != "rewrite" {
			t.Error("the phase is", st.Phase)
		}
	})
}

// The new base has no row and no name in the position while it is made:
// dropBases, which holds the same lock, must not run meanwhile.
func TestRemovalNewBaseHoldsBases(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		_, _, id := e.pooled("leaked-0123456789-abcdefgh", false)
		st, err := e.s.RemovalStateOf(bg, id)
		e.must(err)
		e.c.bases.Lock()
		var built *store.NewBase
		done := make(chan error, 1)
		go func() {
			var err error
			built, err = e.c.removalNewBase(bg, id, st.Pool)
			done <- err
		}()
		select {
		case err := <-done:
			t.Error("the base was made beside a holder of the lock:", err)
			e.c.bases.Unlock()
		case <-time.After(3 * time.Second):
			e.c.bases.Unlock()
			e.must(<-done)
		}
		if built == nil && !t.Failed() {
			t.Fatal("no new base")
		}
	})
}
