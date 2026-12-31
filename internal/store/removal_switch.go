package store

// The switch, the purge and the file for a restore (removal.md, "Step 7" and
// "Snapshots, backups and restore").

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// NewBase is a base without the removed objects, built before the switch.
type NewBase struct {
	ID    format.RowID   `json:"id"`
	Repo  format.RowID   `json:"repo"`
	Epoch int64          `json:"epoch"`
	Files []SnapshotFile `json:"files"`
	Tips  []format.GitID `json:"tips"`
	Size  int64          `json:"size"`
}

// RemovalNextNo is the removal number that repo will have after the switch of
// this removal: the files of a new base are named with it.
func (s *Store) RemovalNextNo(ctx context.Context, id, repo format.RowID) (int64, error) {
	n, err := s.RemovalNo(ctx, repo)
	if err != nil {
		return 0, err
	}
	repos, err := removalRepos(ctx, s.db.Read, id)
	if slices.ContainsFunc(repos, func(x removalRepo) bool { return x.repo == repo }) {
		n++
	}
	return n, err
}

// RemovalBase reads and stores what the copies phase made of the base.
func (s *Store) RemovalBase(ctx context.Context, id format.RowID, set *NewBase) (*NewBase, error) {
	j, err := s.loadJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if set != nil {
		j.p.Base = set
		return set, s.savePosition(ctx, j)
	}
	return j.p.Base, nil
}

// RemovalView is what the new copies are made from: the rows, with the new
// values where the removal has them.
type RemovalView struct {
	s       *Store
	pool    format.RowID
	g       *graph
	tags    map[format.ID]*poolTag
	changed map[format.ID]bool
	tagged  map[format.ID]bool
	done    map[format.ID]*rewrite
	byGit   map[format.GitID]format.ID
}

// RemovalRound rewrites what is new and gives the view of this moment.
func (s *Store) RemovalRound(ctx context.Context, id format.RowID) (*RemovalView, error) {
	j, err := s.loadJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := s.round(ctx, j); err != nil {
		return nil, err
	}
	return s.RemovalViewOf(ctx, id)
}

// RemovalViewOf gives the view of the last round from the rows, and writes
// nothing. An object that came after that round began and has no new form was
// not searched: the view does not know it.
func (s *Store) RemovalViewOf(ctx context.Context, id format.RowID) (*RemovalView, error) {
	r, err := readRemoval(ctx, s.db.Read, id)
	if err != nil {
		return nil, err
	}
	var p progress
	if len(r.position) > 0 {
		if err := json.Unmarshal(r.position, &p); err != nil {
			return nil, err
		}
	}
	v := &RemovalView{s: s, pool: r.pool, byGit: map[format.GitID]format.ID{}}
	if v.tags, err = poolTags(ctx, s.db.Read, r.pool); err != nil {
		return nil, err
	}
	if v.g, err = s.graph(ctx, r.pool); err != nil {
		return nil, err
	}
	targets, _, err := s.targetSet(ctx, s.db.Read, id)
	if err != nil {
		return nil, err
	}
	if v.changed, v.tagged, err = s.affected(ctx, r.pool, v.g, v.tags, targets); err != nil {
		return nil, err
	}
	if v.done, err = rewrites(ctx, s.db.Read, id); err != nil {
		return nil, err
	}
	know := func(git format.GitID, id format.ID, created int64) {
		if created < p.Since || v.done[id] != nil {
			v.byGit[git] = id
		}
	}
	for _, n := range v.g.order {
		know(n.git, n.id, n.created)
	}
	for _, t := range v.tags {
		know(t.git, t.id, t.created)
	}
	return v, nil
}

// Map gives the git id that an object has after the removal. ok is false for an
// object that came after the view and builds on one that changes: the copy gets
// it when it is brought up to date.
func (v *RemovalView) Map(git format.GitID) (format.GitID, bool) {
	id, known := v.byGit[git]
	if !known {
		return git, false
	}
	if w := v.done[id]; w != nil {
		return w.git, true
	}
	return git, !v.changed[id] && !v.tagged[id]
}

// Changes says whether a new form of the object is in the view.
func (v *RemovalView) Changes(git format.GitID) bool { return v.done[v.byGit[git]] != nil }

// Old gives the git ids that no new copy may have.
func (v *RemovalView) Old() (out []format.GitID) {
	for id, w := range v.done {
		if n := v.g.nodes[id]; n != nil && n.git != w.git {
			out = append(out, n.git)
		} else if t := v.tags[id]; t != nil && t.git != w.git {
			out = append(out, t.git)
		}
	}
	return out
}

// Commit is GitCommit with the new values.
func (v *RemovalView) Commit(ctx context.Context, id format.ID) (*GitCommit, error) {
	c, err := v.s.GitCommit(ctx, v.pool, id)
	if err != nil {
		return nil, err
	}
	if w := v.done[id]; w != nil {
		c.Git, c.Tree = w.git, w.tree
		n, err := v.s.tree(ctx, v.pool, w.tree)
		if err != nil {
			return nil, err
		}
		c.GitTree = n.GitID()
	}
	for i := range c.Parents {
		if w := v.done[c.Parents[i].ID]; w != nil {
			c.Parents[i].Git = w.git
		}
	}
	return c, nil
}

