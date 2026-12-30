package store

// The split of a pool (storage.md, "Splitting a pool"): a repository that
// changes its visibility moves to a pool of its own, in batches.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// splitBatch is how many changesets one transaction copies; a test lowers it.
var splitBatch = 500

// splitWait is how long the split stays away while a removal runs.
const splitWait = time.Minute

func splitKey(repo format.RowID) string { return "split_pool/" + repo.String() }

// splitWork is the payload of a job "split_pool".
type splitWork struct {
	Pool     format.RowID `json:"pool"` // the new one; zero: not made yet
	To       string       `json:"to"`   // the visibility
	By       format.RowID `json:"by"`
	Removals int          `json:"removals"` // of the old pool, when the new one was made
}

// poolRemovals says how many removals the old pool has had that concern repo,
// and whether one of them is still open. A cancelled one counts: the run that
// threw the new pool away for it may have failed after its files went.
func poolRemovals(ctx context.Context, q querier, pool, repo format.RowID) (all int, open bool, err error) {
	var n int
	err = q.QueryRowContext(ctx, `SELECT count(*), count(CASE WHEN state IN ('blocked','running') THEN 1 END)
		FROM removals WHERE pool_id=$1 AND (repo_id IS NULL OR repo_id=$2)`, pool[:], repo[:]).Scan(&all, &n)
	return all, n > 0, err
}

// setVisibility is the part of repo_set that changes who may see r. It moves no
// data: a repository that shares its pool gets a job for that.
func (s *Store) setVisibility(ctx context.Context, tx *sql.Tx, c *access.Caller, r *repoRow, to string, confirm []string) (split bool, err error) {
	repo := r.Access.ID
	if to != "private" && to != "public" {
		return false, fmt.Errorf("%w: visibility is private or public", format.ErrInvalid)
	}
	if err := underRemoval(ctx, tx, repo); err != nil {
		return false, err
	}
	_, removing, err := poolRemovals(ctx, tx, r.Pool, repo)
	if err != nil {
		return false, err
	}
	var splitting int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE job_key=$1`, splitKey(repo)).Scan(&splitting); err != nil {
		return false, err
	}
	switch {
	case removing:
		return false, fmt.Errorf("%w: a removal is running", db.ErrUnavailable)
	case splitting > 0:
		return false, fmt.Errorf("%w: the pool of the repository is being split: try again", db.ErrUnavailable)
	case to == r.Access.Visibility:
		return false, nil
	}
	// Else one reader of a private repository could fork it and publish the fork.
	if to == "public" && r.Access.ForkedFrom != nil {
		source, err := findRepo(ctx, tx, r.Access.ForkedFrom.String())
		if err != nil && !errors.Is(err, access.ErrNotFound) {
			return false, err
		}
		if err != nil || source.Access.Visibility != "public" || source.Mode == "deleted" || source.Mode == "purging" {
			if err := access.Require(ctx, tx, c, access.Ask{Right: "server_admin"}, &r.Access, r.Name); err != nil {
				return false, err
			}
		}
	}
	forks := []string{}
	if err := each(ctx, tx, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			forks = append(forks, format.RowID(id).String())
		}
		return err
	}, `SELECT repo_id FROM repos WHERE pool_id=$1 AND repo_id<>$2 ORDER BY repo_id`, r.Pool[:], repo[:]); err != nil {
		return false, err
	}
	shared := len(forks) > 0
	if confirmed := slices.Sorted(slices.Values(confirm)); shared && !slices.Equal(confirmed, forks) {
		return false, &MoveError{Code: access.ErrConflict, Details: map[string]any{"forks": forks},
			Message: "the repository shares its objects with these repositories: send their ids as confirm_forks"}
	}
	// To private the row changes at once, so that the repository does not stay
	// public during the split. To public the split comes first.
	if to == "private" || !shared {
		if err := s.changeVisibility(ctx, tx, repo, c.Principal, r.Access.Visibility, to); err != nil {
			return false, err
		}
	}
	if !shared {
		return false, nil
	}
	return true, s.AddJob(ctx, tx, splitKey(repo), "split_pool", repo, splitWork{To: to, By: c.Principal}, 0)
}

func (s *Store) changeVisibility(ctx context.Context, tx *sql.Tx, repo, by format.RowID, from, to string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE repos SET visibility=$2 WHERE repo_id=$1`, repo[:], to); err != nil {
		return err
	}
	_, err := s.AppendEvent(ctx, tx, repo, "repo", nil, &by, map[string]any{"change": "visibility", "from": from, "to": to})
	return err
}

