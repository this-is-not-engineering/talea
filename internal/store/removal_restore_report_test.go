package store

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// loseFile deletes the file of a text in every pool, as an accident does.
func loseFile(t *testing.T, s *Store, text string) (names []string) {
	t.Helper()
	id := sha256.Sum256([]byte(text))
	must(t, s.objects().List(ctx, "contents/", func(object string, _ int64, _ time.Time) error {
		if c, ok := fileContent(object); ok && c.ID == id {
			names = append(names, object)
			return s.objects().Delete(ctx, object, true)
		}
		return nil
	}))
	if len(names) == 0 {
		t.Fatal("no file of", text)
	}
	return names
}

// warnings gives those of all removals of the ids that still have a plan.
func warnings(t *testing.T, s *Store, ids []format.RowID) (all []string) {
	t.Helper()
	for _, id := range ids {
		got, err := s.RemovalGet(ctx, ana, RemovalRef{id})
		must(t, err)
		if got.Plan != nil {
			all = append(all, got.Plan.Warnings...)
		}
	}
	return all
}

func runAgain(t *testing.T, s *Store, repo, id format.RowID) {
	t.Helper()
	must(t, s.RemovalScan(ctx, id, nil))
	must(t, s.RemovalRewrite(ctx, id))
	must(t, s.RemovalSwitch(ctx, id, nil))
	ended(t, s, repo, id)
}

// A file that no removal had to do with is lost. Beside a removal that has not
// ended tal restore counts it. A damaged one stays a fault.
func TestRestoreTellsOfLostFile(t *testing.T) {
	quick(t)
	for _, how := range []string{"runs again", "goes on by itself"} {
		t.Run(how, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				inBucket(t, s)
				repo := appRepo(t, s)
				serverAdminAccount(t, s, ana)
				head := commit(t, s, repo, "one", map[string]string{"a": "hunter2", "gone": "nobody has this later"})
				move(t, s, repo, main_, head)
				var backup string
				save := func() {
					var err error
					backup, err = s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
					must(t, err)
				}
				if how == "runs again" {
					save()
					onlyRow(t, s, masks("hunter2"), poolID(t, s, repo), true)
				} else {
					made, err := s.RemovalCreate(ctx, ana, masks("hunter2"))
					must(t, err)
					id := made.RemovalID
					must(t, s.RemovalScan(ctx, id, nil))
					startNow(t, s, id)
					must(t, s.RemovalRewrite(ctx, id))
					must(t, s.RemovalWriteFile(ctx, id))
					save()
					must(t, s.RemovalSwitch(ctx, id, nil))
					ended(t, s, repo, id)
				}
				lost := loseFile(t, s, "nobody has this later")
				var rules []string
				sum, err := Restore(ctx, target(t, s, dsn), t.TempDir(), s.bucket, backup, func(f Fault) { rules = append(rules, f.Rule) })
				must(t, err)
				// The masked file and the lost one.
				if len(rules) != 0 || sum.Faults != 0 || sum.LeftOut != 2 || sum.LeftOutPools != 1 {
					t.Errorf("faults %v (%d), left out %d of %d pools", rules, sum.Faults, sum.LeftOut, sum.LeftOutPools)
				}

				for _, name := range lost {
					must(t, putBytes(ctx, t, s.objects(), name, "wrong"))
				}
				rules = nil
				sum, err = Restore(ctx, target(t, s, dsn), t.TempDir(), s.bucket, backup, func(f Fault) { rules = append(rules, f.Rule) })
				must(t, err)
				if !slices.Equal(rules, []string{"content_bytes"}) || sum.Faults != 1 || sum.LeftOut != 1 {
					t.Errorf("damaged: faults %v (%d), left out %d", rules, sum.Faults, sum.LeftOut)
				}
			})
		})
	}
}

// Two removals run again. The server starts once more after the first has ended:
// the last one keeps the count of the lost file.
func TestRestoreWarningStaysAfterASecondStart(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		inBucket(t, s)
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		head := commit(t, s, repo, "one", map[string]string{"a": "hunter2", "b": "swordfish", "gone": "nobody has this later"})
		move(t, s, repo, main_, head)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		onlyRow(t, s, masks("hunter2"), poolID(t, s, repo), true)
		onlyRow(t, s, masks("swordfish"), poolID(t, s, repo), true)
		loseFile(t, s, "nobody has this later")
		again := restoredStore(t, s, dsn, backup)
		must(t, again.RemovalRestore(ctx))
		ids, err := rowIDs(ctx, again.db.Read, `SELECT removal_id FROM removals WHERE state='running' ORDER BY started_at, removal_id`)
		must(t, err)
		runAgain(t, again, repo, ids[0])
		must(t, again.RemovalRestore(ctx))
		runAgain(t, again, repo, ids[1])
		if all := warnings(t, again, ids); !slices.ContainsFunc(all, func(w string) bool { return strings.Contains(w, "1 files are erased whole") }) {
			t.Errorf("no warning of the token: %q", all)
		}
	})
}

