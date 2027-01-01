package store

// The scan and the plan (removal.md, "Step 4: the scan").

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

const (
	scanStep = 200 // contents between two stored positions
	// µs: a row can commit 60 s after it took its time, and its time is from the
	// clock of one server, which can be 120 s behind that of another.
	scanSlack = 180_000_000
)

// progress is removals.position.
type progress struct {
	Purging bool         `json:"purging,omitempty"` // the steps "purge" were added
	Scanned []byte       `json:"scanned,omitempty"` // the last content that was searched
	Since   int64        `json:"since,omitempty"`   // what is newer is not searched yet
	Plan    *RemovalPlan `json:"plan,omitempty"`
	Base    *NewBase     `json:"base,omitempty"`
}

// job is a removal as one step of its job sees it.
type job struct {
	*removalRow
	req *request
	ns  needles
	p   progress
	// The contents that the last round searched.
	seen map[format.ID]bool
}

func (s *Store) loadJob(ctx context.Context, id format.RowID) (*job, error) {
	r, err := readRemoval(ctx, s.db.Read, id)
	if err != nil {
		return nil, err
	}
	req, err := parseRequest(r.request)
	if err != nil {
		return nil, err
	}
	j := &job{removalRow: r, req: req, ns: req.needles()}
	if r.position != nil {
		if err := json.Unmarshal(r.position, &j.p); err != nil {
			return nil, err
		}
	}
	return j, nil
}

