package store

import (
	"crypto/sha256"
	"path/filepath"
	"slices"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// erased_place reports a place of a file taken whole that holds something else,
// and nothing that an ordinary run leaves behind: a fork apart that kept the
// file, the path written anew, a rename, and a restore that ran the removal
// again.
func TestVerifyErasedPlace(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		app, fork, head := appAndForkWithNotes(t, s, "hunter2")
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		splitFork(t, s, fork)
		onlyRow(t, s, RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: "notes"}}}, poolID(t, s, app), true)
		if got := fileAt(t, s, poolID(t, s, fork), head, "notes"); got != "hunter2" {
			t.Fatalf("the fork has %q", got)
		}
		next := commit(t, s, app, "two", map[string]string{"notes": "anew"}, head)
		last := commit(t, s, app, "three", map[string]string{"moved": "anew"}, next)
		move(t, s, app, main_, last)
		noFaults(t, s)

		again := restoredStore(t, s, dsn, backup)
		ran(t, again, app)
		noFaults(t, again)

		anew := sha256.Sum256([]byte("anew"))
		pool := poolID(t, s, app)
		exec(t, s, `UPDATE changeset_files SET content_id=$1 WHERE pool_id=$2 AND changeset_id=$3`,
			anew[:], pool[:], head[:])
		_, faults := verify(t, s)
		if !slices.ContainsFunc(faults, func(f Fault) bool {
			return f.Rule == "erased_place" && f.Object[1] == "content "+format.ID(anew).String()
		}) {
			t.Errorf("no erased_place in %v", faults)
		}
	})
}
