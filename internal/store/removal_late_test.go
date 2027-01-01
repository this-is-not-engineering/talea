package store

// A removal beside a split or a deleted fork, and after a restore of a backup
// from before them.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/fault"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// forkedApp is a public ana/app with one changeset on main, and its fork ana/copy.
func forkedApp(t *testing.T, s *Store, message string) (app, fork format.RowID, shared format.ID) {
	t.Helper()
	app = appRepo(t, s)
	serverAdminAccount(t, s, ana)
	_, err := visibility(t, s, "ana/app", "public")
	must(t, err)
	shared = commit(t, s, app, message, map[string]string{"a": "1"})
	moveAll(t, s, callOf(app, to(main_, format.ID{}, shared)))
	made, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/copy"})
	must(t, err)
	return app, made.ID, shared
}

// finishRemoval runs a removal of a block, of any pool, to its end.
func finishRemoval(t *testing.T, s *Store, id format.RowID) {
	t.Helper()
	atSwitch(t, s, id, func() { must(t, s.RemovalWriteFile(ctx, id)) })
	ended(t, s, format.RowID{}, id)
}

// A split that has not finished does not hold a removal for ever: not one that
// has made no pool yet, and not one whose half-made pool got a row of its own.
func TestRemovalBesideSplit(t *testing.T) {
	quick(t)
	for _, when := range []string{"not begun", "half made"} {
		t.Run(when, func(t *testing.T) {
			eachStore(t, func(t *testing.T, s *Store) {
				f := newForks(t, s)
				serverAdminAccount(t, s, ana)
				old := poolID(t, s, f.app)
				var p *splitter
				if when == "half made" {
					p = began(t, s, f)
				} else {
					_, err := visibility(t, s, "ana/app", "private", f.copy.String())
					must(t, err)
				}
				made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
					Literals: []RemovalLiteral{{Find: "hunter2"}}})
				must(t, err)
				if p != nil {
					if len(made.Blocked) != 2 {
						t.Fatalf("%+v", made)
					}
					atSwitch(t, s, made.RemovalID, func() { must(t, s.RemovalWriteFile(ctx, made.RemovalID)) })
					st, err := s.RemovalStateOf(ctx, made.RemovalID)
					must(t, err)
					for _, x := range st.Repos {
						must(t, s.RemovalOpened(ctx, made.RemovalID, x.ID))
					}
					must(t, s.RemovalPhase(ctx, made.RemovalID, "open", "purge"))
					if err := s.RemovalPurge(ctx, made.RemovalID); !errors.Is(err, ErrSplitting) {
						t.Fatal("the purge does not wait for the half-made pool:", err)
					}
					// It drops its pool, as the job does that runs while a removal is open.
					exec(t, s, `UPDATE jobs SET lease_until=0, run_after=0 WHERE job_key=$1`, p.j.Key)
					runJobs(t, s, "split_pool")
					if n := one[int](t, s, `SELECT count(*) FROM pools WHERE pool_id=$1`, p.to[:]); n != 0 {
						t.Fatal("the half-made pool stays")
					}
					must(t, s.RemovalPurge(ctx, made.RemovalID))
				}
				for _, b := range made.Blocked {
					if p == nil || b.RemovalID != made.RemovalID {
						finishRemoval(t, s, b.RemovalID)
					}
				}
				if n := one[int](t, s, `SELECT count(*) FROM removals WHERE state<>'done'`); n != 0 {
					t.Error(n, "removals have not ended")
				}
				exec(t, s, `UPDATE jobs SET lease_until=0, run_after=0 WHERE kind='split_pool'`)
				runJobs(t, s, "split_pool")
				if poolID(t, s, f.app) == old {
					t.Error("no split afterwards")
				}
				noTrace(t, s, "hunter2")
			})
		})
	}
}

// Two rows of one request, of a pool and of the one split from it, run in one
// pool after a restore of a backup from before the split, or from the middle of
// it. What both have is masked as before, and what only one of them named still
// goes whole, also the file whose mask the other one made.
func TestRestoreBeforeSplit(t *testing.T) {
	quick(t)
	const secret, private = bucketSecret, "private words"
	for _, when := range []string{"before", "during"} {
		for _, place := range []string{"disk", "bucket"} {
			t.Run(when+" the split, "+place, func(t *testing.T) {
				eachBackup(t, func(t *testing.T, s *Store, dsn string) {
					if place == "bucket" {
						inBucket(t, s)
					}
					repo, copied, shared := forkedApp(t, s, "log in with "+secret)
					tag := taggedAs(t, s, repo, shared, "tag v1\ntagger ana <ana@example.com> 1700000000 +0000\n\nuse "+secret+"\n")
					// Each repository has a commit that only it can name.
					own := func(repo format.RowID) format.ID {
						id := commit(t, s, repo, private+" and "+secret, map[string]string{"b": private + " in " + secret}, shared)
						moveAll(t, s, callOf(repo, to("refs/heads/own", format.ID{}, id)))
						return id
					}
					ofCopy, ofApp := own(copied), format.ID{}
					name, named := "ana/copy", ofCopy
					if when == "during" {
						ofApp = commit(t, s, repo, private+" of app", map[string]string{"m": private + " at " + secret}, shared)
						moveAll(t, s, callOf(repo, to("refs/heads/mine", format.ID{}, ofApp)))
						name, named = "ana/app", ofApp
					}
					old := poolID(t, s, repo)
					var p *splitter
					if when == "during" {
						p = began(t, s, forks{app: repo, copy: copied})
					}
					backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
					must(t, err)

					if p != nil {
						switched(t, s, p)
					} else {
						_, err = visibility(t, s, "ana/app", "private", copied.String())
						must(t, err)
						runJobs(t, s, "split_pool")
					}
					if poolID(t, s, repo) == old {
						t.Fatal("no split")
					}
					file := "b"
					if when == "during" {
						file = "m"
					}
					made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: name,
						Literals: []RemovalLiteral{{Find: secret}}, Changesets: []format.ID{named},
						Files: []RemovalFile{{Path: file, Rev: named.String()}}})
					must(t, err)
					if len(made.Blocked) != 2 {
						t.Fatalf("%+v", made)
					}
					// The pool without the named commit runs first, so that its run masks
					// that commit in the restored pool.
					first, second := made.Blocked[0].RemovalID, made.Blocked[1].RemovalID
					if first == made.RemovalID {
						first, second = second, first
					}
					finishRemoval(t, s, first)
					finishRemoval(t, s, second)

					again := restoredStore(t, s, dsn, backup)
					ran(t, again, repo)
					for _, q := range []struct {
						stmt string
						id   format.ID
					}{
						{`SELECT tail FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, shared},
						{`SELECT git_id FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, shared},
						{`SELECT tail FROM tags WHERE pool_id=$1 AND tag_id=$2`, tag},
						{`SELECT git_id FROM tags WHERE pool_id=$1 AND tag_id=$2`, tag},
					} {
						got, want := one[[]byte](t, again, q.stmt, old[:], q.id[:]), one[[]byte](t, s, q.stmt, old[:], q.id[:])
						if !bytes.Equal(got, want) {
							t.Errorf("%s: %q, the removals made %q", q.stmt, got, want)
						}
					}
					// The other repository keeps its commit, only masked.
					texts := []string{secret, private + " and", private + " in"}
					if when == "during" {
						texts = []string{secret, private + " of", private + " at"}
					}
					noTrace(t, again, texts...)
					noFaults(t, again)
				})
			})
		}
	}
}

// The half-made pool of a split can go at any step of its own removal, which
// still ends.
func TestRemovalOfHalfMadePoolThatGoes(t *testing.T) {
	quick(t)
	for _, at := range []struct {
		point string
		nth   int
	}{{"removal.searched", 1}, {"removal.rewrite", 1}, {"removal.searched", 2}, {"removal.searched", 3},
		{"removal.switch_round", 1}, {"removal.switch_searched", 1}} {
		t.Run(fmt.Sprintf("%s %d", at.point, at.nth), func(t *testing.T) {
			eachStore(t, func(t *testing.T, s *Store) {
				f := newForks(t, s)
				serverAdminAccount(t, s, ana)
				key := commit(t, s, f.app, "log in with hunter2", map[string]string{"key": "hunter2"}, f.tagged)
				moveAll(t, s, callOf(f.app, to("refs/heads/key", format.ID{}, key)))
				p := began(t, s, f)
				made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
					Literals: []RemovalLiteral{{Find: "hunter2"}}})
				must(t, err)
				id := format.RowID(one[[]byte](t, s, `SELECT removal_id FROM removals WHERE pool_id=$1`, p.to[:]))
				split := func() {
					exec(t, s, `UPDATE jobs SET lease_until=0, run_after=0 WHERE job_key=$1`, p.j.Key)
					runJobs(t, s, "split_pool")
				}
				passed := 0
				fault.Hook = func(point string) {
					if point == at.point {
						if passed++; passed == at.nth {
							split()
						}
					}
				}
				defer func() { fault.Hook = nil }()
				must(t, s.RemovalScan(ctx, id))
				startNow(t, s, id)
				// As the job does: it stops at an error and begins again.
				for try := 0; try < 3; try++ {
					for _, step := range []func(context.Context, format.RowID) error{s.RemovalRewrite, s.RemovalWriteFile,
						s.RemovalHold, func(ctx context.Context, id format.RowID) error { return s.RemovalSwitch(ctx, id, nil) }} {
						if err = step(ctx, id); err != nil {
							break
						}
					}
					if err == nil {
						break
					}
				}
				must(t, err)
				if passed < at.nth {
					t.Fatal("the pool did not go")
				}
				fault.Hook = nil
				ended(t, s, format.RowID{}, id)
				for _, b := range made.Blocked {
					if b.RemovalID != id {
						finishRemoval(t, s, b.RemovalID)
					}
				}
				split()
				noTrace(t, s, "hunter2")
			})
		})
	}
}

// After a split the old pool has dropped its copy of a file that only the
// repository split off has. A removal of that file takes it there too.
func TestRemovalTakesFileThatLeftThePool(t *testing.T) {
	quick(t)
	for _, place := range []string{"disk", "bucket", "bucket, unlinked"} {
		t.Run(place, func(t *testing.T) {
			eachStore(t, func(t *testing.T, s *Store) {
				if place != "disk" {
					inBucket(t, s)
				}
				repo, copied, shared := forkedApp(t, s, "one")
				mine := commit(t, s, repo, "of app", map[string]string{"secret": bucketSecret}, shared)
				moveAll(t, s, callOf(repo, to("refs/heads/mine", format.ID{}, mine)))
				_, err := visibility(t, s, "ana/app", "private", copied.String())
				must(t, err)
				runJobs(t, s, "split_pool")
				runJobs(t, s, "collect")
				if place == "bucket, unlinked" {
					unlinkAll(t, s)
				}
				made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
					Files: []RemovalFile{{Path: "secret", Rev: mine.String()}}})
				must(t, err)
				for _, b := range made.Blocked {
					finishRemoval(t, s, b.RemovalID)
				}
				noTrace(t, s, bucketSecret)
			})
		})
	}
}