func (s *Store) savePosition(ctx context.Context, j *job) error {
	b, err := json.Marshal(j.p)
	if err != nil {
		return err
	}
	return s.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE removals SET position=$1 WHERE removal_id=$2`, b, j.id[:])
		return err
	})
}

// RemovalState is what the job removal_run does next.
type RemovalState struct {
	State, Phase string
	Pool         format.RowID
	Repos        []RemovalRepo
	Purging      bool // the steps "purge" were added
}

// RemovalRepo is one repository that a removal holds.
type RemovalRepo struct {
	ID    format.RowID
	State string // closed, built, open
}

// RemovalStateOf reads it.
func (s *Store) RemovalStateOf(ctx context.Context, id format.RowID) (RemovalState, error) {
	r, err := readRemoval(ctx, s.db.Read, id)
	if err != nil {
		return RemovalState{}, err
	}
	repos, err := removalRepos(ctx, s.db.Read, id)
	out := RemovalState{State: r.state, Phase: r.phase, Pool: r.pool}
	if len(r.position) > 0 {
		var p progress
		if err := json.Unmarshal(r.position, &p); err != nil {
			return out, err
		}
		out.Purging = p.Purging
	}
	for _, x := range repos {
		out.Repos = append(out.Repos, RemovalRepo{x.repo, x.state})
	}
	return out, err
}

// idList reads a column of ids.
func idList(ctx context.Context, q querier, stmt string, args ...any) (out []format.ID, err error) {
	err = each(ctx, q, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			out = append(out, format.ID(id))
		}
		return err
	}, stmt, args...)
	return out, err
}

type storedContent struct {
	Content
	pointerOnly bool // only LFS names it
	created     int64
}

// contentsSince gives the contents of the pool that were made from then on, in
// order of id and after the one that was searched last.
func (s *Store) contentsSince(ctx context.Context, pool format.RowID, since int64, after []byte, limit int) (out []storedContent, err error) {
	if after == nil {
		after = []byte{}
	}
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id []byte
		var c storedContent
		var lfs, listed int
		err := rows.Scan(&id, &c.name, &c.Size, &c.created, &lfs, &listed)
		if err == nil {
			c.ID, c.pool, c.pointerOnly = format.ID(id), pool, lfs != 0 && listed == 0
			out = append(out, c)
		}
		return err
	}, `SELECT c.content_id, c.file_name, c.size, c.created_at,
		CASE WHEN EXISTS (SELECT 1 FROM lfs_objects l WHERE l.pool_id=c.pool_id AND l.oid=c.content_id) THEN 1 ELSE 0 END,
		CASE WHEN EXISTS (SELECT 1 FROM changeset_files f WHERE f.pool_id=c.pool_id AND f.content_id=c.content_id) THEN 1 ELSE 0 END
		FROM contents c WHERE c.pool_id=$1 AND c.created_at>=$2 AND c.content_id>$3 ORDER BY c.content_id LIMIT $4`,
		pool[:], since, after, limit)
	return out, err
}

// searchFile gives the place in ns of a needle that the content holds, or -1.
// It reads past the cache: a removal must not fill it again with what goes.
func (s *Store) searchFile(ctx context.Context, c *Content, ns needles) (int, error) {
	found, damaged, err := s.searchStored(ctx, c, ns)
	if err == nil && damaged {
		err = fmt.Errorf("%w: content %s", format.ErrDamaged, c.ID)
	}
	return found, disk(err)
}

// search adds the targets that are there now: contents and texts made from
// since on. A crash between two steps only repeats some.
func (s *Store) search(ctx context.Context, j *job, since int64) error {
	add := func(kind string, id format.ID) error {
		return s.update(ctx, func(tx *sql.Tx) error { return insertTarget(ctx, tx, j.id, j.pool, kind, id) })
	}
	after := []byte(nil)
	if since == 0 {
		after = j.p.Scanned
	}
	// What a row of this removal made is the new text, not a target.
	made, taken := map[format.ID]bool{}, map[format.ID]bool{}
	targets, err := removalTargets(ctx, s.db.Read, j.id)
	if err != nil {
		return err
	}
	for _, t := range targets {
		if t.kind == "content" && len(t.replacement) == 32 {
			made[format.ID(t.replacement)] = true
		}
		if t.kind == "content" || t.kind == "lfs" {
			taken[t.id] = true
		}
	}
	saveRequest := func(tx *sql.Tx) error {
		b, err := json.Marshal(j.req)
		if err != nil {
			return err
		}
		// A cancel or a from since the job was read has deleted the request.
		_, err = tx.ExecContext(ctx, `UPDATE removals SET request=$1 WHERE removal_id=$2
			AND state IN ('blocked','running')`, b, j.id[:])
		return err
	}
	for len(j.ns) > 0 {
		batch, err := s.contentsSince(ctx, j.pool, since, after, scanStep)
		if err != nil {
			return err
		}
		var read []storedContent
		var list []*Content
		for i, c := range batch {
			after = c.ID[:]
			if j.seen != nil {
				j.seen[c.ID] = true
			}
			if !made[c.ID] {
				read, list = append(read, c), append(list, &batch[i].Content)
			}
		}
		at, errs := s.searchEach(ctx, j.ns, list)
		for i, c := range read {
			found, err := at[i], errs[i]
			// A restore of a backup: the run before this one wiped the file.
			gone := errors.Is(err, fs.ErrNotExist)
			if gone && taken[c.ID] {
				continue
			}
			// Also one that its record cannot name, as a file that came during the
			// removal: the bytes are gone, so it goes whole. Two servers, whose clocks may
			// differ, can have given the two times. In a bucket also an older one that no
			// path keeps.
			late := gone && j.startedAt.Valid && c.created >= j.startedAt.Int64-scanSlack
			if gone && !late && s.bucket != nil {
				if !c.pointerOnly {
					// As a version that came after the plan: only if no path keeps it.
					goes, err := lateVersions(ctx, s.db.Read, j, []format.ID{c.ID})
					if err != nil {
						return err
					}
					late = len(goes) > 0
				}
			}
			if err != nil && !late {
				return err
			}
			if !late && found < 0 {
				continue
			}
			kind := "content"
			if c.pointerOnly {
				kind = "lfs"
			} else if late {
				j.req.Erase = append(j.req.Erase, c.ID)
				// Both at once, and before the position moves past the content.
				if err := s.update(ctx, func(tx *sql.Tx) error {
					if err := insertTarget(ctx, tx, j.id, j.pool, kind, c.ID); err != nil {
						return err
					}
					return saveRequest(tx)
				}); err != nil {
					return err
				}
				continue
			}
			if err := add(kind, c.ID); err != nil {
				return err
			}
		}
		if since == 0 {
			j.p.Scanned = after
			if err := s.savePosition(ctx, j); err != nil {
				return err
			}
			fault.Point("removal.scan")
		}
		if len(batch) < scanStep {
			break
		}
	}
	for _, q := range []struct{ kind, stmt string }{
		{"tail", `SELECT changeset_id, tail FROM changesets WHERE pool_id=$1 AND created_at>=$2`},
		{"tag", `SELECT tag_id, tail FROM tags WHERE pool_id=$1 AND created_at>=$2`},
	} {
		var found []format.ID
		err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
			var id, text []byte
			err := rows.Scan(&id, &text)
			if err == nil && j.ns.in(text) {
				found = append(found, format.ID(id))
			}
			return err
		}, q.stmt, j.pool[:], since)
		if err != nil {
			return err
		}
		for _, id := range found {
			if err := add(q.kind, id); err != nil {
				return err
			}
		}
	}
	// Path names, and every version of the paths of files without rev.
	var names, whole []format.ID
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var path, content []byte
		if err := rows.Scan(&path, &content); err != nil {
			return err
		}
		for part := range bytes.SplitSeq(path, []byte{'/'}) {
			if j.ns.in(part) {
				names = append(names, sha256.Sum256(part))
			}
		}
		if content != nil && j.req.erasesPath(path) && !made[format.ID(content)] {
			whole = append(whole, format.ID(content))
		}
		return nil
	}, `SELECT DISTINCT f.path, f.content_id FROM changeset_files f JOIN changesets c
		ON c.pool_id=f.pool_id AND c.changeset_id=f.changeset_id WHERE f.pool_id=$1 AND c.created_at>=$2`, j.pool[:], since)
	if err != nil {
		return err
	}
	for _, id := range names {
		if err := add("name", id); err != nil {
			return err
		}
	}
	// Names stand in too many answers to hide one of them (removal.md, "Step 3:
	// the block").
	if len(names) > 0 && !j.whole {
		if err := s.update(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE removals SET whole_repo=1 WHERE removal_id=$1`, j.id[:])
			return err
		}); err != nil {
			return err
		}
		j.whole = true
	}
	if j.req.Again {
		if whole, err = s.notErased(ctx, j.pool, whole); err != nil {
			return err
		}
	}
	// The plan has shown what the scan takes; later only some versions go.
	if j.phase != "scan" {
		if whole, err = lateVersions(ctx, s.db.Read, j, whole); err != nil {
			return err
		}
	}
	for _, id := range whole {
		if err := add("content", id); err != nil {
			return err
		}
	}
	if len(whole) > 0 {
		j.req.Erase = append(j.req.Erase, whole...)
		return s.update(ctx, saveRequest)
	}
	return nil
}