// splitter is one run of the job.
type splitter struct {
	s        *Store
	j        *Job
	w        splitWork
	repo     format.RowID
	from, to format.RowID // the pools

	// In a bucket no request is sent inside a transaction: what one finds it
	// needs waits here, the transaction is undone, and it runs again.
	before []func(context.Context) error
	copied map[string]bool // file names that the new pool has
	wiped  bool            // nothing of the new pool is left in the bucket
}

var errRequestsFirst = errors.New("requests first")

func (p *splitter) unpack() error { return json.Unmarshal(p.j.Payload, &p.w) }

// splitPool is the job "split_pool". Every step can run again.
func (s *Store) splitPool(ctx context.Context, j *Job) (time.Duration, error) {
	p := &splitter{s: s, j: j, repo: j.Repo}
	if err := p.unpack(); err != nil {
		return 0, err
	}
	if done, wait, err := p.begin(ctx); done || wait > 0 || err != nil {
		if done {
			return Once, err
		}
		return wait, err
	}
	for more := true; more; {
		var removal bool
		err := p.tx(ctx, func(tx *sql.Tx) (err error) {
			if removal, err = p.removal(ctx, tx); err != nil || removal {
				return err
			}
			if err := s.db.LockPool(ctx, tx, p.from); err != nil {
				return err
			}
			more, err = p.copy(ctx, tx, splitBatch)
			return err
		})
		if err != nil {
			return 0, err
		}
		if removal {
			return splitWait, nil
		}
		fault.Point("split.batch")
	}
	fault.Point("split.before_switch")
	removal, err := p.end(ctx)
	if err != nil {
		return 0, err
	}
	if removal {
		return splitWait, nil
	}
	s.Wake(p.repo)
	return Once, nil
}

// tx runs f in a transaction of this job, under its lease.
func (p *splitter) tx(ctx context.Context, f func(tx *sql.Tx) error) error {
	for {
		err := p.j.hold(func(lease int64) error {
			return p.s.update(ctx, func(tx *sql.Tx) error {
				p.before = nil
				if err := leased(ctx, tx, `UPDATE jobs SET lease_until=$2 WHERE job_key=$1 AND lease_until=$2`, p.j.Key, lease); err != nil {
					return err
				}
				if err := f(tx); err != nil {
					return err
				}
				if len(p.before) > 0 {
					return errRequestsFirst
				}
				return nil
			})
		})
		if !errors.Is(err, errRequestsFirst) {
			return err
		}
		for _, request := range p.before {
			if err := request(ctx); err != nil {
				return err
			}
		}
	}
}

// begin makes the new pool and keeps its id in the payload.
func (p *splitter) begin(ctx context.Context) (done bool, wait time.Duration, err error) {
	var w splitWork // p.w follows the commit: the closure can run again
	err = p.tx(ctx, func(tx *sql.Tx) error {
		done, wait, w = false, 0, p.w
		var from []byte
		var mode string
		switch err := tx.QueryRowContext(ctx, `SELECT pool_id, mode FROM repos WHERE repo_id=$1`, p.repo[:]).Scan(&from, &mode); {
		case errors.Is(err, sql.ErrNoRows):
			done = true
			return nil
		case err != nil:
			return err
		}
		p.from = format.RowID(from)
		if p.from == w.Pool {
			done = true
			return nil
		}
		// With a new pool already there, the next step looks for removals and
		// takes the pool away.
		if p.to = w.Pool; p.to != (format.RowID{}) {
			return nil
		}
		all, open, err := poolRemovals(ctx, tx, p.from, p.repo)
		if err != nil {
			return err
		}
		if open {
			wait = splitWait
			return nil
		}
		w.Pool, w.Removals = newRowID(), all
		if _, err := tx.ExecContext(ctx, `INSERT INTO pools (pool_id, split_from, salt_key, created_at)
			SELECT $1, pool_id, salt_key, $3 FROM pools WHERE pool_id=$2`, w.Pool[:], p.from[:], now()); err != nil {
			return err
		}
		return p.keep(ctx, tx, w)
	})
	if err == nil && !done && wait == 0 {
		p.w, p.to = w, w.Pool
	}
	return done, wait, err
}

