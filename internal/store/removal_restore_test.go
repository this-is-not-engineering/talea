package store

// A backup from before two removals: both run again (removal.md, "Snapshots,
// backups and restore").

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

const secondSecret = "password=an0ther-marker-value"

// removed runs a removal of one literal from ana/app to its end, without git,
// and writes its record where the job does.
func removed(t *testing.T, s *Store, repo format.RowID, find string) {
	t.Helper()
	made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: find}}})
	must(t, err)
	atSwitch(t, s, made.RemovalID, func() { must(t, s.RemovalWriteFile(ctx, made.RemovalID)) })
	ended(t, s, repo, made.RemovalID)
}

func ended(t *testing.T, s *Store, _, id format.RowID) {
	t.Helper()
	st, err := s.RemovalStateOf(ctx, id)
	must(t, err)
	for _, x := range st.Repos {
		must(t, s.RemovalOpened(ctx, id, x.ID))
	}
	must(t, s.RemovalPhase(ctx, id, "open", "purge"))
	must(t, s.RemovalPurge(ctx, id))
	if state := one[string](t, s, `SELECT state FROM removals WHERE removal_id=$1`, id[:]); state != "done" {
		t.Fatal(state)
	}
}

// ran does what the server does with a restored database: every removal of the
// records, one after the other.
func ran(t *testing.T, s *Store, repo format.RowID) {
	t.Helper()
	must(t, s.RemovalRestore(ctx))
	// A split that was under way drops its pool for them.
	exec(t, s, `UPDATE jobs SET lease_until=0, run_after=0 WHERE kind='split_pool'`)
	runJobs(t, s, "split_pool")
	ids, err := rowIDs(ctx, s.db.Read, `SELECT removal_id FROM removals WHERE state='running' ORDER BY started_at, removal_id`)
	must(t, err)
	for i, id := range ids {
		must(t, s.RemovalScan(ctx, id))
		// The next one of the pool waits, also after the scan has started this one.
		if i+1 < len(ids) && one[bool](t, s, `SELECT a.pool_id=b.pool_id FROM removals a, removals b
			WHERE a.removal_id=$1 AND b.removal_id=$2`, id[:], ids[i+1][:]) {
			if err := s.RemovalScan(ctx, ids[i+1]); !errors.Is(err, ErrEarlier) {
				t.Fatal("the later removal does not wait:", err)
			}
		}
		must(t, s.RemovalRewrite(ctx, id))
		must(t, s.RemovalSwitch(ctx, id, nil))
		ended(t, s, repo, id)
	}
}