// notErased leaves out the tokens that no record says were erased again. A
// restore erased them before this removal got here, and a new token would give
// new git ids also in repositories that this removal does not rebuild.
func (s *Store) notErased(ctx context.Context, pool format.RowID, ids []format.ID) ([]format.ID, error) {
	var records []RemovalRecord
	var out []format.ID
	var err error
	for _, id := range ids {
		var size int64
		if err := s.db.Read.QueryRowContext(ctx, `SELECT size FROM contents WHERE pool_id=$1 AND content_id=$2`,
			pool[:], id[:]).Scan(&size); err != nil {
			return nil, err
		}
		var b []byte
		if size == tokenSize {
			if b, err = s.contentBytes(ctx, pool, id); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, format.ErrDamaged) {
				return nil, err
			}
		}
		if wholeContent.Match(b) {
			if records == nil {
				if records, err = s.removalFiles(ctx); err != nil {
					return nil, err
				}
			}
			if !slices.ContainsFunc(records, func(f RemovalRecord) bool { return f.Edits[id.String()] != nil }) {
				continue
			}
		}
		out = append(out, id)
	}
	return out, nil
}

// lateVersions keeps, of the contents that came to an erased path after the
// plan, those that the removal takes. One that a file which stays has too is
// left: that file would go with it, and a rewritten changeset with it gets no
// new form again. The empty one holds no text.
func lateVersions(ctx context.Context, q querier, j *job, ids []format.ID) (out []format.ID, err error) {
	for _, id := range ids {
		if id == sha256.Sum256(nil) {
			continue
		}
		stays := false
		err := each(ctx, q, func(rows *sql.Rows) error {
			var path []byte
			err := rows.Scan(&path)
			stays = stays || !j.req.erasesPath(path)
			return err
		}, `SELECT path FROM changeset_files WHERE pool_id=$1 AND content_id=$2`, j.pool[:], id[:])
		if err != nil {
			return nil, err
		}
		if !stays {
			out = append(out, id)
		}
	}
	return out, nil
}

type node struct {
	id, tree                   format.ID
	git                        format.GitID
	fix                        []byte
	generation, created, chain int64
	depth                      int64
	parents                    []format.ID
}

// graph is all changesets of a pool, parents before children.
//
// shortcut: in memory, 200 bytes each; a pass in SQL when a pool has millions.
type graph struct {
	nodes map[format.ID]*node
	order []*node
}

