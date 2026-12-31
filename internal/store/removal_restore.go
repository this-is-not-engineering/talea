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
	"io"
	"io/fs"
	"log/slog"
	"maps"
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
	// A removal that runs again by this: the database is from before what it
	// wiped, which an earlier one in copies or hold still reads.
	older := false
	for _, f := range files {
		again, err := s.runsAgain(ctx, f.RemovalID, false)
		if err != nil {
			return err
		}
		older = older || again
	}
	for i, f := range files {
		again, err := s.runsAgain(ctx, f.RemovalID, older)
		if err != nil {
			return err
		}
		if !again {
			continue
		}
		slog.WarnContext(ctx, "the database is from before a removal: it runs again", "removal_id", f.RemovalID.String())
		if err := s.restore(ctx, files, i); err != nil {
			return fmt.Errorf("run the removal %s again: %w", f.RemovalID, err)
		}
	}
	return nil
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

// runsIn tells whether a record runs again in the pool. One of another request
// that does not made nothing of the files there.
func (s *Store) runsIn(ctx context.Context, pool format.RowID, f *RemovalRecord) (bool, error) {
	in, err := s.poolFor(ctx, f)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && in == pool, err
}

// held gives, by kind and id, the contents that the repositories of a pool
// still have: by an upload or LFS object of one, or in what one of them reaches.
func (s *Store) held(ctx context.Context, pool format.RowID) (map[string]bool, error) {
	g, err := s.graph(ctx, pool)
	if err != nil {
		return nil, err
	}
	repos, err := rowIDs(ctx, s.db.Read, `SELECT repo_id FROM repos WHERE pool_id=$1`, pool[:])
	if err != nil {
		return nil, err
	}
	reached := map[format.ID]bool{}
	for _, repo := range repos {
		of, err := s.reachedBy(ctx, repo, g)
		if err != nil {
			return nil, err
		}
		maps.Copy(reached, of)
	}
	out := map[string]bool{}
	if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var changeset, content []byte
		err := rows.Scan(&changeset, &content)
		if err == nil && reached[format.ID(changeset)] {
			out["content"+string(content)] = true
		}
		return err
	}, `SELECT changeset_id, content_id FROM changeset_files WHERE pool_id=$1 AND content_id IS NOT NULL`, pool[:]); err != nil {
		return nil, err
	}
	given, err := idList(ctx, s.db.Read, `SELECT content_id FROM uploads WHERE pool_id=$1
		UNION SELECT oid FROM lfs_objects WHERE pool_id=$1`, pool[:])
	if err != nil {
		return nil, err
	}
	for _, id := range given {
		out["content"+string(id[:])], out["lfs"+string(id[:])] = true, true
	}
	return out, nil
}

// withCase gives the record with the edits of every record of its request and
// with targets of the others, its own first. After a restore of a backup from
// before the collector of a split ran, its pool can hold what only another one
// names. A record that runs in the same pool gives all its targets, as does one
// without files without rev. Another one gives no content that a repository of
// this pool has, unless this record erased it whole: the removal may have kept
// it here, as a file that stands at another path.
func (s *Store) withCase(ctx context.Context, pool format.RowID, records []RemovalRecord, f RemovalRecord) (RemovalRecord, error) {
	f.Targets = slices.Clone(f.Targets)
	seen := map[string]bool{}
	for _, t := range f.Targets {
		seen[t.Kind+string(t.ID)] = true
	}
	edits := map[string][]edit{}
	var held map[string]bool
	for _, g := range records {
		if g.CaseID != f.CaseID || g.RemovalID == f.RemovalID {
			continue
		}
		maps.Copy(edits, g.Edits)
		same, err := s.runsIn(ctx, pool, &g)
		if err != nil {
			return f, err
		}
		if !same && held == nil {
			if held, err = s.held(ctx, pool); err != nil {
				return f, err
			}
		}
		for _, t := range g.Targets {
			key := t.Kind + string(t.ID)
			if !seen[key] && (same || len(g.Paths) == 0 || !held[key] || slices.Contains(f.Erase, format.ID(t.ID))) {
				seen[key] = true
				f.Targets = append(f.Targets, t)
			}
		}
	}
	maps.Copy(edits, f.Edits)
	f.Edits = edits
	return f, nil
}

// restore runs the removal of records[i] again. Those after it ran after it.
func (s *Store) restore(ctx context.Context, records []RemovalRecord, i int) error {
	pool, err := s.poolFor(ctx, &records[i])
	if errors.Is(err, sql.ErrNoRows) {
		return nil // nothing of it is in the backup
	}
	if err != nil {
		return err
	}
	later := slices.Clone(records[i:])
	if later[0], err = s.withCase(ctx, pool, records, records[i]); err != nil {
		return err
	}
	f := &later[0]
	key, err := restoreKey(ctx, s.db.Read, pool)
	if err != nil {
		return err
	}
	req := &request{Again: true}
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
	for _, id := range f.Erase {
		req.Erase = append(req.Erase, formsOf(records[:i], id)...)
	}
	targets, contents, err := s.restoreTargets(ctx, pool, records, later)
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
		return s.addRemovalJob(ctx, tx, "removal_scan", f.RemovalID, 0)
	})
}