// The plan of a removal that has ended can name what a later one takes out.
func TestRemovalTakesEarlierPlan(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		const name = "eve@example.invalid"
		in := input(t, s, repo, "one", map[string]string{"a": bucketSecret})
		in.Tail = []byte("author eve <" + name + "> 1 +0000\ncommitter ana <ana@example.com> 1 +0000\n\none\n")
		move(t, s, repo, main_, store(t, s, in).ID)
		removed(t, s, repo, bucketSecret)
		if got := one[[]byte](t, s, `SELECT position FROM removals`); !strings.Contains(string(got), name) {
			t.Fatalf("the plan does not name the author: %s", got)
		}
		removed(t, s, repo, name)
		noTrace(t, s, bucketSecret, name)
	})
}

// No literal names the author of a changeset that goes whole, so the plan of the
// removal itself must not keep them.
func TestRemovalTakesAuthorFromOwnPlan(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		const name = "eve@example.invalid"
		in := input(t, s, repo, "one", map[string]string{"a": "a\n"})
		in.Tail = []byte("author eve <" + name + "> 1 +0000\ncommitter ana <ana@example.com> 1 +0000\n\none\n")
		id := store(t, s, in).ID
		move(t, s, repo, main_, id)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", Changesets: []format.ID{id}})
		must(t, err)
		atSwitch(t, s, made.RemovalID, func() { must(t, s.RemovalWriteFile(ctx, made.RemovalID)) })
		ended(t, s, repo, made.RemovalID)
		noTrace(t, s, name)
		to := restoredStore(t, s, dsn, backup)
		ran(t, to, repo)
		noTrace(t, to, name)
	})
}

// deleteFork deletes ana/copy, which has a pool of its own, up to the files of that
// pool that wait for a job unlink.
func deleteFork(t *testing.T, s *Store, repo format.RowID) {
	t.Helper()
	pool := poolID(t, s, repo)
	_, err := s.RepoDelete(ctx, ana, RepoGetInput{Repo: "ana/copy"})
	must(t, err)
	exec(t, s, `DELETE FROM jobs WHERE kind='unborrow'`)
	exec(t, s, `UPDATE jobs SET run_after=0 WHERE kind='purge_repo'`)
	j := take(t, s, "purge_repo")
	left, _, err := s.PurgeRepo(ctx, j)
	must(t, err)
	if !left {
		t.Fatal("the repository stays")
	}
	runJobs(t, s, "collect")
	if n := one[int](t, s, `SELECT count(*) FROM pools WHERE pool_id=$1`, pool[:]); n != 0 {
		t.Fatal("the pool stays")
	}
}

// The files of a pool that is gone have nobody but a removal to take them.
func TestRemovalTakesFilesOfGonePool(t *testing.T) {
	quick(t)
	for _, place := range []string{"disk", "bucket", "bucket, unlinked"} {
		t.Run(place, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				if place != "disk" {
					inBucket(t, s)
				}
				repo, copied, shared := forkedApp(t, s, "one")
				own := commit(t, s, copied, "of the fork", map[string]string{"secret": bucketSecret}, shared)
				moveAll(t, s, callOf(copied, to("refs/heads/own", format.ID{}, own)))
				_, err := visibility(t, s, "ana/app", "private", copied.String())
				must(t, err)
				runJobs(t, s, "split_pool")
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)
				deleteFork(t, s, copied)
				if place == "bucket, unlinked" {
					unlinkAll(t, s)
				}
				removed(t, s, repo, bucketSecret)
				noTrace(t, s, bucketSecret)
				// The backup has the fork, whose rows name the file that the removal
				// took. No removal runs there, so tal restore says that it is missing.
				if place == "bucket" {
					restoredStore(t, s, dsn, backup, "content_bytes")
				}
			})
		})
	}
}

// The same bytes were a plain file in the backup and only an LFS object when
// they were removed.
func TestBucketRestoreOfFileThatBecameObject(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		inBucket(t, s)
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		head := commit(t, s, repo, "one", map[string]string{"big": bucketSecret})
		move(t, s, repo, "refs/heads/big", head)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)

		oid, pointer := pointerTo(bucketSecret)
		put(t, s, repo, bucketSecret)
		next := commit(t, s, repo, "as an object", map[string]string{"big": pointer})
		moveAll(t, s, callOf(repo, forced(to("refs/heads/big", head, next))))
		exec(t, s, `UPDATE drafts SET expires_at=1`)
		runExpire(t, s)
		runJobs(t, s, "collect")
		if n := one[int](t, s, `SELECT count(*) FROM changeset_files WHERE content_id=$1`, oid[:]); n != 0 {
			t.Fatal("the plain file stays")
		}
		removed(t, s, repo, bucketSecret)
		var kind string
		must(t, s.db.Read.QueryRowContext(ctx, `SELECT kind FROM removal_targets WHERE target_id=$1`, oid[:]).Scan(&kind))
		if kind != "lfs" {
			t.Fatal("the target is", kind)
		}

		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		noTrace(t, again, bucketSecret)
		noFaults(t, again)
	})
}

// Two rows of one request run in one pool, or one holds what only the other
// names, after a restore of a backup from before the collector of a split ran.
// Whichever row runs first, the result is that of the removals.
func TestRestoreBeforeCollect(t *testing.T) {
	quick(t)
	const long = "log in with hunter2 at the front door of the building, please"
	const eve = "hunter2 and the diagnosis of eve"
	literal := []RemovalLiteral{{Find: "hunter2"}}
	for name, x := range map[string]struct {
		place         string
		message, file string
		literals      []RemovalLiteral
		named, path   bool // the commit of app, or its file, is named whole
		split         bool // the backup is from between the split and collect
		restart       bool // the server starts again after the first row ended
		traces        []string
	}{
		"literal shorter than its mask": {place: "disk", message: long, file: "x", literals: literal},
		"named changeset":               {place: "disk", message: eve, file: "x", literals: literal, named: true, traces: []string{"diagnosis of eve"}},
		"server start between the rows": {place: "disk", message: "one", file: eve, literals: literal, path: true, restart: true,
			traces: []string{"diagnosis of eve"}},
		"file of one repository in a bucket": {place: "bucket", message: "one", file: eve, literals: literal},
		"backup before collect":              {place: "disk", message: "one", file: eve, path: true, split: true, traces: []string{"diagnosis of eve"}},
		"backup before collect, bucket":      {place: "bucket", message: "one", file: eve, path: true, split: true, traces: []string{"diagnosis of eve"}},
		"changeset, backup before collect":   {place: "disk", message: eve, file: "x", named: true, split: true, traces: []string{"diagnosis of eve"}},
	} {
		for _, order := range []string{"app first", "copy first"} {
			t.Run(name+", "+order, func(t *testing.T) {
				eachBackup(t, func(t *testing.T, s *Store, dsn string) {
					if x.place == "bucket" {
						inBucket(t, s)
					}
					repo, copied, shared := forkedApp(t, s, "one")
					own := commit(t, s, repo, x.message, map[string]string{"f": x.file}, shared)
					moveAll(t, s, callOf(repo, to("refs/heads/mine", format.ID{}, own)))
					var backup string
					back := func() {
						var err error
						backup, err = s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
						must(t, err)
					}
					if !x.split {
						back()
					}
					_, err := visibility(t, s, "ana/app", "private", copied.String())
					must(t, err)
					runJobs(t, s, "split_pool")
					if x.split {
						back()
					}
					runJobs(t, s, "collect")

					in := RemovalCreateInput{Repo: "ana/app", Literals: x.literals}
					if x.named {
						in.Changesets = []format.ID{own}
					}
					if x.path {
						in.Files = []RemovalFile{{Path: "f", Rev: own.String()}}
					}
					made, err := s.RemovalCreate(ctx, ana, in)
					must(t, err)
					if len(made.Blocked) != 2 {
						t.Fatalf("%+v", made)
					}
					// The order of the start is the order after the restore.
					ids := []format.RowID{made.Blocked[0].RemovalID, made.Blocked[1].RemovalID}
					if (ids[0] == made.RemovalID) != (order == "app first") {
						ids[0], ids[1] = ids[1], ids[0]
					}
					for _, id := range ids {
						finishRemoval(t, s, id)
					}

					again := restoredStore(t, s, dsn, backup)
					if x.restart {
						must(t, again.RemovalRestore(ctx))
						must(t, again.RemovalScan(ctx, ids[0]))
						must(t, again.RemovalRewrite(ctx, ids[0]))
						must(t, again.RemovalSwitch(ctx, ids[0], nil))
						ended(t, again, repo, ids[0])
					}
					ran(t, again, repo)
					was, now := poolID(t, s, repo), poolID(t, again, repo)
					want, err := s.ReadTail(ctx, repo, was, own)
					must(t, err)
					got, err := again.ReadTail(ctx, repo, now, own)
					must(t, err)
					if string(got) != string(want) {
						t.Errorf("the message %q, the removals made %q", got, want)
					}
					if got, want := fileAt(t, again, now, own, "f"), fileAt(t, s, was, own, "f"); got != want {
						t.Errorf("the file %q, the removals made %q", got, want)
					}
					noTrace(t, again, append(x.traces, "hunter2 ")...)
					noFaults(t, again)
				})
			})
		}
	}
}

// The backup holds a file only as an upload, and the commit that names it comes
// later: the removal after the restore still ends.
func TestRestoreOfUploadBeforeSplit(t *testing.T) {
	quick(t)
	for _, place := range []string{"disk", "bucket"} {
		t.Run(place, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				if place == "bucket" {
					inBucket(t, s)
				}
				repo := appRepo(t, s)
				serverAdminAccount(t, s, ana)
				_, err := visibility(t, s, "ana/app", "public")
				must(t, err)
				const file = "hunter2 and the diagnosis of eve"
				uploaded(t, s, repo, file)
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)
				shared := commit(t, s, repo, "one", map[string]string{"f": file})
				moveAll(t, s, callOf(repo, to(main_, format.ID{}, shared)))
				fork, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/copy"})
				must(t, err)
				_, err = visibility(t, s, "ana/app", "private", fork.ID.String())
				must(t, err)
				runJobs(t, s, "split_pool")
				runJobs(t, s, "collect")
				made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
					Literals: []RemovalLiteral{{Find: "hunter2"}}})
				must(t, err)
				for _, b := range made.Blocked {
					finishRemoval(t, s, b.RemovalID)
				}
				again := restoredStore(t, s, dsn, backup)
				ran(t, again, repo)
				noTrace(t, again, "hunter2")
				noFaults(t, again)
			})
		})
	}
}

