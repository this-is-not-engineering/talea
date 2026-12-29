// Package db opens SQLite or PostgreSQL with the settings that the server
// relies on, runs the migrations and gives the transaction helper.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// DB is one open database. Every statement uses $1, $2 and so on.
type DB struct {
	// Write is for everything that changes rows. On SQLite it is one connection,
	// so inside Tx use only the tx: a second use of Write would wait for ever.
	Write *sql.DB
	// Read is for reading outside a transaction that writes.
	Read *sql.DB

	postgres bool
}

// Postgres tells which database this is, for the few statements that differ.
func (d *DB) Postgres() bool { return d.postgres }

// Close closes all connections.
func (d *DB) Close() error {
	if d.Read == d.Write {
		return d.Write.Close()
	}
	return errors.Join(d.Read.Close(), d.Write.Close())
}

// Open opens a postgres:// URL, or else the SQLite file at the path dsn.
// It does not migrate.
func Open(ctx context.Context, dsn string) (*DB, error) {
	switch {
	case dsn == "":
		return nil, errors.New("db: no database is named")
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		return openPostgres(ctx, dsn)
	}
	return openSQLite(ctx, dsn)
}

func openSQLite(ctx context.Context, path string) (*DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// FULL: with NORMAL a power loss can undo a commit that a caller already heard about.
	pragmas := []string{"busy_timeout(10000)", "synchronous(FULL)", "foreign_keys(1)", "cache_size(-65536)"}
	open := func(conns int, q url.Values) (*sql.DB, error) {
		u := url.URL{Scheme: "file", Path: abs, RawQuery: q.Encode()}
		p, err := sql.Open("sqlite", u.String())
		if err != nil {
			return nil, err
		}
		p.SetMaxOpenConns(conns)
		p.SetMaxIdleConns(conns)
		if err := p.PingContext(ctx); err != nil {
			p.Close()
			return nil, fmt.Errorf("db: open %s: %w", path, err)
		}
		return p, nil
	}
	w, err := open(1, url.Values{"_txlock": {"immediate"}, "_pragma": append([]string{"journal_mode(WAL)"}, pragmas...)})
	if err != nil {
		return nil, err
	}
	r, err := open(8, url.Values{"_pragma": append([]string{"query_only(1)"}, pragmas...)})
	if err != nil {
		w.Close()
		return nil, err
	}
	return &DB{Write: w, Read: r}, nil
}

func openPostgres(ctx context.Context, dsn string) (*DB, error) {
	// The errors of url.Parse repeat the URL, which may hold a password.
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, errors.New("db: the database URL cannot be read")
	}
	if _, set := u.User.Password(); set || u.Query().Has("password") {
		return nil, errors.New("db: the password comes from PGPASSFILE or PGPASSWORD, not from the URL")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("db: %w", err)
	}
	hosts := []string{cfg.Host}
	for _, f := range cfg.Fallbacks {
		hosts = append(hosts, f.Host)
	}
	for _, h := range hosts {
		if !local(h) && u.Query().Get("sslmode") != "verify-full" {
			return nil, fmt.Errorf("db: the URL needs sslmode=verify-full for the host %q", h)
		}
	}
	for k, v := range map[string]string{
		"synchronous_commit":                  "on",
		"default_transaction_isolation":       "read committed",
		"idle_in_transaction_session_timeout": "10s",
		"statement_timeout":                   "60s", // jobs raise it with SET LOCAL
		"lock_timeout":                        "5s",
		"tcp_keepalives_idle":                 "10",
	} {
		cfg.RuntimeParams[k] = v
	}
	p := stdlib.OpenDB(*cfg)
	if err := checkPostgres(ctx, p); err != nil {
		p.Close()
		return nil, err
	}
	return &DB{Write: p, Read: p, postgres: true}, nil
}

func local(host string) bool {
	ip := net.ParseIP(host)
	return strings.HasPrefix(host, "/") || host == "localhost" || ip != nil && ip.IsLoopback()
}

type pgSettings struct {
	version                             int
	encoding, provider, collate         string
	fsync, fullPageWrites, databaseName string
}

func checkPostgres(ctx context.Context, p *sql.DB) error {
	var s pgSettings
	if err := p.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&s.version); err != nil {
		return fmt.Errorf("db: connect: %w", err)
	}
	if s.version >= 160000 { // older ones lack columns of the next query
		err := p.QueryRowContext(ctx, `SELECT datname, pg_encoding_to_char(encoding), datlocprovider::text, datcollate,
			current_setting('fsync'), current_setting('full_page_writes')
			FROM pg_database WHERE datname = current_database()`).
			Scan(&s.databaseName, &s.encoding, &s.provider, &s.collate, &s.fsync, &s.fullPageWrites)
		if err != nil {
			return fmt.Errorf("db: read the settings: %w", err)
		}
	}
	return s.check()
}

// check refuses a server on which data can get lost or texts sort in another order.
func (s pgSettings) check() error {
	// "b" is the builtin provider of newer releases; all its locales sort by code point.
	collation := s.provider == "b" || s.provider == "c" &&
		(s.collate == "C" || strings.EqualFold(strings.ReplaceAll(s.collate, "-", ""), "C.UTF8"))
	switch {
	case s.version < 160000:
		return errors.New("db: PostgreSQL 16 or newer is needed")
	case s.encoding != "UTF8":
		return fmt.Errorf("db: the encoding of database %q is %s, not UTF8", s.databaseName, s.encoding)
	case !collation:
		return fmt.Errorf("db: the collation of database %q is not C or C.UTF-8", s.databaseName)
	case s.fsync != "on":
		return errors.New("db: PostgreSQL runs with fsync off")
	case s.fullPageWrites != "on":
		return errors.New("db: PostgreSQL runs with full_page_writes off")
	}
	return nil
}