func fileAt(t *testing.T, s *Store, pool format.RowID, head format.ID, path string) string {
	t.Helper()
	tree := format.ID(one[[]byte](t, s, `SELECT tree_id FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, pool[:], head[:]))
	e, found, err := s.at(ctx, pool, tree, []byte(path))
	must(t, err)
	if !found {
		t.Fatal("no file", path)
	}
	b, err := s.contentBytes(ctx, pool, e.ID)
	must(t, err)
	return string(b)
}

// Two removals in one pool, of which one file and one message hold both texts.
func TestRestoreAfterTwoRemovals(t *testing.T) {
	quick(t)
	for _, place := range []string{"disk", "bucket"} {
		t.Run(place, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				if place == "bucket" {
					inBucket(t, s)
				}
				repo := appRepo(t, s)
				serverAdminAccount(t, s, ana)
				pool := poolID(t, s, repo)
				head := commit(t, s, repo, "used "+bucketSecret+" and "+secondSecret, map[string]string{
					"first": "a " + bucketSecret, "second": "b " + secondSecret,
					"both": "keep this\n" + bucketSecret + "\nand this\n" + secondSecret + "\n",
				})
				move(t, s, repo, "refs/heads/main", head)
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)
				removed(t, s, repo, bucketSecret)
				removed(t, s, repo, secondSecret)
				git := func(s *Store) format.GitID {
					return format.GitID(one[[]byte](t, s, `SELECT git_id FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, pool[:], head[:]))
				}
				was := git(s)

				dir, to := t.TempDir(), target(t, s, dsn)
				sum, err := Restore(ctx, to, dir, s.bucket, backup, func(f Fault) { t.Error("tal restore reports", f) })
				must(t, err)
				if sum.Faults != 0 {
					t.Error("tal restore counts", sum.Faults, "faults")
				}
				// The operator brings the newest removals/ along.
				if s.bucket == nil {
					must(t, os.CopyFS(filepath.Join(dir, "removals"), os.DirFS(filepath.Join(s.dir, "removals"))))
				}
				d, err := db.Open(ctx, to)
				must(t, err)
				t.Cleanup(func() { d.Close() })
				again := New(d, dir)
				if s.bucket != nil {
					again.UseBucket(s.bucket)
				}
				ran(t, again, repo)
				if got := git(again); got != was {
					t.Errorf("git id %s, the removals made %s", got, was)
				}
				if got, want := fileAt(t, again, pool, head, "both"), "keep this\n***REMOVED***\nand this\n***REMOVED***\n"; got != want {
					t.Errorf("the file with both texts: %q", got)
				}
				tail, err := again.ReadTail(ctx, repo, pool, head)
				must(t, err)
				if was, err := s.ReadTail(ctx, repo, pool, head); err != nil || string(tail) != string(was) {
					t.Errorf("the message %q, the removals made %q (%v)", tail, was, err)
				}
				for _, st := range []*Store{s, again} {
					for _, secret := range []string{bucketSecret, secondSecret} {
						err := each(ctx, st.db.Read, func(rows *sql.Rows) error {
							var b []byte
							err := rows.Scan(&b)
							if bytes.Contains(b, []byte(secret)) {
								t.Error("removal_targets still holds", secret)
							}
							return err
						}, `SELECT replacement FROM removal_targets`)
						must(t, err)
					}
				}
				noFaults(t, again)
			})
		})
	}
}

