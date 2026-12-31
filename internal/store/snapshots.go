package store

// Snapshots (servers.md): the rows that list the files of a git directory which
// are in the bucket. With the contents on disk only a base has a row, and no
// file is stored a second time.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

const (
	snapshotsKept  = 2
	snapshotAfter  = time.Hour
	snapshotMany   = 1000 // new changesets that do not wait for the hour
	snapshotLook   = 5 * time.Minute
	snapshotUpload = 24 * time.Hour // no upload of one snapshot takes longer
)

// Bucket is the bucket of the files that never change, nil if they are on disk.
func (s *Store) Bucket() *Bucket { return s.bucket }

// SnapshotObject is the name of one file of a snapshot. A name is a hash, so it
// is never overwritten.
func SnapshotObject(repo format.RowID, removalNo int64, sha256 string) string {
	return "git/" + repo.String() + "/" + strconv.FormatInt(removalNo, 10) + "/" + sha256
}

// Snapshot is one row of snapshots.
type Snapshot struct {
	ID, Repo, Pool            format.RowID
	Kind                      string // "copy" or "base"
	Epoch, EventNo, RemovalNo int64
	Files                     []SnapshotFile
	Tips                      []format.GitID
	Base                      *format.RowID // of a fork: its base
	Created                   int64
}

// Object is the name of the file f of this snapshot.
func (sn *Snapshot) Object(f SnapshotFile) string {
	return SnapshotObject(sn.Repo, sn.RemovalNo, f.SHA256)
}

func readSnapshots(ctx context.Context, q querier, where string, args ...any) (out []Snapshot, err error) {
	err = each(ctx, q, func(rows *sql.Rows) error {
		var sn Snapshot
		var id, repo, pool []byte
		var files string
		if err := rows.Scan(&id, &repo, &pool, &sn.Kind, &sn.Epoch, &sn.EventNo, &sn.RemovalNo, &files, &sn.Created); err != nil {
			return err
		}
		var f snapshotFiles
		if err := json.Unmarshal([]byte(files), &f); err != nil {
			return err
		}
		sn.ID, sn.Repo, sn.Pool = format.RowID(id), format.RowID(repo), format.RowID(pool)
		sn.Files, sn.Tips, sn.Base = f.Files, f.Tips, f.Base
		out = append(out, sn)
		return nil
	}, `SELECT snapshot_id, repo_id, pool_id, kind, epoch, event_no, removal_no, files, created_at FROM snapshots `+where, args...)
	return out, err
}

// CopySnapshots lists the snapshots of a repository that have its present
// removal number, the newest first.
func (s *Store) CopySnapshots(ctx context.Context, repo format.RowID) ([]Snapshot, error) {
	return readSnapshots(ctx, s.db.Read, `WHERE repo_id=$1 AND kind='copy'
		AND removal_no=(SELECT removal_no FROM repos WHERE repo_id=$1) ORDER BY created_at DESC`, repo[:])
}

// SnapshotState is what decides whether a repository gets a new snapshot.
type SnapshotState struct {
	Shown, RemovalNo int64
	Mode             string
}

func (s *Store) SnapshotState(ctx context.Context, repo format.RowID) (st SnapshotState, err error) {
	err = s.db.Read.QueryRowContext(ctx, `SELECT event_shown, removal_no, mode FROM repos WHERE repo_id=$1`, repo[:]).
		Scan(&st.Shown, &st.RemovalNo, &st.Mode)
	return st, err
}

// SnapshotWanted tells whether something has moved since the last snapshot and
// enough time has passed or changesets have come. repacked is the time of the
// last full repack. moving: the home shall move, so what moved does not wait.
// wait: when to look again.
func (s *Store) SnapshotWanted(ctx context.Context, repo, pool format.RowID, repacked time.Time, moving bool) (now bool, wait time.Duration, err error) {
	all, err := s.CopySnapshots(ctx, repo)
	if err != nil {
		return false, 0, err
	}
	st, err := s.SnapshotState(ctx, repo)
	if err != nil {
		return false, 0, err
	}
	if len(all) == 0 {
		return true, snapshotAfter, nil
	}
	last := all[0]
	age := time.Since(time.UnixMicro(last.Created))
	switch {
	case repacked.After(time.UnixMicro(last.Created)):
		return true, snapshotAfter, nil
	case st.Shown <= last.EventNo:
		return false, snapshotAfter, nil
	case moving || age >= snapshotAfter:
		return true, snapshotAfter, nil
	}
	// shortcut: a look at the whole pool, only while something moved in the last
	// hour; an index on (pool_id, created_at) when that is too slow.
	var n int
	err = s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM changesets
		WHERE pool_id=$1 AND created_at>$2 LIMIT $3) x`, pool[:], last.Created, snapshotMany).Scan(&n)
	if n >= snapshotMany {
		return true, snapshotAfter, err
	}
	return false, min(snapshotLook, snapshotAfter-age), err
}

// AddSnapshot writes the row of a snapshot of a copy and keeps the newest two.
// It writes nothing, and says so, if a removal has begun since the copy was
// read: the files hold what it removes. server must still be the home, else
// ErrNotHome.
func (s *Store) AddSnapshot(ctx context.Context, sn Snapshot, server format.RowID, bytes int64) (added bool, err error) {
	b, err := json.Marshal(snapshotFiles{sn.Files, sn.Tips, sn.Base})
	if err != nil {
		return false, err
	}
	err = s.update(ctx, func(tx *sql.Tx) error {
		n, err := affected(ctx, tx, `INSERT INTO snapshots
			(snapshot_id, repo_id, pool_id, kind, epoch, event_no, removal_no, files, bytes, created_at)
			SELECT $1, repo_id, pool_id, 'copy', $2, $3, removal_no, $4, $5, $6 FROM repos
			WHERE repo_id=$7 AND removal_no=$8 AND mode<>'removing' AND EXISTS
			(SELECT 1 FROM homes h WHERE h.repo_id=repos.repo_id AND h.server_id=$9 AND h.epoch=$2)`,
			sn.ID[:], sn.Epoch, sn.EventNo, string(b), bytes, now(), sn.Repo[:], sn.RemovalNo, server[:])
		if added = n == 1; err != nil {
			return err
		}
		if !added {
			// A removal costs this snapshot only; another home is an error.
			var here int
			err := tx.QueryRowContext(ctx, `SELECT count(*) FROM homes WHERE repo_id=$1 AND server_id=$2 AND epoch=$3`,
				sn.Repo[:], server[:], sn.Epoch).Scan(&here)
			if err == nil && here == 0 {
				err = ErrNotHome
			}
			return err
		}
		old, err := readSnapshots(ctx, tx, `WHERE repo_id=$1 AND kind='copy' ORDER BY created_at DESC`, sn.Repo[:])
		if err != nil {
			return err
		}
		for _, o := range old[min(len(old), snapshotsKept):] {
			if _, err := tx.ExecContext(ctx, `DELETE FROM snapshots WHERE snapshot_id=$1`, o.ID[:]); err != nil {
				return err
			}
		}
		return nil
	})
	return added, err
}

// DropCopySnapshots forgets the snapshots of a repository: it left its pool,
// and they need its base.
func (s *Store) DropCopySnapshots(ctx context.Context, repo format.RowID) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM snapshots WHERE repo_id=$1 AND kind='copy'`, repo[:])
		return err
	})
}

