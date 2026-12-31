package store

// The operation repo_fork (events.md, storage.md) and the rows of the base of a
// pool (servers.md, "The base of a pool").

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The keys of the two jobs that follow a fork on the git side.
func baseKey(pool format.RowID) string { return "base/" + pool.String() }
func copyKey(repo format.RowID) string { return "git_copy/" + repo.String() }

// BaseWork is the payload of a job "base". Its repository is the source.
type BaseWork struct {
	Pool format.RowID `json:"pool"`
}

// RepoForkInput is the input of repo_fork.
type RepoForkInput struct {
	Repo string `json:"repo"`
	To   string `json:"to"` // owner/name
}

// RepoFork is the operation repo_fork: the rows now, the base of the pool and
// the git copy of the fork as jobs. server is the home of the fork.
func (s *Store) RepoFork(ctx context.Context, c *access.Caller, server format.RowID, in RepoForkInput) (Repository, error) {
	var out Repository
	if c == nil || c.Anonymous {
		return out, fmt.Errorf("%w: sign in first", access.ErrDenied)
	}
	owner, name, err := newName(in.To)
	if err != nil {
		return out, err
	}
	err = s.act(ctx, func(tx *sql.Tx) (format.RowID, error) {
		var none format.RowID
		source, err := FindRepo(ctx, tx, in.Repo)
		if err != nil {
			return none, err
		}
		if err := access.Require(ctx, tx, c, access.Ask{Right: "read"}, &source.Access, source.Name); err != nil {
			return none, err
		}
		// The order of the locks is pool, source, owner.
		if err := s.db.LockPool(ctx, tx, source.Pool); err != nil {
			return none, err
		}
		if s.db.Postgres() {
			if _, err := tx.ExecContext(ctx, `SELECT 1 FROM repos WHERE repo_id=$1 FOR SHARE`, source.Access.ID[:]); err != nil {
				return none, err
			}
		}
		// As they are under the lock.
		if source, err = FindRepo(ctx, tx, source.Access.ID.String()); err != nil {
			return none, err
		}
		var removals int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM removals
			WHERE pool_id=$1 AND repo_id IS NULL AND state IN ('blocked','running')`, source.Pool[:]).Scan(&removals); err != nil {
			return none, err
		}
		if source.Mode == "removing" || removals > 0 {
			return none, fmt.Errorf("%w: a removal is running", db.ErrUnavailable)
		}
		// A fork made now would stay in the pool that its source leaves.
		var splitting int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE job_key=$1`, splitKey(source.Access.ID)).Scan(&splitting); err != nil {
			return none, err
		}
		if splitting > 0 {
			return none, fmt.Errorf("%w: the pool of the repository is being split: try again", db.ErrUnavailable)
		}
		if err := s.roomFor(ctx, tx, c, owner, name, none); err != nil {
			return none, err
		}
		fork, err := s.ForkRepo(ctx, tx, c, source.Access.ID, RepoRow{Owner: owner, Name: name, Server: server})
		if err != nil {
			return none, err
		}
		r, err := findRepo(ctx, tx, fork.String())
		if err != nil {
			return fork, err
		}
		// A fork gets no grants and no other rules of its source (access.md).
		if err := protectDefault(ctx, tx, fork, r.DefaultBranch, c.Principal); err != nil {
			return fork, err
		}
		if _, err := s.AppendEvent(ctx, tx, fork, "repo", nil, &c.Principal, map[string]any{"change": "created",
			"visibility": r.Access.Visibility, "default_branch": r.DefaultBranch, "forked": true}); err != nil {
			return fork, err
		}
		if err := s.forkEvents(ctx, tx, c, r); err != nil {
			return fork, err
		}
		var bases int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM snapshots WHERE pool_id=$1 AND kind='base'`,
			r.Pool[:]).Scan(&bases); err != nil {
			return fork, err
		}
		if bases == 0 {
			// One that waits or runs stays as it is.
			if err := s.AddJob(ctx, tx, baseKey(r.Pool), "base", source.Access.ID, BaseWork{r.Pool}, 0); err != nil {
				return fork, err
			}
		}
		if err := s.AddJob(ctx, tx, copyKey(fork), "git_copy", fork, struct{}{}, 0); err != nil {
			return fork, err
		}
		if r, err = findRepo(ctx, tx, fork.String()); err != nil {
			return fork, err
		}
		out = r.public()
		out.ForkedFrom = source.Name
		return fork, nil
	})
	if err != nil {
		return Repository{}, err
	}
	fault.Point("fork.committed")
	return out, nil
}

// forkEvents writes one "ref" event for each branch and tag of a new fork. They
// stay hidden until its git copy has them.
func (s *Store) forkEvents(ctx context.Context, tx *sql.Tx, c *access.Caller, r repoRow) error {
	var moves []refEvent
	var ids []format.ID
	if err := each(ctx, tx, func(rows *sql.Rows) error {
		m := refEvent{Via: "fork"}
		var changeset, tag []byte
		if err := rows.Scan(&m.Ref, &changeset, &tag, &m.MoveNo); err != nil {
			return err
		}
		if tag != nil {
			changeset = tag
		}
		moves, ids = append(moves, m), append(ids, format.ID(changeset))
		return nil
	}, `SELECT name, changeset_id, tag_id, move_no FROM refs WHERE repo_id=$1 ORDER BY move_no`, r.Access.ID[:]); err != nil {
		return err
	}
	for i, m := range moves {
		t, err := readTarget(ctx, tx, r.Pool, ids[i])
		if err != nil {
			return err
		}
		if t == nil {
			return fmt.Errorf("store: %s of a new fork names nothing", m.Ref)
		}
		m.New = t.value()
		if _, err := s.AppendEvent(ctx, tx, r.Access.ID, "ref", &m.MoveNo, &c.Principal, m); err != nil {
			return err
		}
	}
	return nil
}

// Base is the base of a pool: the objects that its forks borrow.
type Base struct {
	ID        format.RowID
	Repo      format.RowID // the source, which does not borrow
	Tips      []format.GitID
	Files     []SnapshotFile
	RemovalNo int64 // with Repo and Files: the names in the bucket
}

// Object is the name of the file f of this base.
func (b *Base) Object(f SnapshotFile) string { return SnapshotObject(b.Repo, b.RemovalNo, f.SHA256) }

// SnapshotFile is one file of a snapshot (servers.md, "The file list").
type SnapshotFile struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type snapshotFiles struct {
	Files []SnapshotFile `json:"files"`
	Tips  []format.GitID `json:"tips"`
	Base  *format.RowID  `json:"base,omitempty"` // of a fork: the snapshot_id of its base
}

// BaseOf gives the base of a pool, nil if it has none. waits: a job base of
// another repository than repo will make one.
func (s *Store) BaseOf(ctx context.Context, pool, repo format.RowID) (base *Base, waits bool, err error) {
	err = s.view(ctx, func(tx *sql.Tx) error {
		base, waits = nil, false
		var id, builder []byte
		var files string
		var removalNo int64
		switch err := tx.QueryRowContext(ctx, `SELECT snapshot_id, repo_id, files, removal_no FROM snapshots
			WHERE pool_id=$1 AND kind='base'`, pool[:]).Scan(&id, &builder, &files, &removalNo); {
		case err == nil:
			var f snapshotFiles
			if err := json.Unmarshal([]byte(files), &f); err != nil {
				return err
			}
			base = &Base{ID: format.RowID(id), Repo: format.RowID(builder), Tips: f.Tips, Files: f.Files, RemovalNo: removalNo}
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		var jobs int
		err := tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE job_key=$1 AND repo_id<>$2`,
			baseKey(pool), repo[:]).Scan(&jobs)
		waits = jobs > 0
		return err
	})
	return base, waits, err
}

