package gitcopy

// A restore over a data directory that still has git/ (servers.md, test 15): the
// copy of a removal that runs again is checked against its targets.

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

type restored struct {
	*served
	bucket *store.Bucket
}

func onBothPlaces(t *testing.T, f func(t *testing.T, r *restored)) {
	for _, place := range []string{"disk", "bucket"} {
		t.Run(place, func(t *testing.T) {
			eachServed(t, func(t *testing.T, e *served) {
				r := &restored{served: e}
				if place == "bucket" {
					r.bucket = fakeBucket(e, taltest.NewS3(t))
					e.s.UseBucket(r.bucket)
				}
				f(t, r)
			})
		})
	}
}

func (r *restored) backup() string {
	r.t.Helper()
	b, err := r.s.Backup(bg, r.dsn, filepath.Join(r.t.TempDir(), "backups"))
	r.must(err)
	return b
}

// restore brings the backup into a new database over the same directories,
// starts, and runs the removals to their end.
func (r *restored) restore(backup string) {
	r.t.Helper()
	to := filepath.Join(r.t.TempDir(), "again.db")
	if strings.HasPrefix(r.dsn, "postgres") {
		name := fmt.Sprintf("restored%x", time.Now().UnixNano())
		_, err := r.d.Write.ExecContext(bg, `CREATE DATABASE `+name+` TEMPLATE template0`)
		r.must(err)
		u, err := url.Parse(r.dsn)
		r.must(err)
		u.Path = "/" + name
		to = u.String()
	}
	r.c.Close()
	r.web.Close()
	_, err := store.Restore(bg, to, r.data, r.bucket, backup, func(store.Fault) {})
	r.must(err)
	r.dsn = to
	r.connect()
	if r.bucket != nil {
		r.s.UseBucket(r.bucket)
	}
	r.must(r.s.RemovalRestore(bg))
	r.exec(`UPDATE homes SET server_id=$1`, r.server[:])
	// A job that fails, or that waits for steps at the homes, comes back.
	for idle := 0; idle < 20; {
		j := r.removalJob()
		if j == nil {
			idle++
			r.exec(`UPDATE jobs SET run_after=0, lease_until=0 WHERE kind IN ('removal_scan','removal_run','removal_repo')`)
			continue
		}
		if err := r.s.RunJob(bg, j, r.c.Removal); err != nil {
			r.t.Log("job:", err)
		}
	}
	var open int
	var last string
	r.must(r.d.Read.QueryRowContext(bg, `SELECT count(*), COALESCE(max(last_error),'') FROM removals
		WHERE state IN ('blocked','running')`).Scan(&open, &last))
	if open > 0 {
		r.t.Fatal("removals that do not end:", open, last)
	}
}

// only runs the row of the pool of repo to its end, and cancels the others.
func (r *restored) only(repo format.RowID, in store.RemovalCreateInput) {
	r.t.Helper()
	made, err := r.s.RemovalCreate(bg, r.ana, in)
	r.must(err)
	r.removalJobs()
	pool, err := r.c.pool(bg, repo)
	r.must(err)
	for _, b := range made.Blocked {
		st, err := r.s.RemovalStateOf(bg, b.RemovalID)
		r.must(err)
		if st.Pool != pool {
			_, err := r.s.RemovalCancel(bg, r.ana, store.RemovalRef{RemovalID: b.RemovalID})
			r.must(err)
			continue
		}
		r.startRemoval(b.RemovalID)
		r.removalJobs()
		r.removalDone(b.RemovalID)
	}
}

// forked makes the public ana/app and its fork, with their git copies.
func (r *restored) forked() (app, fork format.RowID, head format.ID) {
	r.t.Helper()
	app = r.repo("ana/app")
	public := "public"
	_, err := r.s.RepoSet(bg, r.ana, store.RepoSetInput{Repo: "ana/app", Visibility: &public})
	r.must(err)
	head = r.commit(app, "one", map[string]string{"a": "1"})
	r.set(app, "refs/heads/main", format.ID{}, head)
	made, err := r.s.RepoFork(bg, r.ana, r.server, store.RepoForkInput{Repo: "ana/app", To: "ana/copy"})
	r.must(err)
	r.forkJobs("base", "git_copy")
	return app, made.ID, head
}

// split gives the fork its own pool.
func (r *restored) split(fork format.RowID) {
	r.t.Helper()
	private := "private"
	_, err := r.s.RepoSet(bg, r.ana, store.RepoSetInput{Repo: "ana/app", Visibility: &private, ConfirmForks: []string{fork.String()}})
	r.must(err)
	work := map[string]func(context.Context, *store.Job) (time.Duration, error){
		"split_pool": r.s.Work, "collect": r.s.Work, "unborrow": r.c.Unborrow, "base": r.c.Base, "git_copy": r.c.ForkCopy}
	for _, kind := range []string{"split_pool", "collect", "unborrow", "base", "git_copy"} {
		r.exec(`UPDATE jobs SET run_after=0 WHERE kind=$1`, kind)
		for {
			j, err := r.s.TakeJob(bg, kind)
			r.must(err)
			if j == nil {
				break
			}
			r.must(r.s.RunJob(bg, j, work[kind]))
		}
	}
}

