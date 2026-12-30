package store

// The purge: what was removed leaves the rows, the files and the texts.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// ErrSplitting says that the purge must wait for a split of the pool.
var ErrSplitting = fmt.Errorf("%w: a split of the pool has to clean up first", db.ErrUnavailable)

// textColumn is a column with words from callers.
type textColumn struct {
	table, column string
	key           string // the primary key, by which a row is written back
	scope         string // which rows belong to the removal; $1 is its id
	json          bool
	whole         bool // a part of a key: the whole value is exchanged
}

const (
	ofRepos = `repo_id IN (SELECT repo_id FROM removal_repos WHERE removal_id=$1)`
	orNone  = `(repo_id IS NULL OR ` + ofRepos + `)`
	ofPool  = `pool_id=(SELECT pool_id FROM removals WHERE removal_id=$1)`
	ofAll   = `EXISTS (SELECT 1 FROM removals WHERE removal_id=$1)` // accounts have no repository
)

// The two tables of removal.md, "Text columns". A test reads the schema and
// fails when a TEXT column is in neither and not in noFreeText.
var exchangedColumns = []textColumn{
	{table: "access_changes", column: "input", key: "change_id", scope: orNone, json: true},
	{table: "changes", column: "label", key: "repo_id, change_id", scope: ofRepos, whole: true},
	{table: "changes", column: "target", key: "repo_id, change_id", scope: ofRepos, whole: true},
	{table: "checks", column: "output", key: "repo_id, changeset_id, name", scope: ofRepos},
	{table: "events", column: "data", key: "repo_id, event_no", scope: ofRepos, json: true},
	{table: "follows", column: "problem", key: "repo_id", scope: ofRepos, json: true},
	{table: "follows", column: "skipped", key: "repo_id", scope: ofRepos, json: true},
	{table: "imports", column: "progress", key: "repo_id", scope: ofRepos, json: true},
	{table: "imports", column: "report", key: "repo_id", scope: ofRepos, json: true},
	{table: "jobs", column: "last_error", key: "job_key", scope: orNone},
	{table: "jobs", column: "payload", key: "job_key", scope: orNone, json: true},
	{table: "landed", column: "ref", key: "repo_id, ref, source_id", scope: ofRepos, whole: true},
	{table: "origins", column: "acting_for", key: "pool_id, changeset_id, repo_id", scope: ofPool},
	{table: "principals", column: "display", key: "principal_id", scope: ofAll},
	{table: "ref_moves", column: "acting_for", key: "repo_id, move_no", scope: ofRepos},
	{table: "ref_moves", column: "ref", key: "repo_id, move_no", scope: ofRepos, whole: true},
	{table: "ref_moves", column: "request_key", key: "repo_id, move_no", scope: ofRepos, whole: true},
	{table: "removals", column: "last_error", key: "removal_id", scope: ofPool},
	{table: "removals", column: "reason", key: "removal_id", scope: ofPool},
	{table: "ssh_keys", column: "label", key: "fingerprint", scope: ofAll},
	{table: "tokens", column: "label", key: "token_hash", scope: ofAll},
}

// Names and rules in use: a person changes them before the start.
var reportedColumns = []string{"refs.name", "repos.owner", "repos.name", "repos.default_branch", "checks.name",
	"ref_rules.pattern", "ref_rules.check_name", "path_rules.pattern", "path_rules.path", "grants.pattern",
	"tokens.scope", "ssh_keys.scope", "trusts.scope", "trusts.claims", "follows.url", "imports.url",
	"principals.name", "emails.email", "emails.shown", "identities.issuer", "identities.subject"}

// cleanJSON applies f to every decoded string.
func cleanJSON(b []byte, f func(string) string) ([]byte, bool) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return b, false
	}
	changed := false
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case string:
			y := f(x)
			changed = changed || y != x
			return y
		case []any:
			for i := range x {
				x[i] = walk(x[i])
			}
		case map[string]any:
			out := map[string]any{}
			for k, val := range x {
				out[walk(k).(string)] = walk(val)
			}
			return out
		}
		return v
	}
	v = walk(v)
	if !changed {
		return b, false
	}
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	if e.Encode(v) != nil {
		return b, false
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), true
}