// Tail is the text of a changeset or tag in its new form. It is for the copy
// that the removal builds, so no block holds it back.
func (v *RemovalView) Tail(ctx context.Context, id format.ID, tag bool) ([]byte, error) {
	if w := v.done[id]; w != nil && w.tail != nil {
		return w.tail, nil
	}
	if tag {
		return v.s.readText(ctx, "tag", `SELECT tail FROM tags WHERE pool_id=$1 AND tag_id=$2`, v.pool, id)
	}
	return v.s.readText(ctx, "changeset", `SELECT tail FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, v.pool, id)
}

// Blob reads a content for such a copy.
func (v *RemovalView) Blob(ctx context.Context, id format.ID) (io.ReadCloser, int64, error) {
	c := Content{pool: v.pool, ID: id}
	if err := v.s.db.Read.QueryRowContext(ctx, `SELECT file_name, size FROM contents WHERE pool_id=$1 AND content_id=$2`,
		v.pool[:], id[:]).Scan(&c.name, &c.Size); err != nil {
		return nil, 0, fmt.Errorf("content %s: %w", id, err)
	}
	r, err := v.s.open(ctx, &c)
	if err != nil {
		return nil, 0, disk(err)
	}
	return r, c.Size, nil
}

// RemovalRecord is what removals/<removal_id>.json holds: enough to run the
// removal again on a database from before it. It has no literal, and neither a
// new tail nor the reason: it stays when a later removal takes a text out.
type RemovalRecord struct {
	RemovalID    format.RowID      `json:"removal_id"`
	CaseID       format.RowID      `json:"case_id"`
	Pool         format.RowID      `json:"pool_id"`
	Repo         *format.RowID     `json:"repo_id,omitempty"`
	WholeRepo    bool              `json:"whole_repo"`
	CreatedBy    format.RowID      `json:"created_by"`
	CreatedAt    int64             `json:"created_at"`
	StartedAt    int64             `json:"started_at"`
	Repositories []format.RowID    `json:"repositories"`
	Targets      []fileTarget      `json:"targets"`
	Erase        []format.ID       `json:"erase,omitempty"` // of them, those that are replaced whole
	Prints       []filePrint       `json:"prints"`
	Edits        map[string][]edit `json:"edits"` // by target id: content and tail
	Restore      []restorePrint    `json:"restore_prints"`
	Paths        []restorePrint    `json:"restore_paths"`
	// Contents without a row whose files the removal deletes, targets aside.
	Dropped [][]byte `json:"dropped,omitempty"`
	// The blocks that the removal took over with from.
	Took []format.RowID `json:"took,omitempty"`
}

type fileTarget struct {
	Kind        string `json:"kind"`
	ID          []byte `json:"id"`
	Replacement []byte `json:"replacement,omitempty"`
}

type filePrint struct {
	Repo []byte `json:"repo_id,omitempty"`
	Key  []byte `json:"key"`
	restorePrint
}

// restoreKey is the key of the restore prints. It is in every backup of the
// database and not in the file.
func restoreKey(ctx context.Context, q querier, pool format.RowID) ([32]byte, error) {
	var salt []byte
	err := q.QueryRowContext(ctx, `SELECT salt_key FROM pools WHERE pool_id=$1`, pool[:]).Scan(&salt)
	var k [32]byte
	if err == nil {
		k = [32]byte(salt)
	}
	return mac(k, []byte("restore prints")), err
}

func printOf(text, mask []byte, key [32]byte) restorePrint {
	p := NewPrint(text, key)
	return restorePrint{Len: p.Len, Roll: p.Roll, Mac: p.Mac[:], Mask: mask}
}

// difference is one edit that turns old into new.
func difference(old, new []byte) []edit {
	a := 0
	for a < len(old) && a < len(new) && old[a] == new[a] {
		a++
	}
	b := 0
	for b < len(old)-a && b < len(new)-a && old[len(old)-1-b] == new[len(new)-1-b] {
		b++
	}
	return []edit{{At: a, Len: len(old) - a - b, New: new[a : len(new)-b]}}
}

// lineEdits turns old into new with one edit for each place that differs. The
// record stays after later removals, so it must not copy what a line keeps: a
// later one may take that out.
func lineEdits(ns needles, old, new []byte) []edit {
	if e := ns.edits(old); bytes.Equal(apply(old, e), new) {
		return e
	}
	o, n := slices.Collect(bytes.Lines(old)), slices.Collect(bytes.Lines(new))
	if len(o) != len(n) {
		return difference(old, new)
	}
	var out []edit
	at := 0
	for i := range o {
		if !bytes.Equal(o[i], n[i]) {
			e := ns.edits(o[i])
			if !bytes.Equal(apply(o[i], e), n[i]) {
				e = difference(o[i], n[i])
			}
			for _, x := range e {
				x.At += at
				out = append(out, x)
			}
		}
		at += len(o[i])
	}
	return out
}

// tailEdits are the edits for a changeset or tag tail, from its plain form. The
// header and the message are compared apart: a masked text of several lines
// does not move the lines of the header.
func tailEdits(ns needles, old, new []byte, tag bool) []edit {
	dup := headerLine(new, "x-duplicate")
	// Only a number is from a removal: a header of the writer's own may hold a
	// text that a later one takes out.
	if _, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(string(dup), "x-duplicate "))); err != nil {
		dup = nil
	}
	old, new = plainTail(old, tag), plainTail(new, tag)
	oh, om, ok := bytes.Cut(old, []byte("\n\n"))
	nh, nm, also := bytes.Cut(new, []byte("\n\n"))
	var out []edit
	if e := ns.edits(old); bytes.Equal(apply(old, e), new) {
		out = e
	} else if ok && also {
		out = lineEdits(ns, oh, nh)
		for _, x := range lineEdits(ns, om, nm) {
			x.At += len(oh) + 2
			out = append(out, x)
		}
	} else {
		out = lineEdits(ns, old, new)
	}
	if dup != nil {
		// It goes back as the last header, as the first run had it.
		end := len(old)
		if ok {
			end = len(oh) + 1
		}
		i, _ := slices.BinarySearchFunc(out, end+1, func(e edit, at int) int { return cmp.Compare(e.At, at) })
		out = slices.Insert(out, i, edit{At: end, New: append(bytes.TrimSuffix(dup, []byte{'\n'}), '\n')})
	}
	for i := range out {
		out[i].Of = len(old)
	}
	return out
}

// RemovalWriteFile writes the file for a restore, outside the database, before
// anything changes. A file that is there stays as it is.
func (s *Store) RemovalWriteFile(ctx context.Context, id format.RowID) error {
	object := "removals/" + id.String() + ".json"
	found := false
	if err := s.objects().List(ctx, object, func(string, int64, time.Time) error { found = true; return nil }); err != nil || found {
		return err
	}
	j, err := s.loadJob(ctx, id)
	if err != nil {
		return err
	}
	f := RemovalRecord{RemovalID: j.id, CaseID: j.caseID, Pool: j.pool, Repo: j.repo, WholeRepo: j.whole,
		CreatedBy: j.createdBy, CreatedAt: j.createdAt, StartedAt: j.startedAt.Int64, Edits: map[string][]edit{},
		Took: j.req.Took, Erase: j.req.Erase}
	repos, err := removalRepos(ctx, s.db.Read, id)
	if err != nil {
		return err
	}
	for _, x := range repos {
		f.Repositories = append(f.Repositories, x.repo)
	}
	targets, err := removalTargets(ctx, s.db.Read, id)
	if err != nil {
		return err
	}
	for _, t := range targets {
		x := fileTarget{Kind: t.kind, ID: slices.Clone(t.id[:])}
		if t.kind == "name" || t.kind == "content" {
			x.Replacement = t.replacement
		}
		f.Targets = append(f.Targets, x)
		if t.replacement == nil {
			continue
		}
		var old, new []byte
		var size int // of the old content
		switch t.kind {
		case "content":
			if slices.Contains(j.req.Erase, t.id) {
				// It goes whole, and its bytes may be gone: the edit needs
				// only their length.
				err = s.db.Read.QueryRowContext(ctx, `SELECT size FROM contents WHERE pool_id=$1 AND content_id=$2`,
					j.pool[:], t.id[:]).Scan(&size)
			} else {
				old, err = s.contentBytes(ctx, j.pool, t.id)
			}
			if err == nil {
				new, err = s.contentBytes(ctx, j.pool, format.ID(t.replacement))
			}
		case "tail":
			old, err = s.readText(ctx, "changeset", `SELECT tail FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, j.pool, t.id)
			new = t.replacement
		case "tag":
			old, err = s.readText(ctx, "tag", `SELECT tail FROM tags WHERE pool_id=$1 AND tag_id=$2`, j.pool, t.id)
			new = t.replacement
		default:
			continue
		}
		if err != nil {
			return err
		}
		switch {
		case t.kind == "content" && slices.Contains(j.req.Erase, t.id):
			f.Edits[t.id.String()] = []edit{{Len: size, New: new}}
		case t.kind == "content":
			f.Edits[t.id.String()] = lineEdits(j.ns, old, new)
		case !bytes.Equal(old, new):
			// An entry drops the signature when the edits run; a tail that
			// stays whole has none.
			f.Edits[t.id.String()] = tailEdits(j.ns, old, new, t.kind == "tag")
		}
	}
	if f.Dropped, err = s.dropped(ctx, j); err != nil {
		return err
	}
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var p filePrint
		var roll []byte
		err := rows.Scan(&p.Repo, &p.Key, &p.Len, &roll, &p.Mac)
		if err == nil {
			p.Roll = binary.BigEndian.Uint64(roll)
			f.Prints = append(f.Prints, p)
		}
		return err
	}, `SELECT repo_id, key, length, roll, mac FROM removal_prints WHERE removal_id=$1 ORDER BY print_id`, id[:])
	if err != nil {
		return err
	}
	key, err := restoreKey(ctx, s.db.Read, j.pool)
	// The half-made pool of a split, which went since: nothing to run again.
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, l := range j.req.Literals {
		f.Restore = append(f.Restore, printOf(l.Find, l.Mask, key))
	}
	// A removal that is a restore itself has prints and no literals.
	for _, p := range j.req.Prints {
		p.Key = nil
		f.Restore = append(f.Restore, p)
	}
	for _, p := range j.req.Paths {
		f.Paths = append(f.Paths, printOf(p, nil, key))
	}
	for _, p := range j.req.Restored {
		p.Key = nil
		f.Paths = append(f.Paths, p)
	}
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return disk(s.writeObject(ctx, object, b))
}