func (p *splitter) keep(ctx context.Context, tx *sql.Tx, w splitWork) error {
	b, err := json.Marshal(w)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE jobs SET payload=$2 WHERE job_key=$1`, p.j.Key, string(b))
	return err
}

// removal looks for a removal that began since the new pool was made. Then the
// new pool goes, so that it keeps no copy of what is removed.
func (p *splitter) removal(ctx context.Context, tx *sql.Tx) (bool, error) {
	all, open, err := poolRemovals(ctx, tx, p.from, p.repo)
	if err != nil || !open && all == p.w.Removals {
		return false, err
	}
	// A removal of the new pool may run: its targets name what goes here.
	for _, del := range []string{
		`DELETE FROM removal_targets WHERE pool_id=$1`,
		`DELETE FROM changeset_parents WHERE pool_id=$1`,
		`DELETE FROM changesets WHERE pool_id=$1`,
		`DELETE FROM trees WHERE pool_id=$1`,
		`DELETE FROM git_trees WHERE pool_id=$1`,
		`DELETE FROM contents WHERE pool_id=$1`,
		`DELETE FROM erased WHERE pool_id=$1`,
		`DELETE FROM pools WHERE pool_id=$1`,
	} {
		if _, err := tx.ExecContext(ctx, del, p.to[:]); err != nil {
			return false, err
		}
	}
	if p.s.bucket == nil {
		if err := os.RemoveAll(filepath.Join(p.s.dir, "contents", p.to.String())); err != nil {
			return false, disk(err)
		}
	} else if !p.wiped {
		p.before = append(p.before, func(ctx context.Context) error {
			if err := p.s.bucket.wipe(ctx, "contents/"+p.to.String()+"/"); err != nil {
				return err
			}
			p.wiped, p.copied = true, nil
			return p.s.cache.dropPool(p.to)
		})
	}
	p.w.Pool = format.RowID{}
	return true, p.keep(ctx, tx, p.w)
}

// gitTrees copies the git trees that are kept as they were received, for these
// directories. Those of the whole pool would take names of a fork along.
func (p *splitter) gitTrees(ctx context.Context, tx *sql.Tx, trees []format.ID) error {
	for _, id := range trees {
		n, err := p.s.tree(ctx, p.from, id)
		if err != nil {
			return err
		}
		if n.Received == nil {
			continue
		}
		if err := p.gitTree(ctx, tx, *n.Received, n.Entries); err != nil {
			return err
		}
	}
	return nil
}

// gitTree copies one, and those of the directories without a file that it
// names: they are no entries of the node and have no row in trees.
func (p *splitter) gitTree(ctx context.Context, tx *sql.Tx, git format.GitID, entries []format.Entry) error {
	n, err := affected(ctx, tx, `INSERT INTO git_trees (pool_id, git_id, data)
		SELECT $2, git_id, data FROM git_trees WHERE pool_id=$1 AND git_id=$3 ON CONFLICT (pool_id, git_id) DO NOTHING`,
		p.from[:], p.to[:], git[:])
	if err != nil || n == 0 { // none is kept, or it went with what it names
		return err
	}
	var data []byte
	if err := tx.QueryRowContext(ctx, `SELECT data FROM git_trees WHERE pool_id=$1 AND git_id=$2`,
		p.to[:], git[:]).Scan(&data); err != nil {
		return err
	}
	named, err := format.ParseTree(data)
	if err != nil {
		return err
	}
	for _, e := range named {
		if e.Mode != format.ModeDir || slices.ContainsFunc(entries, func(o format.Entry) bool { return bytes.Equal(o.Name, e.Name) }) {
			continue
		}
		if err := p.gitTree(ctx, tx, e.Git, nil); err != nil {
			return err
		}
	}
	return nil
}

// missing are the changesets that the repository reaches or has as a draft and
// that the new pool lacks, parents first.
// shortcut: each batch looks at the whole pool; keep a cursor on generation when
// that is too slow.
const missingSQL = `WITH RECURSIVE d(id) AS (
  SELECT changeset_id FROM drafts WHERE repo_id=$1
  UNION SELECT p.parent_id FROM d
    CROSS JOIN changesets x CROSS JOIN changeset_parents p
    WHERE x.pool_id=$2 AND x.changeset_id=d.id AND p.pool_id=$2 AND p.changeset_id=d.id AND NOT EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=$1 AND h.chain_id=x.chain_id AND h.depth>=x.depth))
