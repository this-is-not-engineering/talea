package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	osexec "os/exec" // the tests have a function exec
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// tal backup and tal restore (storage.md, "Backup and restore"). The order is
// first the database, then the contents: each row of the copy then has its file,
// because files are written before rows and none goes away for 14 days. keys/
// is not copied: the command tells its user to keep a copy elsewhere.

const (
	manifestName = "manifest.json"
	sqliteCopy   = "tal.db"
	postgresDump = "tal.dump"
	partial      = ".partial"
)

// Manifest is manifest.json of a backup.
type Manifest struct {
	Release  int       `json:"release"`
	Schema   int64     `json:"schema"`
	Database string    `json:"database"`         // "sqlite" or "postgres"
	Bucket   bool      `json:"bucket,omitempty"` // the contents stayed in the bucket
	Repos    int64     `json:"repos"`
	Contents int64     `json:"contents"`
	Time     time.Time `json:"time"`
}

func isPostgres(dsn string) bool {
	return strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://")
}

var errFileGone = errors.New("a content file of the database copy is missing")

// Backup writes a new directory below dir and returns its path. dsn is the
// database of the server, as db.Open takes it. It can run beside the server.
func (s *Store) Backup(ctx context.Context, dsn, dir string) (string, error) {
	started := time.Now()
	final := filepath.Join(dir, started.UTC().Format("20060102T150405.000000Z"))
	tmp := final + partial
	previous, err := newestBackup(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	var m Manifest
	for try := 1; ; try++ {
		if err := os.Mkdir(tmp, 0o700); err != nil {
			return "", err
		}
		m, err = s.copyAll(ctx, dsn, tmp, previous)
		if err == nil {
			break
		}
		// A removal can delete a file at once: one more try from the start.
		if failed := os.RemoveAll(tmp); failed != nil || try == 2 || !errors.Is(err, errFileGone) {
			return "", errors.Join(err, failed)
		}
	}
	// A file of the copy may be deleted 14 days after it was taken.
	if time.Since(started) >= fileKept {
		return "", errors.Join(fmt.Errorf("%w: the backup took longer than 14 days", db.ErrUnavailable), os.RemoveAll(tmp))
	}
	m.Time = started.UTC()
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	if err := writeFileSync(filepath.Join(tmp, manifestName), strings.NewReader(string(b)+"\n")); err != nil {
		return "", err
	}
	if err := syncDirs(tmp); err != nil {
		return "", err
	}
	fault.Point("backup.before_rename")
	if err := os.Rename(tmp, final); err != nil {
		return "", err
	}
	return final, syncDir(dir)
}

// newestBackup is the newest finished backup in dir, or "".
func newestBackup(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, e := range slices.Backward(entries) { // the names are times
		path := filepath.Join(dir, e.Name())
		if !e.IsDir() || strings.HasSuffix(e.Name(), partial) {
			continue
		}
		if _, err := os.Stat(filepath.Join(path, manifestName)); err == nil {
			return path, nil
		}
	}
	return "", nil
}

// copyAll fills the directory of a backup. With a bucket the contents are not
// copied: the versions that the bucket keeps are their backup.
func (s *Store) copyAll(ctx context.Context, dsn, to, previous string) (Manifest, error) {
	m := Manifest{Release: db.Release, Database: "sqlite", Bucket: s.bucket != nil}
	// files reads from one state of the database: that of its copy.
	files := func(q querier) error {
		err := q.QueryRowContext(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
			(SELECT count(*) FROM repos), (SELECT count(*) FROM contents)`).Scan(&m.Schema, &m.Repos, &m.Contents)
		if err != nil || m.Bucket {
			return err
		}
		var names []string
		if err := each(ctx, q, func(rows *sql.Rows) error {
			var pool []byte
			var name string
			err := rows.Scan(&pool, &name)
			if err == nil {
				names = append(names, filepath.Join("contents", format.RowID(pool).String(), filepath.FromSlash(name)))
			}
			return err
		}, `SELECT pool_id, file_name FROM contents`); err != nil {
			return err
		}
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.copyContent(name, to, previous); err != nil {
				return err
			}
		}
		return nil
	}
	var err error
	if s.db.Postgres() {
		m.Database = "postgres"
		err = s.dumpPostgres(ctx, dsn, filepath.Join(to, postgresDump), files)
	} else {
		err = dumpSQLite(ctx, dsn, filepath.Join(to, sqliteCopy), files)
	}
	if err != nil {
		return m, err
	}
	return m, s.copyRemovals(ctx, to)
}

func (s *Store) copyRemovals(ctx context.Context, to string) error {
	var names []string
	if err := s.objects().List(ctx, "removals/", func(name string, _ int64, _ time.Time) error {
		names = append(names, name)
		return nil
	}); err != nil {
		return err
	}
	for _, name := range names {
		b, err := s.readObject(ctx, name)
		if err != nil {
			return err
		}
		target := filepath.Join(to, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := writeFileSync(target, bytes.NewReader(b)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) copyContent(name, to, previous string) error {
	target := filepath.Join(to, name)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	// A name is never used again, so the file of an older backup is the same.
	if previous != "" {
		err := os.Link(filepath.Join(previous, name), target)
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	err := copyFile(filepath.Join(s.dir, name), target)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", errFileGone, err)
	}
	return err
}

func openSQLiteFile(path, mode string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path, RawQuery: url.Values{"mode": {mode}, "_pragma": {"busy_timeout(10000)"}}.Encode()}
	return sql.Open("sqlite", u.String())
}

// dumpSQLite copies the database on a connection of its own, while others write.
func dumpSQLite(ctx context.Context, dsn, to string, read func(querier) error) error {
	path, err := filepath.Abs(dsn)
	if err != nil {
		return err
	}
	source, err := openSQLiteFile(path, "rw")
	if err != nil {
		return err
	}
	defer source.Close()
	if to, err = filepath.Abs(to); err != nil {
		return err
	}
	if _, err := source.ExecContext(ctx, `VACUUM INTO $1`, to); err != nil {
		return fmt.Errorf("backup: copy the database: %w", err)
	}
	f, err := os.Open(to)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	fault.Point("backup.db_copied")
	copied, err := openSQLiteFile(to, "ro")
	if err != nil {
		return err
	}
	return errors.Join(read(copied), copied.Close())
}

// dumpPostgres runs pg_dump in the snapshot of a transaction, and read in that
// transaction.
func (s *Store) dumpPostgres(ctx context.Context, dsn, to string, read func(querier) error) error {
	tx, err := s.db.Read.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// It waits for pg_dump and for the copy of every file.
	for _, stmt := range []string{`SET LOCAL idle_in_transaction_session_timeout = 0`, `SET LOCAL statement_timeout = 0`} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	var snapshot string
	if err := tx.QueryRowContext(ctx, `SELECT pg_export_snapshot()`).Scan(&snapshot); err != nil {
		return err
	}
	if err := pgTool(ctx, "pg_dump", "-Fc", "--snapshot="+snapshot, "--file="+to, "--dbname="+dsn); err != nil {
		return err
	}
	f, err := os.Open(to)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	fault.Point("backup.db_copied")
	return read(tx)
}

// pgTool runs a program of PostgreSQL. The password, if one is needed, comes from
// PGPASSFILE or PGPASSWORD: the URL holds none.
func pgTool(ctx context.Context, name string, args ...string) error {
	out, err := osexec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s: %w: %s", db.ErrUnavailable, name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// writeFileSync writes a new file and puts it on disk.
func writeFileSync(path string, r io.Reader) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func copyFile(from, to string) error {
	f, err := os.Open(from)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeFileSync(to, f)
}

// filesBelow calls f with the path, from root, of each file. A root that does
// not exist has none.
func filesBelow(root string, f func(rel string) error) error {
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		return f(rel)
	})
	if errors.Is(err, fs.ErrNotExist) {
		if _, statErr := os.Stat(root); errors.Is(statErr, fs.ErrNotExist) {
			return nil
		}
	}
	return err
}

// syncDirs puts the entries of every directory below root on disk.
func syncDirs(root string) error {
	return filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.IsDir() {
			return err
		}
		return syncDir(path)
	})
}

// Restore brings a backup into a data directory and an empty database, with the
// server stopped, and then runs Verify. The server may start only if that finds
// no fault. bucket is that of the setting contents, or nil.
func Restore(ctx context.Context, dsn, dataDir string, bucket *Bucket, backup string, report func(Fault)) (Summary, error) {
	var none Summary
	b, err := os.ReadFile(filepath.Join(backup, manifestName))
	if err != nil {
		return none, fmt.Errorf("%w: no finished backup: %w", format.ErrInvalid, err)
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return none, fmt.Errorf("%w: %s cannot be read: %w", format.ErrInvalid, manifestName, err)
	}
	kind := "sqlite"
	if isPostgres(dsn) {
		kind = "postgres"
	}
	if m.Database != kind {
		return none, fmt.Errorf("%w: the backup is of %s and the target is %s", format.ErrInvalid, m.Database, kind)
	}
	if m.Bucket && bucket == nil {
		return none, fmt.Errorf(`%w: the backup is of a server with a bucket and holds no contents: set "contents"`, format.ErrInvalid)
	}
	if err := emptyTarget(ctx, dsn); err != nil {
		return none, err
	}

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return none, err
	}
	open := func(d *db.DB) *Store {
		s := New(d, dataDir)
		if bucket != nil {
			s.UseBucket(bucket)
		}
		return s
	}
	if err := open(nil).restoreFiles(ctx, backup); err != nil {
		return none, err
	}
	fault.Point("restore.contents_copied")
	if kind == "postgres" {
		err = pgTool(ctx, "pg_restore", "--single-transaction", "--exit-on-error", "--dbname="+dsn, filepath.Join(backup, postgresDump))
		if err == nil {
			err = restored(ctx, dsn)
		}
	} else {
		err = restoreSQLite(ctx, dsn, filepath.Join(backup, sqliteCopy))
	}
	if err != nil {
		return none, err
	}

	d, err := db.Open(ctx, dsn)
	if err != nil {
		return none, err
	}
	defer d.Close()
	return open(d).verifyRestored(ctx, report)
}

// verifyRestored is Verify without the files that a removal wiped and that the
// server takes out of the rows at its start, when it runs the removal again.
func (s *Store) verifyRestored(ctx context.Context, report func(Fault)) (Summary, error) {
	records, err := s.removalFiles(ctx)
	if err != nil {
		return Summary{}, err
	}
	older, err := s.beforeSome(ctx, records)
	if err != nil {
		return Summary{}, err
	}
	again := map[format.RowID]bool{} // the pools in which a removal runs again
	type file struct {
		pool format.RowID
		id   format.ID
	}
	// What a removal that goes on by itself replaces, and what it makes of that:
	// its purge wipes both, the second only where no changeset has it.
	replaced, made := map[file]bool{}, map[file]bool{}
	for _, f := range records {
		// Also one that goes on by itself: a backup made during it names files that
		// its purge deleted afterwards.
		r, err := readRemoval(ctx, s.db.Read, f.RemovalID)
		if err != nil && !errors.Is(err, access.ErrNotFound) {
			return Summary{}, err
		}
		if err == nil && (r.state == "done" || r.state == "cancelled") {
			continue
		}
		pool, err := s.poolFor(ctx, &f)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Summary{}, err
		}
		runs, err := s.runsAgain(ctx, f.RemovalID, older)
		if err != nil {
			return Summary{}, err
		}
		targets := slices.Clone(f.Targets)
		if !runs {
			// The rows also have what was found after the record was written.
			rows, err := removalTargets(ctx, s.db.Read, f.RemovalID)
			if err != nil {
				return Summary{}, err
			}
			for _, t := range rows {
				targets = append(targets, fileTarget{Kind: t.kind, ID: slices.Clone(t.id[:]), Replacement: t.replacement})
			}
		}
		// f.Pool can be half made.
		for _, pool := range []format.RowID{pool, f.Pool} {
			if runs {
				again[pool] = true
				continue
			}
			for _, t := range targets {
				if t.Kind == "content" || t.Kind == "lfs" {
					replaced[file{pool, format.ID(t.ID)}] = true
				}
				if t.Kind == "content" && len(t.Replacement) == len(format.ID{}) {
					made[file{pool, format.ID(t.Replacement)}] = true
				}
			}
		}
	}
	excused, left, pools := 0, 0, map[format.RowID]bool{}
	sum, err := s.Verify(ctx, false, func(f Fault) {
		var pool format.RowID
		var id format.ID
		if f.Rule == "content_bytes" && pool.UnmarshalText([]byte(f.Object[0])) == nil &&
			id.UnmarshalText([]byte(f.Object[1])) == nil && (again[pool] || replaced[file{pool, id}] ||
			made[file{pool, id}] && !s.inHistory(ctx, pool, id)) {
			// A damaged file stays a fault.
			if lost, _, err := s.lostContent(ctx, pool, id); err == nil && lost {
				excused++
				// No record says which of these the removal wiped.
				if again[pool] {
					left++
					pools[pool] = true
				}
				return
			}
		}
		report(f)
	})
	sum.Faults -= excused
	sum.LeftOut, sum.LeftOutPools = left, len(pools)
	return sum, err
}

// inHistory also says yes when it cannot tell: the fault stays.
func (s *Store) inHistory(ctx context.Context, pool format.RowID, id format.ID) bool {
	var n int
	err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM changeset_files WHERE pool_id=$1 AND content_id=$2`,
		pool[:], id[:]).Scan(&n)
	return err != nil || n > 0
}

// emptyTarget refuses a target that has a database. An old -wal beside a new
// database destroys it.
func emptyTarget(ctx context.Context, dsn string) error {
	if !isPostgres(dsn) {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_, err := os.Lstat(dsn + suffix)
			if err == nil {
				return fmt.Errorf("%w: %s exists; restore wants a target without a database", access.ErrConflict, dsn+suffix)
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	}
	d, err := db.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer d.Close()
	var n int
	err = d.Read.QueryRowContext(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname=current_schema()`).Scan(&n)
	if err == nil && n > 0 {
		err = fmt.Errorf("%w: the database is not empty", access.ErrConflict)
	}
	return err
}

// restoreFiles copies the contents and removals that are missing. It never
// deletes one there.
func (s *Store) restoreFiles(ctx context.Context, backup string) error {
	tmp := filepath.Join(s.dir, "tmp")
	if err := s.mkdir(tmp); err != nil {
		return err
	}
	for _, part := range []string{"contents", "removals"} {
		there := map[string]bool{}
		if err := s.objects().List(ctx, part+"/", func(name string, _ int64, _ time.Time) error {
			there[name] = true
			return nil
		}); err != nil {
			return err
		}
		err := filesBelow(filepath.Join(backup, part), func(rel string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := part + "/" + filepath.ToSlash(rel)
			if there[name] {
				return nil
			}
			// By way of tmp/, so that no half file gets the name.
			half := filepath.Join(tmp, "restore-"+newRowID().String())
			if err := copyFile(filepath.Join(backup, part, rel), half); err != nil {
				return err
			}
			return s.putFile(ctx, name, half)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// restoreSQLite puts the copy of the database in its place. It gets its new
// numbers before that, so a crash leaves a target that restore takes again.
func restoreSQLite(ctx context.Context, path, from string) error {
	tmp := path + ".restoring"
	// What an earlier run left, its -wal first of all.
	for _, suffix := range []string{"-wal", "-shm", ""} {
		if err := os.Remove(tmp + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := copyFile(from, tmp); err != nil {
		return err
	}
	if err := restored(ctx, tmp); err != nil {
		return err
	}
	if _, err := os.Stat(tmp + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: the restored database did not close", db.ErrUnavailable)
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// restored is step 4 of a restore: what tal db restored does, and no job stays
// leased.
func restored(ctx context.Context, dsn string) error {
	d, err := db.Open(ctx, dsn)
	if err != nil {
		return err
	}
	err = d.Tx(ctx, func(tx *sql.Tx) error {
		if err := raiseNumbers(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE jobs SET lease_until = 0`)
		return err
	})
	return errors.Join(err, d.Close())
}

// raiseNumbers makes every event number and epoch of before the restore old
// (servers.md, "Upgrades and recovery").
func raiseNumbers(ctx context.Context, tx *sql.Tx) error {
	for _, stmt := range []string{
		`UPDATE repos SET event_no = event_no + 1000000, event_shown = event_no + 1000000`,
		`UPDATE homes SET server_id = NULL, epoch = epoch + 1000000`,
		`DELETE FROM copies`,
		`DELETE FROM servers`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// DBRestored is tal db restored, for a database that was brought back by other
// means or after a failover. It refuses while a server has a live lease.
func (s *Store) DBRestored(ctx context.Context) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		// On SQLite there is one server and its lease is never read.
		if s.db.Postgres() {
			t, err := s.clock(ctx, tx)
			if err != nil {
				return err
			}
			var live int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM servers WHERE lease_until > $1`, t).Scan(&live); err != nil {
				return err
			}
			if live > 0 {
				return fmt.Errorf("%w: a server still runs; stop all servers", access.ErrConflict)
			}
		}
		return raiseNumbers(ctx, tx)
	})
}
