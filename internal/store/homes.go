package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// Which server is the home of a repository (servers.md, "Homes"). Each change
// of server_id raises the epoch, and each write of a home checks it.

// ErrNotHome says that this server is not the home, or not with this epoch.
var ErrNotHome = fmt.Errorf("%w: this server is not the home of the repository", db.ErrUnavailable)

// HomeJobs are the kinds of job that touch a git copy: only the home of their
// repository takes them.
var HomeJobs = []string{"import", "follow", "follow_switch", "mirror", "snapshot", "repack", "base", "git_copy", "unborrow", "removal_repo"}

// Home is the home of a repository, as the rows say.
type Home struct {
	Server     format.RowID // zero: nobody
	Name, Addr string
	Cert       [32]byte
	Epoch      int64
	Live       bool // the lease of its server is good
}

// Held is what a server must know about a repository that it is the home of.
type Held struct {
	Epoch  int64
	Branch string // repos.default_branch
}

// HomeOf reads the home of a repository.
func (s *Store) HomeOf(ctx context.Context, repo format.RowID) (Home, error) {
	var h Home
	t, err := s.clock(ctx, s.db.Read)
	if err != nil {
		return h, err
	}
	var server, cert []byte
	var name, addr sql.NullString
	var until sql.NullInt64
	err = s.db.Read.QueryRowContext(ctx, `SELECT h.server_id, h.epoch, s.name, s.addr, s.cert_sha256, s.lease_until
		FROM homes h LEFT JOIN servers s ON s.server_id=h.server_id WHERE h.repo_id=$1`, repo[:]).
		Scan(&server, &h.Epoch, &name, &addr, &cert, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return h, noRepo()
	}
	if err != nil {
		return h, err
	}
	if server != nil {
		h.Server = format.RowID(server)
	}
	h.Name, h.Addr = name.String, addr.String
	copy(h.Cert[:], cert)
	// SQLite has one server, and its lease is never read.
	h.Live = until.Valid && (!s.db.Postgres() || until.Int64 > t)
	return h, nil
}

// ClaimHome makes server, whose name is name, the home of a repository that has
// no home with a good lease. A server of this name does not count: its old
// process is dead. The lease of server itself must be good: the database clock
// may have jumped, or its machine was suspended. ok is false if nothing changed.
func (s *Store) ClaimHome(ctx context.Context, repo, server format.RowID, name string) (epoch int64, ok bool, err error) {
	err = s.update(ctx, func(tx *sql.Tx) error {
		ok = false
		// A claim that waits for the row would still check the servers as they
		// were before the wait, and miss one that has just started.
		if s.db.Postgres() {
			if _, err := tx.ExecContext(ctx, `SELECT 1 FROM homes WHERE repo_id = $1 FOR NO KEY UPDATE`, repo[:]); err != nil {
				return err
			}
		}
		// After the wait.
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `UPDATE homes SET server_id = $1, epoch = epoch + 1
			WHERE repo_id = $2 AND server_id IS DISTINCT FROM $1
			  AND (server_id IS NULL OR NOT EXISTS (
			        SELECT 1 FROM servers s
			        WHERE s.server_id = homes.server_id AND s.name <> $3 AND s.lease_until > $4))
			  AND EXISTS (SELECT 1 FROM servers me WHERE me.server_id = $1 AND me.lease_until > $4)
			RETURNING epoch`, server[:], repo[:], name, t).Scan(&epoch)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		ok = true
		return ResetHomeJobs(ctx, tx, t, `= $2`, repo[:])
	})
	if err != nil {
		return 0, false, err
	}
	if ok {
		fault.Point("home.claimed")
	}
	return epoch, ok, nil
}

// ResetHomeJobs runs in the transaction of each change of home: a job that ran
// or failed is due at once, so that nobody waits for the job lease of a dead
// server. A job that waits for its time stays. where compares jobs.repo_id and
// uses arg as $2.
func ResetHomeJobs(ctx context.Context, tx *sql.Tx, now int64, where string, arg []byte) error {
	args := append([]any{now, arg}, anys(HomeJobs)...)
	_, err := tx.ExecContext(ctx, `UPDATE jobs SET lease_until = 0, run_after = $1
		WHERE repo_id `+where+` AND attempts > 0 AND kind IN (`+marks(3, len(HomeJobs))+`)`, args...)
	return err
}

func anys(kinds []string) []any {
	out := make([]any, len(kinds))
	for i, k := range kinds {
		out[i] = k
	}
	return out
}

// marks gives n parameters of a statement, the first with this number.
func marks(first, n int) string {
	m := make([]string, n)
	for i := range m {
		m[i] = "$" + strconv.Itoa(first+i)
	}
	return strings.Join(m, ",")
}

// found reads the repository of a query that gives at most one.
func (s *Store) found(ctx context.Context, query string, args ...any) (format.RowID, bool, error) {
	var repo []byte
	err := s.db.Read.QueryRowContext(ctx, query, args...).Scan(&repo)
	if errors.Is(err, sql.ErrNoRows) {
		return format.RowID{}, false, nil
	}
	if err != nil {
		return format.RowID{}, false, err
	}
	return format.RowID(repo), true, nil
}

// Homeless gives one repository without a live home, the one with the newest
// event first.
func (s *Store) Homeless(ctx context.Context) (format.RowID, bool, error) {
	t, err := s.clock(ctx, s.db.Read)
	if err != nil {
		return format.RowID{}, false, err
	}
	return s.found(ctx, `SELECT h.repo_id FROM homes h JOIN repos r ON r.repo_id = h.repo_id
		LEFT JOIN events e ON e.repo_id = r.repo_id AND e.event_no = r.event_no
		WHERE NOT EXISTS (SELECT 1 FROM servers s WHERE s.server_id = h.server_id AND s.lease_until > $1)
		ORDER BY coalesce(e.created_at, 0) DESC LIMIT 1`, t)
}

