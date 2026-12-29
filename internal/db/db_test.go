package db_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

var ctx = context.Background()

func TestMain(m *testing.M) {
	code := m.Run()
	taltest.StopPostgres()
	os.Exit(code)
}

func open(t *testing.T, dsn string) *db.DB {
	t.Helper()
	d, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func exec1(t *testing.T, d *db.DB, q string, args ...any) {
	t.Helper()
	if _, err := d.Write.ExecContext(ctx, q, args...); err != nil {
		t.Fatalf("%v\n%s", err, q)
	}
}

func value[T any](t *testing.T, p *sql.DB, q string, args ...any) (v T) {
	t.Helper()
	if err := p.QueryRowContext(ctx, q, args...).Scan(&v); err != nil {
		t.Fatalf("%v\n%s", err, q)
	}
	return v
}

var pool = []byte("0123456789abcdef")

func addPool(t *testing.T, d *db.DB, id []byte) {
	t.Helper()
	exec1(t, d, `INSERT INTO pools (pool_id, salt_key, created_at) VALUES ($1, $2, 0)`, id, make([]byte, 32))
}

// files is the real first migration and what a test adds to it.
func files(t *testing.T, more map[string]string) fstest.MapFS {
	t.Helper()
	first, err := os.ReadFile("migrations/101.sql")
	if err != nil {
		t.Fatal(err)
	}
	f := fstest.MapFS{"101.sql": {Data: first}}
	for name, text := range more {
		f[name] = &fstest.MapFile{Data: []byte(text)}
	}
	return f
}

func versions(t *testing.T, d *db.DB) int {
	t.Helper()
	return value[int](t, d.Read, `SELECT count(*) FROM schema_migrations`)
}

func TestFirstMigrationIsTheDesign(t *testing.T) {
	a, err := os.ReadFile("migrations/101.sql")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../../docs/design/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatal("migrations/101.sql differs from docs/design/schema.sql")
	}
}

// layout lists tables with their columns, and the indexes made by CREATE INDEX.
func layout(t *testing.T, d *db.DB) []string {
	t.Helper()
	q := `SELECT m.name || '.' || p.name FROM sqlite_master m, pragma_table_info(m.name) p WHERE m.type = 'table'
		UNION ALL SELECT 'index ' || tbl_name || ' ' || name FROM sqlite_master WHERE type = 'index' AND sql IS NOT NULL`
	if d.Postgres() {
		q = `SELECT c.table_name || '.' || c.column_name FROM information_schema.columns c
			JOIN information_schema.tables t USING (table_schema, table_name)
			WHERE c.table_schema = 'public' AND t.table_type = 'BASE TABLE'
			UNION ALL SELECT 'index ' || t.relname || ' ' || i.relname FROM pg_index x
			JOIN pg_class i ON i.oid = x.indexrelid JOIN pg_class t ON t.oid = x.indrelid
			WHERE t.relnamespace = 'public'::regnamespace
			AND NOT EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conindid = x.indexrelid)`
	}
	rows, err := d.Read.QueryContext(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var all []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		all = append(all, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(all)
	return all
}

func TestSameSchema(t *testing.T) {
	var got [][]string
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d := open(t, dsn)
		got = append(got, layout(t, d))
		if err := d.Migrate(ctx); err != nil || versions(t, d) != 1 {
			t.Fatalf("a second run: %v", err)
		}
		if !d.Postgres() {
			_, err := d.Write.ExecContext(ctx, `INSERT INTO pools (pool_id, salt_key, created_at) VALUES ($1, $2, 0)`,
				string(pool), make([]byte, 32))
			if err == nil {
				t.Error("a text in a BYTEA column was accepted")
			}
		}
	})
	if len(got) != 2 || len(got[0]) < 100 || !slices.Equal(got[0], got[1]) {
		t.Fatalf("the schemas differ:\n%q", got)
	}
}

