package store

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// waitForLock returns when a statement of this database waits for a lock, or
// when done is closed.
func waitForLock(t *testing.T, s *Store, done <-chan struct{}) {
	t.Helper()
	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		select {
		case <-done:
			return
		default:
		}
		if one[int](t, s, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`) > 0 {
			return
		}
	}
	t.Fatal("nothing waits")
}

// Creates do not wait for moves. One that commits between the reads of rebuild
// has parent rows for a changeset that the first read did not see.
func TestRebuildBesideCreate(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		if !s.db.Postgres() {
			return // one writer
		}
		repo, pool := newRepo(t, s, "r")
		tip := commit(t, s, repo, "one", map[string]string{"a": "1"})
		move(t, s, repo, "refs/heads/main", tip)

		create, err := s.db.Write.BeginTx(ctx, nil)
		must(t, err)
		defer create.Rollback()
		_, err = create.ExecContext(ctx, `LOCK TABLE changeset_parents IN ACCESS EXCLUSIVE MODE`)
		must(t, err)

		done := make(chan struct{})
		var failed error
		go func() {
			defer close(done)
			defer func() {
				if p := recover(); p != nil {
					failed = fmt.Errorf("panic: %v", p)
				}
			}()
			failed = s.inTx(func(tx *sql.Tx) error {
				_, err := rebuild(ctx, tx, pool, repo)
				return err
			})
		}()
		waitForLock(t, s, done)

		child := format.ID{1}
		_, err = create.ExecContext(ctx, `INSERT INTO changesets SELECT pool_id, $1, tail, NULL, $2, tree_id, 2, chain_id, 2, committed_at, created_at
			FROM changesets WHERE changeset_id=$3`, child[:], make([]byte, 20), tip[:])
		must(t, err)
		_, err = create.ExecContext(ctx, `INSERT INTO changeset_parents (pool_id, changeset_id, position, parent_id) VALUES ($1,$2,0,$3)`,
			pool[:], child[:], tip[:])
		must(t, err)
		must(t, create.Commit())
		<-done
		must(t, failed)
	})
}

// access.md: repo_fork reads the row of the owner FOR KEY SHARE, so that a
// rename cannot pass between.
func TestForkOwner(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		source, _ := newRepo(t, s, "r")
		fork := func(owner string) error {
			return s.inTx(func(tx *sql.Tx) error {
				_, err := s.ForkRepo(ctx, tx, ana, source, RepoRow{Owner: owner, Name: "f"})
				return err
			})
		}
		if err := fork("nobody"); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("fork for an owner that does not exist: %v", err)
		}
		noFaults(t, s)
		if !s.db.Postgres() {
			return // one writer
		}
		exec(t, s, `INSERT INTO principals (principal_id, kind, name, display, created_at) VALUES ($1,'group','acme','',0)`, make([]byte, 16))
		rename, err := s.db.Write.BeginTx(ctx, nil)
		must(t, err)
		defer rename.Rollback()
		_, err = rename.ExecContext(ctx, `UPDATE principals SET name='acme2' WHERE name='acme'`)
		must(t, err)

		done := make(chan struct{})
		var failed error
		go func() {
			defer close(done)
			failed = fork("acme")
		}()
		waitForLock(t, s, done)
		must(t, rename.Commit())
		<-done
		if !errors.Is(failed, access.ErrNotFound) {
			t.Errorf("fork beside a rename of the owner: %v", failed)
		}
		noFaults(t, s)
	})
}

// effective drops what changes nothing. A mode that no change may have must not
// pass as that.
func TestDirectoryModeInAChangeIsRefused(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, pool := newRepo(t, s, "r")
		base := commit(t, s, repo, "one", map[string]string{"d/a": "1"})
		tree := one[[]byte](t, s, `SELECT tree_id FROM changesets WHERE changeset_id=$1`, base[:])
		root, err := s.tree(ctx, pool, format.ID(tree))
		must(t, err)
		in := input(t, s, repo, "two", nil, base)
		in.Changes = []format.Change{{Path: []byte("d"), Mode: format.ModeDir, Blob: root.Entries[0].ID}}
		if _, err := s.StoreChangeset(ctx, in); !errors.Is(err, format.ErrInvalid) {
			t.Errorf("a change with the mode of a directory: %v", err)
		}
	})
}