// A removal over two unrelated pools: what it kept in one, because the file
// stood at another path there, stays after a restore.
func TestRestoreKeepsWhatAnotherPoolKept(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		move(t, s, repo, main_, commit(t, s, repo, "one", map[string]string{".env": "same bytes"}))
		other, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/other"})
		must(t, err)
		head := commit(t, s, other.ID, "two", map[string]string{"keep": "same bytes", ".env": "other bytes"})
		move(t, s, other.ID, main_, head)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", AllPools: true,
			Files: []RemovalFile{{Path: ".env"}}})
		must(t, err)
		for _, b := range made.Blocked {
			finishRemoval(t, s, b.RemovalID)
		}
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		if got := fileAt(t, again, poolID(t, again, other.ID), head, "keep"); got != "same bytes" {
			t.Errorf("the other pool has %q", got)
		}
		noTrace(t, again, "other bytes")
		noFaults(t, again)
	})
}

// The same, where only one pool still had the file when the removal ran: the
// pool of the backup holds it, and only the record of the other one names it.
func TestRestoreTakesFileOfOtherPool(t *testing.T) {
	quick(t)
	const file = "hunter2 and the diagnosis of eve"
	literal := []RemovalLiteral{{Find: "hunter2"}}
	for name, x := range map[string]struct {
		place       string
		literals    []RemovalLiteral
		named, path bool // the file is named with its rev; another path is named without one
		binary      bool // then the whole file gets a token, the same one again
	}{
		"named file":                   {place: "disk", named: true},
		"named file and a path":        {place: "disk", named: true, path: true},
		"literal in a bucket":          {place: "bucket", literals: literal},
		"literal and a path, a bucket": {place: "bucket", literals: literal, path: true},
		"literal in a binary file":     {place: "disk", literals: literal, binary: true},
	} {
		for _, keeps := range []string{"app", "copy"} {
			for _, order := range []string{"app first", "copy first"} {
				t.Run(name+", "+keeps+" keeps it, "+order, func(t *testing.T) {
					eachBackup(t, func(t *testing.T, s *Store, dsn string) {
						if x.place == "bucket" {
							inBucket(t, s)
						}
						app := appRepo(t, s)
						serverAdminAccount(t, s, ana)
						_, err := visibility(t, s, "ana/app", "public")
						must(t, err)
						one := commit(t, s, app, "one", map[string]string{"a": "1"})
						data := file
						if x.binary {
							data = "\x00" + file
						}
						old := commit(t, s, app, "two", map[string]string{"a": "1", "f": data}, one)
						moveAll(t, s, callOf(app, to(main_, format.ID{}, one), to("refs/heads/old", format.ID{}, old)))
						var backup string
						back := func() {
							var err error
							backup, err = s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
							must(t, err)
						}
						// Where app keeps it, the backup has the fork too.
						if keeps == "copy" {
							back()
						}
						made, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/copy"})
						must(t, err)
						repos := map[string]format.RowID{"app": app, "copy": made.ID}
						drops := map[string]string{"app": "copy", "copy": "app"}[keeps]
						// The repository that keeps the file is the one that gets a new pool.
						_, err = visibility(t, s, "ana/"+keeps, "private", repos[drops].String())
						must(t, err)
						runJobs(t, s, "split_pool")
						runJobs(t, s, "collect")
						if keeps == "app" {
							back()
						}
						moveAll(t, s, callOf(repos[drops], to("refs/heads/old", old, format.ID{})))
						exec(t, s, `UPDATE drafts SET expires_at=1`)
						runExpire(t, s)
						runJobs(t, s, "collect")

						in := RemovalCreateInput{Repo: "ana/" + keeps, Literals: x.literals}
						if x.named {
							in.Files = []RemovalFile{{Path: "f", Rev: old.String()}}
						}
						if x.path {
							in.Files = append(in.Files, RemovalFile{Path: "nowhere"})
						}
						removal, err := s.RemovalCreate(ctx, ana, in)
						must(t, err)
						if len(removal.Blocked) != 2 {
							t.Fatalf("%+v", removal)
						}
						ids := []format.RowID{removal.Blocked[0].RemovalID, removal.Blocked[1].RemovalID}
						if (ids[0] == removal.RemovalID) != (order == keeps+" first") {
							ids[0], ids[1] = ids[1], ids[0]
						}
						for _, id := range ids {
							finishRemoval(t, s, id)
						}
						want := fileAt(t, s, poolID(t, s, repos[keeps]), old, "f")

						again := restoredStore(t, s, dsn, backup)
						ran(t, again, app)
						has := []format.RowID{app}
						if keeps == "app" {
							has = append(has, repos["copy"])
						}
						for _, repo := range has {
							if got := fileAt(t, again, poolID(t, again, repo), old, "f"); got != want {
								t.Errorf("the file %q, the removal made %q", got, want)
							}
						}
						noTrace(t, again, "hunter2 ")
						noFaults(t, again)
					})
				})
			}
		}
	}
}

// What a repository has dropped since the backup is in the restored pool again,
// and only the record of the other pool, whose row has nothing to run for, has
// the edits.
func TestRestoreOfDroppedChangesetBesideSplit(t *testing.T) {
	quick(t)
	const secret = "hunter2 and the diagnosis of eve"
	for _, what := range []string{"changeset", "tag", "changeset, other row first", "tag, other row first"} {
		kind, reversed := strings.CutSuffix(what, ", other row first")
		t.Run(what, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				app := appRepo(t, s)
				serverAdminAccount(t, s, ana)
				_, err := visibility(t, s, "ana/app", "public")
				must(t, err)
				base := commit(t, s, app, "one", map[string]string{"a": "1"})
				move(t, s, app, main_, base)
				var own, tag format.ID
				if kind == "tag" {
					own = commit(t, s, app, "three", map[string]string{"a": "1"}, base)
					move(t, s, app, "refs/heads/old", own)
					tag = taggedAs(t, s, app, own, "tag v1\ntagger ana <ana@example.com> 1700000000 +0000\n\n"+secret+"\n")
				} else {
					own = commit(t, s, app, secret, map[string]string{"a": "1"}, base)
					move(t, s, app, "refs/heads/old", own)
				}
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)
				_, err = s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/copy"})
				must(t, err)
				_, err = visibility(t, s, "ana/copy", "private", app.String())
				must(t, err)
				runJobs(t, s, "split_pool")
				runJobs(t, s, "collect")
				in := RemovalCreateInput{Repo: "ana/copy", Literals: []RemovalLiteral{{Find: "hunter2"}}}
				if kind == "tag" {
					moveAll(t, s, callOf(app, to("refs/tags/v1", tag, format.ID{}), to("refs/heads/old", own, format.ID{})))
					in.Tags = []string{"v1"}
				} else {
					moveAll(t, s, callOf(app, to("refs/heads/old", own, format.ID{})))
					in.Changesets = []format.ID{own}
				}
				exec(t, s, `UPDATE drafts SET expires_at=1`)
				runExpire(t, s)
				runJobs(t, s, "collect")
				made, err := s.RemovalCreate(ctx, ana, in)
				must(t, err)
				if len(made.Blocked) != 2 {
					t.Fatalf("%+v", made)
				}
				// The order of the start is the order after the restore.
				if reversed {
					slices.Reverse(made.Blocked)
				}
				for _, b := range made.Blocked {
					finishRemoval(t, s, b.RemovalID)
				}
				again := restoredStore(t, s, dsn, backup)
				ran(t, again, app)
				noTrace(t, again, "hunter2 ", "diagnosis of eve")
				noFaults(t, again)
			})
		})
	}
}

// The first removal that runs again makes of the new content of the second one
// what the second one needs, and does not use it itself.
func TestRestoreKeepsNewContentOfALaterRemoval(t *testing.T) {
	quick(t)
	for _, place := range []string{"disk", "bucket"} {
		t.Run(place, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				if place == "bucket" {
					inBucket(t, s)
				}
				repo := appRepo(t, s)
				serverAdminAccount(t, s, ana)
				other, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/other"})
				must(t, err)
				const file = "x=hunter2\ny=swordfish\n"
				head := commit(t, s, repo, "one", map[string]string{"f": file})
				move(t, s, repo, main_, head)
				there := commit(t, s, other.ID, "two", map[string]string{"f": file})
				move(t, s, other.ID, main_, there)
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)
				removed(t, s, repo, "hunter2")
				made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", AllPools: true,
					Literals: []RemovalLiteral{{Find: "swordfish"}}})
				must(t, err)
				for _, b := range made.Blocked {
					finishRemoval(t, s, b.RemovalID)
				}
				again := restoredStore(t, s, dsn, backup)
				ran(t, again, repo)
				for id, h := range map[format.RowID]format.ID{repo: head, other.ID: there} {
					if got, want := fileAt(t, again, poolID(t, again, id), h, "f"), fileAt(t, s, poolID(t, s, id), h, "f"); got != want {
						t.Errorf("the file %q, the removals made %q", got, want)
					}
				}
				// The other repository keeps the first text, which only app gave up.
				noTrace(t, again, "swordfish")
				noFaults(t, again)
			})
		})
	}
}

// The collector of a split waits for a removal of the old pool: it would take
// changesets that the removal has rewritten.
func TestCollectWaitsForRemoval(t *testing.T) {
	quick(t)
	eachStore(t, func(t *testing.T, s *Store) {
		repo, copied, shared := forkedApp(t, s, "one")
		own := commit(t, s, copied, "hunter2", map[string]string{"f": "hunter2"}, shared)
		moveAll(t, s, callOf(copied, to("refs/heads/own", format.ID{}, own)))
		old := poolID(t, s, repo)
		_, err := visibility(t, s, "ana/copy", "private", repo.String())
		must(t, err)
		runJobs(t, s, "split_pool")
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Literals: []RemovalLiteral{{Find: "hunter2"}}})
		must(t, err)
		for _, b := range made.Blocked {
			if poolOfRemoval := one[[]byte](t, s, `SELECT pool_id FROM removals WHERE removal_id=$1`, b.RemovalID[:]); format.RowID(poolOfRemoval) != old {
				finishRemoval(t, s, b.RemovalID)
				continue
			}
			atSwitch(t, s, b.RemovalID, func() {
				runJobs(t, s, "collect")
				must(t, s.RemovalWriteFile(ctx, b.RemovalID))
			})
			ended(t, s, repo, b.RemovalID)
		}
		exec(t, s, `UPDATE jobs SET run_after=0 WHERE kind='collect'`)
		runJobs(t, s, "collect")
		if n := one[int](t, s, `SELECT count(*) FROM jobs WHERE kind='collect'`); n != 0 {
			t.Error(n, "jobs collect stay")
		}
		if inPool(t, s, "changesets", "changeset_id", old, own[:]) != 0 {
			t.Error("the changeset of the fork stays in the old pool")
		}
		noTrace(t, s, "hunter2")
		noFaults(t, s)
	})
}