func TestSettings(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d := open(t, dsn)
		if d.Postgres() {
			for name, want := range map[string]string{
				"synchronous_commit": "on", "transaction_isolation": "read committed", "statement_timeout": "1min",
				"lock_timeout": "5s", "idle_in_transaction_session_timeout": "10s",
			} {
				if got := value[string](t, d.Read, `SELECT current_setting($1)`, name); got != want {
					t.Errorf("%s = %s, want %s", name, got, want)
				}
			}
			if n := value[int](t, d.Read, `SELECT count(*) FROM pg_attribute a JOIN pg_class k ON k.oid = a.attrelid
				WHERE k.relkind = 'r' AND k.relnamespace = 'public'::regnamespace
				AND a.attname IN ('pool_id', 'repo_id') AND a.attstattarget IS DISTINCT FROM 0`); n != 0 {
				t.Errorf("%d columns still have statistics", n)
			}
			return
		}
		for _, p := range []*sql.DB{d.Write, d.Read} {
			for name, want := range map[string]string{
				"journal_mode": "wal", "busy_timeout": "10000", "synchronous": "2", "foreign_keys": "1", "cache_size": "-65536",
			} {
				if got := value[string](t, p, `PRAGMA `+name); got != want {
					t.Errorf("%s = %s, want %s", name, got, want)
				}
			}
		}
		if w, r := d.Write.Stats().MaxOpenConnections, d.Read.Stats().MaxOpenConnections; w != 1 || r != 8 {
			t.Errorf("%d writers and %d readers", w, r)
		}
		if _, err := d.Read.ExecContext(ctx, `DELETE FROM pools`); err == nil {
			t.Error("a reader wrote")
		}
	})
}

func TestStrangePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a ?b#%c.db")
	open(t, path)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestOpenRefuses(t *testing.T) {
	for dsn, want := range map[string]string{
		"":                                    "no database",
		"postgres://tal:secret@localhost/tal": "password",
		"postgres://localhost/tal?password=secret":           "password",
		"postgres://tal:secret@%zz/tal":                      "cannot be read",
		"postgres://db.example/tal":                          "verify-full",
		"postgres://db.example/tal?sslmode=require":          "verify-full",
		"postgres://localhost,db.example/tal?sslmode=prefer": "verify-full",
		filepath.Join(t.TempDir(), "no", "such", "tal.db"):   "open",
	} {
		d, err := db.Open(ctx, dsn)
		if err == nil {
			d.Close()
			t.Errorf("%q was accepted", dsn)
		} else if !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: %v", dsn, err)
		}
	}
}

func TestCheckSettings(t *testing.T) {
	ok := func(v int, enc, provider, collate, fsync, fpw string) {
		if err := db.CheckSettings(v, enc, provider, collate, fsync, fpw); err != nil {
			t.Error(err)
		}
	}
	bad := func(v int, enc, provider, collate, fsync, fpw string) {
		if db.CheckSettings(v, enc, provider, collate, fsync, fpw) == nil {
			t.Error("accepted", v, enc, provider, collate, fsync, fpw)
		}
	}
	ok(160000, "UTF8", "c", "C", "on", "on")
	ok(160004, "UTF8", "c", "C.UTF-8", "on", "on")
	ok(170000, "UTF8", "b", "en_US.UTF-8", "on", "on")
	bad(150008, "UTF8", "c", "C", "on", "on")
	bad(160000, "LATIN1", "c", "C", "on", "on")
	bad(160000, "UTF8", "c", "en_US.UTF-8", "on", "on")
	bad(160000, "UTF8", "i", "C", "on", "on")
	bad(160000, "UTF8", "c", "C", "off", "on")
	bad(160000, "UTF8", "c", "C", "on", "off")
}

func TestOpenRefusesDatabase(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d := open(t, dsn)
		if !d.Postgres() {
			return
		}
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		for suffix, options := range map[string]string{
			"_latin": "ENCODING 'LATIN1' LOCALE 'C'",
			"_icu":   "LOCALE_PROVIDER icu ICU_LOCALE 'en' LOCALE 'C'",
		} {
			name := strings.TrimPrefix(u.Path, "/") + suffix
			exec1(t, d, "CREATE DATABASE "+name+" TEMPLATE template0 "+options)
			other := *u
			other.Path = "/" + name
			if o, err := db.Open(ctx, other.String()); err == nil {
				o.Close()
				t.Errorf("%s was accepted", options)
			} else {
				t.Log(err)
			}
			exec1(t, d, "DROP DATABASE "+name+" WITH (FORCE)")
		}
	})
}

