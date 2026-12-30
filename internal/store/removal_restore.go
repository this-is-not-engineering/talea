package store

// A database from before a removal brings the removed text back. The files in
// removals/, outside the database, run the removal again (removal.md,
// "Snapshots, backups and restore").

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func (s *Store) removalFiles(ctx context.Context) (out []RemovalRecord, err error) {
	var names []string
	if err := s.objects().List(ctx, "removals/", func(name string, _ int64, _ time.Time) error {
		if strings.HasSuffix(name, ".json") {
			names = append(names, name)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, name := range names {
		b, err := s.readObject(ctx, name)
		if err != nil {
			return nil, err
		}
		var f RemovalRecord
		if err := json.Unmarshal(b, &f); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", format.ErrDamaged, path.Base(name), err)
		}
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b RemovalRecord) int { return cmp.Compare(a.StartedAt, b.StartedAt) })
	return out, nil
}

// RemovalRestore runs at the start of the server, before it answers a request.
func (s *Store) RemovalRestore(ctx context.Context) error {
	files, err := s.removalFiles(ctx)
	if err != nil {
		return err
	}
	for _, f := range files {
		r, err := readRemoval(ctx, s.db.Read, f.RemovalID)
		switch {
		case errors.Is(err, access.ErrNotFound):
		case err != nil:
			return err
		case r.state == "blocked" || r.state == "running" && (r.phase == "scan" || r.phase == "ready" || r.phase == "rewrite"):
		default:
			continue // it goes on by itself, or has ended
		}
		slog.WarnContext(ctx, "the database is from before a removal: it runs again", "removal_id", f.RemovalID.String())
		if err := s.restore(ctx, &f); err != nil {
			return fmt.Errorf("run the removal %s again: %w", f.RemovalID, err)
		}
	}
	return nil
}

func (s *Store) restore(ctx context.Context, f *RemovalRecord) error {
	pool := f.Pool
	var one int
	err := s.db.Read.QueryRowContext(ctx, `SELECT 1 FROM pools WHERE pool_id=$1`, pool[:]).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		// The backup is older than a split: the repositories are in another pool.
		for _, repo := range f.Repositories {
			if pool, err = poolOf(ctx, s.db.Read, repo); !errors.Is(err, access.ErrNotFound) {
				break
			}
		}
		if errors.Is(err, access.ErrNotFound) {
			return nil // nothing of it is in the backup
		}
	}
	if err != nil {
		return err
	}
	key, err := restoreKey(ctx, s.db.Read, pool)
	if err != nil {
		return err
	}
	req := &request{}
	for _, p := range f.Restore {
		p.Key = key[:]
		req.Prints = append(req.Prints, p)
	}
	for _, p := range f.Paths {
		p.Key = key[:]
		req.Restored = append(req.Restored, p)
	}
	targets, contents, err := s.restoreTargets(ctx, pool, f)
	if err != nil {
		return err
	}
	stored, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return s.removalTx(ctx, func(tx *sql.Tx) error {
		if err := s.holdPool(ctx, tx, pool); err != nil {
			return err
		}
		do := func(stmt string, args ...any) error {
			_, err := tx.ExecContext(ctx, stmt, args...)
			return err
		}
		var scope []byte
		if f.Repo != nil {
			scope = f.Repo[:]
		}
		whole := 0
		if f.WholeRepo {
			whole = 1
		}
		// The rows of the file stand in place of older ones.
		for _, table := range []string{"removal_targets", "removal_prints", "removal_rewrites"} {
			if err := do(`DELETE FROM `+table+` WHERE removal_id=$1`, f.RemovalID[:]); err != nil {
				return err
			}
		}
		if err := do(`INSERT INTO removals (removal_id, case_id, pool_id, repo_id, state, phase, whole_repo, request, reason,
			created_by, created_at, started_at) VALUES ($1,$2,$3,$4,'running','scan',$5,$6,$7,$8,$9,$10)
			ON CONFLICT (removal_id) DO UPDATE SET pool_id=excluded.pool_id, state='running', phase='scan', position=NULL,
			plan_id=NULL, request=excluded.request, started_at=excluded.started_at`, f.RemovalID[:], f.CaseID[:], pool[:], scope,
			whole, stored, f.Reason, f.CreatedBy[:], f.CreatedAt, f.StartedAt); err != nil {
			return err
		}
		for _, c := range contents {
			if _, err := s.insertContent(ctx, tx, pool, c); err != nil {
				return err
			}
		}
		for _, t := range targets {
			if err := insertTarget(ctx, tx, f.RemovalID, pool, t.kind, t.id); err != nil {
				return err
			}
			if err := do(`UPDATE removal_targets SET replacement=$1 WHERE removal_id=$2 AND pool_id=$3 AND kind=$4 AND target_id=$5`,
				t.replacement, f.RemovalID[:], pool[:], t.kind, t.id[:]); err != nil {
				return err
			}
		}
		for _, p := range f.Prints {
			id := newRowID()
			if err := do(`INSERT INTO removal_prints (print_id, removal_id, pool_id, repo_id, key, length, roll, mac)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, id[:], f.RemovalID[:], pool[:], p.Repo, p.Key, p.Len, rollBytes(p.Roll), p.Mac); err != nil {
				return err
			}
		}
		var repos []format.RowID
		for _, repo := range f.Repositories {
			var in []byte
			err := tx.QueryRowContext(ctx, `SELECT pool_id FROM repos WHERE repo_id=$1`, repo[:]).Scan(&in)
			if errors.Is(err, sql.ErrNoRows) || err == nil && !bytes.Equal(in, pool[:]) {
				continue
			}
			if err != nil {
				return err
			}
			repos = append(repos, repo)
		}
		if err := do(`DELETE FROM removal_repos WHERE removal_id=$1`, f.RemovalID[:]); err != nil {
			return err
		}
		if _, err := s.closeRepos(ctx, tx, &f.CreatedBy, f.RemovalID, repos); err != nil {
			return err
		}
		// A job of the earlier run may wait.
		if err := do(`DELETE FROM jobs WHERE job_key IN ($1,$2)`, "removal_scan "+f.RemovalID.String(),
			"removal_run "+f.RemovalID.String()); err != nil {
			return err
		}
		return s.addRemovalJob(ctx, tx, "removal_scan", f.RemovalID, 0)
	})
}

// restoreTargets makes the new values of the file again from what the backup
// has, so that the commits get the same git ids.
func (s *Store) restoreTargets(ctx context.Context, pool format.RowID, f *RemovalRecord) (out []removalTarget, contents []*Content, err error) {
	edited := func(old []byte, edits []edit) []byte {
		at := 0
		for _, e := range edits {
			if e.At < at || e.Len < 0 || e.At+e.Len > len(old) {
				return nil // other bytes than the file was made from
			}
			at = e.At + e.Len
		}
		return apply(old, edits)
	}
	for _, t := range f.Targets {
		x := removalTarget{kind: t.Kind, id: format.ID(t.ID)}
		edits, has := f.Edits[x.id.String()]
		var old []byte
		switch t.Kind {
		case "name":
			x.replacement = t.Replacement
		case "content":
			old, err = s.contentBytes(ctx, pool, x.id)
		case "tail":
			old, err = s.readText(ctx, "changeset", `SELECT tail FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, pool, x.id)
		case "tag":
			old, err = s.readText(ctx, "tag", `SELECT tail FROM tags WHERE pool_id=$1 AND tag_id=$2`, pool, x.id)
		}
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, access.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			err, old = nil, nil // made after the backup, or gone
		}
		if err != nil {
			return nil, nil, err
		}
		if old != nil && has {
			if b := edited(old, edits); b != nil {
				x.replacement = b
				if t.Kind == "content" {
					c, err := s.writeFile(ctx, pool, bytes.NewReader(b), int64(len(b)), nil)
					if err != nil {
						return nil, nil, disk(err)
					}
					contents, x.replacement = append(contents, c), c.ID[:]
				}
			}
		}
		out = append(out, x)
	}
	return out, contents, nil
}