// dropped gives the contents without a row whose files the purge deletes,
// because the collector dropped them: the scan does not see them, so they are
// no targets. A backup from before names them, and its restore must know that
// their bytes are gone.
func (s *Store) dropped(ctx context.Context, j *job) (out [][]byte, err error) {
	targets, _, err := s.targetSet(ctx, s.db.Read, j.id)
	if err != nil {
		return nil, err
	}
	seen := map[format.ID]bool{}
	add := func(c Content, held bool) {
		if held && !seen[c.ID] && !targets.removes(c.ID) {
			seen[c.ID] = true
			out = append(out, slices.Clone(c.ID[:]))
		}
	}
	// It picks no version: wipeDeleted only walks here.
	look := func(object string, open func() (io.ReadCloser, error)) (bool, error) {
		c, ok := fileContent(object)
		if !ok {
			return false, nil
		}
		held := j.everyDropped()
		if !held {
			held, err = s.holdsRemoved(j, targets, &c, open)
		}
		add(c, held)
		return false, err
	}
	found, err := s.rowless(ctx)
	if err != nil {
		return nil, err
	}
	other, err := s.otherPools(ctx, j.pool)
	if err != nil {
		return nil, err
	}
	for _, f := range found {
		c, ok := fileContent("contents/" + f.pool + "/" + f.name)
		if !ok || other[f.pool] {
			continue
		}
		held := f.unlinked && j.everyDropped()
		if !held {
			held, err = s.holdsRemoved(j, targets, &c, func() (io.ReadCloser, error) {
				return s.objects().Get(ctx, c.object(), 0, -1)
			})
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
		}
		add(c, held)
	}
	if s.bucket != nil {
		err = s.bucket.wipeDeleted(ctx, "contents/", func(object string, open func() (io.ReadCloser, error)) (bool, error) {
			if c, ok := fileContent(object); ok && !other[c.pool.String()] {
				return look(object, open)
			}
			return false, nil
		})
	}
	return out, err
}