// madeOf gives what the removals of the records made of a content, one after the
// other.
func madeOf(records []RemovalRecord, id format.ID) (out []format.ID) {
	for _, f := range records {
		for _, t := range f.Targets {
			if t.Kind == "content" && len(t.Replacement) == len(id) && bytes.Equal(t.ID, id[:]) {
				id = format.ID(t.Replacement)
				out = append(out, id)
			}
		}
	}
	return out
}

// erasedAs gives the new content of the first of the records that took the
// content whole, or a form that an earlier one had made of it. madeOf can miss
// that record: the mask of another pool leads it to other bytes.
func erasedAs(records []RemovalRecord, id format.ID) (format.ID, bool) {
	ids := []format.ID{id}
	for _, f := range records {
		var masked []format.ID
		for _, t := range f.Targets {
			if t.Kind != "content" || len(t.Replacement) != len(id) || !slices.Contains(ids, format.ID(t.ID)) {
				continue
			}
			if slices.Contains(f.Erase, format.ID(t.ID)) {
				return format.ID(t.Replacement), true
			}
			masked = append(masked, format.ID(t.Replacement))
		}
		ids = append(ids, masked...)
	}
	return format.ID{}, false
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

// erasedLater gives, by content of this pool, the new content of a later removal
// of another pool that erased it whole. This pool may only mask it: a masked
// form would stay, and a file that only has the bytes of such a form is not to
// go. So what the other pool erased, and what a removal of its pool, or one that
// runs here, had masked that from, get that new content at once, before this
// pool masks them.
func (s *Store) erasedLater(ctx context.Context, pool format.RowID, records []RemovalRecord, i int) (map[format.ID]*Content, error) {
	out := map[format.ID]*Content{}
	for j := i + 1; j < len(records); j++ {
		g := records[j]
		if g.Pool == records[i].Pool {
			continue
		}
		if here, err := s.runsIn(ctx, pool, &g); err != nil {
			return nil, err
		} else if !here {
			continue
		}
		for _, t := range g.Targets {
			// An LFS object that goes whole keeps its bytes and has no edit.
			if t.Kind != "content" || !slices.Contains(g.Erase, format.ID(t.ID)) || len(g.Edits[format.ID(t.ID).String()]) != 1 {
				continue
			}
			ids := []format.ID{format.ID(t.ID)}
			for _, h := range slices.Backward(records[:j]) {
				// The mask of a pool apart from this one and from that of g made
				// nothing of the files here.
				if h.Pool != g.Pool {
					if here, err := s.runsIn(ctx, pool, &h); err != nil {
						return nil, err
					} else if !here {
						continue
					}
				}
				for _, x := range h.Targets {
					if x.Kind == "content" && len(x.Replacement) == len(format.ID{}) &&
						slices.Contains(ids, format.ID(x.Replacement)) {
						ids = append(ids, format.ID(x.ID))
					}
				}
			}
			token := g.Edits[format.ID(t.ID).String()][0].New
			var c *Content
			for _, id := range ids {
				if out[id] != nil || slices.Contains(records[i].Erase, id) {
					continue
				}
				has, err := column(ctx, s.db.Read, `SELECT content_id FROM contents WHERE pool_id=$1 AND content_id=$2`, pool[:], id[:])
				if err != nil {
					return nil, err
				}
				if len(has) == 0 {
					continue
				}
				if c == nil {
					if c, err = s.writeFile(ctx, pool, bytes.NewReader(token), int64(len(token)), nil); err != nil {
						return nil, disk(err)
					}
				}
				out[id] = c
			}
		}
	}
	return out, nil
}

// newAgain stores the new content of a target whose old bytes are gone. made is
// what the removals made of it: the record keeps its id, and the purge only
// takes the files that hold a text. So the first of them that is still there
// stands in. Without one the whole content is erased.
func (s *Store) newAgain(ctx context.Context, pool format.RowID, records []RemovalRecord, made []format.ID) (*Content, error) {
	// A split that the backup does not know stored it under another pool.
	pools := []format.RowID{pool}
	for _, f := range records {
		if !slices.Contains(pools, f.Pool) {
			pools = append(pools, f.Pool)
		}
	}
	store := func(b []byte) (*Content, error) {
		c, err := s.writeFile(ctx, pool, bytes.NewReader(b), int64(len(b)), nil)
		return c, disk(err)
	}
	for _, id := range made {
		for _, in := range pools {
			var names []string
			prefix := "contents/" + in.String() + "/"
			if err := s.objects().List(ctx, prefix+id.String()[:2]+"/"+id.String()+".", func(object string, _ int64, _ time.Time) error {
				names = append(names, strings.TrimPrefix(object, prefix))
				return nil
			}); err != nil {
				return nil, err
			}
			for _, name := range names {
				b, err := s.readContent(ctx, &Content{pool: in, name: name})
				if errors.Is(err, format.ErrDamaged) {
					continue
				}
				if err != nil {
					return nil, err
				}
				c, err := store(b)
				if err != nil || c.ID == id {
					return c, err
				}
			}
		}
	}
	return store([]byte(wholeToken(newToken())))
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

// restoreTargets makes the new values of the first record of later again from
// what the backup has, so that the commits get the same git ids. The new tails
// wait for the run: the edits fit only what the removals before this one have
// left.
func (s *Store) restoreTargets(ctx context.Context, pool format.RowID, records, later []RemovalRecord) (out []removalTarget, contents []*Content, err error) {
	f := &later[0]
	all := slices.Clone(f.Targets)
	seen := map[string]bool{}
	for _, t := range all {
		seen[string(t.ID)] = true
	}
	erased, err := s.erasedLater(ctx, pool, records, len(records)-len(later))
	if err != nil {
		return nil, nil, err
	}
	// near are the records that can tell what became of a file here: those of the
	// request, and those that run in this pool. line are those of them that did
	// so: the rows of the request that ran before this one, whose targets withCase
	// may leave out, and from "from" on this removal and the later ones. apart are
	// the other records that ran before this one.
	var near, line, apart []RemovalRecord
	start, from := len(records)-len(later), 0
	for i, g := range records {
		if i == start {
			g, from = later[0], len(line)
		}
		if g.CaseID != f.CaseID {
			if here, err := s.runsIn(ctx, pool, &g); err != nil {
				return nil, nil, err
			} else if !here {
				if i < start {
					apart = append(apart, g)
				}
				continue
			}
		}
		near = append(near, g)
		if i >= start || g.CaseID == f.CaseID {
			line = append(line, g)
		}
	}
	named := func(id format.ID) bool {
		return slices.ContainsFunc(near, func(g RemovalRecord) bool {
			return slices.Contains(g.Erase, id) ||
				slices.ContainsFunc(g.Targets, func(t fileTarget) bool { return bytes.Equal(t.ID, id[:]) })
		})
	}
	// What a later removal wiped is gone for this one too, which takes it along. So
	// is what an earlier one of a pool apart wiped: a removal also sweeps the pools
	// that are gone. Of that, what a record near here names is left to it.
	for i, g := range slices.Concat(later, apart) {
		ids := slices.Clip(g.Dropped)
		for _, t := range g.Targets {
			if i > 0 && (t.Kind == "content" || t.Kind == "lfs") {
				ids = append(ids, t.ID)
			}
			// The purge also deletes a new content that nothing uses.
			if t.Kind == "content" && t.Replacement != nil {
				ids = append(ids, t.Replacement)
			}
		}
		for _, id := range ids {
			if !seen[string(id)] && (i < len(later) || !named(format.ID(id))) {
				seen[string(id)] = true
				all = append(all, fileTarget{Kind: "dropped", ID: id})
			}
		}
	}
	own := records[start] // f without what withCase added
	for _, t := range all {
		x := removalTarget{kind: t.Kind, id: format.ID(t.ID)}
		switch t.Kind {
		case "name":
			x.replacement = t.Replacement
		case "content", "dropped", "lfs":
			if erased[x.id] != nil {
				continue
			}
			lost, pointer, err := s.lostContent(ctx, pool, x.id)
			if err != nil {
				return nil, nil, err
			}
			// A dropped file that is still there is as any other.
			if t.Kind == "dropped" && !lost {
				continue
			}
			// files without rev lists every dropped file of the pool, also one that no
			// removal took: a split after the backup may have its bytes in its pool.
			if t.Kind == "dropped" && !named(x.id) {
				c, err := s.newAgain(ctx, pool, records, []format.ID{x.id})
				if err != nil {
					return nil, nil, err
				}
				if c.ID == x.id {
					contents = append(contents, c)
					continue
				}
				s.discard(true, c)
			}
			// The bytes of an object stay one, except where the backup has them
			// as a file that is gone: that one is replaced as any content.
			if t.Kind == "lfs" && (!lost || pointer) {
				break
			}
			x.kind = "content"
			switch {
			case pointer:
				x.kind = "lfs"
			case lost: // a removal wiped it
				made := line
				// What its own target became, it made: another row may have made
				// something else of the same bytes elsewhere.
				mine := slices.ContainsFunc(own.Targets, func(t fileTarget) bool { return t.Kind == "content" && bytes.Equal(t.ID, x.id[:]) })
				if mine {
					made = line[from:]
				}
				forms := madeOf(made, x.id)
				if !mine {
					if whole, ok := erasedAs(made, x.id); ok {
						forms = []format.ID{whole}
					}
				}
				c, err := s.newAgain(ctx, pool, records, forms)
				if err != nil {
					return nil, nil, err
				}
				contents, x.replacement = append(contents, c), c.ID[:]
			default:
				edits, has := f.Edits[x.id.String()]
				old, err := s.contentBytes(ctx, pool, x.id)
				if errors.Is(err, sql.ErrNoRows) {
					break // made after the backup, or gone
				}
				if err != nil {
					return nil, nil, err
				}
				if b := edited(old, edits); has && b != nil {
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
	for id, c := range erased {
		contents = append(contents, c)
		out = append(out, removalTarget{kind: "content", id: id, replacement: c.ID[:]})
	}
	return out, contents, nil
}
