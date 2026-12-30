package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/this-is-not-engineering/talea/internal/fault"
)

// Release is the number of this release. A migration has the version
// Release * 100 + counter.
const Release = 1

//go:embed migrations/*.sql
var embedded embed.FS

// Migrate brings the schema to this release. A schema from more than one release
// above is refused and left as it is. On SQLite the caller holds the lock file
// of data_dir.
func (d *DB) Migrate(ctx context.Context) error {
	dir, err := fs.Sub(embedded, "migrations")
	if err != nil {
		return err
	}
	return d.migrate(ctx, dir)
}

type migration struct {
	version int64
	text    string
}

// migrations reads <version>.sql, or <version>.<dialect>.sql where the text must differ.
func (d *DB) migrations(dir fs.FS) ([]migration, error) {
	dialect, other := "sqlite", "postgres"
	if d.postgres {
		dialect, other = other, dialect
	}
	names, err := fs.Glob(dir, "*.sql")
	if err != nil {
		return nil, err
	}
	var all []migration
	for _, name := range names {
		number, rest, _ := strings.Cut(name, ".")
		if rest == other+".sql" {
			continue
		}
		v, err := strconv.ParseInt(number, 10, 64)
		if err != nil || rest != "sql" && rest != dialect+".sql" {
			return nil, fmt.Errorf("db: bad name of a migration: %s", name)
		}
		b, err := fs.ReadFile(dir, name)
		if err != nil {
			return nil, err
		}
		all = append(all, migration{v, string(b)})
	}
	slices.SortFunc(all, func(a, b migration) int { return int(a.version - b.version) })
	return all, nil
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// applied returns the versions that ran, and refuses a schema that is too new.
func (d *DB) applied(ctx context.Context, q querier) (map[int64]bool, error) {
	exists := `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`
	if d.postgres {
		exists = `SELECT count(to_regclass('schema_migrations'))`
	}
	var n int
	if err := q.QueryRowContext(ctx, exists).Scan(&n); err != nil || n == 0 {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	done := map[int64]bool{}
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		if v/100 > Release+1 {
			return nil, fmt.Errorf("db: the schema has version %d, from release %d; this is release %d and works up to %d",
				v, v/100, Release, Release+1)
		}
		done[v] = true
	}
	return done, rows.Err()
}

// The number of the advisory lock of the migrations: "talea".
const migrationLock int64 = 0x74616c6561

func (d *DB) migrate(ctx context.Context, dir fs.FS) error {
	all, err := d.migrations(dir)
	if err != nil {
		return err
	}
	return d.Locked(ctx, migrationLock, func() error { return d.apply(ctx, all) })
}

// Locked runs f while this process holds the advisory lock key, which one
// process of a database can have at a time. On SQLite f runs alone: the caller
// holds the lock file of data_dir.
func (d *DB) Locked(ctx context.Context, key int64, f func() error) (err error) {
	if !d.postgres {
		return f()
	}
	// A session lock, on a connection without a transaction: one would end after
	// 10 s without a statement.
	conn, err := d.Write.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Ask again and again. A server that waits inside pg_advisory_lock holds a
	// snapshot, and CREATE INDEX CONCURRENTLY of the other one waits for it.
	for locked := false; !locked; {
		if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil {
			return fmt.Errorf("db: advisory lock: %w", err)
		}
		if !locked {
			if err := pause(ctx); err != nil {
				return err
			}
		}
	}
	defer func() {
		_, e := conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, key)
		err = errors.Join(err, e)
	}()
	return f()
}

func (d *DB) apply(ctx context.Context, all []migration) error {
	conn, err := d.Write.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	done, err := d.applied(ctx, conn)
	if err != nil {
		return err
	}
	ran := false
	for _, m := range all {
		if done[m.version] {
			continue
		}
		if ran {
			fault.Point("migrate.between")
		}
		ran = true
		switch {
		case !d.postgres:
			err = d.applySQLite(ctx, conn, m)
		case strings.HasPrefix(m.text, "-- no transaction"):
			err = applyIndex(ctx, conn, m)
		default:
			err = applyPostgres(ctx, conn, m)
		}
		if err != nil {
			return fmt.Errorf("db: migration %d: %w", m.version, err)
		}
	}
	if d.postgres {
		if _, err := conn.ExecContext(ctx, noStatistics); err != nil {
			return fmt.Errorf("db: statistics: %w", err)
		}
	}
	return nil
}