SELECT c.changeset_id FROM changesets c WHERE c.pool_id=$2
  AND (EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=$1 AND h.chain_id=c.chain_id AND h.depth>=c.depth)
    OR c.changeset_id IN (SELECT id FROM d))
  AND NOT EXISTS (SELECT 1 FROM changesets n WHERE n.pool_id=$3 AND n.changeset_id=c.changeset_id)
ORDER BY c.generation LIMIT $4`

// copy copies at most batch changesets, and with the last of them the contents
// that only an upload or a pointer names. more: there is more to do.
func (p *splitter) copy(ctx context.Context, tx *sql.Tx, batch int) (more bool, err error) {
	ids, err := column(ctx, tx, missingSQL, p.repo[:], p.from[:], p.to[:], batch)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		if err := p.changeset(ctx, tx, id); err != nil {
			return false, fmt.Errorf("changeset %s: %w", id, err)
		}
	}
	if len(ids) == batch {
		return true, nil
	}
	return false, p.contents(ctx, tx, `SELECT content_id FROM uploads WHERE repo_id=$3
		UNION SELECT oid FROM lfs_objects WHERE repo_id=$3`, p.repo[:])
}

// contents copies the contents that the query selects ($1 old pool, $2 new one,
// $3 arg). Files come before rows: a link keeps the time of the old file, and
// the sweep deletes an old file without a row.
func (p *splitter) contents(ctx context.Context, tx *sql.Tx, selected string, arg []byte) error {
	where := ` FROM contents WHERE pool_id=$1 AND content_id IN (` + selected + `)
		AND content_id NOT IN (SELECT content_id FROM contents WHERE pool_id=$2)`
	type file struct {
		id   []byte
		name string
	}
	var files []file
	if err := each(ctx, tx, func(rows *sql.Rows) error {
		var f file
		err := rows.Scan(&f.id, &f.name)
		files = append(files, f)
		return err
	}, `SELECT content_id, file_name`+where, p.from[:], p.to[:], arg); err != nil {
		return err
	}
	dirs := map[string]bool{}
	for _, f := range files {
		name := f.name
		if p.s.bucket != nil {
			if !p.copied[name] {
				p.before = append(p.before, func(ctx context.Context) error {
					from, to := &Content{pool: p.from, name: name}, &Content{pool: p.to, name: name}
					if err := p.s.bucket.copy(ctx, from.object(), to.object()); err != nil {
						return err
					}
					if p.copied == nil {
						p.copied = map[string]bool{}
					}
					p.copied[name] = true
					return nil
				})
			}
			continue
		}
		old, path := p.s.contentPath(&Content{pool: p.from, name: name}), p.s.contentPath(&Content{pool: p.to, name: name})
		t := time.Now()
		if err := errors.Join(os.Chtimes(old, t, t), p.s.mkdir(filepath.Dir(path))); err != nil {
			return disk(err)
		}
		if err := os.Link(old, path); err != nil && !errors.Is(err, fs.ErrExist) {
			return disk(err)
		}
		dirs[filepath.Dir(path)] = true
	}
	for dir := range dirs {
		if err := syncDir(dir); err != nil {
			return disk(err)
		}
	}
	// Rows only for the files that are linked: under READ COMMITTED a second
	// look also sees what was committed meanwhile.
	for _, f := range files {
		n, err := affected(ctx, tx, `INSERT INTO contents (pool_id, content_id, git_id, size, file_name, stored_size, created_at)
			SELECT $2, content_id, git_id, size, file_name, stored_size, created_at FROM contents
			WHERE pool_id=$1 AND content_id=$3 AND file_name=$4`, p.from[:], p.to[:], f.id, f.name)
		if err != nil {
			return err
		}
		if n == 0 { // it went meanwhile
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO lfs_pointers (pool_id, content_id, oid, size)
			SELECT $2, content_id, oid, size FROM lfs_pointers WHERE pool_id=$1 AND content_id=$3`,
			p.from[:], p.to[:], f.id); err != nil {
			return err
		}
	}
	return nil
}