func (s *Store) writeAtomic(path string, b []byte) error {
	if err := s.mkdir(filepath.Dir(path)); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close(), os.Rename(f.Name(), path)); err != nil && !errors.Is(err, fs.ErrClosed) {
		return err
	}
	return syncDir(filepath.Dir(path))
}

const (
	// searchers is how many contents are read at once: from a bucket one read
	// takes long enough that writers bring more than one reader can search.
	searchers = 8
	// heldSearch is how long the search under the lock may take. It is under the
	// 5 s that a writer waits and the idle limit of the database.
	heldSearch = 2 * time.Second
)

// searchEach is searchFile for each content, searchers of them at once. After
// the end of ctx or a failure it starts no new read, and the rest get that
// error: a bucket that does not answer takes a minute for each.
func (s *Store) searchEach(ctx context.Context, ns needles, list []*Content) ([]int, []error) {
	at, errs := make([]int, len(list)), make([]error, len(list))
	free := make(chan struct{}, searchers)
	var wg sync.WaitGroup
	var failed atomic.Pointer[error]
	for i, c := range list {
		free <- struct{}{}
		err := ctx.Err()
		if first := failed.Load(); first != nil {
			err = *first
		}
		if err != nil {
			errs[i] = err
			<-free
			continue
		}
		wg.Go(func() {
			at[i], errs[i] = s.searchFile(ctx, c, ns)
			if err := errs[i]; err != nil && !errors.Is(err, fs.ErrNotExist) {
				failed.CompareAndSwap(nil, &err)
			}
			<-free
		})
	}
	wg.Wait()
	return at, errs
}

// searchAll says whether one of the contents holds a needle.
func (s *Store) searchAll(ctx context.Context, ns needles, list []*Content) (bool, error) {
	for part := range slices.Chunk(list, searchers) {
		at, errs := s.searchEach(ctx, ns, part)
		if err := errors.Join(errs...); err != nil {
			return false, err
		}
		if slices.ContainsFunc(at, func(at int) bool { return at >= 0 }) {
			return true, nil
		}
	}
	return false, nil
}

// searchSince searches the contents that came after the round, again until few
// are new: what comes after that is searched under the lock. Here the pool is
// not held: a download may take long, and in the transaction of the switch it
// kept writers waiting and ran into the idle limit of the database.
func (s *Store) searchSince(ctx context.Context, j *job, since int64) (bool, error) {
	// shortcut: after so many passes the writers are faster, and the search
	// under the lock runs out of time: more searchers then.
	for pass, n := 0, searchers; len(j.ns) > 0 && n >= searchers && pass < 10; pass++ {
		n = 0
		var after []byte
		for {
			batch, err := s.contentsSince(ctx, j.pool, since, after, scanStep)
			if err != nil {
				return false, err
			}
			var list []*Content
			for _, c := range batch {
				after = c.ID[:]
				if !j.seen[c.ID] {
					list = append(list, &c.Content)
				}
			}
			if found, err := s.searchAll(ctx, j.ns, list); err != nil || found {
				return found, err
			}
			for _, c := range list {
				j.seen[c.ID] = true
			}
			n += len(list)
			if len(batch) < scanStep {
				break
			}
		}
	}
	return false, nil
}

