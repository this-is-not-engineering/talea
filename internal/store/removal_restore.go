package store

// A database from before a removal brings the removed text back. The files in
// removals/, outside the database, run the removal again (removal.md,
// "Snapshots, backups and restore").

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	older, err := s.anyAgain(ctx, files)
	if err != nil {
		return err
	}
	again := map[format.RowID][]RemovalRecord{} // by the pool in which they run
	for _, f := range files {
		if runs, err := s.runsAgain(ctx, f.RemovalID, older); err != nil {
			return err
		} else if !runs {
			continue
		}
		pool, err := s.poolFor(ctx, &f)
		if errors.Is(err, sql.ErrNoRows) {
			continue // nothing of it is in the backup
		}
		if err != nil {
			return err
		}
		again[pool] = append(again[pool], f)
	}
	for pool, here := range again {
		var settled tally
		for i, f := range here {
			slog.WarnContext(ctx, "the database is from before a removal: it runs again", "removal_id", f.RemovalID.String())
			if err := s.restore(ctx, pool, files, here, i, &settled); err != nil {
				return fmt.Errorf("run the removal %s again: %w", f.RemovalID, err)
			}
		}
	}
	return nil
}

// RemovalsToRunAgain gives the removals that RemovalRestore would run again.
func (s *Store) RemovalsToRunAgain(ctx context.Context) (out []format.RowID, err error) {
	files, err := s.removalFiles(ctx)
	if err != nil {
		return nil, err
	}
	older, err := s.anyAgain(ctx, files)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		again, err := s.runsAgain(ctx, f.RemovalID, older)
		if err != nil {
			return nil, err
		}
		if again {
			out = append(out, f.RemovalID)
		}
	}
	return out, nil
}

// anyAgain tells whether a removal runs again by its own state: the database is
// from before what it wiped, which an earlier one in copies or hold still reads.
func (s *Store) anyAgain(ctx context.Context, files []RemovalRecord) (bool, error) {
	for _, f := range files {
		if again, err := s.runsAgain(ctx, f.RemovalID, false); err != nil || again {
			return again, err
		}
	}
	return false, nil
}