// A backup from a removal's copies or hold, restored after a later removal wiped
// a file: the first one runs again, and does not stop at that file.
func TestRestoreOfBackupDuringCopiesThenAnother(t *testing.T) {
	quick(t)
	for _, place := range []string{"disk", "bucket"} {
		for _, when := range []string{"copies", "hold", "copies, the later one blocked"} {
			phase, blocked := strings.CutSuffix(when, ", the later one blocked")
			t.Run(place+", "+when, func(t *testing.T) {
				eachBackup(t, func(t *testing.T, s *Store, dsn string) {
					if place == "bucket" {
						inBucket(t, s)
					}
					repo, id, head := removalOf(t, s, map[string]string{"a": bucketSecret, "b": secondSecret},
						RemovalCreateInput{Literals: []RemovalLiteral{{Find: bucketSecret}}})
					must(t, s.RemovalScan(ctx, id))
					startNow(t, s, id)
					must(t, s.RemovalRewrite(ctx, id))
					must(t, s.RemovalWriteFile(ctx, id))
					exec(t, s, `UPDATE removals SET phase=$1 WHERE removal_id=$2`, phase, id[:])
					var later format.RowID
					second := func() {
						made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
							Literals: []RemovalLiteral{{Find: secondSecret}}})
						must(t, err)
						later = made.RemovalID
					}
					// Then the backup has a row for each file of a removal.
					if blocked {
						second()
					}
					backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
					must(t, err)
					must(t, s.RemovalSwitch(ctx, id, nil))
					ended(t, s, repo, id)
					if !blocked {
						second()
					}
					finishRemoval(t, s, later)

					again := restoredStore(t, s, dsn, backup)
					ran(t, again, repo)
					if got, want := gitOfChangeset(t, again, head), gitOfChangeset(t, s, head); got != want {
						t.Errorf("git id %s, the removals made %s", got, want)
					}
					noTrace(t, again, bucketSecret, secondSecret)
					noFaults(t, again)
				})
			})
		}
	}
}

// Two requests take the same text from two pools, and the rows run mixed. After
// the restore the edits that the second request made in one pool do not fit
// what the first one left in the other, and nothing of them is used there.
func TestRestoreOfTwoRequestsMixed(t *testing.T) {
	quick(t)
	const message = "hunter2 was here"
	for _, when := range []string{"before", "after"} {
		t.Run(when+" the split", func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				repo, copied, shared := forkedApp(t, s, message)
				var backup string
				back := func() {
					var err error
					backup, err = s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
					must(t, err)
				}
				if when == "before" {
					back()
				}
				old := poolID(t, s, repo)
				_, err := visibility(t, s, "ana/app", "private", copied.String())
				must(t, err)
				runJobs(t, s, "split_pool")
				runJobs(t, s, "collect")
				if when == "after" {
					back()
				}
				// The rows of a request, that of the old pool first.
				request := func() []format.RowID {
					made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/copy", AllPools: true,
						Literals: []RemovalLiteral{{Find: "hunter2"}}})
					must(t, err)
					if len(made.Blocked) != 2 {
						t.Fatalf("%+v", made)
					}
					ids := []format.RowID{made.Blocked[0].RemovalID, made.Blocked[1].RemovalID}
					if format.RowID(one[[]byte](t, s, `SELECT pool_id FROM removals WHERE removal_id=$1`, ids[0][:])) != old {
						ids[0], ids[1] = ids[1], ids[0]
					}
					return ids
				}
				first := request()
				finishRemoval(t, s, first[0])
				second := request()
				for _, id := range []format.RowID{second[0], second[1], first[1]} {
					finishRemoval(t, s, id)
				}
				again := restoredStore(t, s, dsn, backup)
				ran(t, again, repo)
				for _, r := range []format.RowID{repo, copied} {
					want, err := s.ReadTail(ctx, r, poolID(t, s, r), shared)
					must(t, err)
					got, err := again.ReadTail(ctx, r, poolID(t, again, r), shared)
					must(t, err)
					if string(got) != string(want) {
						t.Errorf("the message %q, the removals made %q", got, want)
					}
				}
				noTrace(t, again, "hunter2 ")
				noFaults(t, again)
			})
		})
	}
}

// One file erases bytes at its path, which another repository has with only the
// literal masked. After a restore each gets back what its own row made.
func TestBucketRestoreOfSameBytesTwoWays(t *testing.T) {
	quick(t)
	const file = "hunter2 and the diagnosis of eve"
	for _, order := range []string{"app first", "other first"} {
		t.Run(order, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				inBucket(t, s)
				repo := appRepo(t, s)
				serverAdminAccount(t, s, ana)
				head := commit(t, s, repo, "one", map[string]string{".env": file})
				move(t, s, repo, main_, head)
				other, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/other"})
				must(t, err)
				there := commit(t, s, other.ID, "two", map[string]string{"b": file})
				move(t, s, other.ID, main_, there)
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)
				made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", AllPools: true,
					Literals: []RemovalLiteral{{Find: "hunter2"}}, Files: []RemovalFile{{Path: ".env"}}})
				must(t, err)
				if len(made.Blocked) != 2 {
					t.Fatalf("%+v", made)
				}
				if (made.Blocked[0].RemovalID == made.RemovalID) != (order == "app first") {
					slices.Reverse(made.Blocked)
				}
				for _, b := range made.Blocked {
					finishRemoval(t, s, b.RemovalID)
				}
				again := restoredStore(t, s, dsn, backup)
				ran(t, again, repo)
				for _, x := range []struct {
					repo format.RowID
					head format.ID
					path string
				}{{repo, head, ".env"}, {other.ID, there, "b"}} {
					want := fileAt(t, s, poolID(t, s, x.repo), x.head, x.path)
					if got := fileAt(t, again, poolID(t, again, x.repo), x.head, x.path); got != want {
						t.Errorf("%s is %q, the removals made %q", x.path, got, want)
					}
				}
				noTrace(t, again, "hunter2 ")
				noFaults(t, again)
			})
		})
	}
}

// The purge of the first run deletes the new content of an upload, which nothing
// uses. A backup from before that names it: the removal that runs again still
// ends.
func TestBucketRestoreOfPurgedNewContent(t *testing.T) {
	quick(t)
	// From rewrite it runs again by itself, from copies only after a later one.
	for _, phase := range []string{"rewrite", "copies"} {
		t.Run(phase, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				inBucket(t, s)
				repo := appRepo(t, s)
				serverAdminAccount(t, s, ana)
				move(t, s, repo, main_, commit(t, s, repo, "one", map[string]string{"a": "a"}))
				uploaded(t, s, repo, bucketSecret)
				made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
					Literals: []RemovalLiteral{{Find: bucketSecret}}})
				must(t, err)
				id := made.RemovalID
				must(t, s.RemovalScan(ctx, id))
				startNow(t, s, id)
				must(t, s.RemovalRewrite(ctx, id))
				must(t, s.RemovalWriteFile(ctx, id))
				exec(t, s, `UPDATE removals SET phase=$1 WHERE removal_id=$2`, phase, id[:])
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)
				exec(t, s, `UPDATE removals SET phase='copies' WHERE removal_id=$1`, id[:])
				must(t, s.RemovalSwitch(ctx, id, nil))
				ended(t, s, repo, id)
				if phase == "copies" {
					// In another pool, so that it does not list the content itself.
					other, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/other"})
					must(t, err)
					move(t, s, other.ID, main_, commit(t, s, other.ID, "two", map[string]string{"b": "b"}))
					made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/other",
						Literals: []RemovalLiteral{{Find: secondSecret}}})
					must(t, err)
					finishRemoval(t, s, made.RemovalID)
				}
				// tal restore looks before the server has run the removal again.
				again := restoredStore(t, s, dsn, backup, "content_bytes")
				ran(t, again, repo)
				noTrace(t, again, bucketSecret)
				noFaults(t, again)
			})
		})
	}
}

// The first run made a new content that no changeset used yet in the backup. It
// is dropped and unlinked later: the removal that runs again takes its row too.
func TestBucketRestoreOfUnlinkedNewContent(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		inBucket(t, s)
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		first := commit(t, s, repo, "one", map[string]string{"a": "a"})
		move(t, s, repo, main_, first)
		own := commit(t, s, repo, "own", map[string]string{"notes": "key " + shortSecret}, first)
		moveAll(t, s, callOf(repo, to("refs/heads/own", format.ID{}, own)))
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Files: []RemovalFile{{Path: "notes", Rev: own.String()}}})
		must(t, err)
		id := made.RemovalID
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		must(t, s.RemovalRewrite(ctx, id))
		must(t, s.RemovalWriteFile(ctx, id))
		exec(t, s, `UPDATE removals SET phase='rewrite' WHERE removal_id=$1`, id[:])
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		exec(t, s, `UPDATE removals SET phase='copies' WHERE removal_id=$1`, id[:])
		must(t, s.RemovalSwitch(ctx, id, nil))
		ended(t, s, repo, id)
		moved := one[[]byte](t, s, `SELECT changeset_id FROM refs WHERE repo_id=$1 AND name='refs/heads/own'`, repo[:])
		moveAll(t, s, callOf(repo, forced(to("refs/heads/own", format.ID(moved), format.ID{}))))
		exec(t, s, `UPDATE drafts SET expires_at=1`)
		runExpire(t, s)
		runJobs(t, s, "collect")
		unlinkAll(t, s)
		again := restoredStore(t, s, dsn, backup, "content_bytes")
		ran(t, again, repo)
		noTrace(t, again, shortSecret)
		noFaults(t, again)
	})
}

// One row of a removal ends and another request takes the other one over. After
// a restore of a backup from before the split both run in one pool: the edits of
// the second do not fit what the first masked, and the message is not erased.
func TestRestoreOfTakenOverRow(t *testing.T) {
	quick(t)
	for _, order := range []string{"app first", "copy first"} {
		t.Run(order, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				repo, copied, shared := forkedApp(t, s, "hunter2 was here")
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)
				_, err = visibility(t, s, "ana/app", "private", copied.String())
				must(t, err)
				runJobs(t, s, "split_pool")
				runJobs(t, s, "collect")
				made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
					Literals: []RemovalLiteral{{Find: "hunter2"}}})
				must(t, err)
				if len(made.Blocked) != 2 {
					t.Fatalf("%+v", made)
				}
				if (made.Blocked[0].RemovalID == made.RemovalID) != (order == "app first") {
					slices.Reverse(made.Blocked)
				}
				finishRemoval(t, s, made.Blocked[0].RemovalID)
				taken, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{From: &made.Blocked[1].RemovalID})
				must(t, err)
				for _, b := range taken.Blocked {
					finishRemoval(t, s, b.RemovalID)
				}
				again := restoredStore(t, s, dsn, backup)
				ran(t, again, repo)
				for _, r := range []format.RowID{repo, copied} {
					want, err := s.ReadTail(ctx, r, poolID(t, s, r), shared)
					must(t, err)
					got, err := again.ReadTail(ctx, r, poolID(t, again, r), shared)
					must(t, err)
					if string(got) != string(want) {
						t.Errorf("the message %q, the removals made %q", got, want)
					}
				}
				noTrace(t, again, "hunter2 ")
				noFaults(t, again)
			})
		})
	}
}