func (s *Store) graph(ctx context.Context, pool format.RowID) (*graph, error) {
	g := &graph{nodes: map[format.ID]*node{}}
	err := s.view(ctx, func(tx *sql.Tx) error {
		g.nodes, g.order = map[format.ID]*node{}, nil
		err := each(ctx, tx, func(rows *sql.Rows) error {
			var id, git, tree []byte
			n := &node{}
			err := rows.Scan(&id, &git, &tree, &n.fix, &n.generation, &n.created, &n.chain, &n.depth)
			if err == nil {
				n.id, n.git, n.tree = format.ID(id), format.GitID(git), format.ID(tree)
				g.nodes[n.id], g.order = n, append(g.order, n)
			}
			return err
		}, `SELECT changeset_id, git_id, tree_id, git_tree_fix, generation, created_at, chain_id, depth
			FROM changesets WHERE pool_id=$1 ORDER BY generation, changeset_id`, pool[:])
		if err != nil {
			return err
		}
		return each(ctx, tx, func(rows *sql.Rows) error {
			var id, parent []byte
			err := rows.Scan(&id, &parent)
			if n := g.nodes[format.ID(id)]; err == nil && n != nil {
				n.parents = append(n.parents, format.ID(parent))
			}
			return err
		}, `SELECT changeset_id, parent_id FROM changeset_parents WHERE pool_id=$1 ORDER BY changeset_id, position`, pool[:])
	})
	return g, err
}

type poolTag struct {
	id, changeset format.ID
	target        *format.ID // a tag that this one names
	git           format.GitID
	created       int64
}

func poolTags(ctx context.Context, q querier, pool format.RowID) (out map[format.ID]*poolTag, err error) {
	out = map[format.ID]*poolTag{}
	err = each(ctx, q, func(rows *sql.Rows) error {
		var id, git, changeset, target []byte
		t := &poolTag{}
		err := rows.Scan(&id, &git, &changeset, &target, &t.created)
		if err == nil {
			t.id, t.git, t.changeset = format.ID(id), format.GitID(git), format.ID(changeset)
			if target != nil {
				x := format.ID(target)
				t.target = &x
			}
			out[t.id] = t
		}
		return err
	}, `SELECT tag_id, git_id, changeset_id, target_tag_id, created_at FROM tags WHERE pool_id=$1`, pool[:])
	return out, err
}

// targetSet is the block list of one removal, by kind.
type targetSet map[string]map[format.ID][]byte // id -> replacement

func (s *Store) targetSet(ctx context.Context, q querier, removal format.RowID) (targetSet, []removalTarget, error) {
	all, err := removalTargets(ctx, q, removal)
	out := targetSet{"content": {}, "lfs": {}, "tail": {}, "tag": {}, "name": {}}
	for _, t := range all {
		out[t.kind][t.id] = t.replacement
	}
	return out, all, err
}

// removes says whether the content is one that no new copy may have.
func (t targetSet) removes(id format.ID) bool {
	_, content := t["content"][id]
	_, object := t["lfs"][id]
	return content || object
}

func (t targetSet) name(part []byte) ([]byte, bool) {
	r, ok := t["name"][sha256.Sum256(part)]
	return r, ok
}

// affected gives the changesets and tags that get a new form: those that hold a
// target, and all that follow them.
func (s *Store) affected(ctx context.Context, pool format.RowID, g *graph, tags map[format.ID]*poolTag, t targetSet) (changesets, tagged map[format.ID]bool, err error) {
	changesets, tagged = map[format.ID]bool{}, map[format.ID]bool{}
	for id := range t["tail"] {
		// A restore has targets that the backup does not know.
		if g.nodes[id] != nil {
			changesets[id] = true
		}
	}
	for id := range t["content"] {
		holders, err := idList(ctx, s.db.Read, `SELECT changeset_id FROM changeset_files WHERE pool_id=$1 AND content_id=$2`, pool[:], id[:])
		if err != nil {
			return nil, nil, err
		}
		for _, h := range holders {
			changesets[h] = true
		}
	}
	if len(t["name"]) > 0 {
		err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
			var id, path []byte
			if err := rows.Scan(&id, &path); err != nil {
				return err
			}
			for part := range bytes.SplitSeq(path, []byte{'/'}) {
				if _, ok := t.name(part); ok {
					changesets[format.ID(id)] = true
				}
			}
			return nil
		}, `SELECT changeset_id, path FROM changeset_files WHERE pool_id=$1`, pool[:])
		if err != nil {
			return nil, nil, err
		}
	}
	for _, n := range g.order {
		if slices.ContainsFunc(n.parents, func(p format.ID) bool { return changesets[p] }) {
			changesets[n.id] = true
		}
	}
	var visit func(x *poolTag) bool
	seen := map[format.ID]bool{}
	visit = func(x *poolTag) bool {
		if seen[x.id] {
			return tagged[x.id]
		}
		seen[x.id] = true
		_, hit := t["tag"][x.id]
		switch {
		case x.target == nil:
			hit = hit || changesets[x.changeset]
		case tags[*x.target] != nil:
			hit = visit(tags[*x.target]) || hit
		}
		tagged[x.id] = hit
		return hit
	}
	for _, x := range tags {
		if !visit(x) {
			delete(tagged, x.id)
		}
	}
	return changesets, tagged, nil
}