// runsAgain tells whether the database is from before the removal: else it goes
// on by itself, or has ended. older says that it is from before some removal.
func (s *Store) runsAgain(ctx context.Context, id format.RowID, older bool) (bool, error) {
	r, err := readRemoval(ctx, s.db.Read, id)
	if errors.Is(err, access.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return r.state == "blocked" || r.state == "running" && (r.phase == "scan" || r.phase == "ready" || r.phase == "rewrite" ||
		older && (r.phase == "copies" || r.phase == "hold")), nil
}

// poolFor gives the pool in which a record runs again, or sql.ErrNoRows if the
// backup has nothing of it. Its repositories say where: the backup can be older
// than a split, or from the middle of one, with a row for the pool that the
// split has only begun.
func (s *Store) poolFor(ctx context.Context, f *RemovalRecord) (format.RowID, error) {
	for _, repo := range f.Repositories {
		if pool, err := poolOf(ctx, s.db.Read, repo); !errors.Is(err, access.ErrNotFound) {
			return pool, err
		}
	}
	var one int
	return f.Pool, s.db.Read.QueryRowContext(ctx, `SELECT 1 FROM pools WHERE pool_id=$1`, f.Pool[:]).Scan(&one)
}

// withCase gives the record with the names, tails and tags that the others of
// its request take, its own first. After a restore of a backup from before the
// collector of a split ran, its pool can hold what only another one names. The
// scan finds the contents among them, by the text or the path, and a file that
// is named whole stands in Erase of each.
func withCase(records []RemovalRecord, f RemovalRecord) RemovalRecord {
	f.Targets = slices.Clone(f.Targets)
	for _, g := range records {
		if g.CaseID != f.CaseID || g.RemovalID == f.RemovalID {
			continue
		}
		for _, t := range g.Targets {
			if t.Kind != "content" && t.Kind != "lfs" && !slices.ContainsFunc(f.Targets, func(x fileTarget) bool {
				return x.Kind == t.Kind && bytes.Equal(x.ID, t.ID)
			}) {
				f.Targets = append(f.Targets, t)
			}
		}
	}
	return f
}

// tally counts, for the warnings, the files that heal gave a token because nobody
// has their bytes, and because a removal of another repository erased them.
type tally struct{ lost, elsewhere int }

// restore runs the removal of here[i] again, one of the records that run again
// in the pool, in their order.
func (s *Store) restore(ctx context.Context, pool format.RowID, records, here []RemovalRecord, i int, settled *tally) error {
	own := withCase(records, here[i])
	f := &own
	key, err := restoreKey(ctx, s.db.Read, pool)
	if err != nil {
		return err
	}
	req := &request{Again: true, Erase: slices.Clone(f.Erase)}
	for _, p := range f.Restore {
		p.Key = key[:]
		req.Prints = append(req.Prints, p)
	}
	for _, p := range f.Paths {
		p.Key = key[:]
		req.Restored = append(req.Restored, p)
	}
	// What earlier removals masked of a content that goes whole holds its text
	// too, also in files of a pool that is gone: the purge takes those that have
	// no row.
	earlier := records[:slices.IndexFunc(records, func(g RemovalRecord) bool { return g.RemovalID == f.RemovalID })]
	for _, id := range f.Erase {
		req.Erase = append(req.Erase, formsOf(earlier, id)...)
	}
	// Once for the pool, before anything runs there.
	var targets []removalTarget
	var contents []*Content
	if i == 0 {
		if targets, contents, err = s.heal(ctx, pool, records, here, req.needles(), key[:], settled); err != nil {
			return err
		}
	}
	// The last one has the warnings: the plan of an earlier one goes when a later
	// one ends.
	if i == len(here)-1 {
		req.Lost, req.Elsewhere = settled.lost, settled.elsewhere
	}
	// A start after an earlier one ended counts no more what that one settled.
	var was []byte
	err = s.db.Read.QueryRowContext(ctx, `SELECT request FROM removals WHERE removal_id=$1`, f.RemovalID[:]).Scan(&was)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	old, err := parseRequest(was)
	if err != nil {
		return err
	}
	req.Lost, req.Elsewhere = max(req.Lost, old.Lost), max(req.Elsewhere, old.Elsewhere)
	healed := map[format.ID]bool{}
	for _, t := range targets {
		healed[t.id] = true
	}
	// The rest get their new values when the removal runs.
	for _, t := range f.Targets {
		x := removalTarget{kind: t.Kind, id: format.ID(t.ID)}
		if t.Kind == "name" {
			x.replacement = t.Replacement
		} else if (t.Kind == "content" || t.Kind == "lfs") && healed[x.id] {
			continue
		}
		targets = append(targets, x)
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
			whole, stored, "", f.CreatedBy[:], f.CreatedAt, f.StartedAt); err != nil {
			return err
		}
		for _, c := range contents {
			if _, err := s.insertContent(ctx, tx, pool, c); err != nil {
				return err
			}
			// A row that was there can name a file that is gone.
			if err := do(`UPDATE contents SET file_name=$1, stored_size=$2 WHERE pool_id=$3 AND content_id=$4`,
				c.name, c.stored, pool[:], c.ID[:]); err != nil {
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
		// The modes come back first: else closeRepos would keep removing as the old
		// mode, and the repository would stay closed.
		old, err := removalRepos(ctx, tx, f.RemovalID)
		if err != nil {
			return err
		}
		for _, x := range old {
			if err := s.openRepo(ctx, tx, f.RemovalID, x.repo); err != nil {
				return err
			}
		}
		if err := do(`DELETE FROM removal_repos WHERE removal_id=$1`, f.RemovalID[:]); err != nil {
			return err
		}
		if _, err := s.closeRepos(ctx, tx, &f.CreatedBy, f.RemovalID, repos); err != nil {
			return err
		}
		// A block that this one took over with from ended then, so it ends again.
		// Only in this pool: a block of another one holds until its own file runs.
		for _, id := range f.Took {
			r, err := readRemoval(ctx, tx, id)
			if errors.Is(err, access.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if r.state == "blocked" && r.pool == pool {
				if err := s.cancel(ctx, tx, &access.Caller{Principal: f.CreatedBy}, r); err != nil {
					return err
				}
			}
		}
		// A job of the earlier run may wait.
		if err := do(`DELETE FROM jobs WHERE job_key IN ($1,$2)`, "removal_scan "+f.RemovalID.String(),
			"removal_run "+f.RemovalID.String()); err != nil {
			return err
		}
		if err := dropSteps(ctx, tx, f.RemovalID); err != nil {
			return err
		}
		return s.addRemovalJob(ctx, tx, "removal_scan", f.RemovalID, 0)
	})
}

// formsOf gives all that the removals of the records made of a content.
func formsOf(records []RemovalRecord, id format.ID) []format.ID {
	ids := []format.ID{id}
	for _, f := range records {
		for _, t := range f.Targets {
			if t.Kind == "content" && len(t.Replacement) == len(format.ID{}) && slices.Contains(ids, format.ID(t.ID)) {
				ids = append(ids, format.ID(t.Replacement))
			}
		}
	}
	return ids[1:]
}

// erasure is a content that a removal which runs again in the pool erased whole.
type erasure struct {
	text  []byte         // what stands in its place
	repos []format.RowID // those of the removals that erased it
}

// erasedBy gives, by content, what the records of here erased whole: what they
// replaced whole or by path, and what their masks had turned into that.
func (s *Store) erasedBy(ctx context.Context, pool format.RowID, records, here []RemovalRecord, key []byte) (map[format.ID]*erasure, error) {
	out := map[format.ID]*erasure{}
	erase := func(id format.ID, e *erasure) {
		if old := out[id]; old != nil && old != e {
			e.repos = append(e.repos, old.repos...)
		}
		out[id] = e
	}
	for _, f := range slices.Backward(here) {
		for _, t := range f.Targets {
			if t.Kind == "content" && len(t.Replacement) == len(format.ID{}) {
				if e := out[format.ID(t.Replacement)]; e != nil {
					erase(format.ID(t.ID), e)
				}
			}
		}
		for _, id := range f.Erase {
			e := &erasure{repos: slices.Clone(f.Repositories)}
			// The record of another pool can have the text for it.
			for _, g := range append([]RemovalRecord{f}, records...) {
				if x := g.Edits[id.String()]; len(x) == 1 && slices.Contains(g.Erase, id) {
					e.text = x[0].New
					break
				}
			}
			if e.text == nil {
				e.text = []byte(wholeToken(newToken()))
			}
			erase(id, e)
		}
	}
	// Also each version of a path that goes in every version, named or not.
	var paths []request
	var by [][]format.RowID
	for _, f := range here {
		var r request
		for _, p := range f.Paths {
			p.Key = key
			r.Restored = append(r.Restored, p)
		}
		if len(r.Restored) > 0 {
			paths, by = append(paths, r), append(by, f.Repositories)
		}
	}
	if len(paths) == 0 {
		return out, nil
	}
	return out, each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var path, b []byte
		if err := rows.Scan(&path, &b); err != nil {
			return err
		}
		for i, r := range paths {
			id := format.ID(b)
			if !r.erasesPath(path) {
				continue
			}
			if out[id] == nil {
				out[id] = &erasure{text: []byte(wholeToken(newToken()))}
			}
			out[id].repos = append(out[id].repos, by[i]...)
		}
		return nil
	}, `SELECT DISTINCT path, content_id FROM changeset_files WHERE pool_id=$1 AND content_id IS NOT NULL`, pool[:])
}