// Edits that do not fit a tail erase it only if their file replaced it whole.
func TestRestoredTailMisfit(t *testing.T) {
	id := format.ID{1}
	of := func(erased bool) RemovalRecord {
		f := RemovalRecord{Edits: map[string][]edit{id.String(): {{Len: 1, Of: 999}}}}
		if erased {
			f.Erase = []format.ID{id}
		}
		return f
	}
	for _, erased := range []bool{false, true} {
		for name, x := range map[string]struct {
			own    RemovalRecord
			others []RemovalRecord
		}{"its own file": {own: of(erased)}, "another file": {others: []RemovalRecord{of(erased)}}} {
			b, misfit := restoredTail(x.own, x.others, id, []byte("tree\n\ntext\n"), false)
			if b != nil || misfit != erased {
				t.Errorf("%s, erased %v: %q, misfit %v", name, erased, b, misfit)
			}
		}
	}
}

// files without rev lists every dropped file of a pool, also the live ones of a
// repository that a split took out of it. After a restore of a backup from
// before the split they keep their bytes, which the other pool still has.
func TestBucketRestoreKeepsFilesOfSplit(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		inBucket(t, s)
		app, copied, shared := forkedApp(t, s, "one")
		files := map[string]string{"main.go": "package main", "README": "read me"}
		head := commit(t, s, app, "two", files, shared)
		moveAll(t, s, callOf(app, to(main_, shared, head)))
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		_, err = visibility(t, s, "ana/app", "private", copied.String())
		must(t, err)
		runJobs(t, s, "split_pool")
		runJobs(t, s, "collect")
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: ".env"}}})
		must(t, err)
		for _, b := range made.Blocked {
			finishRemoval(t, s, b.RemovalID)
		}
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, app)
		for path, want := range files {
			if got := fileAt(t, again, poolID(t, again, app), head, path); got != want {
				t.Errorf("%s is %q", path, got)
			}
		}
		noFaults(t, again)
	})
}

// A file that comes to a fork while a removal copies is not in its record. Its
// purge wipes it, and a backup from before the switch names it: the removal that
// runs again takes it whole and ends.
func TestBucketRestoreOfLateFile(t *testing.T) {
	quick(t)
	both := RemovalCreateInput{Literals: []RemovalLiteral{{Find: shortSecret}}, Files: []RemovalFile{{Path: ".env"}}}
	for name, x := range map[string]struct {
		in     RemovalCreateInput
		object bool
		crash  bool // the step of the scan that runs again fails after its position, and is tried again
		early  bool // the bytes came before the removal, and only its path takes the file
		after  bool // the file comes after the backup
		draft  bool // a draft also has the bytes, until after the backup
		slow   bool // the late file is from a server whose clock is behind
	}{
		"path":                              {in: RemovalCreateInput{Files: []RemovalFile{{Path: ".env"}}}},
		"literal":                           {in: RemovalCreateInput{Literals: []RemovalLiteral{{Find: shortSecret}}}},
		"literal, LFS":                      {in: RemovalCreateInput{Literals: []RemovalLiteral{{Find: shortSecret}}}, object: true},
		"literal, a crash":                  {in: RemovalCreateInput{Literals: []RemovalLiteral{{Find: shortSecret}}}, crash: true},
		"an older upload":                   {in: both, early: true},
		"an older upload, after the backup": {in: both, early: true, after: true},
		"an older upload, also in a draft":  {in: both, early: true, after: true, draft: true},
		"literal, a slow clock":             {in: RemovalCreateInput{Literals: []RemovalLiteral{{Find: shortSecret}}}, slow: true},
	} {
		for _, phase := range []string{"rewrite", "copies"} {
			// The job collect waits for a running removal, so only one that runs again
			// meets this.
			if x.draft && phase == "copies" {
				continue
			}
			t.Run(name+", "+phase, func(t *testing.T) {
				eachBackup(t, func(t *testing.T, s *Store, dsn string) {
					inBucket(t, s)
					app, copied, shared := forkedApp(t, s, "one")
					x.in.Repo = "ana/app"
					bytes := "key=" + shortSecret
					if x.early {
						bytes = "a template"
					}
					if x.early && !x.draft {
						uploaded(t, s, copied, bytes)
					}
					if x.draft {
						commit(t, s, copied, "draft", map[string]string{"notes": bytes}, shared)
					}
					made, err := s.RemovalCreate(ctx, ana, x.in)
					must(t, err)
					id := made.RemovalID
					must(t, s.RemovalScan(ctx, id))
					startNow(t, s, id)
					must(t, s.RemovalRewrite(ctx, id))
					must(t, s.RemovalWriteFile(ctx, id))
					comes := func() {
						if x.object {
							put(t, s, copied, bytes)
							return
						}
						late := commit(t, s, copied, "late", map[string]string{".env": bytes}, shared)
						moveAll(t, s, callOf(copied, to("refs/heads/late", format.ID{}, late)))
					}
					if !x.after {
						comes()
					}
					if x.slow {
						file := sha256.Sum256([]byte(bytes))
						exec(t, s, `UPDATE contents SET created_at=created_at-100000000 WHERE content_id=$1`, file[:])
						exec(t, s, `UPDATE changesets SET created_at=created_at-100000000 WHERE changeset_id IN
							(SELECT changeset_id FROM changeset_files WHERE content_id=$1)`, file[:])
					}
					exec(t, s, `UPDATE removals SET phase=$1 WHERE removal_id=$2`, phase, id[:])
					backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
					must(t, err)
					exec(t, s, `UPDATE removals SET phase='copies' WHERE removal_id=$1`, id[:])
					if x.draft {
						// As if it had expired and been collected.
						file := sha256.Sum256([]byte(bytes))
						exec(t, s, `DELETE FROM changeset_files WHERE content_id=$1`, file[:])
					}
					if x.after {
						comes()
					}
					must(t, s.RemovalSwitch(ctx, id, nil))
					ended(t, s, app, id)

					again := restoredStore(t, s, dsn, backup, "content_bytes")
					if x.crash && phase == "rewrite" {
						must(t, again.RemovalRestore(ctx))
						// The late file is older than the slack of a scan, as after a real
						// restore: no later round searches it.
						file := sha256.Sum256([]byte(bytes))
						exec(t, again, `UPDATE removals SET started_at=started_at-600000000 WHERE removal_id=$1`, id[:])
						exec(t, again, `UPDATE contents SET created_at=(SELECT started_at+1 FROM removals WHERE removal_id=$1)
							WHERE content_id=$2`, id[:], file[:])
						func() {
							fault.Hook = func(point string) {
								if point == "removal.scan" {
									panic(point)
								}
							}
							defer func() {
								fault.Hook = nil
								if recover() == nil {
									t.Fatal("the scan passed no fault point")
								}
							}()
							_ = again.RemovalScan(ctx, id)
						}()
					}
					if x.crash && phase == "rewrite" {
						// The same server goes on: a start would begin the scan anew.
						must(t, again.RemovalScan(ctx, id))
						must(t, again.RemovalRewrite(ctx, id))
						must(t, again.RemovalSwitch(ctx, id, nil))
						ended(t, again, app, id)
					} else {
						ran(t, again, app)
					}
					if st, err := again.RemovalStateOf(ctx, id); err != nil || st.State != "done" {
						t.Error(st.State, err)
					}
					// No row still names the file that is gone.
					file := sha256.Sum256([]byte(bytes))
					if n := one[int](t, again, `SELECT (SELECT count(*) FROM changeset_files WHERE content_id=$1)
						+ (SELECT count(*) FROM lfs_objects WHERE oid=$1)`, file[:]); n != 0 {
						t.Error(n, "rows name the lost file")
					}
					noTrace(t, again, shortSecret)
					noFaults(t, again)
				})
			})
		}
	}
}

// A file that is lost by accident stops a removal that goes on by itself, also
// one in a bucket: somebody may still need the bytes, which the bucket can give
// back.
func TestRemovalStopsAtLostFile(t *testing.T) {
	quick(t)
	for _, place := range []string{"disk", "bucket"} {
		for _, use := range []string{"a path that stays", "LFS", "nothing"} {
			// What nothing uses is lost for good in a bucket: see the scan.
			if use == "nothing" && place == "bucket" {
				continue
			}
			t.Run(place+", "+use, func(t *testing.T) {
				eachStore(t, func(t *testing.T, s *Store) {
					if place == "bucket" {
						inBucket(t, s)
					}
					repo := appRepo(t, s)
					lost := format.ID(sha256.Sum256([]byte("a template")))
					switch use {
					case "nothing":
						uploaded(t, s, repo, "a template")
					case "LFS":
						put(t, s, repo, "a template")
					default:
						head := commit(t, s, repo, "one", map[string]string{".env": "a template", "notes": "a template"})
						move(t, s, repo, "refs/heads/main", head)
					}
					pool := poolID(t, s, repo)
					c := Content{pool: pool, ID: lost, name: one[string](t, s,
						`SELECT file_name FROM contents WHERE pool_id=$1 AND content_id=$2`, pool[:], lost[:])}
					made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
						Literals: []RemovalLiteral{{Find: shortSecret}}, Files: []RemovalFile{{Path: ".env"}}})
					must(t, err)
					must(t, s.objects().Delete(ctx, c.object(), true))
					if err := s.RemovalScan(ctx, made.RemovalID); !errors.Is(err, fs.ErrNotExist) {
						t.Error("the scan goes on:", err)
					}
				})
			})
		}
	}
}