func TestRetry(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d := open(t, dsn)
		run := func(statement string, args ...any) (calls int, err error) {
			err = d.Retry(ctx, func() error {
				calls++
				return d.Tx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, statement, args...)
					return err
				})
			})
			return calls, err
		}
		for name, c := range map[string]struct {
			statement string
			args      []any
		}{
			"unique":      {`INSERT INTO schema_migrations (version, applied_at) VALUES (101, 0)`, nil},
			"foreign key": {`INSERT INTO homes (repo_id, epoch, read_copies) VALUES ($1, 1, 0)`, []any{pool}},
		} {
			if calls, err := run(c.statement, c.args...); calls != 6 || !errors.Is(err, db.ErrUnavailable) {
				t.Errorf("%s: %d calls, %v", name, calls, err)
			}
		}

		// A lost race that does not come back.
		calls := 0
		err := d.Retry(ctx, func() error {
			calls++
			return d.Tx(ctx, func(tx *sql.Tx) error {
				version := 101
				if calls > 1 {
					version = 102
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES ($1, 0)`, version)
				return err
			})
		})
		if err != nil || calls != 2 || versions(t, d) != 2 {
			t.Errorf("%d calls, %v", calls, err)
		}

		// An error of the caller comes back at once, and its transaction is undone.
		mine := errors.New("mine")
		calls = 0
		err = d.Retry(ctx, func() error {
			calls++
			return d.Tx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `DELETE FROM schema_migrations`); err != nil {
					return err
				}
				return mine
			})
		})
		if err != mine || calls != 1 || versions(t, d) != 2 {
			t.Errorf("%d calls, %v", calls, err)
		}

		if !d.Postgres() {
			// A second writer that does not wait gets code 5.
			other, err := sql.Open("sqlite", "file:"+dsn+"?_txlock=immediate")
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			err = d.Tx(ctx, func(*sql.Tx) error {
				_, err := other.BeginTx(ctx, nil)
				if !d.LostRace(err) {
					t.Errorf("busy is not a lost race: %v", err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		for _, code := range []string{"40001", "40P01"} {
			calls = 0
			err := d.Retry(ctx, func() error { calls++; return &pgconn.PgError{Code: code} })
			if calls != 6 || !errors.Is(err, db.ErrUnavailable) {
				t.Errorf("%s: %d calls, %v", code, calls, err)
			}
		}
		for name, statement := range map[string]string{
			"statement timeout": `SET LOCAL statement_timeout = '10ms'; SELECT pg_sleep(1)`,
			"lost connection":   `SELECT pg_terminate_backend(pg_backend_pid())`,
		} {
			if calls, err := run(statement); calls != 1 || !errors.Is(err, db.ErrUnavailable) {
				t.Errorf("%s: %d calls, %v", name, calls, err)
			}
		}
	})
}

func TestLockPool(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d := open(t, dsn)
		addPool(t, d, pool)
		lock := func() (calls int, err error) {
			err = d.Retry(ctx, func() error {
				calls++
				return d.Tx(ctx, func(tx *sql.Tx) error {
					if d.Postgres() {
						if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '100ms'`); err != nil {
							return err
						}
					}
					return d.LockPool(ctx, tx, [16]byte(pool))
				})
			})
			return calls, err
		}
		if _, err := lock(); err != nil {
			t.Fatal(err)
		}
		if !d.Postgres() {
			return
		}
		// What a removal holds: the advisory lock of the pool, with the first 8 bytes of its id.
		err := d.Tx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(('x3031323334353637')::bit(64)::bigint)`); err != nil {
				return err
			}
			calls, err := lock()
			if calls != 1 || !errors.Is(err, db.ErrUnavailable) {
				t.Errorf("LockPool passed a removal: %d calls, %v", calls, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestUpgrade(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d := open(t, dsn)
		addPool(t, d, pool)
		f := files(t, map[string]string{
			"102.sql": `ALTER TABLE pools ADD COLUMN note TEXT`,
			"103.sql": `CREATE INDEX pools_by_time ON pools (created_at)`,
		})
		if d.Postgres() {
			// A long reader: the ALTER gives up after 1 s and tries again.
			tx, err := d.Write.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(`SELECT * FROM pools`); err != nil {
				t.Fatal(err)
			}
			time.AfterFunc(1500*time.Millisecond, func() { tx.Rollback() })
		}
		if err := d.MigrateFrom(ctx, f); err != nil {
			t.Fatal(err)
		}
		got := layout(t, d)
		if versions(t, d) != 3 || !slices.Contains(got, "pools.note") || !slices.Contains(got, "index pools pools_by_time") {
			t.Fatalf("not upgraded: %q", got)
		}
		if n := value[int](t, d.Read, `SELECT count(*) FROM pools`); n != 1 {
			t.Fatalf("%d pools", n)
		}
	})
}

func TestNewerSchema(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d := open(t, dsn)
		// One release above is what a server sees during an upgrade.
		exec1(t, d, `INSERT INTO schema_migrations (version, applied_at) VALUES (201, 0)`)
		if err := d.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		exec1(t, d, `INSERT INTO schema_migrations (version, applied_at) VALUES (301, 0)`)
		before := layout(t, d)
		err := d.MigrateFrom(ctx, files(t, map[string]string{"102.sql": `ALTER TABLE pools ADD COLUMN note TEXT`}))
		if err == nil || !strings.Contains(err.Error(), "301") {
			t.Fatal("accepted:", err)
		}
		if versions(t, d) != 3 || !slices.Equal(before, layout(t, d)) {
			t.Fatal("something changed")
		}
	})
}

func TestBadMigration(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d := open(t, dsn)
		addPool(t, d, pool)
		exec1(t, d, `INSERT INTO git_trees (pool_id, git_id, data) VALUES ($1, $2, $3)`, pool, make([]byte, 20), []byte{1})
		for name, f := range map[string]map[string]string{
			// Leaves a row without its pool. SQLite runs it with the foreign keys off.
			"no target": {"102.sql": `DELETE FROM pools`},
			"half":      {"102.sql": `ALTER TABLE pools ADD COLUMN note TEXT; ALTER TABLE nothing ADD COLUMN note TEXT`},
			"bad name":  {"next.sql": `SELECT 1`},
			"no index":  {"102.postgres.sql": "-- no transaction\nSELECT 1", "102.sqlite.sql": "nonsense"},
		} {
			if err := d.MigrateFrom(ctx, files(t, f)); err == nil {
				t.Errorf("%s: accepted", name)
			}
			if versions(t, d) != 1 || slices.Contains(layout(t, d), "pools.note") {
				t.Errorf("%s: something changed", name)
			}
			if n := value[int](t, d.Read, `SELECT count(*) FROM pools`); n != 1 {
				t.Errorf("%s: %d pools", name, n)
			}
		}
		if !d.Postgres() && value[int](t, d.Write, `PRAGMA foreign_keys`) != 1 {
			t.Error("the foreign keys stayed off")
		}
	})
}

// Two servers start at once, after a build of the index that did not finish.
func TestIndexWithoutTransaction(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d, other := open(t, dsn), open(t, dsn)
		addPool(t, d, pool)
		addPool(t, d, []byte("another pool ..."))
		if d.Postgres() {
			if _, err := d.Write.ExecContext(ctx, `CREATE UNIQUE INDEX CONCURRENTLY pools_by_time ON pools (created_at)`); err == nil {
				t.Fatal("the build did not fail")
			}
		}
		f := files(t, map[string]string{
			"102.postgres.sql": "-- no transaction\nCREATE INDEX CONCURRENTLY pools_by_time ON pools (created_at)",
			"102.sqlite.sql":   `CREATE INDEX pools_by_time ON pools (created_at)`,
		})
		var wg sync.WaitGroup
		for _, s := range []*db.DB{d, other} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := s.MigrateFrom(ctx, f); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if versions(t, d) != 2 {
			t.Fatal("not recorded")
		}
		if !d.Postgres() {
			return
		}
		if !value[bool](t, d.Read, `SELECT indisvalid FROM pg_index WHERE indexrelid = 'pools_by_time'::regclass`) {
			t.Fatal("the index is not valid")
		}
		// A crash after the build and before the row: the index is there.
		exec1(t, d, `DELETE FROM schema_migrations WHERE version = 102`)
		if err := d.MigrateFrom(ctx, f); err != nil || versions(t, d) != 2 {
			t.Fatal(err)
		}
	})
}

func between(t *testing.T) fstest.MapFS {
	return files(t, map[string]string{
		"102.sql": `ALTER TABLE pools ADD COLUMN one TEXT`,
		"103.sql": `ALTER TABLE pools ADD COLUMN two TEXT`,
	})
}

// TestHelperMigrate is the program that TestKillBetweenMigrations kills.
func TestHelperMigrate(t *testing.T) {
	dsn := os.Getenv("TAL_TEST_MIGRATE")
	if dsn == "" {
		return
	}
	taltest.SetHook()
	if err := open(t, dsn).MigrateFrom(ctx, between(t)); err != nil {
		t.Fatal(err)
	}
}

func TestKillBetweenMigrations(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperMigrate$")
		cmd.Env = append(os.Environ(), "TAL_TEST_MIGRATE="+dsn, "TAL_TEST_KILL=migrate.between:1")
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("the load never reached migrate.between: %v\n%s", err, out)
		}
		d := open(t, dsn)
		if versions(t, d) != 2 || slices.Contains(layout(t, d), "pools.two") {
			t.Fatal("want one file of two")
		}
		if err := d.MigrateFrom(ctx, between(t)); err != nil {
			t.Fatal(err)
		}
		if versions(t, d) != 3 || !slices.Contains(layout(t, d), "pools.two") {
			t.Fatal("the next start did not finish it")
		}
	})
}