const record = `INSERT INTO schema_migrations (version, applied_at) VALUES ($1, $2)`

var openedComment = regexp.MustCompile(`/\*sqlite (.*?) \*/`)

func sqliteText(s string) string {
	s = strings.NewReplacer("BYTEA", "BLOB", "BIGINT", "INTEGER").Replace(s)
	return openedComment.ReplaceAllString(s, "$1")
}

func (d *DB) applySQLite(ctx context.Context, conn *sql.Conn, m migration) (err error) {
	// A new table, a copy and a rename need the foreign keys off. The check before
	// the commit replaces them. The pragma does nothing inside a transaction.
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer func() {
		_, e := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA foreign_keys = ON`)
		err = errors.Join(err, e)
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Another process may have run it while this one waited for BEGIN IMMEDIATE.
	if done, err := d.applied(ctx, tx); err != nil || done[m.version] {
		return err
	}
	if _, err := tx.ExecContext(ctx, sqliteText(m.text)); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return err
	}
	broken := rows.Next()
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if broken {
		return errors.New("a foreign key has no target")
	}
	if _, err := tx.ExecContext(ctx, record, m.version, time.Now().UnixMicro()); err != nil {
		return err
	}
	return tx.Commit()
}

// applyPostgres waits only shortly for a table lock and tries again: all other
// requests wait behind a statement that waits for one.
func applyPostgres(ctx context.Context, conn *sql.Conn, m migration) error {
	for try := 1; ; try++ {
		err := func() error {
			tx, err := conn.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			for _, s := range []string{`SET LOCAL lock_timeout = '1s'`, m.text} {
				if _, err := tx.ExecContext(ctx, s); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, record, m.version, time.Now().UnixMicro()); err != nil {
				return err
			}
			return tx.Commit()
		}()
		var pe *pgconn.PgError
		if try == 100 || !errors.As(err, &pe) || pe.Code != "55P03" {
			return err
		}
		if err := pause(ctx); err != nil {
			return err
		}
	}
}

var indexName = regexp.MustCompile(`(?i)CREATE\s+(?:UNIQUE\s+)?INDEX\s+CONCURRENTLY\s+(?:IF\s+NOT\s+EXISTS\s+)?(\w+)`)

// applyIndex runs a file that holds one CREATE INDEX CONCURRENTLY.
func applyIndex(ctx context.Context, conn *sql.Conn, m migration) (err error) {
	match := indexName.FindStringSubmatch(m.text)
	if match == nil {
		return errors.New("a file without a transaction must hold one CREATE INDEX CONCURRENTLY")
	}
	defer func() {
		_, e := conn.ExecContext(context.WithoutCancel(ctx), `RESET statement_timeout; RESET lock_timeout`)
		err = errors.Join(err, e)
	}()
	// The build waits for every older transaction.
	if _, err := conn.ExecContext(ctx, `SET statement_timeout = 0; SET lock_timeout = 0`); err != nil {
		return err
	}
	var valid bool
	err = conn.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`, match[1]).Scan(&valid)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case !valid: // left by a build that did not finish
		if _, err := conn.ExecContext(ctx, `DROP INDEX `+match[1]); err != nil {
			return err
		}
	}
	if !valid {
		if _, err := conn.ExecContext(ctx, m.text); err != nil {
			return err
		}
	}
	_, err = conn.ExecContext(ctx, record, m.version, time.Now().UnixMicro())
	return err
}

// A pool or repository that is newer than the last ANALYZE would else count as
// one row, and every index with pool_id in front would look equally good.
const noStatistics = `DO $$ DECLARE r record; BEGIN
  FOR r IN SELECT a.attrelid::regclass AS t, a.attname AS c
    FROM pg_attribute a JOIN pg_class k ON k.oid = a.attrelid
    WHERE k.relkind = 'r' AND k.relnamespace = current_schema()::regnamespace
      AND a.attname IN ('pool_id', 'repo_id') AND a.attstattarget IS DISTINCT FROM 0
  LOOP EXECUTE format('ALTER TABLE %s ALTER COLUMN %I SET STATISTICS 0', r.t, r.c); END LOOP;
END $$`