// shows is the file in a clone.
func (r *restored) shows(name, path string) string {
	r.t.Helper()
	dir := r.t.TempDir()
	trimmed(r.t, dir, "clone", "--quiet", r.url(name), "now")
	b, err := os.ReadFile(filepath.Join(dir, "now", path))
	r.must(err)
	return string(b)
}

// Each repository masks its own password in .env, which makes the same bytes of
// both, and ana/app then takes .env whole. After a restore from before the split
// both run in one pool, and the masked bytes never arise.
func TestRestoreOverCopiesTwoMasksThenPath(t *testing.T) {
	onBothPlaces(t, func(t *testing.T, r *restored) {
		app, fork, head := r.forked()
		own := r.commit(fork, "own", map[string]string{".env": "PASSWORD=hunter2\n"}, head)
		r.set(fork, "refs/heads/main", head, own)
		tip := r.commit(app, "app", map[string]string{".env": "PASSWORD=swordfish\n"}, head)
		r.set(app, "refs/heads/main", head, tip)
		r.shows("ana/app", "a")
		r.shows("ana/copy", "a")
		backup := r.backup()
		r.split(fork)
		r.only(app, store.RemovalCreateInput{Repo: "ana/app", Literals: []store.RemovalLiteral{{Find: "swordfish"}}})
		r.only(fork, store.RemovalCreateInput{Repo: "ana/copy", Literals: []store.RemovalLiteral{{Find: "hunter2"}}})
		r.only(app, store.RemovalCreateInput{Repo: "ana/app", Files: []store.RemovalFile{{Path: ".env"}}})
		r.restore(backup)
		for _, name := range []string{"ana/app", "ana/copy"} {
			if got := r.shows(name, ".env"); !strings.HasPrefix(got, "erased ") {
				t.Errorf(".env of %s is %q", name, got)
			}
		}
	})
}

// The mask of the second removal makes the bytes that the first one erased.
func TestRestoreOverCopiesMaskMakesWhatWasErased(t *testing.T) {
	onBothPlaces(t, func(t *testing.T, r *restored) {
		repo := r.repo("ana/app")
		head := r.commit(repo, "one", map[string]string{"old.env": "PASSWORD=***REMOVED***\n", "config": "PASSWORD=hunter2\n"})
		r.set(repo, "refs/heads/main", format.ID{}, head)
		r.shows("ana/app", "config")
		backup := r.backup()
		r.only(repo, store.RemovalCreateInput{Repo: "ana/app", Files: []store.RemovalFile{{Path: "old.env", Rev: head.String()}}})
		r.only(repo, store.RemovalCreateInput{Repo: "ana/app", Literals: []store.RemovalLiteral{{Find: "hunter2"}}})
		want := r.shows("ana/app", "config")
		r.restore(backup)
		// In a bucket the file of config is gone, and what the second one made of it
		// is what the first one erased: it gets a token.
		if got := r.shows("ana/app", "config"); got != want && (r.bucket == nil || !strings.HasPrefix(got, "erased ")) {
			t.Errorf("config is %q, the removals made %q", got, want)
		}
	})
}

// One request with a text and a path after a split. In ana/app the path has the
// bytes that the mask makes in the fork.
func TestRestoreOverCopiesMaskMakesPathOfOtherPool(t *testing.T) {
	onBothPlaces(t, func(t *testing.T, r *restored) {
		app, fork, head := r.forked()
		r.split(fork)
		tip := r.commit(app, "app", map[string]string{".env": "PASSWORD=***REMOVED***\n"}, head)
		r.set(app, "refs/heads/main", head, tip)
		own := r.commit(fork, "own", map[string]string{"config": "PASSWORD=hunter2\n"}, head)
		r.set(fork, "refs/heads/main", head, own)
		r.shows("ana/app", "a")
		r.shows("ana/copy", "a")
		backup := r.backup()
		made, err := r.s.RemovalCreate(bg, r.ana, store.RemovalCreateInput{Repo: "ana/app",
			Literals: []store.RemovalLiteral{{Find: "hunter2"}}, Files: []store.RemovalFile{{Path: ".env"}}})
		r.must(err)
		r.removalJobs()
		for _, x := range made.Blocked {
			r.startRemoval(x.RemovalID)
			r.removalJobs()
			r.removalDone(x.RemovalID)
		}
		r.restore(backup)
		// Masked or erased, as the order of the two rows says.
		if got := r.shows("ana/copy", "config"); strings.Contains(got, "hunter2") {
			t.Errorf("config is %q", got)
		}
	})
}

// After a restore the second removal already runs, and cannot be cancelled,
// while the first opens.
func TestRestoreTwoRemovalsOfNewCommits(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		r := &restored{served: e}
		repo := r.repo("ana/app")
		a := r.commit(repo, "one", map[string]string{"a": "hunter2\n"})
		r.set(repo, "refs/heads/main", format.ID{}, a)
		r.set(repo, "refs/heads/side", format.ID{}, r.commit(repo, "two", map[string]string{"b": "swordfish\n"}))
		r.shows("ana/app", "a")
		backup := r.backup()
		for _, text := range []string{"hunter2", "swordfish"} {
			r.only(repo, store.RemovalCreateInput{Repo: "ana/app", Literals: []store.RemovalLiteral{{Find: text}}})
		}
		r.restore(backup) // fails if a removal does not end
		if got := r.shows("ana/app", "a"); !strings.Contains(got, "REMOVED") {
			t.Errorf("a is %q", got)
		}
	})
}