// heal settles, before the first removal runs again in a pool, what no record
// could tell once a mask has run: a content that a removal erased gets a token,
// and one whose file is gone gets its own bytes or what masks made of it, where
// a pool still has them, and else a token. All of this is safe to give: it was
// not erased here, a mask only takes text away, and each removal that runs again
// here searches it for its literals.
func (s *Store) heal(ctx context.Context, pool format.RowID, records, here []RemovalRecord, ns needles,
	key []byte, settled *tally) (targets []removalTarget, contents []*Content, err error) {
	// What another removal that goes on by itself replaces is its own.
	taken := map[format.ID]bool{}
	if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id, by []byte
		err := rows.Scan(&id, &by)
		if err == nil && !slices.ContainsFunc(here, func(f RemovalRecord) bool { return f.RemovalID == format.RowID(by) }) {
			taken[format.ID(id)] = true
		}
		return err
	}, `SELECT x.target_id, x.removal_id FROM removal_targets x JOIN removals m ON m.removal_id=x.removal_id
		WHERE x.pool_id=$1 AND x.kind='content' AND m.state='running' AND x.replacement IS NOT NULL`, pool[:]); err != nil {
		return nil, nil, err
	}
	erased, err := s.erasedBy(ctx, pool, records, here, key)
	if err != nil {
		return nil, nil, err
	}
	there := map[string]bool{}
	prefix := "contents/" + pool.String() + "/"
	if err := s.objects().List(ctx, prefix, func(object string, _ int64, _ time.Time) error {
		there[strings.TrimPrefix(object, prefix)] = true
		return nil
	}); err != nil {
		return nil, nil, err
	}
	// made are the contents that stand in place of others: their files are there
	// again.
	made := map[format.ID]bool{}
	put := func(id format.ID, b []byte) error {
		to := format.ID(sha256.Sum256(b))
		if !made[to] {
			c, err := s.writeFile(ctx, pool, bytes.NewReader(b), int64(len(b)), nil)
			if err != nil {
				return disk(err)
			}
			contents, made[to] = append(contents, c), true
		}
		if to != id {
			targets = append(targets, removalTarget{kind: "content", id: id, replacement: to[:]})
		}
		return nil
	}
	// The erased ones first: what a lost one gets can be the same bytes.
	whole := map[format.ID]*erasure{}
	var lost []storedContent
	for after := []byte(nil); ; {
		batch, err := s.contentsSince(ctx, pool, 0, after, scanStep)
		if err != nil {
			return nil, nil, err
		}
		for _, c := range batch {
			after = c.ID[:]
			e := erased[c.ID]
			switch {
			case taken[c.ID]:
			case e == nil:
				if !there[c.name] {
					lost = append(lost, c)
				}
			case c.pointerOnly:
				targets, whole[c.ID] = append(targets, removalTarget{kind: "lfs", id: c.ID}), e
			default:
				// Its own token can have been erased since.
				text := e.text
				for next := erased[sha256.Sum256(text)]; next != nil && !bytes.Equal(next.text, text); next = erased[sha256.Sum256(text)] {
					text = next.text
				}
				if err := put(c.ID, text); err != nil {
					return nil, nil, err
				}
				whole[c.ID] = e
			}
		}
		if len(batch) < scanStep {
			break
		}
	}
	if settled.elsewhere, err = s.keptElsewhere(ctx, pool, whole); err != nil {
		return nil, nil, err
	}
	// Where a pool still has a lost content, or what masks made of it.
	left := map[format.ID][]Content{}
	for _, c := range lost {
		for _, id := range append(formsOf(records, c.ID), c.ID) {
			left[id] = nil
		}
	}
	if len(left) > 0 {
		if err := s.objects().List(ctx, "contents/", func(object string, _ int64, _ time.Time) error {
			if c, ok := fileContent(object); ok {
				if _, wanted := left[c.ID]; wanted {
					left[c.ID] = append(left[c.ID], c)
				}
			}
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}
	for _, c := range lost {
		if made[c.ID] {
			continue
		}
		b, err := s.formLeft(ctx, left, erased, slices.Concat([]format.ID{c.ID}, formsOf(here, c.ID), formsOf(records, c.ID)))
		if err != nil {
			return nil, nil, err
		}
		if n := ns.replace(b); !bytes.Equal(n, b) {
			// A mask of another length would break a binary file.
			if bytes.IndexByte(b, 0) >= 0 {
				n = nil
			}
			b = n
		}
		if b != nil && erased[sha256.Sum256(b)] != nil {
			b = nil
		}
		if c.pointerOnly && (b == nil || sha256.Sum256(b) != c.ID) {
			targets = append(targets, removalTarget{kind: "lfs", id: c.ID})
			continue
		}
		if b == nil || sha256.Sum256(b) != c.ID && wholeContent.Match(b) {
			// A removal of this pool may have given it a token itself.
			told, err := s.formLeft(ctx, left, erased, formsOf(here, c.ID))
			if err != nil {
				return nil, nil, err
			}
			if !wholeContent.Match(told) {
				slog.WarnContext(ctx, "the file of a content is gone, and no record tells what it became: it is erased",
					"pool_id", pool.String(), "content_id", c.ID.String())
				settled.lost++
			}
			if b == nil {
				b = []byte(wholeToken(newToken()))
			}
		}
		if err := put(c.ID, b); err != nil {
			return nil, nil, err
		}
	}
	// A content that another one became has its file again.
	return slices.DeleteFunc(targets, func(t removalTarget) bool { return made[t.id] }), contents, nil
}

// keptElsewhere counts the erased contents that a repository of the pool has
// whose removal did not erase them: it may have kept or masked the file.
func (s *Store) keptElsewhere(ctx context.Context, pool format.RowID, whole map[format.ID]*erasure) (int, error) {
	if len(whole) == 0 {
		return 0, nil
	}
	repos, err := rowIDs(ctx, s.db.Read, `SELECT repo_id FROM repos WHERE pool_id=$1`, pool[:])
	if err != nil {
		return 0, err
	}
	var g *graph
	found := map[format.ID]bool{}
	for _, repo := range repos {
		other := map[format.ID]bool{}
		for id, e := range whole {
			if !slices.Contains(e.repos, repo) {
				other[id] = true
			}
		}
		if len(other) == 0 {
			continue
		}
		if g == nil {
			if g, err = s.graph(ctx, pool); err != nil {
				return 0, err
			}
		}
		reached, err := s.reachedBy(ctx, repo, g)
		if err != nil {
			return 0, err
		}
		if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
			var changeset, content []byte
			err := rows.Scan(&changeset, &content)
			if err == nil && other[format.ID(content)] && reached[format.ID(changeset)] {
				found[format.ID(content)] = true
			}
			return err
		}, `SELECT changeset_id, content_id FROM changeset_files WHERE pool_id=$1 AND content_id IS NOT NULL`, pool[:]); err != nil {
			return 0, err
		}
		given, err := idList(ctx, s.db.Read, `SELECT content_id FROM uploads WHERE repo_id=$1
			UNION SELECT oid FROM lfs_objects WHERE repo_id=$1`, repo[:])
		if err != nil {
			return 0, err
		}
		for _, id := range given {
			if other[id] {
				found[id] = true
			}
		}
	}
	return len(found), nil
}

