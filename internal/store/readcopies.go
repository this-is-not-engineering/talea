package store

// The rows of the read copies (servers.md, "Read copies"). ready is 0 while a
// copy is made, 1 when it can serve reads, and -1 when a removal took from its
// repository and its directory may still be there.

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// How long after its lease the row of a server stays.
const copyRowKept = 5 * time.Minute

// ReadCopy is the row of one read copy, with what decides whether it stays.
type ReadCopy struct {
	Ready     int64
	RemovalNo int64
	Home      bool // this server is the home, which holds no read copy
	// Unwanted: the repository is deleted, or has more copies than wanted and this
	// is one of the newest.
	Unwanted bool
}

// copiesBefore counts the copies of live servers, not of the home, that came
// before the row c. $1 is the time.
const copiesBefore = `SELECT count(*) FROM copies o JOIN servers v ON v.server_id = o.server_id
	WHERE o.repo_id = c.repo_id AND v.lease_until > $1 AND o.server_id IS DISTINCT FROM h.server_id
	  AND (o.created_at < c.created_at OR o.created_at = c.created_at AND o.server_id < c.server_id)`

// ReadCopyOf reads the row of the read copy of repo on server.
func (s *Store) ReadCopyOf(ctx context.Context, repo, server format.RowID) (out ReadCopy, ok bool, err error) {
	t, err := s.clock(ctx, s.db.Read)
	if err != nil {
		return out, false, err
	}
	var mode string
	var wanted, before int64
	err = s.db.Read.QueryRowContext(ctx, `SELECT c.ready, r.removal_no, r.mode, coalesce(h.server_id = c.server_id, FALSE),
			h.read_copies, (`+copiesBefore+`)
		FROM copies c JOIN repos r ON r.repo_id = c.repo_id JOIN homes h ON h.repo_id = c.repo_id
		WHERE c.repo_id = $2 AND c.server_id = $3`, t, repo[:], server[:]).
		Scan(&out.Ready, &out.RemovalNo, &mode, &out.Home, &wanted, &before)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	out.Unwanted = mode == "deleted" || mode == "purging" || before >= wanted
	return out, true, nil
}

// ReadCopyServer gives a live server with a ready read copy of repo, one by
// chance, for a server that is neither the home nor has a copy itself.
func (s *Store) ReadCopyServer(ctx context.Context, repo, self format.RowID) (out Home, ok bool, err error) {
	t, err := s.clock(ctx, s.db.Read)
	if err != nil {
		return out, false, err
	}
	var server, cert []byte
	err = s.db.Read.QueryRowContext(ctx, `SELECT v.server_id, v.name, v.addr, v.cert_sha256
		FROM copies c JOIN servers v ON v.server_id = c.server_id JOIN homes h ON h.repo_id = c.repo_id
		WHERE c.repo_id = $1 AND c.ready = 1 AND v.lease_until > $2
		  AND h.server_id IS DISTINCT FROM $3 AND h.server_id IS DISTINCT FROM c.server_id
		  AND NOT EXISTS (SELECT 1 FROM copies o WHERE o.repo_id = $1 AND o.server_id = $3)
		ORDER BY random() LIMIT 1`, repo[:], t, self[:]).Scan(&server, &out.Name, &out.Addr, &cert)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	out.Server, out.Live = format.RowID(server), true
	out.Cert = [32]byte(cert)
	return out, true, nil
}

// ReadCopyRepos gives the repositories that have a row for server.
func (s *Store) ReadCopyRepos(ctx context.Context, server format.RowID) ([]format.RowID, error) {
	return s.ids(ctx, `SELECT repo_id FROM copies WHERE server_id = $1`, server[:])
}

func (s *Store) ids(ctx context.Context, stmt string, args ...any) (out []format.RowID, err error) {
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			out = append(out, format.RowID(id))
		}
		return err
	}, stmt, args...)
	return out, err
}

