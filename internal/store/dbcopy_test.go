package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// eachPair runs f with every kind of source and of target, each pair on new
// databases.
func eachPair(t *testing.T, f func(t *testing.T, s *Store, from, to string)) {
	for _, kind := range []string{"to-sqlite", "to-postgres"} {
		t.Run(kind, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, from string) {
				taltest.EachDB(t, func(t *testing.T, to string) {
					if isPostgres(to) == (kind == "to-postgres") {
						f(t, s, from, to)
					}
				})
			})
		})
	}
}

// everything is the rows of a database, table by table, apart from the versions.
func everything(t *testing.T, dsn string) map[string][]string {
	t.Helper()
	d, err := db.Open(ctx, dsn)
	must(t, err)
	defer d.Close()
	tables, err := tablesInOrder(ctx, d)
	must(t, err)
	all := map[string][]string{}
	for _, table := range tables {
		if table == versionsTable {
			continue
		}
		rows, err := d.Read.QueryContext(ctx, `SELECT * FROM `+table)
		must(t, err)
		cols, err := rows.Columns()
		must(t, err)
		c := &copyRows{rows: rows, cols: cols, values: make([]any, len(cols))}
		for c.Next() {
			var row strings.Builder
			for i, v := range c.values {
				fmt.Fprintf(&row, "%s=%#v ", cols[i], v)
			}
			all[table] = append(all[table], row.String())
		}
		must(t, c.Err())
		slices.Sort(all[table])
	}
	return all
}

func sameRows(t *testing.T, want, got map[string][]string) {
	t.Helper()
	for table := range want {
		if !slices.Equal(want[table], got[table]) {
			t.Errorf("%s: %d rows became %d:\n%v\n%v", table, len(want[table]), len(got[table]), want[table], got[table])
		}
	}
	for table := range got {
		if want[table] == nil {
			t.Errorf("%s: rows from nowhere", table)
		}
	}
}

func TestCopyDatabase(t *testing.T) {
	eachPair(t, func(t *testing.T, s *Store, from, to string) {
		someHistory(t, s)
		must(t, s.StartJobs(ctx))
		// A row that names a later row of its own table: eve is read before bob.
		eve, bob := newRowID(), newRowID()
		add := `INSERT INTO principals (principal_id, kind, name, display, created_at) VALUES ($1,'person',$2,'',0)`
		exec(t, s, add, eve[:], "eve")
		exec(t, s, add, bob[:], "bob")
		exec(t, s, `UPDATE principals SET owner_id=$1 WHERE principal_id=$2`, bob[:], eve[:])
		exec(t, s, `UPDATE principals SET display='Bob' WHERE principal_id=$1`, bob[:])
		// Empty bytes, beside the NULLs of other columns.
		exec(t, s, `UPDATE tags SET tail=$1`, []byte{})
		want := everything(t, from)
		if len(want) < 10 || !strings.Contains(strings.Join(want["tags"], ""), "tail=[]byte{}") {
			t.Fatalf("too little to copy: %v", want)
		}

		must(t, CopyDatabase(ctx, s.db, to, "own"))
		sameRows(t, want, everything(t, to))
		sameRows(t, want, everything(t, from))

		// The target has rows now.
		if err := CopyDatabase(ctx, s.db, to, "own"); !errors.Is(err, access.ErrConflict) {
			t.Error("a second copy into the same target:", err)
		}
		sameRows(t, want, everything(t, to))
	})
}

func TestCopyDatabaseRefused(t *testing.T) {
	eachPair(t, func(t *testing.T, s *Store, from, to string) {
		someHistory(t, s)
		refused := func(why string) {
			t.Helper()
			before := everything(t, to)
			if err := CopyDatabase(ctx, s.db, to, "own"); !errors.Is(err, access.ErrConflict) {
				t.Errorf("%s: %v", why, err)
			}
			sameRows(t, before, everything(t, to))
		}
		d, err := db.Open(ctx, to)
		must(t, err)
		defer d.Close()
		run := func(d *db.DB, stmt string, args ...any) {
			t.Helper()
			_, err := d.Write.ExecContext(ctx, stmt, args...)
			must(t, err)
		}
		run(d, `INSERT INTO signing_keys (public_key, valid_from) VALUES ('k', 0)`)
		refused("a target with one row")
		run(d, `DELETE FROM signing_keys`)

		run(s.db, `UPDATE schema_migrations SET version=version-1`)
		refused("a source of another schema")
		run(s.db, `UPDATE schema_migrations SET version=version+1`)

		server := `INSERT INTO servers (server_id, name, addr, cert_sha256, release, disk_free, started_at, lease_until)
			VALUES ($1,'other','192.0.2.1:7443',$2,1,0,0,9000000000000000)`
		id := newRowID()
		run(s.db, server, id[:], make([]byte, 32))
		// On SQLite the lock of data_dir has stopped whoever wrote a row.
		if s.db.Postgres() {
			refused("a source that another server writes to")
			run(s.db, `UPDATE servers SET addr=''`)
			refused("another server without an address")
			// The server of this data_dir is dead, also one with an address.
			run(s.db, `UPDATE servers SET name='own', addr='192.0.2.1:7443'`)
		}
		must(t, CopyDatabase(ctx, s.db, to, "own"))
	})
}