// reachedBy gives the changesets that a repository can show: what its branches
// reached and what its drafts hold.
func (s *Store) reachedBy(ctx context.Context, repo format.RowID, g *graph) (map[format.ID]bool, error) {
	chains := map[int64]int64{}
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var chain, depth int64
		err := rows.Scan(&chain, &depth)
		chains[chain] = depth
		return err
	}, `SELECT chain_id, depth FROM reached WHERE repo_id=$1`, repo[:])
	if err != nil {
		return nil, err
	}
	out := map[format.ID]bool{}
	for _, n := range g.order {
		if chains[n.chain] >= n.depth {
			out[n.id] = true
		}
	}
	stack, err := idList(ctx, s.db.Read, `SELECT changeset_id FROM drafts WHERE repo_id=$1
		UNION SELECT changeset_id FROM refs WHERE repo_id=$1`, repo[:])
	for len(stack) > 0 {
		n := g.nodes[stack[len(stack)-1]]
		stack = stack[:len(stack)-1]
		if n != nil && !out[n.id] {
			out[n.id] = true
			stack = append(stack, n.parents...)
		}
	}
	return out, err
}

// ErrEarlier says that another removal of the pool runs first.
var ErrEarlier = fmt.Errorf("%w: an earlier removal of the pool runs first", db.ErrUnavailable)

// RemovalScan is the job removal_scan. With the phase ready it gives each
// repository without an affected changeset the step "clean", which opens it at
// its home.
func (s *Store) RemovalScan(ctx context.Context, id format.RowID) error {
	j, err := s.loadJob(ctx, id)
	if err != nil || !j.open() || j.phase != "scan" {
		return err
	}
	// A restore runs its files one after the other: each rewrites what the one
	// before it left.
	if j.state == "running" {
		var earlier int
		if err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM removals WHERE pool_id=$1 AND state='running'
			AND (started_at<$2 OR started_at=$2 AND removal_id<$3)`, j.pool[:], j.startedAt.Int64, j.id[:]).Scan(&earlier); err != nil {
			return err
		}
		if earlier > 0 {
			return ErrEarlier
		}
	}
	// The rounds search from the start of the first scan: one that runs again
	// goes on below what it searched last, and would miss what was made since.
	if j.p.Since == 0 {
		j.p.Since = now() - scanSlack
		if err := s.savePosition(ctx, j); err != nil {
			return err
		}
	}
	if err := s.search(ctx, j, 0); err != nil {
		return err
	}
	// What came meanwhile, or before a crash, with a lower id than the last one.
	if err := s.search(ctx, j, j.p.Since); err != nil {
		return err
	}
	targets, all, err := s.targetSet(ctx, s.db.Read, j.id)
	if err != nil {
		return err
	}
	g, err := s.graph(ctx, j.pool)
	if err != nil {
		return err
	}
	tags, err := poolTags(ctx, s.db.Read, j.pool)
	if err != nil {
		return err
	}
	changed, tagged, err := s.affected(ctx, j.pool, g, tags, targets)
	if err != nil {
		return err
	}
	repos, err := removalRepos(ctx, s.db.Read, j.id)
	if err != nil {
		return err
	}
	plan, reach, err := s.removalPlan(ctx, j, g, tags, targets, changed, tagged, repos)
	if err != nil {
		return err
	}
	var clean []format.RowID
	for i, x := range repos {
		// A path or a literal that the whole repository hides stays hidden.
		if x.state == "closed" && !j.whole && !reach[i] {
			clean = append(clean, x.repo)
		}
	}
	plan2 := planID(all, repos)
	j.p.Plan, j.p.Scanned = plan, nil
	position, err := json.Marshal(j.p)
	if err != nil {
		return err
	}
	err = s.update(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE removals SET phase='ready', position=$1, plan_id=$2, last_error=NULL
			WHERE removal_id=$3 AND phase='scan' AND state IN ('blocked','running')`, position, plan2[:], j.id[:])
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		if j.state != "running" { // a restore does not wait for removal_start
			// The steps of a scan before this one go: what was clean then may not
			// be now.
			if err := dropSteps(ctx, tx, j.id); err != nil {
				return err
			}
			return s.addSteps(ctx, tx, j.id, "clean", clean)
		}
		return s.begin(ctx, tx, j.removalRow, nil, repos)
	})
	return err
}