// exchangeTexts replaces literals and old git ids in the text columns.
func (s *Store) exchangeTexts(ctx context.Context, j *job) error {
	old := newOldIDs()
	for _, stmt := range []string{`SELECT git_id FROM changesets WHERE pool_id=$1`, `SELECT git_id FROM tags WHERE pool_id=$1`,
		`SELECT git_id FROM retired_git_ids WHERE pool_id=$1`} {
		err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
			var git []byte
			err := rows.Scan(&git)
			if err == nil {
				old.add(format.GitID(git))
			}
			return err
		}, stmt, j.pool[:])
		if err != nil {
			return err
		}
	}
	old.sort()
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var was, is []byte
		err := rows.Scan(&was, &is)
		if err == nil {
			old.replace(format.GitID(was), format.GitID(is))
		}
		return err
	}, `SELECT r.git_id, COALESCE(c.git_id, t.git_id) FROM retired_git_ids r
		LEFT JOIN changesets c ON c.pool_id=r.pool_id AND c.changeset_id=r.native_id
		LEFT JOIN tags t ON t.pool_id=r.pool_id AND t.tag_id=r.native_id
		WHERE r.pool_id=$1 AND (c.git_id IS NOT NULL OR t.git_id IS NOT NULL)`, j.pool[:])
	if err != nil {
		return err
	}
	clean := func(v string) string { return string(old.exchange(j.ns.replace([]byte(v)))) }
	tokens := map[string]string{}
	for _, col := range exchangedColumns {
		if err := s.exchangeColumn(ctx, j, col, clean, tokens); err != nil {
			return fmt.Errorf("%s.%s: %w", col.table, col.column, err)
		}
	}
	return nil
}

// exchangeColumn writes each row that changes by its key: by the value, which
// has no index, each write would read the whole table.
func (s *Store) exchangeColumn(ctx context.Context, j *job, col textColumn, clean func(string) string, tokens map[string]string) error {
	keys := strings.Split(col.key, ", ")
	where := make([]string, len(keys))
	for i, k := range keys {
		where[i] = k + "=$" + strconv.Itoa(i+2)
	}
	// Only the value that was read: repositories are open again, and a newer
	// one must not be lost.
	stmt := `UPDATE ` + col.table + ` SET ` + col.column + `=$1 WHERE ` + strings.Join(where, " AND ") +
		` AND ` + col.column + `=$` + strconv.Itoa(len(keys)+2)
	for range exchangeTries {
		lost, err := s.exchangeOnce(ctx, j, col, stmt, len(keys), clean, tokens)
		if err != nil || !lost {
			return err
		}
	}
	return fmt.Errorf("%w: the values change faster than they are exchanged", db.ErrUnavailable)
}

const exchangeTries = 5

// exchangeOnce says whether a row had another value when it was written.
func (s *Store) exchangeOnce(ctx context.Context, j *job, col textColumn, stmt string, keys int,
	clean func(string) string, tokens map[string]string) (lost bool, err error) {
	var changed [][]any // the new value, the key and the old value
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var v string
		key := make([]any, keys)
		into := []any{&v}
		for i := range key {
			into = append(into, &key[i])
		}
		if err := rows.Scan(into...); err != nil {
			return err
		}
		var next string
		switch {
		case col.json:
			b, ok := cleanJSON([]byte(v), clean)
			if !ok {
				return nil
			}
			next = string(b)
		case clean(v) == v:
			return nil
		case col.whole:
			if tokens[v] == "" {
				tokens[v] = wholeToken(newToken())
			}
			next = tokens[v]
		default:
			next = clean(v)
		}
		changed = append(changed, append(append([]any{next}, key...), v))
		return nil
	}, `SELECT `+col.column+`, `+col.key+` FROM `+col.table+` WHERE `+col.column+` IS NOT NULL AND `+col.scope, j.id[:])
	if err != nil {
		return false, err
	}
	for part := range slices.Chunk(changed, 1000) {
		if err := s.update(ctx, func(tx *sql.Tx) error {
			for _, args := range part {
				res, err := tx.ExecContext(ctx, stmt, args...)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				lost = lost || n == 0
			}
			return nil
		}); err != nil {
			return false, err
		}
	}
	return lost, nil
}