// A removal takes a file whole whose bytes are gone: it needs none of them, so
// it ends. A backup that has them erases them too.
func TestRemovalEndsWithLostFile(t *testing.T) {
	quick(t)
	for _, place := range []string{"disk", "bucket"} {
		for _, use := range []string{"an erased path", "an upload"} {
			// On a disk the scan stops at an upload that is gone.
			if place == "disk" && use == "an upload" {
				continue
			}
			t.Run(place+", "+use, func(t *testing.T) {
				eachBackup(t, func(t *testing.T, s *Store, dsn string) {
					if place == "bucket" {
						inBucket(t, s)
					}
					repo := appRepo(t, s)
					serverAdminAccount(t, s, ana)
					in := RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: ".env"}}}
					if use == "an upload" {
						uploaded(t, s, repo, "a template")
						in = RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: shortSecret}}}
					} else {
						move(t, s, repo, main_, commit(t, s, repo, "one", map[string]string{".env": "a template"}))
					}
					backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
					must(t, err)
					lost := format.ID(sha256.Sum256([]byte("a template")))
					pool := poolID(t, s, repo)
					c := Content{pool: pool, ID: lost, name: one[string](t, s,
						`SELECT file_name FROM contents WHERE pool_id=$1 AND content_id=$2`, pool[:], lost[:])}
					file, err := s.readObject(ctx, c.object())
					must(t, err)
					must(t, s.objects().Delete(ctx, c.object(), true))
					made, err := s.RemovalCreate(ctx, ana, in)
					must(t, err)
					finishRemoval(t, s, made.RemovalID)
					noFaults(t, s)

					// An operator finds the file again.
					must(t, s.writeObject(ctx, c.object(), file))
					again := restoredStore(t, s, dsn, backup)
					ran(t, again, repo)
					if n := one[int](t, again, `SELECT count(*) FROM contents WHERE content_id=$1`, lost[:]); n != 0 {
						t.Error("the file is back")
					}
					noFaults(t, again)
				})
			})
		}
	}
}

// onDiskAndBucket runs f with the contents in each of the two places.
func onDiskAndBucket(t *testing.T, f func(t *testing.T, s *Store, dsn string)) {
	quick(t)
	for _, place := range []string{"disk", "bucket"} {
		t.Run(place, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				if place == "bucket" {
					inBucket(t, s)
				}
				f(t, s, dsn)
			})
		})
	}
}

// onlyRow creates a removal and runs only the row of one pool to its end. The
// other rows are cancelled, or stay blocked and are given back.
func onlyRow(t *testing.T, s *Store, in RemovalCreateInput, pool format.RowID, cancel bool) (rest []format.RowID) {
	t.Helper()
	made, err := s.RemovalCreate(ctx, ana, in)
	must(t, err)
	for _, b := range made.Blocked {
		switch {
		case format.RowID(one[[]byte](t, s, `SELECT pool_id FROM removals WHERE removal_id=$1`, b.RemovalID[:])) == pool:
			finishRemoval(t, s, b.RemovalID)
		case cancel:
			_, err := s.RemovalCancel(ctx, ana, RemovalRef{b.RemovalID})
			must(t, err)
		default:
			rest = append(rest, b.RemovalID)
		}
	}
	return rest
}

func splitFork(t *testing.T, s *Store, fork format.RowID) {
	t.Helper()
	_, err := visibility(t, s, "ana/app", "private", fork.String())
	must(t, err)
	runJobs(t, s, "split_pool")
	runJobs(t, s, "collect")
}

// Literals are masked in one pool or in both, and then a removal takes the same
// file whole in ana/app. After a restore of a backup from before the split all
// run in one pool: no masked form of the file comes back, also not one that no
// record names.
func TestRestoreOfErasedFileThatWasMasked(t *testing.T) {
	const file = "hunter2 and swordfish and the diagnosis of eve"
	for _, how := range []string{
		"the fork masks it",
		"the fork masks another file",
		"the block of the other pool is taken over",
		"both mask it, the fork first",
		"both mask it, ana/app first",
	} {
		t.Run(how, func(t *testing.T) {
			onDiskAndBucket(t, func(t *testing.T, s *Store, dsn string) {
				repo, copied, shared := forkedApp(t, s, "one")
				head := commit(t, s, repo, "two", map[string]string{"notes": file}, shared)
				moveAll(t, s, callOf(repo, to(main_, shared, head)))
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)
				splitFork(t, s, copied)
				path, text := "notes", file
				if how == "the fork masks another file" || how == "the block of the other pool is taken over" {
					path, text = "other", "key hunter2"
				}
				own := commit(t, s, copied, "three", map[string]string{path: text}, shared)
				moveAll(t, s, callOf(copied, to(main_, shared, own)))
				fork := func() []format.RowID {
					return onlyRow(t, s, RemovalCreateInput{Repo: "ana/copy", Literals: []RemovalLiteral{{Find: "hunter2"}}},
						poolID(t, s, copied), how != "the block of the other pool is taken over")
				}
				app := func() {
					onlyRow(t, s, RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: "swordfish"}}},
						poolID(t, s, repo), true)
				}
				in := RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: "notes", Rev: head.String()}}}
				switch how {
				case "both mask it, the fork first":
					fork()
					app()
				case "both mask it, ana/app first":
					app()
					fork()
				default:
					if rest := fork(); len(rest) > 0 {
						in.From = &rest[0]
					}
				}
				erase, err := s.RemovalCreate(ctx, ana, in)
				must(t, err)
				for _, b := range erase.Blocked {
					finishRemoval(t, s, b.RemovalID)
				}
				want := fileAt(t, s, poolID(t, s, repo), head, "notes")
				again := restoredStore(t, s, dsn, backup)
				ran(t, again, repo)
				if got := fileAt(t, again, poolID(t, again, repo), head, "notes"); got != want {
					t.Errorf("notes is %q, the removals made %q", got, want)
				}
				noTrace(t, again, "the diagnosis of eve")
				noFaults(t, again)
			})
		})
	}
}

// The fork has its own pool only after the backup, so its removal does not run
// again. The masked file of the fork holds the rest of the erased one, and goes
// with it.
func TestRestoreOfErasedFileThatWasMaskedInAGonePool(t *testing.T) {
	onDiskAndBucket(t, func(t *testing.T, s *Store, dsn string) {
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		_, err := visibility(t, s, "ana/app", "public")
		must(t, err)
		head := commit(t, s, repo, "one", map[string]string{"notes": "hunter2 and the diagnosis of eve"})
		move(t, s, repo, main_, head)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		made, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/copy"})
		must(t, err)
		splitFork(t, s, made.ID)
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/copy", Literals: []RemovalLiteral{{Find: "hunter2"}}},
			poolID(t, s, made.ID), true)
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: "notes", Rev: head.String()}}},
			poolID(t, s, repo), true)
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		noTrace(t, again, "the diagnosis of eve")
		noFaults(t, again)
	})
}

// The mask of the pool of ana/app was made while ana/two was in it, and ana/app
// then left that pool and took the file whole. After a restore from before all
// this, the masked form does not come back.
func TestRestoreOfFileMaskedInThePoolThatAppLeft(t *testing.T) {
	onDiskAndBucket(t, func(t *testing.T, s *Store, dsn string) {
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		_, err := visibility(t, s, "ana/app", "public")
		must(t, err)
		head := commit(t, s, repo, "one", map[string]string{"notes": "hunter2 and swordfish and the diagnosis of eve"})
		move(t, s, repo, main_, head)
		var forks []format.RowID
		for _, to := range []string{"ana/copy", "ana/two"} {
			made, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: to})
			must(t, err)
			forks = append(forks, made.ID)
		}
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		leave := func(name string, confirm ...string) {
			_, err := visibility(t, s, name, "private", confirm...)
			must(t, err)
			runJobs(t, s, "split_pool")
			runJobs(t, s, "collect")
		}
		leave("ana/copy", repo.String(), forks[1].String())
		for _, x := range []struct {
			repo, find string
			id         format.RowID
		}{{"ana/copy", "hunter2", forks[0]}, {"ana/app", "swordfish", repo}} {
			onlyRow(t, s, RemovalCreateInput{Repo: x.repo, Literals: []RemovalLiteral{{Find: x.find}}}, poolID(t, s, x.id), true)
		}
		leave("ana/app", forks[1].String())
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: "notes", Rev: tipOf(t, s, repo, main_).String()}}},
			poolID(t, s, repo), true)
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		if got := fileAt(t, again, poolID(t, again, repo), head, "notes"); !strings.HasPrefix(got, "erased ") {
			t.Errorf("notes is %q, the removals took it whole", got)
		}
		noTrace(t, again, "the diagnosis of eve")
		noFaults(t, again)
	})
}

// ana/app, its fork ana/copy and ana/third have the same old .env. ana/third is
// in a pool of its own since before the backup, as a split fork or as no fork.
// Its mask, and that of the newer .env of ana/app, make the same bytes, which
// ana/app takes whole. The old file of ana/app stays.
func TestRestoreKeepsFileThatOnlyAPoolApartMasked(t *testing.T) {
	for _, third := range []string{"an earlier fork", "no fork"} {
		t.Run(third, func(t *testing.T) {
			onDiskAndBucket(t, func(t *testing.T, s *Store, dsn string) {
				repo := appRepo(t, s)
				serverAdminAccount(t, s, ana)
				_, err := visibility(t, s, "ana/app", "public")
				must(t, err)
				old := commit(t, s, repo, "one", map[string]string{".env": "PASSWORD=olddev"})
				move(t, s, repo, main_, old)
				fork := func(name string) format.RowID {
					made, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: name})
					must(t, err)
					return made.ID
				}
				// The fork leaves the pool by becoming private itself.
				leave := func(name string) {
					_, err := visibility(t, s, name, "private", repo.String())
					must(t, err)
					runJobs(t, s, "split_pool")
					runJobs(t, s, "collect")
				}
				var apart format.RowID
				if third == "an earlier fork" {
					apart = fork("ana/third")
					leave("ana/third")
				} else {
					made, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/third"})
					must(t, err)
					apart = made.ID
					move(t, s, apart, main_, commit(t, s, apart, "other", map[string]string{".env": "PASSWORD=olddev"}))
				}
				copied := fork("ana/copy")
				head := commit(t, s, repo, "two", map[string]string{".env": "PASSWORD=swordfish"}, old)
				moveAll(t, s, callOf(repo, to(main_, old, head)))
				own := commit(t, s, copied, "own", map[string]string{"x": "opensesame"}, old)
				moveAll(t, s, callOf(copied, to(main_, old, own)))
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)
				leave("ana/copy")
				for _, x := range []struct {
					repo, find string
					id         format.RowID
				}{{"ana/copy", "opensesame", copied}, {"ana/third", "olddev", apart}, {"ana/app", "swordfish", repo}} {
					onlyRow(t, s, RemovalCreateInput{Repo: x.repo, Literals: []RemovalLiteral{{Find: x.find}}}, poolID(t, s, x.id), true)
				}
				onlyRow(t, s, RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: ".env", Rev: head.String()}}},
					poolID(t, s, repo), true)
				again := restoredStore(t, s, dsn, backup)
				ran(t, again, repo)
				if got := fileAt(t, again, poolID(t, again, repo), old, ".env"); got != "PASSWORD=olddev" {
					t.Errorf("the old .env is %q, and no removal of its repositories took it", got)
				}
				if got := fileAt(t, again, poolID(t, again, repo), head, ".env"); !strings.HasPrefix(got, "erased ") {
					t.Errorf(".env is %q, the removals took it whole", got)
				}
				noFaults(t, again)
			})
		})
	}
}

