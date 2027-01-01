package store

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

const draftLife = 14 * 24 * time.Hour

// NewChangeset is the input of StoreChangeset.
type NewChangeset struct {
	Repo   format.RowID
	Caller *access.Caller // the author of the call: goes to origins and drafts
	Via    string         // origins.via: "mcp", "http", "git" or "land"
	// Parents, first parent first. Each must be readable in Repo.
	Parents []format.ID
	Tail    []byte // the git commit from "author " on, signed if it is to be signed
	// Sign, if set, gets the git commit that Tail makes and returns the
	// signature that goes into it as the header gpgsig.
	Sign func(commit []byte) ([]byte, error)
	// Changes against the first parent, in any order. One that changes nothing
	// is dropped.
	Changes []format.Change
	// Contents from WriteContent. A change may also name a content that the pool
	// has: the caller has checked that it may use it, by an upload of its own or
	// a file of a readable revision.
	Contents []*Content
	// Objects are the LFS objects that the pointers of this call name.
	Objects []Object
	// Check, if set, runs in the transaction of the write, before anything is
	// written, and again on each repeat. The caller reads there what must still
	// hold: its right, the mode of the repository. An error stores nothing.
	Check func(*sql.Tx) error
	// Rewrite, if set, says what the changeset was made from (merging.md).
	Rewrite *Rewrite
	// Replaces is the draft that this one is a new version of; zero: none.
	Replaces format.ID
}

// Stored is what StoreChangeset did.
type Stored struct {
	ID        format.ID
	Git       format.GitID
	Existed   bool  // Repo could read this changeset before the call
	ExpiresAt int64 // of the draft, in microseconds
	store     *Store
	unused    []*Content
}

// Cleanup deletes the files that no row needs. Call it after the answer is sent.
func (r *Stored) Cleanup() {
	if len(r.unused) > 0 {
		r.store.discard(false, r.unused...)
	}
}

// errStale means that what was read before the transaction is no longer so.
var errStale = fmt.Errorf("%w: the pool changed during the call", db.ErrUnavailable)

// StoreChangeset stores one changeset of a repository as a draft of 14 days:
// its contents, trees, files, origin and draft, in one transaction. It refuses
// what a removal keeps out (RemovedError) and a draft above open_drafts
// (LimitError).
func (s *Store) StoreChangeset(ctx context.Context, in NewChangeset) (*Stored, error) {
	if in.Caller == nil {
		return nil, access.ErrDenied
	}
	committed, err := committedAt(in.Tail)
	if err != nil {
		return nil, err
	}
	var out *Stored
	for try := 0; ; try++ {
		err = s.db.Retry(ctx, func() (err error) {
			out, err = s.storeChangeset(ctx, in, committed)
			return err
		})
		if try == 5 || !errors.Is(err, errStale) {
			break
		}
	}
	if err != nil {
		// What was removed must not wait on disk for the sweep.
		var removed *RemovedError
		if errors.As(err, &removed) || errors.Is(err, errRemovalBegan) {
			all := slices.Clone(in.Contents)
			for _, o := range in.Objects {
				if o.Content != nil {
					all = append(all, o.Content)
				}
			}
			for _, c := range all {
				if used, err := named(ctx, s.db.Read, c); err == nil && !used {
					s.discard(true, c)
				}
			}
		}
		return nil, err
	}
	fault.Point("changeset.committed")
	return out, nil
}

// committedAt is the time of the committer line, in microseconds. An imported
// commit can have a time that cannot be read: it counts as 0, as git shows it.
// One outside the range of the column is set to its limit (reading.md).
func committedAt(tail []byte) (int64, error) {
	head, _, _ := bytes.Cut(tail, []byte("\n\n"))
	_, line, ok := bytes.Cut(head, []byte("\ncommitter "))
	if !ok {
		return 0, fmt.Errorf("%w: the tail has no committer line", format.ErrInvalid)
	}
	line, _, _ = bytes.Cut(line, []byte("\n"))
	// git looks for the time after the last ">".
	i := bytes.LastIndexByte(line, '>')
	f := bytes.Fields(line[i+1:])
	if i < 0 || len(f) == 0 {
		return 0, nil
	}
	// ParseInt gives 0 for what is no number, and the limit for one too large.
	t, _ := strconv.ParseInt(string(f[0]), 10, 64)
	switch {
	case t > math.MaxInt64/1_000_000:
		return math.MaxInt64, nil
	case t < math.MinInt64/1_000_000:
		return math.MinInt64, nil
	}
	return t * 1_000_000, nil
}