// SnapshotWatch adds the job snapshot of a repository, if it is missing.
func (s *Store) SnapshotWatch(ctx context.Context, repo format.RowID) error {
	if s.bucket == nil {
		return nil
	}
	return s.update(ctx, func(tx *sql.Tx) error {
		return s.AddJob(ctx, tx, "snapshot/"+repo.String(), "snapshot", repo, struct{}{}, snapshotLook)
	})
}

// SnapshotDue makes that job due now, after a full repack.
func (s *Store) SnapshotDue(ctx context.Context, repo format.RowID) error {
	if s.bucket == nil {
		return nil
	}
	return s.update(ctx, func(tx *sql.Tx) error {
		return s.due(ctx, tx, "snapshot/"+repo.String(), "snapshot", repo, 0)
	})
}

// namedObjects are the names of the files of all snapshots of these
// repositories. A row of a base names files of the repository that built it.
func (s *Store) namedObjects(ctx context.Context) (map[string]bool, error) {
	all, err := readSnapshots(ctx, s.db.Read, ``)
	if err != nil {
		return nil, err
	}
	named := map[string]bool{}
	for _, sn := range all {
		for _, f := range sn.Files {
			named[sn.Object(f)] = true
		}
	}
	return named, nil
}

// SweepSnapshotFiles deletes what no row names below git/<repo>/ and is older
// than a day: a slower snapshot of a lost home may still send files, and one day
// is longer than any upload.
func (s *Store) SweepSnapshotFiles(ctx context.Context, repo format.RowID) error {
	return s.sweepGit(ctx, "git/"+repo.String()+"/", snapshotUpload)
}

func (s *Store) sweepSnapshots(ctx context.Context) error {
	return s.sweepGit(ctx, "git/", strayKept)
}

func (s *Store) sweepGit(ctx context.Context, prefix string, age time.Duration) error {
	// On disk git/ holds the copies themselves.
	if s.bucket == nil {
		return nil
	}
	var old []string
	if err := s.bucket.List(ctx, prefix, func(name string, _ int64, modified time.Time) error {
		if time.Since(modified) > age {
			old = append(old, name)
		}
		return nil
	}); err != nil {
		return err
	}
	// The rows second: a row that was written meanwhile keeps its file.
	named, err := s.namedObjects(ctx)
	if err != nil {
		return err
	}
	for _, name := range old {
		if !named[name] {
			if err := s.bucket.Delete(ctx, name, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// wipeWork is the payload of a job "wipe_git".
type wipeWork struct {
	Repos []format.RowID `json:"repos"` // those of the removal
	Base  []format.RowID `json:"base,omitempty"`
}

const wipeKind = "wipe_git"

// wipeGit deletes, with all versions that the bucket keeps, the files of these
// repositories that no row names and that may hold what a removal took out.
//
// The switch raised the removal number of each repository of the removal. What
// has the present number there was made from the new copies, and a snapshot
// puts its files before its row: they stay. The repository that built the base
// may be none of them; its number is as before, so all its unnamed files go.
func (s *Store) wipeGit(ctx context.Context, w wipeWork) error {
	if s.bucket == nil {
		return nil
	}
	repos := slices.Concat(w.Repos, w.Base)
	slices.SortFunc(repos, func(a, b format.RowID) int { return strings.Compare(a.String(), b.String()) })
	for _, repo := range slices.Compact(repos) {
		present := ""
		if slices.Contains(w.Repos, repo) {
			no, err := s.RemovalNo(ctx, repo)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				present = SnapshotObject(repo, no, "")
			}
		}
		if err := s.bucket.wipeBut(ctx, "git/"+repo.String()+"/", func() (func(string) bool, error) {
			named, err := s.namedObjects(ctx)
			return func(name string) bool { return named[name] || present != "" && strings.HasPrefix(name, present) }, err
		}); err != nil {
			return err
		}
	}
	return nil
}