// searchHeld searches the few contents that came between searchSince and the
// lock. It says true if one holds a needle or if time ran out: a new round
// takes them then.
func (s *Store) searchHeld(ctx context.Context, ns needles, list []*Content) (bool, error) {
	held, cancel := context.WithTimeout(ctx, heldSearch)
	defer cancel()
	var found bool
	var err error
	done := make(chan struct{})
	// Waited for only so long: a read may not see the end of the context, and the
	// next round searches the file without the lock.
	go func() {
		found, err = s.searchAll(held, ns, list)
		close(done)
	}()
	select {
	case <-done:
		if held.Err() == nil {
			return found, err
		}
	case <-held.Done():
	}
	return true, ctx.Err()
}

// unswitched says whether something came after the round that started at since
// and needs a new form. The pool is held, so nothing else comes.
func (s *Store) unswitched(ctx context.Context, tx *sql.Tx, j *job, since int64) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM changesets c WHERE c.pool_id=$1 AND c.created_at>=$2
			AND NOT EXISTS (SELECT 1 FROM removal_rewrites x WHERE x.removal_id=$3 AND x.object_id=c.changeset_id)
			AND EXISTS (SELECT 1 FROM changeset_parents p JOIN removal_rewrites x ON x.removal_id=$3 AND x.object_id=p.parent_id
				WHERE p.pool_id=c.pool_id AND p.changeset_id=c.changeset_id))
		+ (SELECT count(*) FROM tags t WHERE t.pool_id=$1 AND t.created_at>=$2
			AND NOT EXISTS (SELECT 1 FROM removal_rewrites x WHERE x.removal_id=$3 AND x.object_id=t.tag_id)
			AND EXISTS (SELECT 1 FROM removal_rewrites x WHERE x.removal_id=$3
				AND (x.object_id=t.changeset_id OR x.object_id=t.target_tag_id)))`, j.pool[:], since, j.id[:]).Scan(&n)
	if err != nil || n > 0 {
		return n > 0, err
	}
	// Texts that came after the round and hold a literal that nothing keeps out.
	targets, _, err := s.targetSet(ctx, tx, j.id)
	if err != nil {
		return false, err
	}
	// A target without a row counts: the round may have found it too late to
	// rewrite it.
	found := false
	m := j.ns.matcher()
	for _, stmt := range []string{
		`SELECT tail FROM changesets o WHERE pool_id=$1 AND created_at>=$2
			AND NOT EXISTS (SELECT 1 FROM removal_rewrites x WHERE x.removal_id=$3 AND x.object_id=o.changeset_id)`,
		`SELECT tail FROM tags o WHERE pool_id=$1 AND created_at>=$2
			AND NOT EXISTS (SELECT 1 FROM removal_rewrites x WHERE x.removal_id=$3 AND x.object_id=o.tag_id)`,
	} {
		err = each(ctx, tx, func(rows *sql.Rows) error {
			var text []byte
			err := rows.Scan(&text)
			found = found || err == nil && m.find(text) >= 0
			return err
		}, stmt, j.pool[:], since, j.id[:])
		if err != nil || found {
			return found, err
		}
	}
	// Files of changesets that came after the round, on any parent: paths, and
	// contents that are targets or that the round did not search.
	made := map[format.ID]bool{}
	for _, to := range targets["content"] {
		if len(to) == len(format.ID{}) {
			made[format.ID(to)] = true
		}
	}
	var late []format.ID // at an erased path
	// Came between the search and the lock.
	rest := map[format.ID]*Content{}
	err = each(ctx, tx, func(rows *sql.Rows) error {
		var id, path []byte
		var at, size sql.NullInt64
		var name sql.NullString
		if err := rows.Scan(&path, &id, &at, &name, &size); err != nil {
			return err
		}
		// By component, as the search does: else the round finds nothing to do.
		for part := range bytes.SplitSeq(path, []byte{'/'}) {
			found = found || m.find(part) >= 0
		}
		if id == nil { // a deletion or a submodule
			return nil
		}
		c := format.ID(id)
		to := targets["content"][c]
		// A target that the round gave no new value stays as it is.
		found = found || to != nil
		if j.req.erasesPath(path) && !made[c] {
			late = append(late, c)
		}
		if len(j.ns) > 0 && at.Int64 >= since && !j.seen[c] {
			rest[c] = &Content{pool: j.pool, ID: c, name: name.String, Size: size.Int64}
		}
		return nil
	}, `SELECT f.path, f.content_id, c.created_at, c.file_name, c.size FROM changesets s
		JOIN changeset_files f ON f.pool_id=s.pool_id AND f.changeset_id=s.changeset_id
		LEFT JOIN contents c ON c.pool_id=f.pool_id AND c.content_id=f.content_id
		WHERE s.pool_id=$1 AND s.created_at>=$2
		AND NOT EXISTS (SELECT 1 FROM removal_rewrites x WHERE x.removal_id=$3 AND x.object_id=s.changeset_id)`,
		j.pool[:], since, j.id[:])
	if err != nil {
		return false, err
	}
	// As the search takes them: else the round finds nothing to do.
	if late, err = lateVersions(ctx, tx, j, late); err != nil {
		return false, err
	}
	if found || len(late) > 0 || len(rest) == 0 {
		return found || len(late) > 0, nil
	}
	// Searched here: with writers that do not stop, something is always new.
	found, err = s.searchHeld(ctx, j.ns, slices.Collect(maps.Values(rest)))
	if err == nil && !found {
		for c := range rest {
			j.seen[c] = true
		}
	}
	return found, err
}

// reclose closes again each repository that the scan opened and that reaches
// what gets a new form: a push or a call may have brought it since. All that
// follows an affected changeset is affected, so refs and drafts tell it. A
// branch or tag that is gone again left its objects in the git copy, so the
// moves since the removal began count too.
func (s *Store) reclose(ctx context.Context, tx *sql.Tx, j *job) ([]format.RowID, error) {
	repos, err := rowIDs(ctx, tx, `SELECT DISTINCT r.repo_id FROM removal_repos r
		JOIN (SELECT repo_id, changeset_id AS id FROM refs
			UNION ALL SELECT repo_id, tag_id FROM refs WHERE tag_id IS NOT NULL
			UNION ALL SELECT repo_id, changeset_id FROM drafts
			UNION ALL SELECT repo_id, new_id FROM ref_moves WHERE created_at>=$2
			UNION ALL SELECT repo_id, new_tag_id FROM ref_moves WHERE created_at>=$2) h ON h.repo_id=r.repo_id
		JOIN removal_rewrites x ON x.removal_id=r.removal_id AND x.object_id=h.id
		WHERE r.removal_id=$1 AND r.state='open' ORDER BY r.repo_id`, j.id[:], j.createdAt-scanSlack)
	if err != nil || len(repos) == 0 {
		return nil, err
	}
	_, err = s.closeRepos(ctx, tx, nil, j.id, repos)
	return repos, err
}

// dropTaken drops all prepared rows if an object that came after one of them has
// its new git id, as a push of the same rewrite does: two rows cannot share it.
// The next round sees the object and chooses another id (distinct). All rows,
// because descendants and messages name the id. What was built from them is
// built again, and in the phase hold nobody takes the next id (heldForRewrite).
func dropTaken(ctx context.Context, tx *sql.Tx, j *job) (bool, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM removal_rewrites WHERE removal_id=$1 AND EXISTS (
		SELECT 1 FROM removal_rewrites x WHERE x.removal_id=$1 AND (
			x.kind='commit' AND EXISTS (SELECT 1 FROM changesets c
				WHERE c.pool_id=$2 AND c.git_id=x.new_git_id AND c.changeset_id<>x.object_id)
			OR x.kind='tag' AND EXISTS (SELECT 1 FROM tags t
				WHERE t.pool_id=$2 AND t.git_id=x.new_git_id AND t.tag_id<>x.object_id)))`, j.id[:], j.pool[:])
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	p := j.p
	p.Base = nil
	position, err := json.Marshal(p)
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE removal_repos SET state='closed' WHERE removal_id=$1 AND state='built'`, j.id[:]); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE removals SET phase='hold', position=$1 WHERE removal_id=$2`, position, j.id[:])
	return true, err
}

