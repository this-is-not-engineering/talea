package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The row side of a conversion (import.md, "Conversion"): what the pool has
// under a git id, and the transaction of one batch. gitcopy reads git.

// Bulk writes what an import or a push converts into one repository.
type Bulk struct {
	s          *Store
	repo, pool format.RowID
	check      func(*sql.Tx) error
}

// NewBulk is for one run. check, if set, runs in the transaction of each batch,
// before anything is written: the mode, the epoch, the lease. An error stores
// nothing of the batch.
func (s *Store) NewBulk(ctx context.Context, repo format.RowID, check func(*sql.Tx) error) (*Bulk, error) {
	pool, err := poolOf(ctx, s.db.Read, repo)
	if err != nil {
		return nil, err
	}
	return &Bulk{s: s, repo: repo, pool: pool, check: check}, nil
}

// Known is a changeset that the pool has under a git id.
type Known struct {
	ID       format.ID
	Tree     format.ID // native root
	Readable bool      // in this repository
}

func retired(ctx context.Context, q querier, repo, pool format.RowID, git format.GitID) error {
	var removal, native, id []byte
	err := q.QueryRowContext(ctx, `SELECT r.removal_id, r.native_id, COALESCE(c.git_id, t.git_id) FROM retired_git_ids r
		LEFT JOIN changesets c ON c.pool_id=r.pool_id AND c.changeset_id=r.native_id
		LEFT JOIN tags t ON t.pool_id=r.pool_id AND t.tag_id=r.native_id
		WHERE r.pool_id=$1 AND r.git_id=$2`, pool[:], git[:]).Scan(&removal, &native, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	out := &RemovedError{Removal: format.RowID(removal), Old: git}
	if id != nil {
		// The new id is that of a commit which may be in a private fork only.
		shown, err := readable(ctx, q, pool, repo, format.ID(native))
		if err != nil {
			return err
		}
		if shown {
			out.New = format.GitID(id)
		}
	}
	return out
}

// byGit runs a query for one row of the pool by git id. found is false for none.
func (b *Bulk) byGit(ctx context.Context, q querier, stmt string, git format.GitID, to ...any) (found bool, err error) {
	err = q.QueryRowContext(ctx, stmt, b.pool[:], git[:]).Scan(to...)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Commit looks up a commit. A git id that an erasure replaced is a
// RemovedError.
func (b *Bulk) Commit(ctx context.Context, git format.GitID) (Known, bool, error) {
	var k Known
	if err := retired(ctx, b.s.db.Read, b.repo, b.pool, git); err != nil {
		return k, false, err
	}
	var id, tree []byte
	found, err := b.byGit(ctx, b.s.db.Read, `SELECT changeset_id, tree_id FROM changesets WHERE pool_id=$1 AND git_id=$2`, git, &id, &tree)
	if !found {
		return k, false, err
	}
	k.ID, k.Tree = format.ID(id), format.ID(tree)
	k.Readable, err = readable(ctx, b.s.db.Read, b.pool, b.repo, k.ID)
	return k, err == nil, err
}

// Named gives the git ids of the directories and files that a stored changeset
// wrote: what the origin rule asks for when the rows are read and not git.
func (b *Bulk) Named(ctx context.Context, id format.ID) (trees, blobs []format.GitID, err error) {
	read := func(stmt string) (out []format.GitID, err error) {
		err = each(ctx, b.s.db.Read, func(rows *sql.Rows) error {
			var git []byte
			err := rows.Scan(&git)
			if err == nil {
				out = append(out, format.GitID(git))
			}
			return err
		}, stmt, b.pool[:], id[:])
		return out, err
	}
	trees, err = read(`SELECT git_id FROM (
		SELECT t.git_id AS git_id FROM changeset_trees f CROSS JOIN trees t
		 WHERE f.pool_id=$1 AND f.changeset_id=$2 AND t.pool_id=f.pool_id AND t.tree_id=f.tree_id
		UNION SELECT t.git_id FROM changesets c CROSS JOIN trees t
		 WHERE c.pool_id=$1 AND c.changeset_id=$2 AND t.pool_id=c.pool_id AND t.tree_id=c.tree_id) x`)
	if err != nil {
		return nil, nil, err
	}
	blobs, err = read(`SELECT k.git_id FROM changeset_files f CROSS JOIN contents k
		WHERE f.pool_id=$1 AND f.changeset_id=$2 AND k.pool_id=f.pool_id AND k.content_id=f.content_id`)
	return trees, blobs, err
}

// Content looks up a content.
func (b *Bulk) Content(ctx context.Context, git format.GitID) (format.ID, uint64, bool, error) {
	var id []byte
	var size int64
	found, err := b.byGit(ctx, b.s.db.Read, `SELECT content_id, size FROM contents WHERE pool_id=$1 AND git_id=$2`, git, &id, &size)
	if !found {
		return format.ID{}, 0, false, err
	}
	return format.ID(id), uint64(size), true, nil
}

// Node is a stored directory of the pool. It is shared: do not change it.
func (b *Bulk) Node(ctx context.Context, id format.ID) (*format.Node, error) {
	return b.s.tree(ctx, b.pool, id)
}

// Readable is the origin rule's question for one object: may this repository
// show it (Reachable)?
func (b *Bulk) Readable(ctx context.Context, git format.GitID) (bool, error) {
	ok, err := b.s.Reachable(ctx, b.repo, []format.GitID{git})
	return err == nil && ok[0], err
}

// Refs gives the git id of the commit of each branch and tag.
func (b *Bulk) Refs(ctx context.Context) (out []format.GitID, err error) {
	err = each(ctx, b.s.db.Read, func(rows *sql.Rows) error {
		var git []byte
		err := rows.Scan(&git)
		if err == nil {
			out = append(out, format.GitID(git))
		}
		return err
	}, `SELECT DISTINCT c.git_id FROM refs r CROSS JOIN changesets c
		WHERE r.repo_id=$1 AND c.pool_id=r.pool_id AND c.changeset_id=r.changeset_id`, b.repo[:])
	return out, err
}

// Commit is one git commit of a batch.
type Commit struct {
	Git     format.GitID
	Parents []format.GitID
	Tail    []byte
	Root    *format.Node // of the git tree as received; nil: the pool had the commit
}

// Batch is what one transaction of a conversion stores.
type Batch struct {
	Commits []Commit                   // parents before children
	Nodes   map[format.ID]*format.Node // the new directories of the roots
	// GitTrees are the received trees for which our entries give another git id.
	GitTrees map[format.GitID][]byte
	Contents []*Content // from WriteContent
}

// Converted is what Write stored.
type Converted struct {
	IDs               map[format.GitID]format.ID // of every commit of the batch
	Commits, Contents int                        // new in the pool
	Pointers          int                        // new contents that are LFS pointers
	ContentBytes      int64
}

// Write stores one batch in one transaction. Each new changeset without a child
// in the batch becomes a draft of 14 days that counts for nobody. A git id that
// a row has already is that row, so a repeated batch adds nothing. It refuses
// what a removal keeps out, and a commit whose bytes the rows would not give
// back.
func (b *Bulk) Write(ctx context.Context, in Batch) (*Converted, error) {
	plans, err := b.plan(ctx, in)
	if err != nil {
		return nil, err
	}
	var out *Converted
	var unused []*Content
	err = b.s.db.Retry(ctx, func() error {
		return b.s.db.Tx(ctx, func(tx *sql.Tx) (err error) {
			out, unused, err = b.write(ctx, tx, in, plans)
			return err
		})
	})
	if err != nil {
		// What was removed must not wait on disk for the sweep.
		var removed *RemovedError
		if errors.As(err, &removed) || errors.Is(err, errRemovalBegan) {
			for _, c := range in.Contents {
				if used, err := named(ctx, b.s.db.Read, c); err == nil && !used {
					b.s.discard(true, c)
				}
			}
		}
		return nil, err
	}
	b.s.discard(false, unused...)
	fault.Point("import.batch")
	return out, nil
}

// plan computes what needs no transaction: the changes of each new commit
// against its first parent, and its new directories with their bases.
func (b *Bulk) plan(ctx context.Context, in Batch) ([]*plan, error) {
	load := func(id format.ID) (*format.Node, error) {
		if n := in.Nodes[id]; n != nil {
			return n, nil
		}
		return b.Node(ctx, id)
	}
	roots := map[format.GitID]*format.Node{}
	plans := make([]*plan, len(in.Commits))
	for i, c := range in.Commits {
		if c.Root == nil {
			continue
		}
		roots[c.Git] = c.Root
		var old *format.Node
		if len(c.Parents) > 0 {
			if old = roots[c.Parents[0]]; old == nil {
				k, found, err := b.Commit(ctx, c.Parents[0])
				if err != nil {
					return nil, err
				}
				if !found {
					return nil, missing(c.Parents[0])
				}
				if old, err = load(k.Tree); err != nil {
					return nil, err
				}
			}
		}
		committed, err := committedAt(c.Tail)
		if err != nil {
			return nil, fmt.Errorf("commit %s: %w", c.Git, err)
		}
		p := &plan{pool: b.pool, root: c.Root, tail: c.Tail, gitID: c.Git, committed: committed}
		// The tree is stored as received and not built from the changes: an
		// imported commit can differ from its parent in the form of a tree only.
		if p.changes, err = format.Diff(orEmpty(old), c.Root, load); err != nil {
			return nil, fmt.Errorf("commit %s: %w", c.Git, err)
		}
		if p.text, err = searchText(ctx, b.s.db.Read, b.pool, b.repo, c.Tail, p.changes); err != nil {
			return nil, err
		}
		if p.written, p.bases, err = newDirs(c.Root, old, load); err != nil {
			return nil, err
		}
		plans[i] = p
	}
	return plans, nil
}

func orEmpty(n *format.Node) *format.Node {
	if n == nil {
		return &format.Node{}
	}
	return n
}

func missing(git format.GitID) error {
	return fmt.Errorf("%w: missing object %s", format.ErrInvalid, git)
}

// newDirs gives each directory of root that is not at the same path below old,
// and the one that was there. old is nil for a commit without parents, whose
// root is new also when it is empty.
func newDirs(root, old *format.Node, load func(format.ID) (*format.Node, error)) (written []*format.Node, bases map[format.ID]*format.Node, err error) {
	bases = map[format.ID]*format.Node{}
	var walk func(n, old *format.Node) error
	walk = func(n, old *format.Node) error {
		id := n.ID()
		// Once each: a few trees can name one another billions of times.
		if _, done := bases[id]; done || old != nil && old.ID() == id {
			return nil
		}
		bases[id] = old
		written = append(written, n)
		for _, e := range n.Entries {
			if e.Mode < format.ModeDir {
				continue
			}
			var before *format.Node
			if old != nil {
				if was := entry(old, e.Name); was != nil && was.Mode >= format.ModeDir {
					if was.ID == e.ID {
						continue
					}
					if before, err = load(was.ID); err != nil {
						return err
					}
				}
			}
			child, err := load(e.ID)
			if err != nil {
				return err
			}
			if err := walk(child, before); err != nil {
				return err
			}
		}
		return nil
	}
	return written, bases, walk(root, old)
}

// write is the transaction of a batch.
func (b *Bulk) write(ctx context.Context, tx *sql.Tx, in Batch, plans []*plan) (*Converted, []*Content, error) {
	out := &Converted{IDs: map[format.GitID]format.ID{}}
	if err := b.s.db.LockPool(ctx, tx, b.pool); err != nil {
		return nil, nil, err
	}
	if b.check != nil {
		if err := b.check(tx); err != nil {
			return nil, nil, err
		}
	}
	var key []byte
	if err := tx.QueryRowContext(ctx, `SELECT salt_key FROM pools WHERE pool_id=$1`, b.pool[:]).Scan(&key); err != nil {
		return nil, nil, err
	}

	// Which commits are there, and what the new ones bring.
	var changes []format.Change
	wanted := map[format.ID]bool{}
	for i, c := range in.Commits {
		if err := retired(ctx, tx, b.repo, b.pool, c.Git); err != nil {
			return nil, nil, err
		}
		var id []byte
		found, err := b.byGit(ctx, tx, `SELECT changeset_id FROM changesets WHERE pool_id=$1 AND git_id=$2`, c.Git, &id)
		switch {
		case err != nil:
			return nil, nil, err
		case found:
			out.IDs[c.Git] = format.ID(id)
		case plans[i] == nil:
			return nil, nil, missing(c.Git)
		default:
			for _, ch := range plans[i].changes {
				changes = append(changes, ch)
				if ch.Mode != format.ModeDeleted && ch.Mode != format.ModeSubmodule {
					wanted[ch.Blob] = true
				}
			}
		}
	}
	if err := refuseRemoved(ctx, tx, b.pool, b.repo, changes); err != nil {
		return nil, nil, err
	}

	// Contents in order of id, so that two writers do not wait for each other.
	var unused []*Content
	contents := slices.SortedFunc(slices.Values(in.Contents), func(a, c *Content) int { return bytes.Compare(a.ID[:], c.ID[:]) })
	for _, c := range contents {
		var used, had bool
		var err error
		// A content without a change would be a row that nothing owns.
		if wanted[c.ID] {
			if _, _, had, err = b.contentRow(ctx, tx, c.Git); err != nil {
				return nil, nil, err
			}
			used, err = b.s.insertContent(ctx, tx, b.pool, c)
		} else {
			used, err = named(ctx, tx, c)
		}
		if err != nil {
			return nil, nil, err
		}
		if !used {
			unused = append(unused, c)
		} else if wanted[c.ID] && !had {
			out.Contents++
			out.ContentBytes += c.Size
			if c.pointer != nil {
				out.Pointers++
			}
		}
	}
	for _, git := range slices.SortedFunc(maps.Keys(in.GitTrees), func(a, c format.GitID) int { return bytes.Compare(a[:], c[:]) }) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO git_trees (pool_id, git_id, data) VALUES ($1,$2,$3)
			ON CONFLICT (pool_id, git_id) DO NOTHING`, b.pool[:], git[:], in.GitTrees[git]); err != nil {
			return nil, nil, err
		}
	}

	hasChild := map[format.GitID]bool{}
	for i, c := range in.Commits {
		for _, p := range c.Parents {
			hasChild[p] = true
		}
		if _, ok := out.IDs[c.Git]; ok {
			continue
		}
		if err := b.insert(ctx, tx, key, c, plans[i], out); err != nil {
			return nil, nil, fmt.Errorf("commit %s: %w", c.Git, err)
		}
	}
	t := now()
	for _, c := range in.Commits {
		if hasChild[c.Git] {
			continue
		}
		if err := b.draft(ctx, tx, out.IDs[c.Git], t); err != nil {
			return nil, nil, err
		}
	}
	return out, unused, nil
}

func (b *Bulk) contentRow(ctx context.Context, q querier, git format.GitID) (format.ID, int64, bool, error) {
	var id []byte
	var size int64
	found, err := b.byGit(ctx, q, `SELECT content_id, size FROM contents WHERE pool_id=$1 AND git_id=$2`, git, &id, &size)
	if !found {
		return format.ID{}, 0, false, err
	}
	return format.ID(id), size, true, nil
}

// insert computes the native id of a new commit, whose parents are there, and
// writes its rows.
func (b *Bulk) insert(ctx context.Context, tx *sql.Tx, key []byte, c Commit, p *plan, out *Converted) error {
	var parents []format.ID
	var generation int64
	p.parents = nil
	for _, git := range c.Parents {
		id, ok := out.IDs[git]
		if !ok {
			var raw []byte
			found, err := b.byGit(ctx, tx, `SELECT changeset_id FROM changesets WHERE pool_id=$1 AND git_id=$2`, git, &raw)
			if err != nil {
				return err
			}
			if !found {
				return missing(git)
			}
			id = format.ID(raw)
		}
		par, err := readParent(ctx, tx, b.pool, id)
		if err != nil {
			return err
		}
		parents, p.parents = append(parents, id), append(p.parents, par)
		generation = max(generation, par.generation)
	}
	cs := &format.Changeset{Parents: parents, Tail: c.Tail, GitTree: p.root.GitTree(), Changes: p.changes}
	proof, err := cs.Seal(key)
	if err != nil {
		return err
	}
	p.id = proof.ID()
	if got := format.GitHash("commit", format.CommitBytes(p.root.GitID(), c.Parents, c.Tail)); got != c.Git {
		return fmt.Errorf("%w: the rows would give the git id %s", format.ErrInvalid, got)
	}
	inserted, err := insertChangeset(ctx, tx, NewChangeset{Repo: b.repo, Parents: parents}, p, generation+1)
	if err != nil {
		return err
	}
	out.IDs[c.Git] = p.id
	if inserted {
		out.Commits++
	}
	return nil
}

// draft keeps a changeset that no ref reaches yet. It counts for nobody.
func (b *Bulk) draft(ctx context.Context, tx *sql.Tx, id format.ID, t int64) error {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM changesets c CROSS JOIN reached h
		WHERE c.pool_id=$1 AND c.changeset_id=$2 AND h.repo_id=$3 AND h.chain_id=c.chain_id AND h.depth>=c.depth`,
		b.pool[:], id[:], b.repo[:]).Scan(&one)
	if !errors.Is(err, sql.ErrNoRows) {
		return err // nil: a ref reaches it
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO drafts (repo_id, changeset_id, pool_id, principal_id, created_at, expires_at)
		VALUES ($1,$2,$3,NULL,$4,$5)
		ON CONFLICT (repo_id, changeset_id) DO UPDATE SET expires_at = excluded.expires_at WHERE drafts.expires_at < excluded.expires_at`,
		b.repo[:], id[:], b.pool[:], t, t+int64(draftLife/time.Microsecond))
	return err
}

// Tag is one annotated git tag.
type Tag struct {
	Git, Target format.GitID
	Kind        format.TargetKind // of the target
	Tail        []byte            // after the object and type lines
}

const tagBatch = 1000

// Tags stores annotated tags, each after the one that it points to, in
// transactions of 1,000. It returns their ids and how many are new.
func (b *Bulk) Tags(ctx context.Context, tags []Tag) (ids map[format.GitID]format.ID, stored int, err error) {
	ids = map[format.GitID]format.ID{}
	for part := range slices.Chunk(tags, tagBatch) {
		added := 0
		err := b.s.db.Retry(ctx, func() error {
			return b.s.db.Tx(ctx, func(tx *sql.Tx) error {
				added = 0
				if err := b.s.db.LockPool(ctx, tx, b.pool); err != nil {
					return err
				}
				if b.check != nil {
					if err := b.check(tx); err != nil {
						return err
					}
				}
				var key []byte
				if err := tx.QueryRowContext(ctx, `SELECT salt_key FROM pools WHERE pool_id=$1`, b.pool[:]).Scan(&key); err != nil {
					return err
				}
				for _, t := range part {
					n, err := b.tag(ctx, tx, key, t, ids)
					if err != nil {
						return fmt.Errorf("tag %s: %w", t.Git, err)
					}
					added += n
				}
				return nil
			})
		})
		if err != nil {
			return nil, 0, err
		}
		stored += added
	}
	return ids, stored, nil
}

func (b *Bulk) tag(ctx context.Context, tx *sql.Tx, key []byte, t Tag, ids map[format.GitID]format.ID) (int, error) {
	if err := retired(ctx, tx, b.repo, b.pool, t.Git); err != nil {
		return 0, err
	}
	var have []byte
	found, err := b.byGit(ctx, tx, `SELECT tag_id FROM tags WHERE pool_id=$1 AND git_id=$2`, t.Git, &have)
	if err != nil {
		return 0, err
	}
	if found {
		ids[t.Git] = format.ID(have)
		return 0, nil
	}
	var target, changeset, targetTag []byte
	switch t.Kind {
	case format.TargetChangeset:
		found, err = b.byGit(ctx, tx, `SELECT changeset_id FROM changesets WHERE pool_id=$1 AND git_id=$2`, t.Target, &target)
		changeset = target
	case format.TargetTag:
		found, err = b.byGit(ctx, tx, `SELECT tag_id, changeset_id FROM tags WHERE pool_id=$1 AND git_id=$2`, t.Target, &target, &changeset)
		targetTag = target
	default:
		return 0, fmt.Errorf("%w: no kind of target", format.ErrInvalid)
	}
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, missing(t.Target)
	}
	if err := refuseText(ctx, tx, b.pool, b.repo, t.Tail, nil); err != nil {
		return 0, err
	}
	on := []format.ID{format.ID(changeset)}
	if targetTag != nil {
		on = append(on, format.ID(targetTag))
	}
	if err := heldForRewrite(ctx, tx, b.pool, on, t.Tail, nil, searched{}); err != nil {
		return 0, err
	}
	proof, err := (&format.Tag{Kind: t.Kind, Target: format.ID(target), Tail: t.Tail}).Seal(key)
	if err != nil {
		return 0, err
	}
	if got := format.GitHash("tag", format.TagBytes(t.Target, t.Kind, t.Tail)); got != t.Git {
		return 0, fmt.Errorf("%w: the rows would give the git id %s", format.ErrInvalid, got)
	}
	id := proof.ID()
	_, err = tx.ExecContext(ctx, `INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, target_tag_id, tail, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (pool_id, tag_id) DO NOTHING`,
		b.pool[:], id[:], t.Git[:], changeset, targetTag, t.Tail, now())
	if err != nil {
		return 0, err
	}
	ids[t.Git] = id
	return 1, nil
}