// The mask makes of the file the bytes of an ordinary file, which no removal
// erased. It stays.
func TestRestoreKeepsFileWithBytesOfMask(t *testing.T) {
	mask := "changeme"
	onDiskAndBucket(t, func(t *testing.T, s *Store, dsn string) {
		repo, copied, shared := forkedApp(t, s, "one")
		head := commit(t, s, repo, "two", map[string]string{".env": "PASSWORD=hunter2\n",
			".env.example": "PASSWORD=changeme\n"}, shared)
		moveAll(t, s, callOf(repo, to(main_, shared, head)))
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		splitFork(t, s, copied)
		own := commit(t, s, copied, "three", map[string]string{".env": "PASSWORD=hunter2\n"}, shared)
		moveAll(t, s, callOf(copied, to(main_, shared, own)))
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/copy", Literals: []RemovalLiteral{{Find: "hunter2", Mask: &mask}}},
			poolID(t, s, copied), true)
		erase, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Files: []RemovalFile{{Path: ".env", Rev: head.String()}}})
		must(t, err)
		for _, b := range erase.Blocked {
			finishRemoval(t, s, b.RemovalID)
		}
		want := fileAt(t, s, poolID(t, s, repo), head, ".env.example")
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		if got := fileAt(t, again, poolID(t, again, repo), head, ".env.example"); got != want {
			t.Errorf(".env.example is %q, the removals made %q", got, want)
		}
		noFaults(t, again)
	})
}

// The mask of the second removal makes the bytes that the first one erased.
// After a restore the new content of the second is stored at the start, and the
// purge of the first one leaves it.
func TestRestoreOfMaskThatMakesWhatWasErased(t *testing.T) {
	onDiskAndBucket(t, func(t *testing.T, s *Store, dsn string) {
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		head := commit(t, s, repo, "one", map[string]string{"old.env": "PASSWORD=***REMOVED***\n", "config": "PASSWORD=hunter2\n"})
		move(t, s, repo, main_, head)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		pool := poolID(t, s, repo)
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: "old.env", Rev: head.String()}}}, pool, true)
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: "hunter2"}}}, pool, true)
		want := fileAt(t, s, pool, head, "config")
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		// In a bucket the file of config is gone, and what the second one made of it
		// is what the first one erased: it gets a token.
		if got := fileAt(t, again, poolID(t, again, repo), head, "config"); got != want &&
			(s.bucket == nil || !strings.HasPrefix(got, "erased ")) {
			t.Errorf("config is %q, the removals made %q", got, want)
		}
		noTrace(t, again, "hunter2")
		noFaults(t, again)
	})
}

// The file that was erased came after the backup, and a file that the backup
// has masks to the same bytes as it. Those stay: nothing of the erased file is
// there.
func TestRestoreOfMaskedFileWithoutItsOrigin(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		repo, copied, shared := forkedApp(t, s, "one")
		old := commit(t, s, repo, "two", map[string]string{"g": "hunter2 x"}, shared)
		moveAll(t, s, callOf(repo, to(main_, shared, old)))
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		_, err = visibility(t, s, "ana/app", "private", copied.String())
		must(t, err)
		runJobs(t, s, "split_pool")
		runJobs(t, s, "collect")
		head := commit(t, s, repo, "three", map[string]string{"notes": "token9 x"}, old)
		moveAll(t, s, callOf(repo, to(main_, old, head)))
		own := commit(t, s, copied, "four", map[string]string{"notes": "token9 x"}, shared)
		moveAll(t, s, callOf(copied, to(main_, shared, own)))
		// Each literal in one pool only: the other row is cancelled.
		for _, x := range []struct {
			repo, find string
			pool       format.RowID
		}{{"ana/copy", "token9", poolID(t, s, copied)}, {"ana/app", "hunter2", poolID(t, s, repo)}} {
			made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: x.repo, Literals: []RemovalLiteral{{Find: x.find}}})
			must(t, err)
			for _, b := range made.Blocked {
				pool := one[[]byte](t, s, `SELECT pool_id FROM removals WHERE removal_id=$1`, b.RemovalID[:])
				if format.RowID(pool) == x.pool {
					finishRemoval(t, s, b.RemovalID)
				} else {
					_, err := s.RemovalCancel(ctx, ana, RemovalRef{b.RemovalID})
					must(t, err)
				}
			}
		}
		moved := one[[]byte](t, s, `SELECT changeset_id FROM refs WHERE repo_id=$1 AND name=$2`, repo[:], main_)
		erase, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Files: []RemovalFile{{Path: "notes", Rev: format.ID(moved).String()}}})
		must(t, err)
		for _, b := range erase.Blocked {
			finishRemoval(t, s, b.RemovalID)
		}
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		if got := fileAt(t, again, poolID(t, again, repo), old, "g"); got != "***REMOVED*** x" {
			t.Errorf("g is %q", got)
		}
		noFaults(t, again)
	})
}

// ana/third is no fork of ana/app and has the same file. The record of its
// removal says nothing of what the files of ana/app became: a file that ana/app
// took whole does not come back as ana/third masked it, and one that ana/app
// masked is not lost. Only in a bucket is the file gone.
func TestRestoreLostFileKeepsClearOfPoolApart(t *testing.T) {
	const file = "hunter2 and swordfish and the diagnosis of eve"
	for _, app := range []string{"erased in ana/app", "masked in ana/app"} {
		t.Run(app, func(t *testing.T) {
			onDiskAndBucket(t, func(t *testing.T, s *Store, dsn string) {
				repo, third, head, other := appAndThird(t, s, map[string]string{"notes": file, "x": "opensesame"},
					map[string]string{"notes": file})
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)
				// An earlier removal of ana/app, which has nothing to do with the file.
				removedFrom(t, s, "ana/app", RemovalCreateInput{Literals: []RemovalLiteral{{Find: "opensesame"}}})
				mask := RemovalCreateInput{Literals: []RemovalLiteral{{Find: "hunter2"}}}
				whole := func(rev format.ID) RemovalCreateInput {
					return RemovalCreateInput{Files: []RemovalFile{{Path: "notes", Rev: rev.String()}}}
				}
				if app == "erased in ana/app" {
					removedFrom(t, s, "ana/third", mask)
					removedFrom(t, s, "ana/app", whole(head))
				} else {
					removedFrom(t, s, "ana/third", whole(other))
					removedFrom(t, s, "ana/app", mask)
				}
				made := fileAt(t, s, poolID(t, s, repo), head, "notes")
				again := restoredStore(t, s, dsn, backup)
				ran(t, again, repo)
				got := fileAt(t, again, poolID(t, again, repo), head, "notes")
				if app == "masked in ana/app" && got != made {
					t.Errorf("notes is %q, the first run made %q", got, made)
				}
				if app == "erased in ana/app" && !strings.HasPrefix(got, "erased ") {
					t.Errorf("notes is %q, the first run made %q", got, made)
				}
				if got := fileAt(t, again, poolID(t, again, third), other, "notes"); got == file {
					t.Error("ana/third has its text again")
				}
				noFaults(t, again)
			})
		})
	}
}

// ana/app has dropped a file that its removal wipes with all dropped ones. That
// ana/third, no fork of it, erased the same bytes does not keep them from coming
// back: ana/fourth still has them.
func TestBucketRestoreKeepsDroppedFileThatAPoolApartErased(t *testing.T) {
	quick(t)
	const file = "read me"
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		inBucket(t, s)
		repo, _, head, other := appAndThird(t, s, map[string]string{"a": "a"}, map[string]string{"notes": file})
		fourth, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/fourth"})
		must(t, err)
		move(t, s, fourth.ID, main_, commit(t, s, fourth.ID, "four", map[string]string{"notes": file, "x": "opensesame"}))
		own := commit(t, s, repo, "own", map[string]string{"notes": file}, head)
		moveAll(t, s, callOf(repo, to("refs/heads/own", format.ID{}, own)))
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		moveAll(t, s, callOf(repo, forced(to("refs/heads/own", own, format.ID{}))))
		exec(t, s, `UPDATE drafts SET expires_at=1`)
		runExpire(t, s)
		runJobs(t, s, "collect")
		removedFrom(t, s, "ana/third", RemovalCreateInput{Files: []RemovalFile{{Path: "notes", Rev: other.String()}}})
		removedFrom(t, s, "ana/fourth", RemovalCreateInput{Literals: []RemovalLiteral{{Find: "opensesame"}}})
		removedFrom(t, s, "ana/app", RemovalCreateInput{Files: []RemovalFile{{Path: ".env"}}})
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		if got := fileAt(t, again, poolID(t, again, repo), own, "notes"); got != file {
			t.Errorf("notes is %q", got)
		}
		noFaults(t, again)
	})
}

// After a split the fork masks .env, then ana/app and the fork take it whole,
// twice. The server starts twice before the restored removals have run. The
// removal before the third one has deleted its new content, and it has nothing
// to mask: it gets a token.
func TestRestoreEndsAfterSecondStart(t *testing.T) {
	onDiskAndBucket(t, func(t *testing.T, s *Store, dsn string) {
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		_, err := visibility(t, s, "ana/app", "public")
		must(t, err)
		head := commit(t, s, repo, "one", map[string]string{".env": "PASSWORD=swordfish"})
		move(t, s, repo, main_, head)
		made, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/copy"})
		must(t, err)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		splitFork(t, s, made.ID)
		app, fork := poolID(t, s, repo), poolID(t, s, made.ID)
		env := RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: ".env"}}}
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: "swordfish"}}}, fork, true)
		for _, order := range [][]format.RowID{{fork, app}, {app, fork}, {app, fork}} {
			// The pools that the request still finds, in this order.
			made, err := s.RemovalCreate(ctx, ana, env)
			must(t, err)
			for _, pool := range order {
				for _, b := range made.Blocked {
					if one[bool](t, s, `SELECT pool_id=$1 FROM removals WHERE removal_id=$2`, pool[:], b.RemovalID[:]) {
						finishRemoval(t, s, b.RemovalID)
					}
				}
			}
		}
		again := restoredStore(t, s, dsn, backup)
		must(t, again.RemovalRestore(ctx))
		ran(t, again, repo)
		noTrace(t, again, "swordfish")
	})
}

// appAndThird gives ana/app and ana/third, which are no forks of each other,
// each with one commit on main.
func appAndThird(t *testing.T, s *Store, app, third map[string]string) (repo, other format.RowID, head, its format.ID) {
	t.Helper()
	repo = appRepo(t, s)
	serverAdminAccount(t, s, ana)
	head = commit(t, s, repo, "one", app)
	move(t, s, repo, main_, head)
	made, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/third"})
	must(t, err)
	its = commit(t, s, made.ID, "two", third)
	move(t, s, made.ID, main_, its)
	return repo, made.ID, head, its
}