// RemovalSwitch exchanges the old values for the new ones in one transaction.
// base is nil when the pool keeps its base.
func (s *Store) RemovalSwitch(ctx context.Context, id format.RowID, base *NewBase) error {
	j, err := s.loadJob(ctx, id)
	if err != nil || j.state != "running" || j.phase != "copies" && j.phase != "hold" {
		return err
	}
	for try := 0; ; try++ {
		if try == 2*maxRounds {
			return fmt.Errorf("%w: changesets come faster than the removal follows", db.ErrUnavailable)
		}
		// One writer is enough to keep the switch away, however few it creates.
		if try == maxRounds && j.phase != "hold" {
			if err := s.hold(ctx, j); err != nil {
				return err
			}
		}
		since := now() - scanSlack
		if _, err := s.round(ctx, j); err != nil {
			return err
		}
		dirs, err := s.rewrittenDirs(ctx, j)
		if err != nil {
			return err
		}
		fault.Point("removal.switch_round")
		found, err := s.searchSince(ctx, j, since)
		if err != nil {
			return err
		}
		fault.Point("removal.switch_searched")
		again := false
		var closed []format.RowID
		err = s.removalTx(ctx, func(tx *sql.Tx) error {
			again, closed = false, nil
			if err := s.holdPool(ctx, tx, j.pool); err != nil {
				return err
			}
			if _, err := s.lockRepos(ctx, tx, j.pool, "FOR NO KEY UPDATE"); err != nil {
				return err
			}
			var phase string
			if err := tx.QueryRowContext(ctx, `SELECT phase FROM removals WHERE removal_id=$1`, id[:]).Scan(&phase); err != nil {
				return err
			}
			if phase != "copies" && phase != "hold" {
				return nil
			}
			// The job builds the copies again and comes back.
			if taken, err := dropTaken(ctx, tx, j); err != nil || taken {
				return err
			}
			// Before anything that sends the job round again: a writer to a repository
			// that is still open brings something new each time. The job builds their
			// copies and comes back.
			var err error
			if closed, err = s.reclose(ctx, tx, j); err != nil || len(closed) > 0 {
				return err
			}
			// What the search found, the next round takes.
			if again = found; again {
				return nil
			}
			if again, err = s.unswitched(ctx, tx, j, since); err != nil || again {
				return err
			}
			if err := s.exchangeRows(ctx, tx, j, dirs, base); err != nil {
				return err
			}
			fault.Point("removal.in_switch")
			return nil
		})
		if err != nil || !again {
			if err == nil {
				s.dropTrees()
				for _, repo := range closed {
					s.Wake(repo)
				}
			}
			return err
		}
	}
}