// formLeft reads the first of ids that is left and that no removal erased, or
// gives nil.
func (s *Store) formLeft(ctx context.Context, left map[format.ID][]Content, erased map[format.ID]*erasure, ids []format.ID) ([]byte, error) {
	for _, id := range ids {
		if erased[id] != nil {
			continue
		}
		for _, c := range left[id] {
			b, err := s.readContent(ctx, &c)
			if err == nil && sha256.Sum256(b) == id {
				return b, nil
			}
			if err != nil && !errors.Is(err, format.ErrDamaged) {
				return nil, err
			}
		}
	}
	return nil, nil
}

func (s *Store) readContent(ctx context.Context, c *Content) ([]byte, error) {
	f, err := s.stored(ctx, c)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if lost := f.lost(); lost != nil {
		return nil, lost
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", format.ErrDamaged, err)
	}
	return b, nil
}

// lostContent tells what the backup has of a content: whether its row names a
// file that is gone, and whether only LFS names it, whose bytes are never
// rewritten. Without a row both are false.
func (s *Store) lostContent(ctx context.Context, pool format.RowID, id format.ID) (lost, pointer bool, err error) {
	c := Content{pool: pool, ID: id}
	var only int
	err = s.db.Read.QueryRowContext(ctx, `SELECT c.file_name,
		CASE WHEN EXISTS (SELECT 1 FROM lfs_objects l WHERE l.pool_id=c.pool_id AND l.oid=c.content_id)
		AND NOT EXISTS (SELECT 1 FROM changeset_files f WHERE f.pool_id=c.pool_id AND f.content_id=c.content_id) THEN 1 ELSE 0 END
		FROM contents c WHERE c.pool_id=$1 AND c.content_id=$2`, pool[:], id[:]).Scan(&c.name, &only)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	r, err := s.objects().Get(ctx, c.object(), 0, 1)
	if err == nil {
		r.Close()
	}
	if errors.Is(err, fs.ErrNotExist) {
		return true, only != 0, nil
	}
	return false, only != 0, disk(err)
}