// A refused target gets no schema: it stays as it is.
func TestCopyDatabaseRefusedTargetStays(t *testing.T) {
	eachBackup(t, func(t *testing.T, s *Store, from string) {
		to := target(t, s, from)
		d, err := db.Open(ctx, to)
		must(t, err)
		defer d.Close()
		for _, stmt := range []string{`CREATE TABLE other (x INTEGER)`, `INSERT INTO other VALUES (1)`} {
			_, err := d.Write.ExecContext(ctx, stmt)
			must(t, err)
		}
		if err := CopyDatabase(ctx, s.db, to, "own"); !errors.Is(err, access.ErrConflict) {
			t.Error(err)
		}
		tables, err := tablesInOrder(ctx, d)
		must(t, err)
		if !slices.Equal(tables, []string{"other"}) {
			t.Error("tables of the refused target:", tables)
		}
	})
}

// A table may take longer than PostgreSQL lets a transaction be idle, on the
// source and on the target.
func TestCopyDatabaseSlow(t *testing.T) {
	eachBackup(t, func(t *testing.T, s *Store, from string) {
		if !s.db.Postgres() {
			return
		}
		slept := false
		fault.Hook = func(name string) {
			if name == "dbcopy.table" && !slept {
				slept = true
				time.Sleep(11 * time.Second) // the limit is 10 s
			}
		}
		defer func() { fault.Hook = nil }()
		must(t, CopyDatabase(ctx, s.db, target(t, s, from), "own"))
	})
}

// A copy that breaks in the middle, or loses a row, leaves the target empty.
func TestCopyDatabaseWhole(t *testing.T) {
	eachPair(t, func(t *testing.T, s *Store, from, to string) {
		someHistory(t, s)
		d, err := db.Open(ctx, to)
		must(t, err)
		defer d.Close()
		empty := func() {
			t.Helper()
			if rows := everything(t, to); len(rows) != 0 {
				t.Errorf("the target has rows: %v", rows)
			}
		}
		run := func(stmt string) {
			t.Helper()
			_, err := d.Write.ExecContext(ctx, stmt)
			must(t, err)
		}
		// A row that the target drops silently.
		drop := []string{`CREATE TRIGGER lost BEFORE INSERT ON changesets BEGIN SELECT RAISE(IGNORE); END`}
		undo := `DROP TRIGGER lost`
		if d.Postgres() {
			drop = []string{`CREATE FUNCTION lost() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END'`,
				`CREATE TRIGGER lost BEFORE INSERT ON changesets FOR EACH ROW EXECUTE FUNCTION lost()`}
			undo = `DROP TRIGGER lost ON changesets`
		}
		for _, stmt := range drop {
			run(stmt)
		}
		if err := CopyDatabase(ctx, s.db, to, "own"); err == nil || !strings.Contains(err.Error(), "arrived") {
			t.Error("a lost row:", err)
		}
		empty()
		run(undo)

		broken, stop := context.WithCancel(ctx)
		defer stop()
		tables := 0
		fault.Hook = func(name string) {
			if name == "dbcopy.table" {
				if tables++; tables == 10 {
					stop()
				}
			}
		}
		defer func() { fault.Hook = nil }()
		if err := CopyDatabase(broken, s.db, to, "own"); err == nil || tables != 10 {
			t.Error("a broken copy:", tables, err)
		}
		fault.Hook = nil
		empty()
		must(t, CopyDatabase(ctx, s.db, to, "own"))
	})
}

func TestCopyDatabaseStrayLog(t *testing.T) {
	eachBackup(t, func(t *testing.T, s *Store, from string) {
		to := filepath.Join(t.TempDir(), "tal.db")
		must(t, os.WriteFile(to+"-wal", []byte("old"), 0o600))
		if err := CopyDatabase(ctx, s.db, to, "own"); !errors.Is(err, access.ErrConflict) {
			t.Error(err)
		}
		if _, err := os.Stat(to); !errors.Is(err, os.ErrNotExist) {
			t.Error("a database was made", err)
		}
		// A new file gets the schema.
		must(t, os.Remove(to+"-wal"))
		must(t, CopyDatabase(ctx, s.db, to, "own"))
		sameRows(t, everything(t, from), everything(t, to))
	})
}