// rewrittenDirs gives changeset_trees of each changeset whose directories are
// others after the switch.
func (s *Store) rewrittenDirs(ctx context.Context, j *job) (map[format.ID][]format.ID, error) {
	g, err := s.graph(ctx, j.pool)
	if err != nil {
		return nil, err
	}
	done, err := rewrites(ctx, s.db.Read, j.id)
	if err != nil {
		return nil, err
	}
	load := func(id format.ID) (*format.Node, error) { return s.tree(ctx, j.pool, id) }
	newTree := func(id format.ID) format.ID {
		if w := done[id]; w != nil {
			return w.tree
		}
		return g.nodes[id].tree
	}
	out := map[format.ID][]format.ID{}
	for _, n := range g.order {
		moved := newTree(n.id) != n.tree || len(n.parents) > 0 && newTree(n.parents[0]) != g.nodes[n.parents[0]].tree
		if !moved {
			continue
		}
		root, err := load(newTree(n.id))
		if err != nil {
			return nil, err
		}
		var old *format.Node
		if len(n.parents) > 0 {
			if old, err = load(newTree(n.parents[0])); err != nil {
				return nil, err
			}
		}
		written, _, err := newDirs(root, old, load)
		if err != nil {
			return nil, err
		}
		list := []format.ID{}
		for _, w := range written {
			list = append(list, w.ID())
		}
		out[n.id] = list
	}
	return out, nil
}

// exchangeRows is the switch itself.
func (s *Store) exchangeRows(ctx context.Context, tx *sql.Tx, j *job, dirs map[format.ID][]format.ID, base *NewBase) error {
	do := func(stmt string, args ...any) error {
		_, err := tx.ExecContext(ctx, stmt, args...)
		return err
	}
	for _, x := range []struct{ kind, table, column string }{{"commit", "changesets", "changeset_id"}, {"tag", "tags", "tag_id"}} {
		if err := do(`INSERT INTO retired_git_ids (pool_id, git_id, kind, native_id, removal_id)
			SELECT c.pool_id, c.git_id, x.kind, c.`+x.column+`, x.removal_id FROM removal_rewrites x
			JOIN `+x.table+` c ON c.pool_id=$1 AND c.`+x.column+`=x.object_id
			WHERE x.removal_id=$2 AND x.kind='`+x.kind+`' AND x.new_git_id<>c.git_id
			ON CONFLICT (pool_id, git_id) DO NOTHING`, j.pool[:], j.id[:]); err != nil {
			return err
		}
	}
	if err := do(`INSERT INTO erased (pool_id, object_id, removal_id, record, tail_salt, changes_salt, git_tree_salt, signed_tail_salt)
		SELECT $1, object_id, removal_id, record, tail_salt, changes_salt, git_tree_salt, signed_tail_salt
		FROM removal_rewrites WHERE removal_id=$2 AND record IS NOT NULL
		ON CONFLICT (pool_id, object_id) DO UPDATE SET removal_id=excluded.removal_id, record=excluded.record,
		tail_salt=excluded.tail_salt, changes_salt=excluded.changes_salt, git_tree_salt=excluded.git_tree_salt,
		signed_tail_salt=excluded.signed_tail_salt`, j.pool[:], j.id[:]); err != nil {
		return err
	}
	done, err := rewrites(ctx, tx, j.id)
	if err != nil {
		return err
	}
	for id, w := range done {
		if w.kind == "tag" {
			if err := do(`UPDATE tags SET git_id=$1, tail=COALESCE($2, tail) WHERE pool_id=$3 AND tag_id=$4`,
				w.git[:], w.tail, j.pool[:], id[:]); err != nil {
				return err
			}
			continue
		}
		if err := do(`UPDATE changesets SET git_id=$1, tree_id=$2, git_tree_fix=$3, tail=COALESCE($4, tail)
			WHERE pool_id=$5 AND changeset_id=$6`, w.git[:], w.tree[:], w.fix, w.tail, j.pool[:], id[:]); err != nil {
			return err
		}
		if w.changes == nil {
			continue
		}
		changes, err := format.DecodeChanges(w.changes)
		if err != nil {
			return err
		}
		if err := do(`DELETE FROM changeset_files WHERE pool_id=$1 AND changeset_id=$2`, j.pool[:], id[:]); err != nil {
			return err
		}
		if err := insertFiles(ctx, tx, j.pool, id, changes); err != nil {
			return err
		}
	}
	for id, list := range dirs {
		if err := do(`DELETE FROM changeset_trees WHERE pool_id=$1 AND changeset_id=$2`, j.pool[:], id[:]); err != nil {
			return err
		}
		for _, tree := range list {
			if err := do(`INSERT INTO changeset_trees (pool_id, changeset_id, tree_id) VALUES ($1,$2,$3)
				ON CONFLICT (pool_id, changeset_id, tree_id) DO NOTHING`, j.pool[:], id[:], tree[:]); err != nil {
				return err
			}
		}
	}
	repos, err := removalRepos(ctx, tx, j.id)
	if err != nil {
		return err
	}
	// Also of a repository that the scan opened: since then its copy may have got
	// the text in objects that no row tells of, so it is built anew.
	for _, x := range repos {
		if err := do(`UPDATE repos SET removal_no=removal_no+1 WHERE repo_id=$1`, x.repo[:]); err != nil {
			return err
		}
		if err := do(`DELETE FROM snapshots WHERE repo_id=$1 AND kind<>'base'`, x.repo[:]); err != nil {
			return err
		}
	}
	if base != nil {
		if err := do(`DELETE FROM snapshots WHERE pool_id=$1 AND kind='base'`, j.pool[:]); err != nil {
			return err
		}
		b, err := json.Marshal(snapshotFiles{Files: base.Files, Tips: base.Tips})
		if err != nil {
			return err
		}
		if err := do(`INSERT INTO snapshots (snapshot_id, repo_id, pool_id, kind, epoch, event_no, removal_no, files, bytes, created_at)
			SELECT $1, repo_id, pool_id, 'base', $2, event_shown, removal_no, $3, $4, $5 FROM repos WHERE repo_id=$6 AND pool_id=$7`,
			base.ID[:], base.Epoch, string(b), base.Size, now(), base.Repo[:], j.pool[:]); err != nil {
			return err
		}
	}
	return do(`UPDATE removals SET phase='open', last_error=NULL WHERE removal_id=$1`, j.id[:])
}