// RemovalOpenClean opens a repository that the removal does not change, between
// the scan and the copies.
func (s *Store) RemovalOpenClean(ctx context.Context, removal, repo format.RowID) error {
	err := s.removalTx(ctx, func(tx *sql.Tx) error {
		r, err := readRemoval(ctx, tx, removal)
		if err != nil || !r.open() || r.phase != "ready" && r.phase != "rewrite" {
			return err
		}
		var state string
		err = tx.QueryRowContext(ctx, `SELECT state FROM removal_repos WHERE removal_id=$1 AND repo_id=$2`,
			removal[:], repo[:]).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) || err == nil && state != "closed" {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.openRepo(ctx, tx, removal, repo); err != nil {
			return err
		}
		// A snapshot of the copy from before can hold what a repack has pruned
		// since.
		if _, err := tx.ExecContext(ctx, `DELETE FROM snapshots WHERE repo_id=$1 AND kind='copy'`, repo[:]); err != nil {
			return err
		}
		if s.bucket == nil {
			return nil
		}
		return s.due(ctx, tx, "snapshot/"+repo.String(), "snapshot", repo, 0)
	})
	if err == nil {
		s.Wake(repo)
	}
	return err
}

// PlanPath is a path with versions of a text that is to be removed.
type PlanPath struct {
	Path     string   `json:"path"`
	Versions int      `json:"versions"`           // of the whole pool; 0 for one who is no server_admin
	StillIn  []string `json:"still_in,omitempty"` // repo:branch where it is in the present files
	Repos    []string `json:"repos"`
}

// PlanChange is a changeset that a plan names.
type PlanChange struct {
	ChangesetID format.ID `json:"changeset_id"`
	CommittedAt int64     `json:"committed_at"`
	Author      string    `json:"author"`
}

// PlanPlace is a ref or a rule whose name holds a literal. A person changes it
// before the start.
type PlanPlace struct {
	Kind string `json:"kind"`
	Repo string `json:"repo,omitempty"`
}

// RemovalPlan is what removal_get shows. It never holds a removed text.
type RemovalPlan struct {
	Paths         []PlanPath  `json:"paths,omitempty"`
	First         *PlanChange `json:"first,omitempty"`
	Messages      []format.ID `json:"messages,omitempty"` // changesets whose text changes
	Tags          int         `json:"tags,omitempty"`
	Names         int         `json:"names,omitempty"`
	Objects       int         `json:"lfs_objects,omitempty"`
	Places        []PlanPlace `json:"places,omitempty"`
	Drafts        int         `json:"drafts,omitempty"`
	Repositories  []string    `json:"repositories"`
	GitIDs        int         `json:"git_ids"`
	Signatures    int         `json:"signatures_lost,omitempty"`
	OldIDMessages []format.ID `json:"old_ids_in_messages,omitempty"` // on branches that stay
	Seconds       int         `json:"estimated_seconds"`
	Warnings      []string    `json:"warnings,omitempty"`
}

// only keeps what the named repositories hold.
func (p *RemovalPlan) only(own []string) *RemovalPlan {
	mine := func(r string) bool { return slices.Contains(own, r) }
	out := &RemovalPlan{Repositories: []string{}}
	for _, r := range p.Repositories {
		if mine(r) {
			out.Repositories = append(out.Repositories, r)
		}
	}
	for _, x := range p.Paths {
		x.Repos = slices.DeleteFunc(slices.Clone(x.Repos), func(r string) bool { return !mine(r) })
		x.StillIn = slices.DeleteFunc(slices.Clone(x.StillIn), func(at string) bool {
			repo, _, _ := strings.Cut(at, ":")
			return !mine(repo)
		})
		if len(x.Repos) > 0 {
			x.Versions = 0 // counted over the pool, with what other forks hold
			out.Paths = append(out.Paths, x)
		}
	}
	for _, x := range p.Places {
		if mine(x.Repo) {
			out.Places = append(out.Places, x)
		}
	}
	return out
}

const planList = 1000 // entries of a list in a plan