// changeset copies one changeset whose parents are in the new pool, and what it
// names. Its chain gets a number of its own until the switch, because a move
// may renumber the chains of the old pool meanwhile.
func (p *splitter) changeset(ctx context.Context, tx *sql.Tx, id format.ID) error {
	if err := p.contents(ctx, tx, `SELECT content_id FROM changeset_files
		WHERE pool_id=$1 AND changeset_id=$3 AND content_id IS NOT NULL`, id[:]); err != nil {
		return err
	}
	const trees = `WITH RECURSIVE t(id) AS (
		SELECT tree_id FROM changeset_trees WHERE pool_id=$1 AND changeset_id=$3
		UNION SELECT tree_id FROM changesets WHERE pool_id=$1 AND changeset_id=$3
		UNION SELECT x.base_id FROM trees x JOIN t ON x.tree_id=t.id WHERE x.pool_id=$1 AND x.base_id IS NOT NULL)
		INSERT INTO trees (pool_id, tree_id, git_id, base_id, base_depth, data)
		SELECT $2, tree_id, git_id, base_id, base_depth, data FROM trees
		WHERE pool_id=$1 AND tree_id IN (SELECT id FROM t) ON CONFLICT (pool_id, tree_id) DO NOTHING
		RETURNING tree_id`
	made, err := column(ctx, tx, trees, p.from[:], p.to[:], id[:])
	if err != nil {
		return err
	}
	if err := p.gitTrees(ctx, tx, made); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO changesets
		(pool_id, changeset_id, tail, git_tree_fix, git_id, tree_id, generation, chain_id, depth, committed_at, created_at)
		SELECT $2, changeset_id, tail, git_tree_fix, git_id, tree_id, generation, $4, depth, committed_at, created_at
		FROM changesets WHERE pool_id=$1 AND changeset_id=$3 ON CONFLICT (pool_id, changeset_id) DO NOTHING`,
		p.from[:], p.to[:], id[:], -1-rand.Int64()); err != nil {
		return err
	}
	for _, stmt := range []string{
		`INSERT INTO changeset_parents (pool_id, changeset_id, position, parent_id)
			SELECT $2, changeset_id, position, parent_id FROM changeset_parents WHERE pool_id=$1 AND changeset_id=$3`,
		`INSERT INTO changeset_files (pool_id, changeset_id, path, mode, content_id, submodule_id)
			SELECT $2, changeset_id, path, mode, content_id, submodule_id FROM changeset_files WHERE pool_id=$1 AND changeset_id=$3`,
		`INSERT INTO changeset_trees (pool_id, changeset_id, tree_id)
			SELECT $2, changeset_id, tree_id FROM changeset_trees WHERE pool_id=$1 AND changeset_id=$3`,
		`INSERT INTO origins (pool_id, changeset_id, repo_id, principal_id, token_id, acting_for, launched_by, via, created_at)
			SELECT $2, changeset_id, repo_id, principal_id, token_id, acting_for, launched_by, via, created_at
			FROM origins WHERE pool_id=$1 AND changeset_id=$3`,
		`INSERT INTO erased (pool_id, object_id, removal_id, record, tail_salt, changes_salt, git_tree_salt, signed_tail_salt)
			SELECT $2, object_id, removal_id, record, tail_salt, changes_salt, git_tree_salt, signed_tail_salt FROM erased
			WHERE pool_id=$1 AND object_id IN (SELECT $3
			  UNION SELECT tree_id FROM changeset_trees WHERE pool_id=$1 AND changeset_id=$3
			  UNION SELECT content_id FROM changeset_files WHERE pool_id=$1 AND changeset_id=$3)
			ON CONFLICT (pool_id, object_id) DO NOTHING`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, p.from[:], p.to[:], id[:]); err != nil {
			return fmt.Errorf("%.40s: %w", stmt, err)
		}
	}
	return nil
}

// tags copies the annotated tags that the refs and the history of the
// repository name, and those they point to. One that only a fork has stays.
func (p *splitter) tags(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `WITH RECURSIVE t(id) AS (
		SELECT tag_id FROM refs WHERE repo_id=$3
		UNION SELECT new_tag_id FROM ref_moves WHERE repo_id=$3
		UNION SELECT g.target_tag_id FROM t CROSS JOIN tags g WHERE g.pool_id=$1 AND g.tag_id=t.id)
		INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, target_tag_id, tail, created_at)
		SELECT $2, tag_id, git_id, changeset_id, target_tag_id, tail, created_at FROM tags
		WHERE pool_id=$1 AND tag_id IN (SELECT id FROM t)
		  AND changeset_id IN (SELECT changeset_id FROM changesets WHERE pool_id=$2)
		ON CONFLICT (pool_id, tag_id) DO NOTHING`, p.from[:], p.to[:], p.repo[:]); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO erased (pool_id, object_id, removal_id, record, tail_salt, changes_salt, git_tree_salt, signed_tail_salt)
		SELECT $2, object_id, removal_id, record, tail_salt, changes_salt, git_tree_salt, signed_tail_salt FROM erased
		WHERE pool_id=$1 AND object_id IN (SELECT tag_id FROM tags WHERE pool_id=$2)
		ON CONFLICT (pool_id, object_id) DO NOTHING`, p.from[:], p.to[:])
	return err
}

