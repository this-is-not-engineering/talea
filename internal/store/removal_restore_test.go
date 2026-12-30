package store

// A backup from before two removals: both run again (removal.md, "Snapshots,
// backups and restore").

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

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

func ended(t *testing.T, s *Store, repo, id format.RowID) {
	t.Helper()
	must(t, s.RemovalOpened(ctx, id, repo))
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
	ids, err := rowIDs(ctx, s.db.Read, `SELECT removal_id FROM removals WHERE state='running' ORDER BY started_at, removal_id`)
	must(t, err)
	for i, id := range ids {
		must(t, s.RemovalScan(ctx, id, nil))
		// The next one waits, also after the scan has started this one.
		if i+1 < len(ids) {
			if err := s.RemovalScan(ctx, ids[i+1], nil); !errors.Is(err, ErrEarlier) {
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
