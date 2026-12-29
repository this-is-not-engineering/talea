package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
)

// ErrUnavailable says that the database could not do the work now.
var ErrUnavailable = errors.New("unavailable")

const retries = 5

// Retry is the transaction helper. op does its checks and then calls Tx. If the
// database reports a lost race, all of op runs again, because what the checks
// saw may be gone.
func (d *DB) Retry(ctx context.Context, op func() error) error {
	for try := 0; ; try++ {
		err := op()
		switch {
		case err == nil || ctx.Err() != nil:
			return err
		case d.lostRace(err):
			if try == retries {
				return fmt.Errorf("%w: %w", ErrUnavailable, err)
			}
			if err := pause(ctx); err != nil {
				return err
			}
		case d.outOfReach(err):
			return fmt.Errorf("%w: %w", ErrUnavailable, err)
		default:
			return err
		}
	}
}

// Tx runs fn in one write transaction and commits it. An error of fn rolls back.
// On SQLite the transaction is BEGIN IMMEDIATE.
func (d *DB) Tx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	start := time.Now()
	tx, err := d.Write.BeginTx(ctx, nil) // waits for a connection, or for SQLite's write lock
	DBWaitSeconds.Since(start)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// LockPool is the only way to take a pool row FOR KEY SHARE. The advisory lock
// comes first, so that a removal gets its turn. SQLite has one writer and needs
// neither.
func (d *DB) LockPool(ctx context.Context, tx *sql.Tx, pool [16]byte) error {
	if !d.postgres {
		return nil
	}
	key := int64(binary.BigEndian.Uint64(pool[:8]))
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, key); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `SELECT 1 FROM pools WHERE pool_id = $1 FOR KEY SHARE`, pool[:])
	return err
}

func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Millisecond + rand.N(20*time.Millisecond)):
		return nil
	}
}

func (d *DB) lostRace(err error) bool {
	if pe := (*pgconn.PgError)(nil); errors.As(err, &pe) {
		switch pe.Code {
		case "40001", "40P01", "23503", "23505":
			return true
		}
	}
	if se := (*sqlite.Error)(nil); errors.As(err, &se) {
		switch c := se.Code(); {
		case c&0xff == 5, c == 787, c == 1555, c == 2067:
			return true
		}
	}
	return false
}

// outOfReach reports a time limit or a lost connection of PostgreSQL.
func (d *DB) outOfReach(err error) bool {
	if !d.postgres {
		return false
	}
	if pe := (*pgconn.PgError)(nil); errors.As(err, &pe) {
		switch pe.Code {
		case "55P03", "57014", "25P03", "57P01", "57P02", "57P03":
			return true
		}
		return strings.HasPrefix(pe.Code, "08")
	}
	var ne net.Error
	var ce *pgconn.ConnectError
	return errors.As(err, &ne) || errors.As(err, &ce) || errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}