type parent struct {
	git               format.GitID
	tree              format.ID
	generation, depth int64
}

func readParent(ctx context.Context, q querier, pool format.RowID, id format.ID) (parent, error) {
	var p parent
	var git, tree []byte
	err := q.QueryRowContext(ctx, `SELECT git_id, tree_id, generation, depth FROM changesets WHERE pool_id=$1 AND changeset_id=$2`,
		pool[:], id[:]).Scan(&git, &tree, &p.generation, &p.depth)
	if errors.Is(err, sql.ErrNoRows) {
		return p, noParent()
	}
	if err != nil {
		return p, err
	}
	p.git, p.tree = format.GitID(git), format.ID(tree)
	return p, nil
}

// The same text for "unknown" and "not yours".
func noParent() error { return fmt.Errorf("%w: no such changeset", access.ErrNotFound) }

// effective drops the changes that change nothing against root. A path that the
// format refuses stays, so that Apply refuses the call.
func effective(changes []format.Change, root *format.Node, load func(format.ID) (*format.Node, error)) ([]format.Change, error) {
	changes = slices.Clone(changes)
	slices.SortFunc(changes, func(a, b format.Change) int { return bytes.Compare(a.Path, b.Path) })
	out := changes[:0]
	for _, c := range changes {
		var e *format.Entry
		n, path := root, c.Path
		for {
			name, rest, deeper := bytes.Cut(path, []byte{'/'})
			e = entry(n, name)
			if e == nil || !deeper {
				break
			}
			if e.Mode < format.ModeDir {
				e = nil
				break
			}
			var err error
			if n, err = load(e.ID); err != nil {
				return nil, err
			}
			path = rest
		}
		var nothing bool
		switch {
		case c.Mode > format.ModeSubmodule || format.CheckPath(c.Path, c.Mode) != nil:
		case c.Mode == format.ModeDeleted:
			nothing = e == nil
		case e == nil || e.Mode != c.Mode:
		case c.Mode == format.ModeSubmodule:
			nothing = e.Git == c.Link
		default:
			nothing = e.ID == c.Blob
		}
		if !nothing {
			out = append(out, c)
		}
	}
	return out, nil
}

// plan is what StoreChangeset computes before its transaction.
type plan struct {
	pool      format.RowID
	key       []byte
	parents   []parent
	changes   []format.Change
	root      *format.Node
	written   []*format.Node
	bases     map[format.ID]*format.Node
	tail      []byte // in.Tail, signed
	gitID     format.GitID
	id        format.ID
	committed int64
	text      searched
}

