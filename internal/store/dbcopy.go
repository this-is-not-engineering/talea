package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
)

// tal db copy (servers.md, "From one shape to the next"), from either database
// to either, with the servers stopped.

const versionsTable = "schema_migrations"

// CopyDatabase creates the schema in the database to, as db.Open takes it, and
// copies every row of from there in one transaction. A target with any row is
// refused. On SQLite the caller holds the lock file of data_dir; name is the
// server_name of that directory.
func CopyDatabase(ctx context.Context, from *db.DB, to, name string) error {
	// An old -wal beside a new database destroys it.
	if !isPostgres(to) {
		if _, err := os.Lstat(to); errors.Is(err, fs.ErrNotExist) {
			for _, suffix := range []string{"-wal", "-shm"} {
				if _, err := os.Lstat(to + suffix); !errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("%w: %s is left from another database", access.ErrConflict, to+suffix)
				}
			}
		}
	}
	d, err := db.Open(ctx, to)
	if err != nil {
		return err
	}
	defer d.Close()
	// Before the migrations: a refused target stays as it is.
	tables, err := tablesInOrder(ctx, d)
	if err != nil {
		return err
	}
	for _, t := range tables {
		var has bool
		if err := d.Read.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+t+`)`).Scan(&has); err != nil {
			return err
		}
		if has && t != versionsTable {
			return fmt.Errorf("%w: the target has rows, in the table %s", access.ErrConflict, t)
		}
	}
	if err := d.Migrate(ctx); err != nil {
		return err
	}
	// The list comes from the schema, so no new table can be forgotten.
	if tables, err = tablesInOrder(ctx, d); err != nil {
		return err
	}

	// One state of the source.
	var opts *sql.TxOptions
	if from.Postgres() {
		opts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	}
	src, err := from.Read.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer src.Rollback()
	if err := readyToCopy(ctx, from, src, d, name); err != nil {
		return err
	}
	tables = slices.DeleteFunc(tables, func(t string) bool { return t == versionsTable })

	if !d.Postgres() {
		return d.Tx(ctx, func(tx *sql.Tx) error {
			// A row may name a row of its own table that comes later.
			if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON`); err != nil {
				return err
			}
			return copyTables(ctx, src, tables, func(t string, rows *copyRows) (int64, error) {
				marks := make([]string, len(rows.cols))
				for i := range marks {
					marks[i] = fmt.Sprintf("$%d", i+1)
				}
				insert, err := tx.PrepareContext(ctx, `INSERT INTO `+t+` (`+strings.Join(rows.cols, ",")+`) VALUES (`+strings.Join(marks, ",")+`)`)
				if err != nil {
					return 0, err
				}
				defer insert.Close()
				for rows.Next() {
					if _, err := insert.ExecContext(ctx, rows.values...); err != nil {
						return 0, err
					}
				}
				var n int64
				err = errors.Join(rows.Err(), tx.QueryRowContext(ctx, `SELECT count(*) FROM `+t).Scan(&n))
				return n, err
			})
		})
	}
	conn, err := d.Write.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(dc any) error {
		return pgx.BeginFunc(ctx, dc.(*stdlib.Conn).Conn(), func(tx pgx.Tx) error {
			if err := unhurried(func(s string) error { _, err := tx.Exec(ctx, s); return err }); err != nil {
				return err
			}
			return copyTables(ctx, src, tables, func(t string, rows *copyRows) (int64, error) {
				if _, err := tx.CopyFrom(ctx, pgx.Identifier{t}, rows.cols, rows); err != nil {
					return 0, err
				}
				var n int64
				err := tx.QueryRow(ctx, `SELECT count(*) FROM `+t).Scan(&n)
				return n, err
			})
		})
	})
}

// unhurried lifts the limits of a connection for a transaction that lasts as
// long as the database is large.
func unhurried(exec func(string) error) error {
	return errors.Join(exec(`SET LOCAL statement_timeout = 0`), exec(`SET LOCAL idle_in_transaction_session_timeout = 0`))
}

// readyToCopy refuses a source of another schema, and one that another server
// may still write to.
func readyToCopy(ctx context.Context, from *db.DB, src *sql.Tx, to *db.DB, name string) error {
	if from.Postgres() {
		if err := unhurried(func(s string) error { _, err := src.ExecContext(ctx, s); return err }); err != nil {
			return err
		}
		// The lock of data_dir proves the server of this name dead. Any other live
		// row may still write, with or without an address.
		var live int
		if err := src.QueryRowContext(ctx, `SELECT count(*) FROM servers WHERE name <> $1
			AND lease_until > (extract(epoch FROM clock_timestamp()) * 1000000)::bigint`, name).Scan(&live); err != nil {
			return err
		}
		if live > 0 {
			return fmt.Errorf("%w: a server still runs; stop all servers and wait for their leases", access.ErrConflict)
		}
	}
	var have, want []int64
	for _, x := range []struct {
		q   querier
		out *[]int64
	}{{src, &have}, {to.Read, &want}} {
		if err := each(ctx, x.q, func(rows *sql.Rows) error {
			var v int64
			err := rows.Scan(&v)
			*x.out = append(*x.out, v)
			return err
		}, `SELECT version FROM `+versionsTable+` ORDER BY version`); err != nil {
			return err
		}
	}
	if !slices.Equal(have, want) {
		return fmt.Errorf("%w: the source has the schema %v and this release makes %v; start the server on the source once",
			access.ErrConflict, have, want)
	}
	return nil
}

// tablesInOrder lists the tables so that each comes after those that its foreign
// keys name.
func tablesInOrder(ctx context.Context, d *db.DB) ([]string, error) {
	query := `SELECT m.name, coalesce(f."table", '') FROM sqlite_master m
		LEFT JOIN pragma_foreign_key_list(m.name) f ON f."table" <> m.name
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite%'`
	if d.Postgres() {
		query = `SELECT c.relname, coalesce(f.relname, '') FROM pg_class c
			LEFT JOIN pg_constraint k ON k.conrelid = c.oid AND k.contype = 'f' AND k.confrelid <> c.oid
			LEFT JOIN pg_class f ON f.oid = k.confrelid
			WHERE c.relkind = 'r' AND c.relnamespace = current_schema()::regnamespace`
	}
	needs := map[string][]string{}
	err := each(ctx, d.Read, func(rows *sql.Rows) error {
		var table, other string
		if err := rows.Scan(&table, &other); err != nil {
			return err
		}
		if needs[table] == nil {
			needs[table] = []string{}
		}
		if other != "" {
			needs[table] = append(needs[table], other)
		}
		return nil
	}, query)
	if err != nil {
		return nil, err
	}
	var order []string
	placed := map[string]bool{}
	for len(order) < len(needs) {
		before := len(order)
		for t, others := range needs {
			if !placed[t] && !slices.ContainsFunc(others, func(o string) bool { return !placed[o] }) {
				order, placed[t] = append(order, t), true
			}
		}
		if len(order) == before {
			return nil, errors.New("the foreign keys of the schema form a circle")
		}
	}
	return order, nil
}

// copyTables reads each table from src, has put write it, and compares the
// number of rows.
func copyTables(ctx context.Context, src *sql.Tx, tables []string, put func(string, *copyRows) (int64, error)) error {
	for _, t := range tables {
		var want int64
		if err := src.QueryRowContext(ctx, `SELECT count(*) FROM `+t).Scan(&want); err != nil {
			return err
		}
		rows, err := src.QueryContext(ctx, `SELECT * FROM `+t)
		if err != nil {
			return err
		}
		cols, err := rows.Columns()
		if err != nil {
			rows.Close()
			return err
		}
		n, err := put(t, &copyRows{rows: rows, cols: cols, values: make([]any, len(cols))})
		if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("copy the table %s: %w", t, err)
		}
		if n != want {
			return fmt.Errorf("copy the table %s: %d rows of %d arrived", t, n, want)
		}
		fault.Point("dbcopy.table")
	}
	return nil
}

// copyRows is the rows of one table, as pgx.CopyFromSource wants them.
type copyRows struct {
	rows   *sql.Rows
	cols   []string
	values []any
	err    error
}

func (c *copyRows) Next() bool {
	if c.err != nil || !c.rows.Next() {
		return false
	}
	into := make([]any, len(c.values))
	for i := range into {
		into[i] = &c.values[i]
	}
	c.err = c.rows.Scan(into...)
	return c.err == nil
}

func (c *copyRows) Values() ([]any, error) { return c.values, nil }

func (c *copyRows) Err() error { return errors.Join(c.err, c.rows.Err()) }