// The record names what the removal took. The backup may have none of it: not
// the changeset, tag, content, object, fork, repository or account that came
// after it. The removals run again all the same and hold nothing afterwards.
func TestRestoreWithoutWhatWasRemoved(t *testing.T) {
	quick(t)
	const secret = bucketSecret
	type world struct {
		t          *testing.T
		s          *Store
		repo       format.RowID
		main, fork format.ID
		copy       format.RowID
		block      format.RowID
		by         *access.Caller
	}
	literal := RemovalCreateInput{Literals: []RemovalLiteral{{Find: secret}}}
	private := RemovalCreateInput{Literals: []RemovalLiteral{{Find: "private words"}}}
	late := func(w *world, message string, files map[string]string) format.ID {
		id := commit(w.t, w.s, w.repo, message, files, w.main)
		move(w.t, w.s, w.repo, "refs/heads/late", id)
		return id
	}
	tagged := func(w *world, on format.ID, message string) {
		taggedAs(w.t, w.s, w.repo, on, "tag v1\ntagger ana <ana@example.com> 1700000000 +0000\n\n"+message+"\n")
	}
	block := func(w *world, from *format.RowID, c *access.Caller) format.RowID {
		in := literal
		if in.From = from; from == nil {
			in.Repo = "ana/app"
		}
		made, err := w.s.RemovalCreate(ctx, c, in)
		must(w.t, err)
		return made.RemovalID
	}
	bob := func(w *world) *access.Caller { return holder(w.t, w.s, 7, "bob", w.repo, "repo_admin") }
	for name, x := range map[string]struct {
		before func(w *world)                    // what the backup has
		after  func(w *world) RemovalCreateInput // what it does not have
	}{
		"message": {after: func(w *world) RemovalCreateInput {
			late(w, "log in with "+secret, map[string]string{"late": "x"})
			return literal
		}},
		"author": {after: func(w *world) RemovalCreateInput {
			in := input(w.t, w.s, w.repo, "x", map[string]string{"late": "x"}, w.main)
			in.Tail = []byte("author " + secret + " <eve@example.com> 1 +0000\ncommitter ana <ana@example.com> 1 +0000\n\nx\n")
			move(w.t, w.s, w.repo, "refs/heads/late", store(w.t, w.s, in).ID)
			return literal
		}},
		"file": {after: func(w *world) RemovalCreateInput {
			late(w, "two", map[string]string{"late": secret})
			return literal
		}},
		"path name": {after: func(w *world) RemovalCreateInput {
			late(w, "two", map[string]string{"dir/" + secret: "x"})
			return literal
		}},
		"tag": {after: func(w *world) RemovalCreateInput {
			tagged(w, w.main, "log in with "+secret)
			return literal
		}},
		"tag on a late commit": {after: func(w *world) RemovalCreateInput {
			tagged(w, late(w, "two", map[string]string{"late": "x"}), "log in with "+secret)
			return literal
		}},
		"named changeset": {after: func(w *world) RemovalCreateInput {
			id := late(w, "private words", map[string]string{"late": "x"})
			return RemovalCreateInput{Changesets: []format.ID{id}, Literals: private.Literals}
		}},
		"named tag": {after: func(w *world) RemovalCreateInput {
			tagged(w, w.main, "private words")
			return RemovalCreateInput{Tags: []string{"v1"}}
		}},
		"named file": {after: func(w *world) RemovalCreateInput {
			late(w, "two", map[string]string{"late": "private words"})
			return RemovalCreateInput{Files: []RemovalFile{{Path: "late", Rev: "refs/heads/late"}}}
		}},
		"erased path": {after: func(w *world) RemovalCreateInput {
			late(w, "two", map[string]string{"late": "private words"})
			return RemovalCreateInput{Files: []RemovalFile{{Path: "late"}}}
		}},
		"upload": {after: func(w *world) RemovalCreateInput {
			uploaded(w.t, w.s, w.repo, secret)
			return literal
		}},
		"LFS object": {after: func(w *world) RemovalCreateInput {
			put(w.t, w.s, w.repo, secret)
			return literal
		}},
		"fork": {after: func(w *world) RemovalCreateInput {
			fork := forkOf(w.t, w.s, w.repo, "f")
			move(w.t, w.s, fork, "refs/heads/late", commit(w.t, w.s, fork, secret, map[string]string{"late": secret}, w.main))
			return literal
		}},
		"pool": {
			before: func(w *world) {
				_, err := visibility(w.t, w.s, "ana/app", "public")
				must(w.t, err)
				fork, err := w.s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/copy"})
				must(w.t, err)
				w.copy = fork.ID
			},
			after: func(w *world) RemovalCreateInput {
				_, err := visibility(w.t, w.s, "ana/app", "private", w.copy.String())
				must(w.t, err)
				runJobs(w.t, w.s, "split_pool")
				if poolID(w.t, w.s, w.repo) == poolID(w.t, w.s, w.copy) {
					w.t.Fatal("no split")
				}
				id := commit(w.t, w.s, w.copy, secret, map[string]string{"late": secret}, w.main)
				move(w.t, w.s, w.copy, "refs/heads/late", id)
				return RemovalCreateInput{Repo: "ana/copy", Literals: literal.Literals}
			},
		},
		"repository": {after: func(w *world) RemovalCreateInput {
			other, err := w.s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/other"})
			must(w.t, err)
			move(w.t, w.s, other.ID, main_, commit(w.t, w.s, other.ID, secret, map[string]string{"late": secret}))
			return RemovalCreateInput{Repo: "ana/other", Literals: literal.Literals}
		}},
		"account": {after: func(w *world) RemovalCreateInput {
			w.by = holder(w.t, w.s, 9, "eve", w.repo, "read")
			serverAdminAccount(w.t, w.s, w.by)
			late(w, secret, map[string]string{"late": "x"})
			return literal
		}},
		// The block of another person ended with the takeover, and ends again.
		"taken over block": {
			before: func(w *world) { w.block = block(w, nil, bob(w)) },
			after: func(w *world) RemovalCreateInput {
				late(w, "private words", map[string]string{"late": "x"})
				return RemovalCreateInput{From: &w.block, Literals: private.Literals}
			},
		},
		"block taken over twice": {
			before: func(w *world) { w.block = block(w, nil, bob(w)) },
			after: func(w *world) RemovalCreateInput {
				second := block(w, &w.block, ana)
				return RemovalCreateInput{From: &second}
			},
		},
		"taken over block that is late": {after: func(w *world) RemovalCreateInput {
			id := block(w, nil, bob(w))
			return RemovalCreateInput{From: &id}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				w := &world{t: t, s: s, repo: appRepo(t, s)}
				serverAdminAccount(t, s, ana)
				w.main = commit(t, s, w.repo, "one", map[string]string{"stays": "stays"})
				move(t, s, w.repo, main_, w.main)
				if x.before != nil {
					x.before(w)
				}
				backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
				must(t, err)

				in := x.after(w)
				if in.Repo == "" && in.From == nil {
					in.Repo = "ana/app"
				}
				if w.by == nil {
					w.by = ana
				}
				made, err := s.RemovalCreate(ctx, w.by, in)
				must(t, err)
				for _, b := range made.Blocked {
					atSwitch(t, s, b.RemovalID, func() { must(t, s.RemovalWriteFile(ctx, b.RemovalID)) })
					ended(t, s, w.repo, b.RemovalID)
				}

				again := restoredStore(t, s, dsn, backup)
				ran(t, again, w.repo)
				if n := one[int](t, again, `SELECT count(*) FROM removals WHERE state IN ('blocked','running')`); n != 0 {
					t.Error(n, "removals are still open")
				}
				if n := one[int](t, again, `SELECT count(*) FROM repos WHERE mode='removing'`); n != 0 {
					t.Error(n, "repositories stay closed")
				}
				noTrace(t, again, secret)
				noFaults(t, again)
			})
		})
	}
}