// end is the last transaction: what is new, the block list, the switch.
func (p *splitter) end(ctx context.Context) (removal bool, err error) {
	s, repo := p.s, p.repo
	err = p.tx(ctx, func(tx *sql.Tx) (err error) {
		if s.db.Postgres() {
			// Moves wait for the pool, creates for the repository.
			for _, lock := range []struct {
				stmt string
				id   format.RowID
			}{{`SELECT 1 FROM pools WHERE pool_id=$1 FOR NO KEY UPDATE`, p.from}, {`SELECT 1 FROM repos WHERE repo_id=$1 FOR UPDATE`, repo}} {
				if _, err := tx.ExecContext(ctx, lock.stmt, lock.id[:]); err != nil {
					return err
				}
			}
		}
		if removal, err = p.removal(ctx, tx); err != nil || removal {
			return err
		}
		for more := true; more; {
			if more, err = p.copy(ctx, tx, splitBatch); err != nil {
				return err
			}
		}
		if err := p.tags(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE changesets SET chain_id=(SELECT o.chain_id FROM changesets o
			WHERE o.pool_id=$2 AND o.changeset_id=changesets.changeset_id) WHERE pool_id=$1
			AND changeset_id IN (SELECT changeset_id FROM changesets WHERE pool_id=$2)`, p.to[:], p.from[:]); err != nil {
			return err
		}
		if err := p.blockList(ctx, tx); err != nil {
			return err
		}
		w := collectWork{Pool: p.from}
		if w.Changesets, err = column(ctx, tx, `SELECT changeset_id FROM refs WHERE repo_id=$1
			UNION SELECT changeset_id FROM drafts WHERE repo_id=$1`, repo[:]); err != nil {
			return err
		}
		if w.Contents, err = column(ctx, tx, `SELECT content_id FROM uploads WHERE repo_id=$1
			UNION SELECT oid FROM lfs_objects WHERE repo_id=$1`, repo[:]); err != nil {
			return err
		}
		// A changeset that expired here lives on only in a fork: its rows would
		// stop the switch.
		for _, table := range []string{"rewrites", "change_versions", "checks"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE repo_id=$1 AND changeset_id NOT IN
				(SELECT changeset_id FROM changesets WHERE pool_id=$2)`, repo[:], p.to[:]); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE repos SET pool_id=$2 WHERE repo_id=$1`, repo[:], p.to[:]); err != nil {
			return err
		}
		if err := s.AddJob(ctx, tx, "collect/"+newRowID().String(), "collect", format.RowID{}, w, 0); err != nil {
			return err
		}
		if err := p.leftOver(ctx, tx); err != nil {
			return err
		}
		if err := s.AddJob(ctx, tx, "unborrow/"+repo.String(), "unborrow", repo, struct{}{}, 0); err != nil {
			return err
		}
		var visibility string
		if err := tx.QueryRowContext(ctx, `SELECT visibility FROM repos WHERE repo_id=$1`, repo[:]).Scan(&visibility); err != nil {
			return err
		}
		if p.w.To == "public" && visibility != "public" {
			return s.changeVisibility(ctx, tx, repo, p.w.By, visibility, "public")
		}
		return nil
	})
	return removal, err
}

// leftOver collects, in the new pool, what left the old one after its batch: a
// draft, an upload or an LFS object can expire meanwhile.
func (p *splitter) leftOver(ctx context.Context, tx *sql.Tx) (err error) {
	w := collectWork{Pool: p.to}
	// These kept the chain number that only a copy has.
	if w.Changesets, err = column(ctx, tx, `SELECT changeset_id FROM changesets WHERE pool_id=$1 AND chain_id<0`, p.to[:]); err != nil {
		return err
	}
	if w.Contents, err = column(ctx, tx, `SELECT content_id FROM contents c WHERE pool_id=$1
		AND NOT EXISTS (SELECT 1 FROM changeset_files f WHERE f.pool_id=$1 AND f.content_id=c.content_id)
		AND NOT EXISTS (SELECT 1 FROM uploads u WHERE u.pool_id=$1 AND u.content_id=c.content_id)
		AND NOT EXISTS (SELECT 1 FROM lfs_objects l WHERE l.pool_id=$1 AND l.oid=c.content_id)`, p.to[:]); err != nil {
		return err
	}
	if len(w.Changesets) == 0 && len(w.Contents) == 0 {
		return nil
	}
	return p.s.AddJob(ctx, tx, "collect/"+newRowID().String(), "collect", format.RowID{}, w, 0)
}

// blockList takes what was removed from the old pool along, so that a removed
// secret cannot come back through the new one.
func (p *splitter) blockList(ctx context.Context, tx *sql.Tx) error {
	for _, stmt := range []string{
		`INSERT INTO removal_targets (removal_id, kind, target_id, pool_id, replacement)
			SELECT removal_id, kind, target_id, $2, replacement FROM removal_targets WHERE pool_id=$1`,
		`INSERT INTO retired_git_ids (pool_id, git_id, kind, native_id, removal_id)
			SELECT $2, git_id, kind, native_id, removal_id FROM retired_git_ids WHERE pool_id=$1`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, p.from[:], p.to[:]); err != nil {
			return err
		}
	}
	// Each print has an id of its own.
	var prints [][]byte
	if err := each(ctx, tx, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		prints = append(prints, id)
		return err
	}, `SELECT print_id FROM removal_prints WHERE pool_id=$1`, p.from[:]); err != nil {
		return err
	}
	for _, old := range prints {
		id := newRowID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO removal_prints (print_id, removal_id, pool_id, repo_id, key, length, roll, mac)
			SELECT $2, removal_id, $3, repo_id, key, length, roll, mac FROM removal_prints WHERE print_id=$1`, old, id[:], p.to[:]); err != nil {
			return err
		}
	}
	return nil
}
