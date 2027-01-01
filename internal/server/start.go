package server

// The start of a server: what it refuses, and its row in servers (servers.md,
// "Start, stop and health").

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// otherWait is how long a start waits for another server to go. A test changes
// it.
var otherWait = 20 * time.Second

// lockSlow is when a start says that it waits for another one. A test changes
// it.
var lockSlow = 5 * time.Second

// startLock is the advisory lock of a start: two servers cannot both pass the
// refusals before either has its row.
const startLock int64 = 0x74616c6562

// enter makes this process a server of the database and sets s.store. A refused
// start has changed nothing there.
func (s *instance) enter(ctx context.Context, name string, key ed25519.PrivateKey) error {
	for deadline, told := time.Now().Add(otherWait), false; ; told = true {
		wait := false
		slow := time.AfterFunc(lockSlow, func() { s.log.Warn("waiting for the start of another server to end") })
		err := s.db.Locked(ctx, startLock, func() (err error) {
			slow.Stop()
			if wait, err = s.refused(ctx, name); err != nil {
				return err
			}
			if err := s.db.Migrate(ctx); err != nil {
				return err
			}
			if err := noteKey(ctx, s.db, key); err != nil {
				return err
			}
			if s.store, err = s.cfg.Store(s.db); err != nil {
				return err
			}
			// Before a request is answered: a database from before a removal
			// brings the removed text back (removal.md, "Snapshots, backups and
			// restore").
			if err := s.restoreRemovals(ctx, name); err != nil {
				return err
			}
			return s.register(ctx, name)
		})
		slow.Stop() // if the lock failed
		if !wait || time.Now().After(deadline) {
			return err
		}
		if !told {
			s.log.Warn("waiting for another server to go", "cause", err.Error())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// refused gives why this server must not start. wait: the reason goes away if
// the other server does not renew its lease.
func (s *instance) refused(ctx context.Context, name string) (wait bool, err error) {
	exists := `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'servers'`
	if s.db.Postgres() {
		exists = `SELECT count(to_regclass('servers'))`
	}
	var tables int
	if err := s.db.Read.QueryRowContext(ctx, exists).Scan(&tables); err != nil || tables == 0 {
		return false, err // a new database
	}
	// SQLite has one server, which the lock of data_dir proves. The leases are
	// never read there: a clock that was wrong would hold up or refuse a start.
	if !s.db.Postgres() {
		return false, s.laterCopy(ctx)
	}
	now, err := s.clock(ctx, s.db.Read)
	if err != nil {
		return false, err
	}
	rows, err := s.db.Read.QueryContext(ctx, `SELECT name, addr, release FROM servers WHERE lease_until > $1`, now)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var other error
	for rows.Next() {
		var its, addr string
		var release int64
		if err := rows.Scan(&its, &addr, &release); err != nil {
			return false, err
		}
		switch {
		// The own row is of a dead process, maybe from before a step back in releases.
		case its != name && (release < db.Release-1 || release > db.Release+1):
			return false, fmt.Errorf("a server of release %d runs on this database: this is release %d, and only neighbouring releases work together", release, db.Release)
		case its == name && addr != "" && addr != s.cfg.InternalAddr:
			other = fmt.Errorf("a server with the name of this data directory runs at %s: if the directory was copied, delete %s on the copy", addr, filepath.Join(s.cfg.DataDir, "server_name"))
		case its != name && s.cfg.InternalAddr == "":
			other = errors.New("another server runs on this database: with several servers each one needs internal_addr")
		case its != name && addr == "":
			other = errors.New("a server without internal_addr runs on this database: stop it first")
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if other != nil {
		return true, other
	}
	return false, s.laterCopy(ctx)
}

// laterCopy refuses a git copy with a higher epoch than its row: the database is
// older than the disk.
func (s *instance) laterCopy(ctx context.Context) error {
	root := filepath.Join(s.cfg.DataDir, "git")
	repos, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, d := range repos {
		var repo format.RowID
		if repo.UnmarshalText([]byte(d.Name())) != nil {
			continue
		}
		var epoch int64
		err := s.db.Read.QueryRowContext(ctx, `SELECT epoch FROM homes WHERE repo_id = $1`, repo[:]).Scan(&epoch)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		copies, err := os.ReadDir(filepath.Join(root, d.Name()))
		if err != nil {
			return err
		}
		for _, c := range copies {
			if n, err := strconv.ParseInt(c.Name(), 10, 64); err == nil && n > epoch {
				return fmt.Errorf("the database is older than the disk: %s is of a later epoch than %d of its row; run tal db restored",
					filepath.Join(root, d.Name(), c.Name()), epoch)
			}
		}
	}
	return nil
}

// restoreRemovals runs the removals again that the database is from before. Not
// if another server ran in the last 5 minutes: it has done that, and a second
// run would reset a removal that goes on.
func (s *instance) restoreRemovals(ctx context.Context, name string) error {
	if !s.db.Postgres() {
		return s.store.RemovalRestore(ctx) // there is no other server
	}
	now, err := s.clock(ctx, s.db.Read)
	if err != nil {
		return err
	}
	var others int
	if err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM servers WHERE name <> $1 AND lease_until > $2`,
		name, now-(5*time.Minute).Microseconds()).Scan(&others); err != nil {
		return err
	}
	if others == 0 {
		return s.store.RemovalRestore(ctx)
	}
	ids, err := s.store.RemovalsToRunAgain(ctx)
	if len(ids) > 0 {
		s.log.Warn("removals are left to the server that ran before this one", "removal_ids", fmt.Sprint(ids))
	}
	return err
}

// register inserts the row of this process and takes the homes that belong to
// this data directory. Its lock proves that the old process with this name is
// dead.
func (s *instance) register(ctx context.Context, name string) error {
	s.name = name
	_, free, err := freeShare(s.cfg.DataDir)
	if err != nil {
		return err
	}
	sent := time.Now()
	err = s.db.Retry(ctx, func() error {
		return s.db.Tx(ctx, func(tx *sql.Tx) error {
			now, err := s.clock(ctx, tx)
			if err != nil {
				return err
			}
			// Without internal ports there is no address and no certificate.
			var cert [32]byte
			if s.peers != nil {
				cert = s.peers.hash()
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO servers (server_id, name, addr, cert_sha256, release, disk_free, started_at, lease_until)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, s.id[:], name, s.cfg.InternalAddr, cert[:], db.Release, free,
				now, now+leaseLife.Microseconds()); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE homes SET server_id = $1, epoch = epoch + 1
				WHERE server_id IN (SELECT server_id FROM servers WHERE name = $2 AND server_id <> $1)`, s.id[:], name); err != nil {
				return err
			}
			old := now - (24 * time.Hour).Microseconds()
			// A server without internal ports is the only one. It also takes the
			// homes that name nobody, or a row that will not be there; on SQLite,
			// whatever the lease of that row says.
			if s.cfg.InternalAddr == "" {
				kept := old
				if !s.db.Postgres() {
					kept = math.MaxInt64
				}
				if _, err := tx.ExecContext(ctx, `UPDATE homes SET server_id = $1, epoch = epoch + 1 WHERE NOT EXISTS (
					SELECT 1 FROM servers s WHERE s.server_id = homes.server_id AND (s.server_id = $1 OR s.lease_until >= $2))`,
					s.id[:], kept); err != nil {
					return err
				}
			}
			// The read copies of the process before are on this disk.
			if _, err := tx.ExecContext(ctx, `UPDATE copies SET server_id = $1
				WHERE server_id IN (SELECT server_id FROM servers WHERE name = $2 AND server_id <> $1)`, s.id[:], name); err != nil {
				return err
			}
			if err := store.ResetHomeJobs(ctx, tx, now, `IN (SELECT repo_id FROM homes WHERE server_id = $2)`, s.id[:]); err != nil {
				return err
			}
			// Last: a row of this name must be there while its homes are taken.
			_, err = tx.ExecContext(ctx, `DELETE FROM servers WHERE lease_until < $1`, old)
			return err
		})
	})
	s.renewed.Store(&sent)
	s.since.Store(&sent) // a new server takes nothing for one lease
	return err
}