// A file whose pool had no repository when it was written names none: a backup
// from before that pool has nothing to do with it, and the server starts.
func TestRestoreOfUnknownPool(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		b, err := json.Marshal(&RemovalRecord{RemovalID: format.RowID{1}, Pool: format.RowID{2}})
		must(t, err)
		must(t, s.writeObject(ctx, "removals/"+(&format.RowID{1}).String()+".json", b))
		must(t, s.RemovalRestore(ctx))
	})
}

// The order of a restore is that of the starts, also where the second removal
// starts on a server whose clock is behind: else the mask runs last, and brings
// back a file that was erased whole.
func TestRemovalRestoreOrderOfClocks(t *testing.T) {
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		same := map[string]string{"f": "customer Jane Roe, hunter2\n"}
		repo, _, head, _ := appAndThird(t, s, same, same)
		pool := poolID(t, s, repo)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		run := func(in RemovalCreateInput, ahead int64) {
			made, err := s.RemovalCreate(ctx, ana, in)
			must(t, err)
			id := made.RemovalID
			must(t, s.RemovalScan(ctx, id))
			startNow(t, s, id)
			// As a start on a server whose clock is ahead of this one.
			exec(t, s, `UPDATE removals SET started_at=started_at+$1 WHERE removal_id=$2`, ahead, id[:])
			must(t, s.RemovalRewrite(ctx, id))
			must(t, s.RemovalWriteFile(ctx, id))
			must(t, s.RemovalSwitch(ctx, id, nil))
			ended(t, s, repo, id)
		}
		run(masks("hunter2"), 60_000_000)
		run(RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: "f", Rev: head.String()}}}, 0)
		again := restoredStore(t, s, dsn, backup)
		ran(t, again, repo)
		noFaults(t, again)
		if got, want := fileAt(t, again, pool, head, "f"), fileAt(t, s, pool, head, "f"); !wholeContent.MatchString(got) || !wholeContent.MatchString(want) {
			t.Errorf("first run %q, restored %q, want a token in both", want, got)
		}
	})
}