// The first run gave a binary file a token, and the record says so: the restore
// does not count the file, whose bytes it wiped itself, as lost.
func TestRestoreDoesNotWarnOfATokenOfTheRecord(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		inBucket(t, s)
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		head := commit(t, s, repo, "one", map[string]string{"bin": "\x00hunter2"})
		move(t, s, repo, main_, head)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		onlyRow(t, s, masks("hunter2"), poolID(t, s, repo), true)
		token := fileAt(t, s, poolID(t, s, repo), head, "bin")
		again := restoredStore(t, s, dsn, backup)
		must(t, again.RemovalRestore(ctx))
		ids, err := rowIDs(ctx, again.db.Read, `SELECT removal_id FROM removals WHERE state='running'`)
		must(t, err)
		runAgain(t, again, repo, ids[0])
		if got := fileAt(t, again, poolID(t, again, repo), head, "bin"); got != token || !wholeContent.MatchString(got) {
			t.Errorf("bin is %q, was %q", got, token)
		}
		if all := warnings(t, again, ids); slices.ContainsFunc(all, func(w string) bool { return strings.Contains(w, "files are erased whole") }) {
			t.Errorf("warnings: %q", all)
		}
	})
}

// A backup made after the rewrite, before the purge, names files that the purge
// wipes and that the record does not: the masked form of an unused upload, and
// after the switch a version of an erased path that came after the record. All
// are counted, also a masked file of history that is lost by accident.
func TestRestoreBesideALaterWipe(t *testing.T) {
	quick(t)
	for _, c := range []struct {
		at   string
		lose bool // the masked file of history, after the removal
		left int
	}{{"copies", false, 4}, {"copies", true, 5}, {"open", false, 5}, {"purge", false, 5}, {"purge", true, 6}} {
		at := c.at
		t.Run(fmt.Sprint(at, " lost=", c.lose), func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				inBucket(t, s)
				repo := appRepo(t, s)
				serverAdminAccount(t, s, ana)
				head := commit(t, s, repo, "one", map[string]string{"a": "hunter2 in history", ".env": "old"})
				move(t, s, repo, main_, head)
				uploaded(t, s, repo, "hunter2 in an upload")
				made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
					Literals: []RemovalLiteral{{Find: "hunter2"}}, Files: []RemovalFile{{Path: ".env"}}})
				must(t, err)
				id := made.RemovalID
				must(t, s.RemovalScan(ctx, id, nil))
				startNow(t, s, id)
				must(t, s.RemovalRewrite(ctx, id))
				must(t, s.RemovalWriteFile(ctx, id))
				var backup string
				var masked string
				save := func() {
					backup, err = s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
					must(t, err)
				}
				if at == "copies" {
					masked = one[string](t, s, `SELECT c.file_name FROM removal_targets t JOIN changeset_files f
						ON f.pool_id=t.pool_id AND f.content_id=t.target_id JOIN contents c
						ON c.pool_id=t.pool_id AND c.content_id=t.replacement WHERE t.kind='content' AND f.path=$1 LIMIT 1`, []byte("a"))
					save()
				} else {
					next := commit(t, s, repo, "two", map[string]string{".env": "late"}, head)
					move(t, s, repo, main_, next)
				}
				must(t, s.RemovalSwitch(ctx, id, nil))
				if at != "copies" {
					st, err := s.RemovalStateOf(ctx, id)
					must(t, err)
					for _, x := range st.Repos {
						must(t, s.RemovalOpened(ctx, id, x.ID))
					}
					if at != "open" {
						must(t, s.RemovalPhase(ctx, id, "open", "purge"))
					}
					save()
					// A file that holds the text before the mask has the new one after.
					masked = one[string](t, s, `SELECT c.file_name FROM removal_targets t JOIN changeset_files f
						ON f.pool_id=t.pool_id AND f.content_id=t.replacement JOIN contents c
						ON c.pool_id=f.pool_id AND c.content_id=f.content_id WHERE t.kind='content' LIMIT 1`)
					if at == "open" {
						must(t, s.RemovalPhase(ctx, id, "open", "purge"))
					}
				}
				if at == "copies" {
					ended(t, s, repo, id)
				} else {
					must(t, s.RemovalPurge(ctx, id))
				}
				if c.lose {
					must(t, s.deleteFile(ctx, poolID(t, s, repo), masked, true))
				}
				var faults []Fault
				sum, err := Restore(ctx, target(t, s, dsn), t.TempDir(), s.bucket, backup, func(f Fault) { faults = append(faults, f) })
				must(t, err)
				if len(faults) != 0 || sum.Faults != 0 || sum.LeftOut != c.left || sum.LeftOutPools != 1 {
					t.Errorf("faults %v (%d), left out %d of %d pools, want %d", faults, sum.Faults, sum.LeftOut, sum.LeftOutPools, c.left)
				}
			})
		})
	}
}
