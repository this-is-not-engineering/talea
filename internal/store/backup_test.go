package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

var databases atomic.Int64

// eachBackup is eachStore with the dsn, which backup needs.
func eachBackup(t *testing.T, f func(t *testing.T, s *Store, dsn string)) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d, err := db.Open(ctx, dsn)
		must(t, err)
		t.Cleanup(func() { d.Close() })
		s := New(d, t.TempDir())
		exec(t, s, `INSERT INTO principals (principal_id, kind, name, display, created_at) VALUES ($1,'person','ana','',0)`, ana.Principal[:])
		f(t, s, dsn)
	})
}

// target is an empty place to restore into: a path without a file, or a new
// empty database.
func target(t *testing.T, s *Store, dsn string) string {
	t.Helper()
	if !s.db.Postgres() {
		return filepath.Join(t.TempDir(), "tal.db")
	}
	name := fmt.Sprint("restore", databases.Add(1))
	_, err := s.db.Write.ExecContext(ctx, `CREATE DATABASE `+name+` TEMPLATE template0`)
	must(t, err)
	t.Cleanup(func() {
		_, err := s.db.Write.ExecContext(context.Background(), `DROP DATABASE `+name+` WITH (FORCE)`)
		must(t, err)
	})
	u, err := url.Parse(dsn)
	must(t, err)
	u.Path = "/" + name
	return u.String()
}

func restore(t *testing.T, dsn, backup string) (*Store, Summary) {
	t.Helper()
	dir := t.TempDir()
	sum, err := Restore(ctx, dsn, dir, nil, backup, func(f Fault) { t.Errorf("after restore: %v", f) })
	must(t, err)
	d, err := db.Open(ctx, dsn)
	must(t, err)
	t.Cleanup(func() { d.Close() })
	return New(d, dir), sum
}

func TestBackupRestore(t *testing.T) {
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		h := someHistory(t, s)
		must(t, s.StartJobs(ctx))
		exec(t, s, `UPDATE jobs SET lease_until=$1`, now()+leaseLife.Microseconds())
		must(t, os.MkdirAll(filepath.Join(s.dir, "removals"), 0o700))
		must(t, os.WriteFile(filepath.Join(s.dir, "removals", "one.json"), []byte("{}"), 0o600))
		must(t, os.MkdirAll(filepath.Join(s.dir, "keys"), 0o700))
		must(t, os.WriteFile(filepath.Join(s.dir, "keys", "signing_key"), []byte("secret"), 0o600))

		dir := filepath.Join(t.TempDir(), "backups")
		first, err := s.Backup(ctx, dsn, dir)
		must(t, err)
		commit(t, s, h.repo, "after the first", map[string]string{"late": "late"}, h.merged)
		second, err := s.Backup(ctx, dsn, dir)
		must(t, err)
		if first == second || strings.HasSuffix(second, partial) {
			t.Fatalf("%s then %s", first, second)
		}
		// A file of the older backup is linked, not copied.
		_, name, pool := fileBytes(t, s, h.small)
		in := filepath.Join("contents", pool.String(), name)
		a, err := os.Stat(filepath.Join(first, in))
		must(t, err)
		b, err := os.Stat(filepath.Join(second, in))
		must(t, err)
		if !os.SameFile(a, b) {
			t.Error("the second backup copied a file that the first one has")
		}
		if _, err := os.Stat(filepath.Join(second, "keys")); !os.IsNotExist(err) {
			t.Error("keys/ is in the backup")
		}

		moveNo := one[int](t, s, `SELECT move_no FROM repos`)
		to := target(t, s, dsn)
		r, sum := restore(t, to, second)
		if sum.Changesets != 5 || sum.Faults != 0 {
			t.Errorf("%+v", sum)
		}
		canRead(t, r, h.repo, []bool{true, true}, h.merged, h.first)
		if data, _, _ := fileBytes(t, r, h.small); string(data) != "raw" {
			t.Errorf("content %q", data)
		}
		if _, err := os.Stat(filepath.Join(r.dir, "removals", "one.json")); err != nil {
			t.Error(err)
		}
		// What tal db restored does, and no job stays leased.
		if got := one[int](t, r, `SELECT count(*) FROM repos WHERE event_no=1000000 AND event_shown=1000000`); got != 1 {
			t.Error("event numbers are not raised")
		}
		if got := one[int](t, r, `SELECT count(*) FROM homes WHERE epoch=1000001 AND server_id IS NULL`); got != 1 {
			t.Error("epochs are not raised")
		}
		if got := one[int](t, r, `SELECT count(*) FROM jobs WHERE lease_until<>0`); got != 0 {
			t.Error("a job stays leased")
		}
		if one[int](t, r, `SELECT move_no FROM repos`) != moveNo {
			t.Error("move_no changed")
		}

		// The same target again is refused: it has a database now.
		if _, err := Restore(ctx, to, r.dir, nil, second, nil); !errors.Is(err, access.ErrConflict) {
			t.Errorf("restore over a database: %v", err)
		}
	})
}