// AddBase writes the row of a base that repo built. Nothing is written if the
// pool is gone or has one, or while a removal holds repo: what it was built
// from may hold the removed text. removalNo is that of repo when its files got
// their names.
func (s *Store) AddBase(ctx context.Context, repo, pool, id format.RowID, epoch, removalNo int64, files []SnapshotFile, tips []format.GitID, bytes int64) error {
	b, err := json.Marshal(snapshotFiles{Files: files, Tips: tips})
	if err != nil {
		return err
	}
	return s.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO snapshots
			(snapshot_id, repo_id, pool_id, kind, epoch, event_no, removal_no, files, bytes, created_at)
			SELECT $1, repo_id, pool_id, 'base', $2, event_shown, removal_no, $3, $4, $5 FROM repos
			WHERE repo_id=$6 AND pool_id=$7 AND mode<>'removing' AND removal_no=$8 ON CONFLICT DO NOTHING`,
			id[:], epoch, string(b), bytes, now(), repo[:], pool[:], removalNo)
		return err
	})
}

// DropBase deletes the row of a base whose files are gone: nothing can borrow
// from it, and copies are then built complete from the rows.
func (s *Store) DropBase(ctx context.Context, id format.RowID) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM snapshots WHERE snapshot_id=$1 AND kind='base'`, id[:])
		return err
	})
}

// Bases lists the bases that stay: those with a row, and the new one of each
// running removal, which gets its row at the switch.
func (s *Store) Bases(ctx context.Context) (out map[format.RowID]bool, err error) {
	err = s.view(ctx, func(tx *sql.Tx) error {
		out = map[format.RowID]bool{}
		err := each(ctx, tx, func(rows *sql.Rows) error {
			var id []byte
			err := rows.Scan(&id)
			if err == nil {
				out[format.RowID(id)] = true
			}
			return err
		}, `SELECT snapshot_id FROM snapshots WHERE kind='base'`)
		if err != nil {
			return err
		}
		return each(ctx, tx, func(rows *sql.Rows) error {
			var position []byte
			var p progress
			err := rows.Scan(&position)
			if err == nil {
				err = json.Unmarshal(position, &p)
			}
			if err == nil && p.Base != nil {
				out[p.Base.ID] = true
			}
			return err
		}, `SELECT position FROM removals WHERE state='running' AND position IS NOT NULL`)
	})
	return out, err
}