// RemovalOpened says that a repository has its new copy: git is open again.
func (s *Store) RemovalOpened(ctx context.Context, removal, repo format.RowID) error {
	err := s.removalTx(ctx, func(tx *sql.Tx) error { return s.openRepo(ctx, tx, removal, repo) })
	if err == nil {
		s.Wake(repo)
	}
	return err
}

// RemovalBuilt says that the new copy of a repository is complete.
func (s *Store) RemovalBuilt(ctx context.Context, removal, repo format.RowID) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE removal_repos SET state='built' WHERE removal_id=$1 AND repo_id=$2 AND state='closed'`,
			removal[:], repo[:])
		return err
	})
}

// RemovalPhase moves a running removal to the next phase.
func (s *Store) RemovalPhase(ctx context.Context, id format.RowID, from, to string) error {
	return s.setPhase(ctx, id, from, to)
}

// RemovalFailed keeps the cause for removal_get, without any removed text.
func (s *Store) RemovalFailed(ctx context.Context, id format.RowID, cause error) error {
	j, err := s.loadJob(ctx, id)
	if err != nil {
		return err
	}
	text := string(j.ns.replace([]byte(cause.Error())))
	err = s.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE removals SET last_error=$1 WHERE removal_id=$2 AND state IN ('blocked','running')`,
			cleanOutput(text[:min(len(text), 4096)]), id[:])
		return err
	})
	return errors.Join(err, errors.New(text))
}

// Tag is the annotated tag with the new values, and the changeset it leads to.
func (v *RemovalView) Tag(ctx context.Context, id format.ID) (*GitTag, format.ID, error) {
	t, err := v.s.GitTag(ctx, v.pool, id)
	if err != nil {
		return nil, format.ID{}, err
	}
	if w := v.done[id]; w != nil {
		t.Git = w.git
	}
	t.TargetGit, _ = v.Map(t.TargetGit)
	return t, v.tags[id].changeset, nil
}

// RemovedContents gives the git ids of the contents that no new copy may have.
// A target that the mask of another target makes is not one: the new copy has
// it as that new form. After a restore a removal can have such a pair, and its
// copy would never pass.
func (s *Store) RemovedContents(ctx context.Context, removal format.RowID) (out []format.GitID, err error) {
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var git []byte
		err := rows.Scan(&git)
		if err == nil {
			out = append(out, format.GitID(git))
		}
		return err
	}, `SELECT c.git_id FROM removal_targets t JOIN contents c ON c.pool_id=t.pool_id AND c.content_id=t.target_id
		WHERE t.removal_id=$1 AND t.kind IN ('content','lfs') AND t.target_id NOT IN (SELECT replacement
		FROM removal_targets WHERE removal_id=$1 AND kind='content' AND replacement IS NOT NULL AND replacement<>target_id)`, removal[:])
	return out, err
}

// Known lists the changesets and tags of the view by their present git ids.
func (v *RemovalView) Known() (out []KnownObject) {
	for git, id := range v.byGit {
		out = append(out, KnownObject{git, id})
	}
	return out
}

// KnownObject is one of them.
type KnownObject struct {
	Git format.GitID
	ID  format.ID
}

// IsTag says whether the id is one of an annotated tag.
func (v *RemovalView) IsTag(id format.ID) bool { return v.tags[id] != nil }