// DropDeadCopies deletes the rows of servers whose lease ended more than 5
// minutes ago.
func (s *Store) DropDeadCopies(ctx context.Context) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM copies WHERE NOT EXISTS (
			SELECT 1 FROM servers v WHERE v.server_id = copies.server_id AND v.lease_until > $1)`,
			t-copyRowKept.Microseconds())
		return err
	})
}

// TakeReadCopies gives server a row, with ready 0, for each repository that has
// fewer live read copies than wanted and neither a copy nor its home there.
func (s *Store) TakeReadCopies(ctx context.Context, server format.RowID) error {
	t, err := s.clock(ctx, s.db.Read)
	if err != nil {
		return err
	}
	// $1 is the time, $2 the server.
	const wanting = `FROM homes h JOIN repos r ON r.repo_id = h.repo_id
		WHERE h.server_id IS DISTINCT FROM $2 AND r.mode IN ('normal', 'following', 'archived')
		  AND h.read_copies > (SELECT count(*) FROM copies c JOIN servers v ON v.server_id = c.server_id
			WHERE c.repo_id = h.repo_id AND v.lease_until > $1 AND c.server_id IS DISTINCT FROM h.server_id)
		  AND NOT EXISTS (SELECT 1 FROM copies c WHERE c.repo_id = h.repo_id AND c.server_id = $2)
		  AND EXISTS (SELECT 1 FROM servers v WHERE v.server_id = h.server_id AND v.lease_until > $1)
		  AND EXISTS (SELECT 1 FROM servers me WHERE me.server_id = $2 AND me.lease_until > $1)`
	repos, err := s.ids(ctx, `SELECT h.repo_id `+wanting, t, server[:])
	if err != nil {
		return err
	}
	for _, repo := range repos {
		err := s.update(ctx, func(tx *sql.Tx) error {
			if s.db.Postgres() {
				// FOR SHARE, not only KEY SHARE: the switch of a removal, which changes
				// the row of repos, must either see the new row of copies or be seen.
				for _, lock := range []string{`SELECT 1 FROM repos WHERE repo_id = $1 FOR SHARE`,
					`SELECT 1 FROM homes WHERE repo_id = $1 FOR NO KEY UPDATE`} {
					if _, err := tx.ExecContext(ctx, lock, repo[:]); err != nil {
						return err
					}
				}
			}
			t, err := s.clock(ctx, tx) // after the wait
			if err != nil {
				return err
			}
			// Counted again, under the locks.
			_, err = tx.ExecContext(ctx, `INSERT INTO copies (repo_id, server_id, ready, created_at)
				SELECT h.repo_id, $2, 0, $1 `+wanting+` AND h.repo_id = $3`, t, server[:], repo[:])
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// ReadCopyReady says that the copy, made with this removal number, can serve. ok
// is false if the row is gone or a removal took from the repository since.
func (s *Store) ReadCopyReady(ctx context.Context, repo, server format.RowID, removalNo int64) (ok bool, err error) {
	err = s.update(ctx, func(tx *sql.Tx) error {
		ok = false
		query := `SELECT removal_no FROM repos WHERE repo_id = $1`
		if s.db.Postgres() {
			query += ` FOR SHARE` // waits for a switch that runs
		}
		var no int64
		if err := tx.QueryRowContext(ctx, query, repo[:]).Scan(&no); err != nil || no != removalNo {
			return err
		}
		n, err := affected(ctx, tx, `UPDATE copies SET ready = 1 WHERE repo_id = $1 AND server_id = $2 AND ready >= 0`, repo[:], server[:])
		ok = n == 1
		return err
	})
	return ok, err
}

// ResetReadCopy says that server has no directory of this copy: it is made anew.
func (s *Store) ResetReadCopy(ctx context.Context, repo, server format.RowID) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE copies SET ready = 0 WHERE repo_id = $1 AND server_id = $2`, repo[:], server[:])
		return err
	})
}

// DropReadCopy deletes the row, after the directory is gone.
func (s *Store) DropReadCopy(ctx context.Context, repo, server format.RowID) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM copies WHERE repo_id = $1 AND server_id = $2`, repo[:], server[:])
		return err
	})
}

// StaleReadCopies counts the read copies of live servers that may still hold
// what this removal took: the removal is not done before they are gone.
func (s *Store) StaleReadCopies(ctx context.Context, removal format.RowID) (n int, err error) {
	t, err := s.clock(ctx, s.db.Read)
	if err != nil {
		return 0, err
	}
	err = s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM copies c JOIN servers v ON v.server_id = c.server_id
		WHERE c.ready < 0 AND v.lease_until > $1
		  AND c.repo_id IN (SELECT repo_id FROM removal_repos WHERE removal_id = $2)`, t, removal[:]).Scan(&n)
	return n, err
}