// plan also says, for each repository, whether it can show an affected changeset.
func (s *Store) removalPlan(ctx context.Context, j *job, g *graph, tags map[format.ID]*poolTag, t targetSet,
	changed, tagged map[format.ID]bool, repos []removalRepo) (*RemovalPlan, []bool, error) {
	p := &RemovalPlan{Repositories: []string{}, Names: len(t["name"]), Objects: len(t["lfs"]), Tags: len(tagged),
		GitIDs: len(changed) + len(tagged)}
	reach := make([]bool, len(repos))
	clean := func(b []byte) string { return strings.ToValidUTF8(string(j.ns.replace(b)), "?") }
	byPath := map[string]*PlanPath{}
	var names []string
	reached := make([]map[format.ID]bool, len(repos))
	for i, x := range repos {
		r, err := findRepo(ctx, s.db.Read, x.repo.String())
		if err != nil {
			return nil, nil, err
		}
		names = append(names, r.Name)
		p.Repositories = append(p.Repositories, r.Name)
		if reached[i], err = s.reachedBy(ctx, x.repo, g); err != nil {
			return nil, nil, err
		}
		for c := range changed {
			reach[i] = reach[i] || reached[i][c]
		}
		var drafts []format.ID
		if drafts, err = idList(ctx, s.db.Read, `SELECT changeset_id FROM drafts WHERE repo_id=$1`, x.repo[:]); err != nil {
			return nil, nil, err
		}
		for _, d := range drafts {
			if changed[d] {
				p.Drafts++
			}
		}
		for _, q := range []struct{ kind, stmt string }{
			{"ref", `SELECT name FROM refs WHERE repo_id=$1`},
			{"ref_rule", `SELECT pattern FROM ref_rules WHERE repo_id=$1`},
			{"path_rule", `SELECT pattern FROM path_rules WHERE repo_id=$1`},
			{"repository", `SELECT name FROM repos WHERE repo_id=$1`},
			{"default_branch", `SELECT default_branch FROM repos WHERE repo_id=$1`},
			{"follow", `SELECT url FROM follows WHERE repo_id=$1`},
		} {
			err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
				var text string
				err := rows.Scan(&text)
				if err == nil && j.ns.in([]byte(text)) {
					p.Places = append(p.Places, PlanPlace{q.kind, r.Name})
				}
				return err
			}, q.stmt, x.repo[:])
			if err != nil {
				return nil, nil, err
			}
		}
		var follows int
		if err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM follows WHERE repo_id=$1 AND state<>'stopped'`,
			x.repo[:]).Scan(&follows); err != nil {
			return nil, nil, err
		}
		if follows > 0 {
			p.Warnings = append(p.Warnings, r.Name+" follows another host, which has the text too; the start ends the follow")
		}
	}

	versions := map[string]map[format.ID]bool{}
	for content := range t["content"] {
		err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
			var path, changeset []byte
			if err := rows.Scan(&path, &changeset); err != nil {
				return err
			}
			key := string(path)
			x := byPath[key]
			if x == nil {
				x = &PlanPath{Path: clean(path), Repos: []string{}}
				byPath[key], versions[key] = x, map[format.ID]bool{}
			}
			versions[key][content] = true
			for i := range repos {
				if reached[i][format.ID(changeset)] && !slices.Contains(x.Repos, names[i]) {
					x.Repos = append(x.Repos, names[i])
				}
			}
			return nil
		}, `SELECT path, changeset_id FROM changeset_files WHERE pool_id=$1 AND content_id=$2`, j.pool[:], content[:])
		if err != nil {
			return nil, nil, err
		}
	}
	paths := slices.Sorted(maps.Keys(byPath))
	for _, key := range paths[:min(len(paths), planList)] {
		x := byPath[key]
		x.Versions = len(versions[key])
		for i, repo := range repos {
			var heads []struct {
				name string
				tree format.ID
			}
			err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
				var name string
				var tree []byte
				err := rows.Scan(&name, &tree)
				if err == nil {
					heads = append(heads, struct {
						name string
						tree format.ID
					}{name, format.ID(tree)})
				}
				return err
			}, `SELECT r.name, c.tree_id FROM refs r JOIN changesets c ON c.pool_id=r.pool_id AND c.changeset_id=r.changeset_id
				WHERE r.repo_id=$1 AND r.name LIKE 'refs/heads/%'`, repo.repo[:])
			if err != nil {
				return nil, nil, err
			}
			for _, h := range heads {
				e, found, err := s.at(ctx, j.pool, h.tree, []byte(key))
				if err != nil {
					return nil, nil, err
				}
				if found && versions[key][e.ID] {
					x.StillIn = append(x.StillIn, names[i]+":"+clean([]byte(h.name)))
				}
			}
		}
		p.Paths = append(p.Paths, *x)
	}

	var signed int
	var messages []format.ID
	for _, n := range g.order {
		if _, ok := t["tail"][n.id]; ok && len(messages) < planList {
			messages = append(messages, n.id)
		}
		if !changed[n.id] {
			continue
		}
		var tail []byte
		if err := s.db.Read.QueryRowContext(ctx, `SELECT tail FROM changesets WHERE pool_id=$1 AND changeset_id=$2`,
			j.pool[:], n.id[:]).Scan(&tail); err != nil {
			return nil, nil, err
		}
		if len(format.Unsigned(tail)) != len(tail) {
			signed++
		}
		if p.First == nil {
			author, _, _ := bytes.Cut(tail, []byte{'\n'})
			name, _, _ := bytes.Cut(bytes.TrimPrefix(author, []byte("author ")), []byte{'>'})
			var at int64
			if err := s.db.Read.QueryRowContext(ctx, `SELECT committed_at FROM changesets WHERE pool_id=$1 AND changeset_id=$2`,
				j.pool[:], n.id[:]).Scan(&at); err != nil {
				return nil, nil, err
			}
			p.First = &PlanChange{n.id, at, clean(append(slices.Clone(name), '>'))}
		}
	}
	p.Messages, p.Signatures = messages, signed

	// Messages that stay and name an id that goes.
	old := newOldIDs()
	for _, n := range g.order {
		old.add(n.git)
		if changed[n.id] {
			old.to[n.git.String()] = ""
		}
	}
	for _, x := range tags {
		old.add(x.git)
		if tagged[x.id] {
			old.to[x.git.String()] = ""
		}
	}
	old.sort()
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id, tail []byte
		err := rows.Scan(&id, &tail)
		if err == nil && !changed[format.ID(id)] && len(old.named(message(tail))) > 0 && len(p.OldIDMessages) < planList {
			p.OldIDMessages = append(p.OldIDMessages, format.ID(id))
		}
		return err
	}, `SELECT changeset_id, tail FROM changesets WHERE pool_id=$1`, j.pool[:])
	if err != nil {
		return nil, nil, err
	}

	var total, contents int64
	if err := s.db.Read.QueryRowContext(ctx, `SELECT COALESCE(sum(size),0), count(*) FROM contents WHERE pool_id=$1`,
		j.pool[:]).Scan(&total, &contents); err != nil {
		return nil, nil, err
	}
	// The rates of the measurement in removal.md.
	p.Seconds = int(total/(50<<20)) + p.GitIDs/150 + 1
	var empty int
	if err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM removal_targets t JOIN contents c
		ON c.pool_id=t.pool_id AND c.content_id=t.target_id WHERE t.removal_id=$1 AND t.kind='content' AND c.size=0`,
		j.id[:]).Scan(&empty); err != nil {
		return nil, nil, err
	}
	if empty > 0 {
		p.Warnings = append(p.Warnings, "a content to remove is empty: every empty file of the pool changes, and new ones are refused")
	}
	if len(t["content"]) > 1000 {
		p.Warnings = append(p.Warnings, "more than 1,000 contents match: the literal is probably too short")
	}
	if len(g.order) > 20 && len(changed) > len(g.order)/2 && len(t["content"]) > int(contents)/2 {
		p.Warnings = append(p.Warnings, "most contents and changesets match: the literal is probably too short")
	}
	if j.req.Lost > 0 {
		p.Warnings = append(p.Warnings, fmt.Sprintf("after a restore %d files are erased whole: their bytes are gone, and no record tells what they became", j.req.Lost))
	}
	if j.req.Elsewhere > 0 {
		p.Warnings = append(p.Warnings, fmt.Sprintf("after a restore %d files are erased whole that a removal erased in another repository of the pool", j.req.Elsewhere))
	}
	return p, reach, nil
}

// at is the entry of a path below a root tree.
func (s *Store) at(ctx context.Context, pool format.RowID, tree format.ID, path []byte) (format.Entry, bool, error) {
	for {
		name, rest, more := bytes.Cut(path, []byte{'/'})
		n, err := s.tree(ctx, pool, tree)
		if err != nil {
			return format.Entry{}, false, err
		}
		e := entry(n, name)
		if e == nil || more && e.Mode < format.ModeDir {
			return format.Entry{}, false, nil
		}
		if !more {
			return *e, true, nil
		}
		tree, path = e.ID, rest
	}
}