// removedFrom runs a removal that has one row to its end, without git.
func removedFrom(t *testing.T, s *Store, repo string, in RemovalCreateInput) {
	t.Helper()
	in.Repo = repo
	made, err := s.RemovalCreate(ctx, ana, in)
	must(t, err)
	if len(made.Blocked) != 1 {
		t.Fatalf("%+v", made)
	}
	finishRemoval(t, s, made.Blocked[0].RemovalID)
}

// ana/app masks a password of a file in the pool that its fork has got since the
// backup, and takes the file whole in its own. An earlier removal of ana/app
// takes the lost file along: it stays erased, though both ran in the one pool of
// the backup.
func TestRestoreKeepsErasedFileErasedBesideTheForkThatLeft(t *testing.T) {
	const file = "hunter2 and swordfish and the diagnosis of eve"
	onDiskAndBucket(t, func(t *testing.T, s *Store, dsn string) {
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		_, err := visibility(t, s, "ana/app", "public")
		must(t, err)
		head := commit(t, s, repo, "one", map[string]string{"notes": file, "x": "opensesame"})
		move(t, s, repo, main_, head)
		made, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/copy"})
		must(t, err)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		splitFork(t, s, made.ID)
		app, fork := poolID(t, s, repo), poolID(t, s, made.ID)
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: "opensesame"}}}, app, true)
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: "hunter2"}}}, fork, true)
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: "notes", Rev: head.String()}}}, app, true)
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		if got := fileAt(t, again, poolID(t, again, repo), head, "notes"); !strings.HasPrefix(got, "erased ") {
			t.Errorf("notes is %q, a removal took it whole", got)
		}
		noFaults(t, again)
	})
}

// ana/app leaves the pool that it shares with a fork, and the fork ends: the old
// pool is gone. A removal of ana/third, no fork of them, deletes its files. The
// backup has ana/app in that pool again, and its own removal ran after the other
// one. The files that no removal took come back from the pool it has got since.
func TestRestoreKeepsFilesThatAPoolApartSwept(t *testing.T) {
	quick(t)
	files := map[string]string{"notes": "the plain notes of ana", "main.go": "package main", "x": "opensesame"}
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		inBucket(t, s)
		repo, fork, shared := forkedApp(t, s, "one")
		head := commit(t, s, repo, "two", files, shared)
		moveAll(t, s, callOf(repo, to("refs/heads/n", format.ID{}, head)))
		made, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/third"})
		must(t, err)
		move(t, s, made.ID, main_, commit(t, s, made.ID, "two", map[string]string{".env": "a"}))
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		splitFork(t, s, fork)
		deleteFork(t, s, fork)
		for _, in := range []RemovalCreateInput{
			{Repo: "ana/third", Files: []RemovalFile{{Path: ".env"}}},
			{Repo: "ana/app", Literals: []RemovalLiteral{{Find: "opensesame"}}},
		} {
			made, err := s.RemovalCreate(ctx, ana, in)
			must(t, err)
			for _, b := range made.Blocked {
				finishRemoval(t, s, b.RemovalID)
			}
		}
		want := map[string]string{}
		for p := range files {
			want[p] = fileAt(t, s, poolID(t, s, repo), head, p)
		}
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		for p := range files {
			if got := fileAt(t, again, poolID(t, again, repo), head, p); got != want[p] {
				t.Errorf("%s is %q, the removals made %q", p, got, want[p])
			}
		}
		noFaults(t, again)
	})
}

// ana/app and the fork mask one password, the fork masks the other one, and
// ana/app takes the file whole. The first removal that runs again must not give
// the lost file what the fork made of its own: ana/app erased it.
func TestRestoreErasedFileGetsNoFormOfTheForkThatLeft(t *testing.T) {
	const file = "hunter2 and swordfish and the diagnosis of eve"
	onDiskAndBucket(t, func(t *testing.T, s *Store, dsn string) {
		repo, fork, head := appAndForkWithNotes(t, s, file)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		splitFork(t, s, fork)
		app, other := poolID(t, s, repo), poolID(t, s, fork)
		made, err := s.RemovalCreate(ctx, ana, masks("hunter2"))
		must(t, err)
		for _, b := range made.Blocked {
			finishRemoval(t, s, b.RemovalID)
		}
		onlyRow(t, s, masks("swordfish"), other, true)
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: "notes", Rev: head.String()}}}, app, true)
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		if got := fileAt(t, again, poolID(t, again, repo), head, "notes"); !strings.HasPrefix(got, "erased ") {
			t.Errorf("erased text is back: %q", got)
		}
		noFaults(t, again)
	})
}

// The fork ends and ana/app masks a third text, which takes along the file of
// the gone fork. After a restore the file of ana/app is still only masked.
func TestRestoreMaskedFileStaysBesideTheForkThatLeft(t *testing.T) {
	const file = "hunter2 and swordfish and opensesame of eve"
	onDiskAndBucket(t, func(t *testing.T, s *Store, dsn string) {
		repo, fork, head := appAndForkWithNotes(t, s, file)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		splitFork(t, s, fork)
		app, other := poolID(t, s, repo), poolID(t, s, fork)
		onlyRow(t, s, masks("hunter2"), app, true)
		onlyRow(t, s, masks("hunter2"), other, true)
		onlyRow(t, s, masks("swordfish"), other, true)
		deleteFork(t, s, fork)
		onlyRow(t, s, masks("opensesame"), app, true)
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		if got := fileAt(t, again, poolID(t, again, repo), head, "notes"); strings.HasPrefix(got, "erased ") {
			t.Errorf("notes is %q, the removals only masked it", got)
		}
		noFaults(t, again)
	})
}

// A fork with its own pool masks a text and ends, and a removal of ana/app takes
// along its file. The backup from before brings the fork back: its file is
// masked, not erased.
func TestRestoreFileOfGoneForkStaysMasked(t *testing.T) {
	quick(t)
	const file = "hunter2 and swordfish and the diagnosis of eve"
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		inBucket(t, s)
		repo, fork, shared := forkedApp(t, s, "one")
		moveAll(t, s, callOf(repo, to("refs/heads/n", format.ID{}, commit(t, s, repo, "two", map[string]string{"notes": file}, shared))))
		own := commit(t, s, fork, "own", map[string]string{"notes": file, "x": "opensesame"}, shared)
		moveAll(t, s, callOf(fork, to("refs/heads/own", format.ID{}, own)))
		splitFork(t, s, fork)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/copy", Literals: []RemovalLiteral{{Find: "opensesame"}}}, poolID(t, s, fork), true)
		deleteFork(t, s, fork)
		onlyRow(t, s, masks("hunter2"), poolID(t, s, repo), true)
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		if got := fileAt(t, again, poolID(t, again, fork), own, "notes"); got != defaultMask+" and swordfish and the diagnosis of eve" {
			t.Errorf("notes of the fork is %q", got)
		}
	})
}

// With all_pools and files without rev, the row of another repository takes the
// files of a gone pool. Those of ana/app come back from the pool it has got.
func TestRestoreKeepsFilesThatAnotherRowSwept(t *testing.T) {
	quick(t)
	files := map[string]string{"notes": "the plain notes of ana", "main.go": "package main", ".env": "b"}
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		inBucket(t, s)
		repo, fork, shared := forkedApp(t, s, "one")
		head := commit(t, s, repo, "two", files, shared)
		moveAll(t, s, callOf(repo, to("refs/heads/n", format.ID{}, head)))
		made, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/third"})
		must(t, err)
		move(t, s, made.ID, main_, commit(t, s, made.ID, "two", map[string]string{".env": "a"}))
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		splitFork(t, s, fork)
		deleteFork(t, s, fork)
		rows, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", AllPools: true, Files: []RemovalFile{{Path: ".env"}}})
		must(t, err)
		app := poolID(t, s, repo)
		// The row of ana/third first.
		for _, mine := range []bool{false, true} {
			for _, b := range rows.Blocked {
				if one[bool](t, s, `SELECT pool_id=$1 FROM removals WHERE removal_id=$2`, app[:], b.RemovalID[:]) == mine {
					finishRemoval(t, s, b.RemovalID)
				}
			}
		}
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		for _, p := range []string{"notes", "main.go"} {
			if got := fileAt(t, again, poolID(t, again, repo), head, p); got != files[p] {
				t.Errorf("%s is %q", p, got)
			}
		}
		noFaults(t, again)
	})
}

// The warnings of a removal that runs again count the files that got a token
// because nobody has their bytes, and those that another repository of the pool
// erased.
func TestRestoreWarnsOfTokens(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		inBucket(t, s)
		repo, fork, head := appAndForkWithNotes(t, s, "hunter2 of eve")
		lost := commit(t, s, repo, "two", map[string]string{"gone": "nobody has this later"}, head)
		move(t, s, repo, "refs/heads/n", lost)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		splitFork(t, s, fork)
		// The fork erases the file that ana/app only masks.
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/copy", Files: []RemovalFile{{Path: "notes", Rev: head.String()}}},
			poolID(t, s, fork), true)
		onlyRow(t, s, masks("hunter2"), poolID(t, s, repo), true)
		id := sha256.Sum256([]byte("nobody has this later"))
		must(t, s.objects().List(ctx, "contents/", func(object string, _ int64, _ time.Time) error {
			if c, ok := fileContent(object); ok && c.ID == id {
				return s.objects().Delete(ctx, object, true)
			}
			return nil
		}))
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		var all []string
		ids, err := rowIDs(ctx, again.db.Read, `SELECT removal_id FROM removals WHERE state='done'`)
		must(t, err)
		for _, id := range ids {
			got, err := again.RemovalGet(ctx, ana, RemovalRef{id})
			must(t, err)
			if got.Plan != nil {
				all = append(all, got.Plan.Warnings...)
			}
		}
		for _, want := range []string{"1 files are erased whole: their bytes are gone", "1 files are erased whole that a removal erased in another repository"} {
			if !slices.ContainsFunc(all, func(w string) bool { return strings.Contains(w, want) }) {
				t.Errorf("no warning %q in %q", want, all)
			}
		}
		noFaults(t, again)
	})
}

// appAndForkWithNotes is ana/app with a file and a fork of it in the same pool.
func appAndForkWithNotes(t *testing.T, s *Store, notes string) (app, fork format.RowID, head format.ID) {
	t.Helper()
	app = appRepo(t, s)
	serverAdminAccount(t, s, ana)
	_, err := visibility(t, s, "ana/app", "public")
	must(t, err)
	head = commit(t, s, app, "one", map[string]string{"notes": notes})
	move(t, s, app, main_, head)
	made, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/copy"})
	must(t, err)
	return app, made.ID, head
}

// masks is a request of ana/app that masks one text.
func masks(text string) RemovalCreateInput {
	return RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: text}}}
}
