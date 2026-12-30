package store

// A removal beside a split or a deleted fork, and after a restore of a backup
// from before them.

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"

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
// pool after a restore of a backup from before the split. What both have is
// masked as before, and what only one of them named still goes whole.
func TestRestoreBeforeSplit(t *testing.T) {
	quick(t)
	const secret, private = bucketSecret, "private words"
	for _, place := range []string{"disk", "bucket"} {
		t.Run(place, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				if place == "bucket" {
					inBucket(t, s)
				}
				repo, copied, shared := forkedApp(t, s, "log in with "+secret)
				tag := taggedAs(t, s, repo, shared, "tag v1\ntagger ana <ana@example.com> 1700000000 +0000\n\nuse "+secret+"\n")
				own := commit(t, s, copied, private+" and "+secret, map[string]string{"b": "2"}, shared)
				moveAll(t, s, callOf(copied, to("refs/heads/own", format.ID{}, own)))
				old := poolID(t, s, repo)
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)

				_, err = visibility(t, s, "ana/app", "private", copied.String())
				must(t, err)
				runJobs(t, s, "split_pool")
				split := poolID(t, s, repo)
				if split == old {
					t.Fatal("no split")
				}
				made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/copy",
					Literals: []RemovalLiteral{{Find: secret}}, Changesets: []format.ID{own}})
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
				noTrace(t, again, secret, private)
				noFaults(t, again)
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
				// The backup has the fork, whose rows name the file: the record says
				// that a removal took it.
				if place == "bucket" {
					restoredStore(t, s, dsn, backup)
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