// fileContent reads the name of a content file, contents/<pool>/<ab>/<file>.
func fileContent(object string) (c Content, ok bool) {
	pool, name, _ := strings.Cut(strings.TrimPrefix(object, "contents/"), "/")
	_, file, _ := strings.Cut(name, "/")
	hexID, _, _ := strings.Cut(file, ".")
	c.name = name
	return c, c.pool.UnmarshalText([]byte(pool)) == nil && c.ID.UnmarshalText([]byte(hexID)) == nil
}

// holdsRemoved tells whether a file without a row holds what the removal takes
// out: it is a target or erased whole, or has a literal. A half-written or
// damaged one cannot be read and counts as one that has.
func (s *Store) holdsRemoved(j *job, targets targetSet, c *Content, open func() (io.ReadCloser, error)) (bool, error) {
	// Erase also names a file that this pool, after a split, has no row for.
	if targets.removes(c.ID) || slices.Contains(j.req.Erase, c.ID) {
		return true, nil
	}
	if len(j.ns) == 0 {
		return false, nil
	}
	body, err := open()
	if err != nil {
		return false, disk(err)
	}
	at, damaged, err := searchBody(body, c.gzipped(), j.ns)
	return at >= 0 || damaged, err
}

// everyDropped tells that every dropped file goes: the removal takes all
// versions of a path, and nobody knows which dropped files were such versions.
func (j *job) everyDropped() bool { return len(j.req.Paths)+len(j.req.Restored) > 0 }

// purgeBucket deletes what a bucket keeps of the removed text beyond the files
// that are deleted by name: old versions, the files of the old snapshots and of
// the old base, and the cache of the pool.
func (s *Store) purgeBucket(ctx context.Context, j *job, targets targetSet) error {
	if s.bucket == nil {
		return nil
	}
	if err := s.cache.dropPool(j.pool); err != nil {
		return disk(err)
	}
	other, err := s.otherPools(ctx, j.pool)
	if err != nil {
		return err
	}
	// A file that was deleted before may hold the text too.
	// shortcut: the versions of all pools are listed at once, to find those of
	// gone pools; list by pool when that takes too much memory.
	if err := s.bucket.wipeDeleted(ctx, "contents/", func(object string, open func() (io.ReadCloser, error)) (bool, error) {
		c, ok := fileContent(object)
		own := strings.HasPrefix(object, "contents/"+j.pool.String()+"/")
		if !own && (!ok || other[c.pool.String()]) {
			return false, nil
		}
		if !ok || j.everyDropped() {
			return true, nil
		}
		return s.holdsRemoved(j, targets, &c, open)
	}); err != nil {
		return err
	}
	rows, err := removalRepos(ctx, s.db.Read, j.id)
	if err != nil {
		return err
	}
	var w wipeWork
	for _, x := range rows {
		w.Repos = append(w.Repos, x.repo)
	}
	if j.p.Base != nil {
		w.Base = []format.RowID{j.p.Base.Repo}
	}
	if err := s.wipeGit(ctx, w); err != nil {
		return err
	}
	// Once more a day later, for what a snapshot that was on its way sent late.
	return s.update(ctx, func(tx *sql.Tx) error {
		return s.AddJob(ctx, tx, wipeKind+"/"+j.id.String(), wipeKind, format.RowID{}, w, snapshotUpload)
	})
}