func TestRestoreRefuses(t *testing.T) {
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		someHistory(t, s)
		good, err := s.Backup(ctx, dsn, t.TempDir())
		must(t, err)
		refused := func(dsn, backup string, want error) {
			t.Helper()
			dir := t.TempDir()
			_, err := Restore(ctx, dsn, dir, nil, backup, func(Fault) {})
			if !errors.Is(err, want) {
				t.Errorf("Restore(%s, %s) = %v, want %v", dsn, backup, err, want)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("a refused restore wrote %v", entries)
			}
		}
		refused(dsn, good, access.ErrConflict)
		refused(target(t, s, dsn), t.TempDir(), format.ErrInvalid)
		if s.db.Postgres() {
			refused(filepath.Join(t.TempDir(), "tal.db"), good, format.ErrInvalid)
			return
		}
		refused("postgres://x@localhost/x", good, format.ErrInvalid)
		for _, name := range []string{"tal.db", "tal.db-wal", "tal.db-shm"} {
			dir := t.TempDir()
			must(t, os.WriteFile(filepath.Join(dir, name), []byte("old"), 0o600))
			refused(filepath.Join(dir, "tal.db"), good, access.ErrConflict)
		}
	})
}

// A file that the database copy names and that is not there stops the backup,
// and nothing half stays.
func TestBackupMissingFile(t *testing.T) {
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		h := someHistory(t, s)
		must(t, os.Remove(contentFile(t, s, h.small)))
		dir := t.TempDir()
		if _, err := s.Backup(ctx, dsn, dir); !errors.Is(err, errFileGone) {
			t.Fatalf("Backup = %v", err)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Errorf("left: %v %v", entries, err)
		}
	})
}

// storage.md, test 9: a backup while creates run and the collector deletes.
func TestBackupBesideWriters(t *testing.T) {
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		repo, _ := newRepo(t, s, "r")
		for i := range 200 {
			commit(t, s, repo, fmt.Sprint("before ", i), map[string]string{"a": fmt.Sprint(i)})
		}
		stop := make(chan struct{})
		var wg sync.WaitGroup
		var made, collected atomic.Int64
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				in := input(t, s, repo, fmt.Sprint("during ", i), map[string]string{"a": fmt.Sprint("new ", i)})
				out, err := s.StoreChangeset(ctx, in)
				if err != nil {
					t.Error(err)
					return
				}
				out.Cleanup()
				made.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				err := s.inTx(func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE drafts SET expires_at=1 WHERE changeset_id IN
						(SELECT changeset_id FROM drafts ORDER BY created_at LIMIT 5)`)
					return err
				})
				if err == nil {
					_, err = s.Expire(ctx)
				}
				if err != nil {
					t.Error(err)
					return
				}
				collected.Add(5)
			}
		}()
		// Both are at work before the backup begins, and go on beside it.
		for made.Load() == 0 || collected.Load() == 0 {
			if t.Failed() {
				break
			}
			time.Sleep(time.Millisecond)
		}
		before := made.Load()
		backup, err := s.Backup(ctx, dsn, t.TempDir())
		during := made.Load() - before
		close(stop)
		wg.Wait()
		must(t, err)
		t.Logf("%d changesets created during the backup", during)
		r, sum := restore(t, target(t, s, dsn), backup)
		if sum.Faults != 0 || sum.Contents == 0 {
			t.Errorf("%+v", sum)
		}
		noFaults(t, r)
	})
}

func TestDBRestored(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "r")
		exec(t, s, `INSERT INTO servers (server_id, name, addr, cert_sha256, release, disk_free, started_at, lease_until)
			VALUES ($1,'a','',$2,1,0,0,$3)`, make([]byte, 16), make([]byte, 32), now()+leaseLife.Microseconds())
		err := s.DBRestored(ctx)
		if s.db.Postgres() {
			if !errors.Is(err, access.ErrConflict) {
				t.Fatalf("with a live server: %v", err)
			}
			exec(t, s, `UPDATE servers SET lease_until=1`)
			err = s.DBRestored(ctx)
		}
		must(t, err)
		if count(t, s, "servers") != 0 || one[int](t, s, `SELECT event_no FROM repos WHERE repo_id=$1`, repo[:]) != 1000000 {
			t.Error("not done")
		}
		noFaults(t, s)
	})
}