func (s *Store) storeChangeset(ctx context.Context, in NewChangeset, committed int64) (*Stored, error) {
	p, err := s.plan(ctx, in)
	if err != nil {
		return nil, err
	}
	p.committed = committed
	var out *Stored
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		out = &Stored{ID: p.id, Git: p.gitID, store: s}
		if err := s.write(ctx, tx, in, p, out); err != nil {
			return err
		}
		fault.Point("changeset.in_tx")
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// plan checks the parents, applies the changes and computes the ids.
func (s *Store) plan(ctx context.Context, in NewChangeset) (*plan, error) {
	pool, err := poolOf(ctx, s.db.Read, in.Repo)
	if err != nil {
		return nil, err
	}
	p := &plan{pool: pool}
	ok, err := s.Readable(ctx, in.Repo, in.Parents)
	if err != nil {
		return nil, err
	}
	if slices.Contains(ok, false) {
		return nil, noParent()
	}
	var parentGits []format.GitID
	for _, id := range in.Parents {
		par, err := readParent(ctx, s.db.Read, pool, id)
		if err != nil {
			return nil, err
		}
		p.parents = append(p.parents, par)
		parentGits = append(parentGits, par.git)
	}

	load := func(id format.ID) (*format.Node, error) { return s.tree(ctx, pool, id) }
	old := &format.Node{}
	if len(p.parents) > 0 {
		if old, err = load(p.parents[0].tree); err != nil {
			return nil, err
		}
	}
	if p.changes, err = effective(in.Changes, old, load); err != nil {
		return nil, err
	}
	blobs := map[format.ID]format.Blob{}
	for _, c := range in.Contents {
		blobs[c.ID] = format.Blob{Git: c.Git, Size: uint64(c.Size)}
	}
	blob := func(id format.ID) (format.Blob, error) {
		if b, ok := blobs[id]; ok {
			return b, nil
		}
		var git []byte
		var size int64
		err := s.db.Read.QueryRowContext(ctx, `SELECT git_id, size FROM contents WHERE pool_id=$1 AND content_id=$2`,
			pool[:], id[:]).Scan(&git, &size)
		if errors.Is(err, sql.ErrNoRows) {
			return format.Blob{}, fmt.Errorf("%w: no such content", access.ErrNotFound)
		}
		if err != nil {
			return format.Blob{}, err
		}
		return format.Blob{Git: format.GitID(git), Size: uint64(size)}, nil
	}
	if p.root, p.written, err = format.Apply(old, p.changes, load, blob); err != nil {
		return nil, err
	}
	// A root changeset without files still needs the row of the empty tree.
	if len(p.parents) == 0 && len(p.written) == 0 {
		p.written = []*format.Node{p.root}
	}
	if len(p.parents) > 0 && len(p.written) > 0 {
		if p.bases, err = bases(p.written, p.root, old, load); err != nil {
			return nil, err
		}
	}

	if err := s.db.Read.QueryRowContext(ctx, `SELECT salt_key FROM pools WHERE pool_id=$1`, pool[:]).Scan(&p.key); err != nil {
		return nil, err
	}
	p.tail = in.Tail
	if in.Sign != nil {
		signature, err := in.Sign(format.CommitBytes(p.root.GitID(), parentGits, in.Tail))
		if err != nil {
			return nil, err
		}
		p.tail = format.AppendHeader(in.Tail, "gpgsig", signature)
	}
	c := &format.Changeset{Parents: in.Parents, Tail: p.tail, GitTree: p.root.GitTree(), Changes: p.changes}
	proof, err := c.Seal(p.key)
	if err != nil {
		return nil, err
	}
	p.id = proof.ID()
	p.gitID = format.GitHash("commit", format.CommitBytes(p.root.GitID(), parentGits, p.tail))
	if p.text, err = searchText(ctx, s.db.Read, pool, in.Repo, p.tail, p.changes); err != nil {
		return nil, err
	}
	return p, nil
}

// write is the transaction of a new changeset.
func (s *Store) write(ctx context.Context, tx *sql.Tx, in NewChangeset, p *plan, out *Stored) error {
	if err := s.db.LockPool(ctx, tx, p.pool); err != nil {
		return err
	}
	if in.Check != nil {
		if err := in.Check(tx); err != nil {
			return err
		}
	}
	var key []byte
	if err := tx.QueryRowContext(ctx, `SELECT salt_key FROM pools WHERE pool_id=$1`, p.pool[:]).Scan(&key); err != nil {
		return err
	}
	if !bytes.Equal(key, p.key) {
		return errStale
	}
	// A split keeps the key and moves the repository.
	if now, err := poolOf(ctx, tx, in.Repo); err != nil || now != p.pool {
		return cmp.Or(err, errStale)
	}
	var generation int64
	for i, id := range in.Parents {
		par, err := readParent(ctx, tx, p.pool, id)
		if err != nil {
			return err
		}
		if par.git != p.parents[i].git {
			return errStale
		}
		generation = max(generation, par.generation)
	}

	// Is the changeset there, or another one with the same commit?
	stored := false
	var found []byte
	err := tx.QueryRowContext(ctx, `SELECT changeset_id FROM changesets WHERE pool_id=$1 AND git_id=$2`, p.pool[:], p.gitID[:]).Scan(&found)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case format.ID(found) != p.id:
		mine := format.CommitBytes(p.root.GitID(), parentGits(p.parents), p.tail)
		theirs, err := commitBytes(ctx, tx, p.pool, format.ID(found))
		if err != nil {
			return err
		}
		if !bytes.Equal(mine, theirs) {
			return fmt.Errorf("%w: another changeset has the git id %s", format.ErrInvalid, p.gitID)
		}
		out.ID, stored = format.ID(found), true
	default:
		stored = true
	}
	if stored {
		if out.Existed, err = readable(ctx, tx, p.pool, in.Repo, out.ID); err != nil {
			return err
		}
	}

	if !stored {
		if err := refuseRemoved(ctx, tx, p.pool, in.Repo, p.changes); err != nil {
			return err
		}
	}
	// A draft that exists already does not count again, and a push is never
	// refused by this limit (access.md).
	if in.Via != "git" {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM drafts WHERE repo_id=$1 AND changeset_id=$2`, in.Repo[:], out.ID[:]).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			err = roomForDraft(ctx, tx, in.Caller)
		}
		if err != nil {
			return err
		}
	}

	// Contents in order of id, so that two calls do not wait for each other.
	contents := slices.Clone(in.Contents)
	slices.SortFunc(contents, func(a, b *Content) int {
		return cmp.Or(bytes.Compare(a.ID[:], b.ID[:]), cmp.Compare(a.name, b.name))
	})
	contents = slices.CompactFunc(contents, func(a, b *Content) bool { return a.name == b.name })
	wanted := map[format.ID]bool{}
	for _, c := range p.changes {
		if c.Mode != format.ModeDeleted && c.Mode != format.ModeSubmodule {
			wanted[c.Blob] = true
		}
	}
	for _, c := range contents {
		var used bool
		// A content without a change would be a row that nothing owns.
		if !stored && wanted[c.ID] {
			used, err = s.insertContent(ctx, tx, p.pool, c)
		} else {
			used, err = named(ctx, tx, c)
		}
		if err != nil {
			return err
		}
		if !used {
			out.unused = append(out.unused, c)
		}
	}

	objects := slices.SortedFunc(slices.Values(in.Objects), func(a, b Object) int { return bytes.Compare(a.ID[:], b.ID[:]) })
	for _, o := range objects {
		unused, err := s.giveObject(ctx, tx, in.Repo, p.pool, in.Caller, o)
		if err != nil {
			return err
		}
		out.unused = append(out.unused, unused...)
	}

	if !stored {
		inserted, err := insertChangeset(ctx, tx, in, p, generation+1)
		if err != nil {
			return err
		}
		// PostgreSQL: a call at the same time wrote it. The insert waited for
		// its commit.
		if !inserted {
			if out.Existed, err = readable(ctx, tx, p.pool, in.Repo, out.ID); err != nil {
				return err
			}
		}
	}
	if err := s.show(ctx, tx, in, p.pool, out); err != nil {
		return err
	}
	if !out.Existed {
		n := naming{before: in.Replaces, replaces: in.Replaces != format.ID{}}
		if r := in.Rewrite; r != nil {
			n.how = r.How
			switch {
			case r.How == "rebase" && len(r.From) > 0:
				n.before = r.From[0] // what follows was dropped
			case r.How == "squash" && len(r.From) > 0:
				n.before = r.From[len(r.From)-1] // the source; the rest stands below it
			}
		}
		if err := nameChange(ctx, tx, in.Repo, p.pool, out.ID, p.tail, n); err != nil {
			return err
		}
	}
	return insertRewrite(ctx, tx, in, p.pool, out.ID)
}

func parentGits(parents []parent) []format.GitID {
	out := make([]format.GitID, len(parents))
	for i, p := range parents {
		out[i] = p.git
	}
	return out
}

// commitBytes is the git commit of a stored changeset.
func commitBytes(ctx context.Context, tx *sql.Tx, pool format.RowID, id format.ID) ([]byte, error) {
	var tree, tail []byte
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(c.git_tree_fix, t.git_id), c.tail FROM changesets c CROSS JOIN trees t
		WHERE c.pool_id=$1 AND c.changeset_id=$2 AND t.pool_id=c.pool_id AND t.tree_id=c.tree_id`, pool[:], id[:]).Scan(&tree, &tail)
	if err != nil {
		return nil, err
	}
	var parents []format.GitID
	err = each(ctx, tx, func(rows *sql.Rows) error {
		var git []byte
		err := rows.Scan(&git)
		if err == nil {
			parents = append(parents, format.GitID(git))
		}
		return err
	}, `SELECT p.git_id FROM changeset_parents e CROSS JOIN changesets p
		WHERE e.pool_id=$1 AND e.changeset_id=$2 AND p.pool_id=e.pool_id AND p.changeset_id=e.parent_id ORDER BY e.position`, pool[:], id[:])
	if err != nil {
		return nil, err
	}
	return format.CommitBytes(format.GitID(tree), parents, tail), nil
}