// dropTreesAndContents deletes the contents that were targets and every tree
// that nothing names now, without the wait of the collector.
func (s *Store) dropTreesAndContents(ctx context.Context, j *job, targets targetSet) error {
	var files []string
	err := s.removalTx(ctx, func(tx *sql.Tx) error {
		files = nil
		if err := s.holdPool(ctx, tx, j.pool); err != nil {
			return err
		}
		do := func(stmt string, args ...any) error {
			_, err := tx.ExecContext(ctx, stmt, args...)
			return err
		}
		old := append(slices.Collect(maps.Keys(targets["content"])), slices.Collect(maps.Keys(targets["lfs"]))...)
		for _, id := range old {
			for _, stmt := range []string{`DELETE FROM uploads WHERE pool_id=$1 AND content_id=$2`,
				`DELETE FROM lfs_objects WHERE pool_id=$1 AND oid=$2`} {
				if err := do(stmt, j.pool[:], id[:]); err != nil {
					return err
				}
			}
		}
		// Also the new contents that nothing uses: the rewrite of an upload. Not
		// one that another running removal has as a replacement: after a restore
		// this one can have made it, from a new content of that one.
		needed, err := column(ctx, tx, `SELECT x.replacement FROM removal_targets x JOIN removals m ON m.removal_id=x.removal_id
			WHERE x.pool_id=$1 AND x.kind='content' AND x.removal_id<>$2 AND m.state='running' AND x.replacement IS NOT NULL`,
			j.pool[:], j.id[:])
		if err != nil {
			return err
		}
		for _, value := range targets["content"] {
			if len(value) == len(format.ID{}) && !slices.Contains(needed, format.ID(value)) {
				old = append(old, format.ID(value))
			}
		}
		for _, id := range old {
			var name string
			err := tx.QueryRowContext(ctx, `SELECT file_name FROM contents c WHERE pool_id=$1 AND content_id=$2
				AND NOT EXISTS (SELECT 1 FROM changeset_files f WHERE f.pool_id=c.pool_id AND f.content_id=c.content_id)
				AND NOT EXISTS (SELECT 1 FROM uploads u WHERE u.pool_id=c.pool_id AND u.content_id=c.content_id)
				AND NOT EXISTS (SELECT 1 FROM lfs_objects l WHERE l.pool_id=c.pool_id AND l.oid=c.content_id)`,
				j.pool[:], id[:]).Scan(&name)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			for _, stmt := range []string{`DELETE FROM lfs_pointers WHERE pool_id=$1 AND content_id=$2`,
				`DELETE FROM contents WHERE pool_id=$1 AND content_id=$2`} {
				if err := do(stmt, j.pool[:], id[:]); err != nil {
					return err
				}
			}
			files = append(files, name)
		}
		return s.dropDeadTrees(ctx, tx, j.pool)
	})
	if err != nil {
		return err
	}
	s.dropTrees()
	for _, name := range files {
		if err := s.deleteFile(ctx, j.pool, name, true); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) dropDeadTrees(ctx context.Context, tx *sql.Tx, pool format.RowID) error {
	type row struct {
		base  *format.ID
		git   format.GitID
		depth int64
		dead  bool
	}
	all := map[format.ID]*row{}
	err := each(ctx, tx, func(rows *sql.Rows) error {
		var id, git, base []byte
		r := &row{}
		var live int
		err := rows.Scan(&id, &git, &base, &r.depth, &live)
		if err == nil {
			r.git, r.dead = format.GitID(git), live == 0
			if base != nil {
				b := format.ID(base)
				r.base = &b
			}
			all[format.ID(id)] = r
		}
		return err
	}, `SELECT t.tree_id, t.git_id, t.base_id, t.base_depth, CASE WHEN
		EXISTS (SELECT 1 FROM changeset_trees c WHERE c.pool_id=t.pool_id AND c.tree_id=t.tree_id) OR
		EXISTS (SELECT 1 FROM changesets c WHERE c.pool_id=t.pool_id AND c.tree_id=t.tree_id) THEN 1 ELSE 0 END
		FROM trees t WHERE t.pool_id=$1`, pool[:])
	if err != nil {
		return err
	}
	var dead []format.ID
	gone, live := map[format.GitID]bool{}, map[format.GitID]bool{}
	for id, r := range all {
		if r.dead {
			dead, gone[r.git] = append(dead, id), true
			continue
		}
		live[r.git] = true
		// A live tree that is stored as a difference to a dead one, at any
		// distance, is stored whole: the dead one holds old names.
		for b := r.base; b != nil; b = all[*b].base {
			if !all[*b].dead {
				continue
			}
			n, err := s.tree(ctx, pool, id) // reads what is committed, which is the same node
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE trees SET data=$1, base_id=NULL, base_depth=0 WHERE pool_id=$2 AND tree_id=$3`,
				encodeEntries(n.Entries), pool[:], id[:]); err != nil {
				return err
			}
			break
		}
	}
	// A difference before its base.
	slices.SortFunc(dead, func(a, b format.ID) int { return int(all[b].depth - all[a].depth) })
	for _, id := range dead {
		if _, err := tx.ExecContext(ctx, `DELETE FROM trees WHERE pool_id=$1 AND tree_id=$2`, pool[:], id[:]); err != nil {
			return err
		}
	}
	for git := range gone {
		if live[git] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM git_trees WHERE pool_id=$1 AND git_id=$2`, pool[:], git[:]); err != nil {
			return err
		}
	}
	return nil
}

// dropStrays deletes what has no row and holds removed bytes: an upload that was
// refused, what a crash left, or what the collector dropped and a job unlink
// still keeps. Every other dropped file stays for that job.
func (s *Store) dropStrays(ctx context.Context, j *job, targets targetSet) error {
	found, err := s.rowless(ctx)
	if err != nil {
		return err
	}
	other, err := s.otherPools(ctx, j.pool)
	if err != nil {
		return err
	}
	for _, f := range found {
		c, ok := fileContent("contents/" + f.pool + "/" + f.name)
		if other[f.pool] || !ok && f.pool != j.pool.String() {
			continue
		}
		removed := f.unlinked && j.everyDropped()
		if ok && !removed {
			removed, err = s.holdsRemoved(j, targets, &c, func() (io.ReadCloser, error) {
				return s.objects().Get(ctx, c.object(), 0, -1)
			})
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
		}
		if removed {
			if err := s.deleteFile(ctx, c.pool, f.name, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// otherPools gives, by name, the pools that stand beside pool. A removal takes
// the files of pool and of the pools that are gone, as that of a deleted fork
// that was split off: nobody else takes those.
func (s *Store) otherPools(ctx context.Context, pool format.RowID) (map[string]bool, error) {
	ids, err := rowIDs(ctx, s.db.Read, `SELECT pool_id FROM pools WHERE pool_id<>$1`, pool[:])
	out := map[string]bool{}
	for _, id := range ids {
		out[id.String()] = true
	}
	return out, err
}

// searchStored searches a file straight in the object store, without the cache
// and the check of its hash. A missing file is fs.ErrNotExist.
func (s *Store) searchStored(ctx context.Context, c *Content, ns needles) (at int, damaged bool, err error) {
	body, err := s.objects().Get(ctx, c.object(), 0, -1)
	if err != nil {
		return -1, false, disk(err)
	}
	return searchBody(body, c.gzipped(), ns)
}

// searchBody searches the bytes of a stored file. It closes body.
func searchBody(body io.ReadCloser, gz bool, ns needles) (at int, damaged bool, err error) {
	f, err := unpacked(body, gz)
	if errors.Is(err, format.ErrDamaged) {
		return -1, true, nil
	}
	if err != nil {
		return -1, false, err
	}
	defer f.Close()
	at, err = ns.inReader(f)
	if lost := f.lost(); lost != nil {
		return -1, false, lost
	}
	return at, err != nil, nil
}

// checkpointTries waits about half a minute for readers to end.
const checkpointTries = 300

// forget takes deleted text out of the SQLite file and its log.
func (s *Store) forget(ctx context.Context) error {
	if s.db.Postgres() {
		return nil
	}
	if _, err := s.db.Write.ExecContext(ctx, `VACUUM`); err != nil {
		return err
	}
	for try := 0; ; try++ {
		var busy, log, done int
		if err := s.db.Write.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &log, &done); err != nil {
			return err
		}
		// No error says that a reader kept the text in the log.
		if busy == 0 {
			return nil
		}
		if try == checkpointTries {
			return fmt.Errorf("%w: a reader keeps the log of the database", db.ErrUnavailable)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// RemovalPurge is the phase purge after the git directories are gone, and the
// end of the removal.
func (s *Store) RemovalPurge(ctx context.Context, id format.RowID) error {
	j, err := s.loadJob(ctx, id)
	if err != nil || j.state != "running" || j.phase != "purge" {
		return err
	}
	// Only a half-made pool is waited for: a split that has none waits for the
	// removal itself.
	half := false
	if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var payload []byte
		var w splitWork
		err := rows.Scan(&payload)
		if err == nil {
			err = json.Unmarshal(payload, &w)
		}
		half = half || w.Pool != (format.RowID{}) && w.Pool != j.pool
		return err
	}, `SELECT j.payload FROM jobs j JOIN repos r ON r.repo_id=j.repo_id
		WHERE j.kind='split_pool' AND r.pool_id=$1`, j.pool[:]); err != nil {
		return err
	}
	if half {
		return ErrSplitting
	}
	targets, _, err := s.targetSet(ctx, s.db.Read, id)
	if err != nil {
		return err
	}
	if err := s.dropTreesAndContents(ctx, j, targets); err != nil {
		return err
	}
	if err := s.dropStrays(ctx, j, targets); err != nil {
		return err
	}
	if err := s.purgeBucket(ctx, j, targets); err != nil {
		return err
	}
	if err := s.exchangeTexts(ctx, j); err != nil {
		return err
	}
	// The own plan names the author of a changeset, also one that went whole.
	if p := j.p.Plan; p != nil && p.First != nil {
		if _, ok := targets["tail"][p.First.ChangesetID]; ok {
			p.First.Author = ""
		}
	}
	// A new message may hold a text that a later removal takes out, and the block
	// list stays: after the switch nothing reads it. The request holds the texts
	// themselves, so it goes before forget. All that needs it is done: a run
	// after a crash finds no literal and has nothing left to exchange.
	if err := s.update(ctx, func(tx *sql.Tx) error {
		for _, stmt := range []string{`UPDATE removal_targets SET replacement=NULL WHERE removal_id=$1 AND kind IN ('tail','tag')`,
			`DELETE FROM removal_rewrites WHERE removal_id=$1`,
			`UPDATE removals SET request=NULL WHERE removal_id=$1`,
			// The plan of another one can name what this one takes out.
			`UPDATE removals SET position=NULL WHERE state<>'running' AND (pool_id=(SELECT pool_id FROM removals WHERE removal_id=$1)
				OR NOT EXISTS (SELECT 1 FROM pools p WHERE p.pool_id=removals.pool_id))`} {
			if _, err := tx.ExecContext(ctx, stmt, id[:]); err != nil {
				return err
			}
		}
		b, err := json.Marshal(j.p)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE removals SET position=$1 WHERE removal_id=$2`, b, id[:])
		return err
	}); err != nil {
		return err
	}
	fault.Point("removal.purge_files")
	if err := s.forget(ctx); err != nil {
		return err
	}
	return s.finish(ctx, j)
}

func (s *Store) finish(ctx context.Context, j *job) error {
	var plan []byte
	if j.p.Plan != nil {
		var err error
		if plan, err = json.Marshal(progress{Plan: j.p.Plan}); err != nil {
			return err
		}
	}
	var repos []removalRepo
	err := s.removalTx(ctx, func(tx *sql.Tx) error {
		if err := s.holdPool(ctx, tx, j.pool); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE removals SET state='done', phase='', request=NULL, position=$1, finished_at=$2,
			last_error=NULL WHERE removal_id=$3 AND state='running'`, plan, now(), j.id[:])
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		var changed int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM retired_git_ids WHERE removal_id=$1`, j.id[:]).Scan(&changed); err != nil {
			return err
		}
		if repos, err = removalRepos(ctx, tx, j.id); err != nil {
			return err
		}
		for _, x := range repos {
			if err := s.removalEvent(ctx, tx, x.repo, nil, j.id, "done", changed > 0); err != nil {
				return err
			}
		}
		// The ids changed: what else is planned for the pool is scanned again.
		others, err := rowIDs(ctx, tx, `SELECT removal_id FROM removals WHERE pool_id=$1 AND state='blocked'`, j.pool[:])
		if err != nil {
			return err
		}
		for _, other := range others {
			if _, err := tx.ExecContext(ctx, `UPDATE removals SET phase='scan', plan_id=NULL, position=NULL WHERE removal_id=$1`,
				other[:]); err != nil {
				return err
			}
			if err := s.addRemovalJob(ctx, tx, "removal_scan", other, 0); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		for _, x := range repos {
			s.Wake(x.repo)
		}
	}
	return err
}