// HomelessJob gives the repository of a due job of these kinds that has no live
// home.
func (s *Store) HomelessJob(ctx context.Context, kinds ...string) (format.RowID, bool, error) {
	t, err := s.clock(ctx, s.db.Read)
	if err != nil || len(kinds) == 0 {
		return format.RowID{}, false, err
	}
	args := append([]any{t}, anys(kinds)...)
	return s.found(ctx, `SELECT j.repo_id FROM jobs j JOIN homes h ON h.repo_id = j.repo_id
		WHERE j.run_after <= $1 AND j.lease_until <= $1 AND j.kind IN (`+marks(2, len(kinds))+`)
		  AND NOT EXISTS (SELECT 1 FROM servers s WHERE s.server_id = h.server_id AND s.lease_until > $1)
		ORDER BY j.run_after LIMIT 1`, args...)
}

// RoomiestServer gives the live server, not this one, with the most free disk,
// if that is at least need bytes.
func (s *Store) RoomiestServer(ctx context.Context, not format.RowID, need int64) (id format.RowID, name string, ok bool, err error) {
	t, err := s.clock(ctx, s.db.Read)
	if err != nil {
		return id, "", false, err
	}
	var b []byte
	err = s.db.Read.QueryRowContext(ctx, `SELECT server_id, name FROM servers
		WHERE server_id <> $1 AND lease_until > $2 AND disk_free >= $3 ORDER BY disk_free DESC LIMIT 1`,
		not[:], t, need).Scan(&b, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return id, "", false, nil
	}
	if err != nil {
		return id, "", false, err
	}
	return format.RowID(b), name, true, nil
}

// HeldHomes gives the repositories whose home the server is.
func (s *Store) HeldHomes(ctx context.Context, server format.RowID) (map[format.RowID]Held, error) {
	held := map[format.RowID]Held{}
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var repo []byte
		var h Held
		err := rows.Scan(&repo, &h.Epoch, &h.Branch)
		if err == nil {
			held[format.RowID(repo)] = h
		}
		return err
	}, `SELECT h.repo_id, h.epoch, r.default_branch FROM homes h JOIN repos r ON r.repo_id = h.repo_id
		WHERE h.server_id = $1`, server[:])
	return held, err
}

// TakeHomeJob is TakeJob for the kinds of HomeJobs: only a job of a repository
// whose home the server is.
func (s *Store) TakeHomeJob(ctx context.Context, server format.RowID, kinds ...string) (*Job, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	return s.leaseJob(ctx, `SELECT j.job_key FROM jobs j JOIN homes h ON h.repo_id = j.repo_id
		WHERE j.run_after <= $2 AND j.lease_until <= $2 AND j.kind IN (`+marks(3, len(kinds))+`)
		  AND h.server_id = $`+strconv.Itoa(3+len(kinds))+`
		ORDER BY j.run_after LIMIT 1`, append(anys(kinds), server[:])...)
}

// SnapshotWork is the payload of the job snapshot.
type SnapshotWork struct {
	To *format.RowID `json:"to,omitempty"` // the server that repo_place wants as the home
}

// GiveHome makes to the home of a repository in place of from, which is its home
// with this epoch, else ErrNotHome. given is false if to is from, or its lease
// has ended: the home stays. Both ways the wish for this move is done.
func (s *Store) GiveHome(ctx context.Context, repo, from format.RowID, epoch int64, to format.RowID) (given bool, err error) {
	wish, err := json.Marshal(SnapshotWork{&to})
	if err != nil {
		return false, err
	}
	err = s.update(ctx, func(tx *sql.Tx) error {
		given = false
		// The locks of a write of the home.
		lock := `SELECT h.epoch FROM repos r JOIN homes h ON h.repo_id = r.repo_id
			WHERE r.repo_id = $1 AND h.server_id = $2 AND h.epoch = $3`
		if s.db.Postgres() {
			lock += ` FOR NO KEY UPDATE`
		}
		var have int64
		err := tx.QueryRowContext(ctx, lock, repo[:], from[:], epoch).Scan(&have)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotHome
		}
		if err != nil {
			return err
		}
		// Only the wish that stands: it may be taken back, or be for another
		// server by now.
		wished, err := affected(ctx, tx, `UPDATE jobs SET payload = '{}' WHERE job_key = $1 AND payload = $2`,
			"snapshot/"+repo.String(), string(wish))
		if err != nil || wished == 0 || to == from {
			return err
		}
		t, err := s.clock(ctx, tx) // after the wait for the lock
		if err != nil {
			return err
		}
		n, err := affected(ctx, tx, `UPDATE homes SET server_id = $1, epoch = epoch + 1
			WHERE repo_id = $2 AND EXISTS (SELECT 1 FROM servers me WHERE me.server_id = $1 AND me.lease_until > $3
			  AND NOT EXISTS (SELECT 1 FROM servers n WHERE n.name = me.name AND n.started_at > me.started_at))`,
			to[:], repo[:], t)
		if given = n == 1; err != nil || !given {
			return err
		}
		return ResetHomeJobs(ctx, tx, t, `= $2`, repo[:])
	})
	if err != nil {
		return false, err
	}
	if given {
		fault.Point("home.given")
	}
	return given, nil
}