// The parent's chain, if the repository does not reach the parent and the next
// place on it is free.
const chainToContinue = `SELECT p.chain_id FROM changesets p WHERE p.pool_id=$1 AND p.changeset_id=$2
  AND NOT EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=$3 AND h.chain_id=p.chain_id AND h.depth>=p.depth)
  AND NOT EXISTS (SELECT 1 FROM changesets c WHERE c.pool_id=p.pool_id AND c.chain_id=p.chain_id AND c.depth=p.depth+1)`

func insertChangeset(ctx context.Context, tx *sql.Tx, in NewChangeset, p *plan, generation int64) (inserted bool, err error) {
	if err := p.text.check(ctx, tx, p.pool, in.Repo, p.tail, p.changes); err != nil {
		return false, err
	}
	if err := heldForRewrite(ctx, tx, p.pool, in.Parents, p.tail, p.changes, p.text); err != nil {
		return false, err
	}
	for _, n := range sortedByID(p.written) {
		if err := insertTree(ctx, tx, p.pool, n, p.bases[n.ID()]); err != nil {
			return false, err
		}
	}
	chain, depth := rand.Int64(), int64(1)
	if len(in.Parents) > 0 {
		// The depth of the parent is as before; its chain can have changed.
		depth = p.parents[0].depth + 1
		err := tx.QueryRowContext(ctx, chainToContinue, p.pool[:], in.Parents[0][:], in.Repo[:]).Scan(&chain)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	root := p.root.ID()
	// The part git_tree of the record: an id covers it, so it is kept.
	var fix []byte
	if g := p.root.GitTree(); g != nil {
		fix = g[:]
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO changesets
		(pool_id, changeset_id, tail, git_tree_fix, git_id, tree_id, generation, chain_id, depth, committed_at, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT (pool_id, changeset_id) DO NOTHING`,
		p.pool[:], p.id[:], p.tail, fix, p.gitID[:], root[:], generation, chain, depth, p.committed, now())
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	for i, id := range in.Parents {
		if _, err := tx.ExecContext(ctx, `INSERT INTO changeset_parents (pool_id, changeset_id, position, parent_id) VALUES ($1,$2,$3,$4)`,
			p.pool[:], p.id[:], i, id[:]); err != nil {
			return false, err
		}
	}
	if err := insertFiles(ctx, tx, p.pool, p.id, p.changes); err != nil {
		return false, err
	}
	for _, n := range p.written {
		tree := n.ID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO changeset_trees (pool_id, changeset_id, tree_id) VALUES ($1,$2,$3)
			ON CONFLICT (pool_id, changeset_id, tree_id) DO NOTHING`, p.pool[:], p.id[:], tree[:]); err != nil {
			return false, err
		}
	}
	return true, nil
}

func insertFiles(ctx context.Context, tx *sql.Tx, pool format.RowID, changeset format.ID, changes []format.Change) error {
	for _, c := range changes {
		var content, submodule []byte
		switch c.Mode {
		case format.ModeDeleted:
		case format.ModeSubmodule:
			submodule = c.Link[:]
		default:
			content = c.Blob[:]
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO changeset_files (pool_id, changeset_id, path, mode, content_id, submodule_id)
			VALUES ($1,$2,$3,$4,$5,$6)`, pool[:], changeset[:], c.Path, int(c.Mode), content, submodule); err != nil {
			return err
		}
	}
	return nil
}

// show writes what makes the changeset readable in the repository: the origin,
// the draft, and a later end for the drafts below it.
func (s *Store) show(ctx context.Context, tx *sql.Tx, in NewChangeset, pool format.RowID, out *Stored) error {
	c, t := in.Caller, now()
	var actingFor any
	if c.Label != "" {
		actingFor = c.Label
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO origins
		(pool_id, changeset_id, repo_id, principal_id, token_id, acting_for, launched_by, via, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (pool_id, changeset_id, repo_id) DO NOTHING`,
		pool[:], out.ID[:], in.Repo[:], c.Principal[:], orNull(c.TokenID), actingFor, orNull(c.Launcher), in.Via, t)
	if err != nil {
		return err
	}
	expires := t + draftLife.Microseconds()
	if _, err = tx.ExecContext(ctx, `INSERT INTO drafts (repo_id, changeset_id, pool_id, principal_id, created_at, expires_at)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (repo_id, changeset_id) DO UPDATE SET expires_at = excluded.expires_at WHERE drafts.expires_at < excluded.expires_at`,
		in.Repo[:], out.ID[:], pool[:], c.Principal[:], t, expires); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT expires_at FROM drafts WHERE repo_id=$1 AND changeset_id=$2`,
		in.Repo[:], out.ID[:]).Scan(&out.ExpiresAt); err != nil {
		return err
	}
	if len(in.Parents) == 0 {
		return nil
	}
	// A stack of n drafts costs n updates once a day, not for each new draft.
	for id := in.Parents[0]; ; {
		res, err := tx.ExecContext(ctx, `UPDATE drafts SET expires_at=$1 WHERE repo_id=$2 AND changeset_id=$3 AND expires_at<$4`,
			expires, in.Repo[:], id[:], expires-(24*time.Hour).Microseconds())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		var below []byte
		err = tx.QueryRowContext(ctx, `SELECT parent_id FROM changeset_parents WHERE pool_id=$1 AND changeset_id=$2 AND position=0`,
			pool[:], id[:]).Scan(&below)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		id = format.ID(below)
	}
}
