package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"slices"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// tal verify: the row rules, and the rules that read the bytes (quality.md,
// "The rules"). no_retired reads the git copies, so it is in gitcopy.

// Summary is what tal verify prints after the faults.
type Summary struct {
	Rules           int `json:"row_rules"`
	Contents        int `json:"contents"`
	Trees           int `json:"trees"`
	Changesets      int `json:"changesets"`
	Tags            int `json:"tags"`
	FilesWithoutRow int `json:"files_without_row"` // younger than 7 days: no fault
	Faults          int `json:"faults"`
	// Of tal restore: lost files of pools in which a removal has not ended: no fault.
	LeftOut      int `json:"left_out,omitempty"`
	LeftOutPools int `json:"left_out_pools,omitempty"`
	// The git copies are checked in gitcopy. One that moved in each try to
	// compare it is busy, which is no fault.
	Copies     int            `json:"copies"`
	BusyCopies []format.RowID `json:"busy_copies,omitempty"`
}

// CopyState is what a git copy is compared with.
type CopyState struct {
	Epoch, RemovalNo int64
	EventNo, Shown   int64
	Removing         bool
	DefaultBranch    string
}

// CopyRepos gives the repositories that can have a git copy.
func (s *Store) CopyRepos(ctx context.Context) ([]format.RowID, error) {
	return rowIDs(ctx, s.db.Read, `SELECT r.repo_id FROM repos r JOIN homes h ON h.repo_id=r.repo_id
		WHERE r.mode<>'purging' ORDER BY r.repo_id`)
}

// CopyState reads it. ok is false for a repository that is gone.
func (s *Store) CopyState(ctx context.Context, repo format.RowID) (out CopyState, ok bool, err error) {
	var mode string
	err = s.db.Read.QueryRowContext(ctx, `SELECT h.epoch, r.removal_no, r.event_no, r.event_shown, r.mode, r.default_branch
		FROM repos r JOIN homes h ON h.repo_id=r.repo_id WHERE r.repo_id=$1 AND r.mode<>'purging'`, repo[:]).
		Scan(&out.Epoch, &out.RemovalNo, &out.EventNo, &out.Shown, &mode, &out.DefaultBranch)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	out.Removing = mode == "removing"
	return out, err == nil, err
}

const verifyPage = 500

type blobInfo struct {
	git  format.GitID
	size uint64
}

// verifier checks one pool. It reads through a store of its own, so that no
// cache of the server hides a damaged row.
type verifier struct {
	*Store
	pool     format.RowID
	key      []byte
	contents map[format.ID]blobInfo
	trees    map[format.ID]format.GitID
	sum      *Summary
	report   func(Fault)
}

func (v *verifier) fault(rule string, id []byte) {
	v.sum.Faults++
	v.report(Fault{Rule: rule, Object: [2]string{v.pool.String(), hex.EncodeToString(id)}})
}

// damage tells whether err is about the stored data, and not about reaching it.
func damage(err error) bool {
	return errors.Is(err, format.ErrDamaged) || errors.Is(err, format.ErrInvalid) || errors.Is(err, format.ErrTooLarge) ||
		errors.Is(err, format.ErrUnknown) || errors.Is(err, access.ErrNotFound)
}

// there tells whether the row is still there. A fault of a row that disappeared
// meanwhile is none.
func (v *verifier) there(ctx context.Context, stmt string, id []byte) (bool, error) {
	var one int
	err := v.db.Read.QueryRowContext(ctx, stmt, v.pool[:], id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (v *verifier) faultIfThere(ctx context.Context, rule, stmt string, id []byte) error {
	ok, err := v.there(ctx, stmt, id)
	if ok {
		v.fault(rule, id)
	}
	return err
}

// pages reads the rows of a pool in pages by their key, the first column of
// stmt, so that no transaction stays open. stmt takes the pool, the last key of
// the page before and the size of a page. handle runs when the page is closed.
func pages[T any](ctx context.Context, v *verifier, stmt string, scan func(*sql.Rows) (T, []byte, error), handle func(T) error) error {
	last := []byte{}
	for {
		var page []T
		err := each(ctx, v.db.Read, func(rows *sql.Rows) error {
			row, key, err := scan(rows)
			page, last = append(page, row), key
			return err
		}, stmt, v.pool[:], last, verifyPage)
		if err != nil {
			return err
		}
		for _, row := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := handle(row); err != nil {
				return err
			}
		}
		if len(page) < verifyPage {
			return nil
		}
	}
}

// Verify runs the rules of quality.md for rows and bytes, and calls report for
// each fault. It can run beside a server. With rebuild it first writes reached
// of each repository anew; nothing else is ever repaired.
func (s *Store) Verify(ctx context.Context, rebuildReached bool, report func(Fault)) (Summary, error) {
	sum := Summary{Rules: len(Rules)}
	if rebuildReached {
		if err := s.rebuildAll(ctx); err != nil {
			return sum, err
		}
	}
	faults, err := s.CheckRows(ctx)
	if err != nil {
		return sum, err
	}
	for _, f := range faults {
		sum.Faults++
		report(f)
	}

	type poolRow struct {
		id  format.RowID
		key []byte
	}
	var pools []poolRow
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id, key []byte
		err := rows.Scan(&id, &key)
		if err == nil {
			pools = append(pools, poolRow{format.RowID(id), key})
		}
		return err
	}, `SELECT pool_id, salt_key FROM pools ORDER BY pool_id`)
	if err != nil {
		return sum, err
	}
	for _, p := range pools {
		one := New(s.db, s.dir)
		one.bucket, one.cache = s.bucket, s.cache
		v := &verifier{Store: one, pool: p.id, key: p.key, contents: map[format.ID]blobInfo{},
			trees: map[format.ID]format.GitID{}, sum: &sum, report: report}
		for _, check := range []func(context.Context) error{v.checkContents, v.checkTrees, v.checkChangesets, v.checkTags} {
			if err := check(ctx); err != nil {
				return sum, err
			}
		}
	}

	if err := s.noErasedText(ctx, &sum, report); err != nil {
		return sum, err
	}
	if err := s.erasedPlaces(ctx, &sum, report); err != nil {
		return sum, err
	}

	found, err := s.strays(ctx)
	if err != nil {
		return sum, err
	}
	for _, f := range found {
		if f.old {
			sum.Faults++
			report(Fault{Rule: "files_without_row", Object: [2]string{f.pool, f.name}})
		} else {
			sum.FilesWithoutRow++
		}
	}
	return sum, nil
}

// rebuildAll writes reached of every repository from its refs, under the locks
// that keep refs where they are.
func (s *Store) rebuildAll(ctx context.Context) error {
	type repo struct{ id, pool format.RowID }
	var repos []repo
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id, pool []byte
		err := rows.Scan(&id, &pool)
		if err == nil {
			repos = append(repos, repo{format.RowID(id), format.RowID(pool)})
		}
		return err
	}, `SELECT repo_id, pool_id FROM repos WHERE mode<>'purging' ORDER BY repo_id`)
	if err != nil {
		return err
	}
	for _, r := range repos {
		err := s.update(ctx, func(tx *sql.Tx) error {
			if err := s.lockForCollect(ctx, tx, r.pool); err != nil {
				return err
			}
			if s.db.Postgres() {
				if _, err := tx.ExecContext(ctx, `SELECT 1 FROM repos WHERE repo_id=$1 FOR SHARE`, r.id[:]); err != nil {
					return err
				}
			}
			_, err := rebuild(ctx, tx, r.pool, r.id)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

const contentThere = `SELECT 1 FROM contents WHERE pool_id=$1 AND content_id=$2`

func (v *verifier) checkContents(ctx context.Context) error {
	type row struct {
		id, git []byte
		size    int64
		name    string
	}
	return pages(ctx, v, `SELECT content_id, git_id, size, file_name FROM contents
		WHERE pool_id=$1 AND content_id>$2 ORDER BY content_id LIMIT $3`,
		func(rows *sql.Rows) (row, []byte, error) {
			var r row
			err := rows.Scan(&r.id, &r.git, &r.size, &r.name)
			return r, r.id, err
		},
		func(r row) error {
			v.sum.Contents++
			id := format.ID(r.id)
			// What the row says counts for the trees, so that one damaged file is
			// one fault.
			v.contents[id] = blobInfo{format.GitID(r.git), uint64(r.size)}
			ok, err := v.contentBytes(ctx, &Content{ID: id, Git: format.GitID(r.git), Size: r.size, pool: v.pool, name: r.name})
			if ok || err != nil {
				return err
			}
			return v.faultIfThere(ctx, "content_bytes", contentThere, r.id)
		})
}

// contentBytes tells whether the file of c holds what the rows say.
func (v *verifier) contentBytes(ctx context.Context, c *Content) (ok bool, err error) {
	// An answer of the bucket that is cut is asked for again.
	err = retry(ctx, func() error {
		ok, err = v.readContent(ctx, c)
		return err
	})
	return ok, err
}

func (v *verifier) readContent(ctx context.Context, c *Content) (bool, error) {
	f, err := v.stored(ctx, c)
	if err != nil {
		// Missing or unreadable is a fault. A bucket that does not answer is not.
		if v.bucket != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, format.ErrDamaged) {
			return false, err
		}
		return false, nil
	}
	defer f.Close()
	h := format.NewContentHash(uint64(c.Size))
	var small bytes.Buffer
	var w io.Writer = h
	if c.Size < pointerBelow {
		w = io.MultiWriter(h, &small)
	}
	if _, err := io.Copy(w, f); err != nil {
		if v.bucket != nil {
			return false, f.lost()
		}
		return false, nil
	}
	if id, git, err := h.Sum(); err != nil || id != c.ID || git != c.Git {
		return false, nil
	}
	if c.Size >= pointerBelow {
		return true, nil
	}
	var oid []byte
	var size int64
	err = v.db.Read.QueryRowContext(ctx, `SELECT oid, size FROM lfs_pointers WHERE pool_id=$1 AND content_id=$2`,
		v.pool[:], c.ID[:]).Scan(&oid, &size)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	p, is := format.ParsePointer(small.Bytes())
	if !is {
		return oid == nil, nil
	}
	return bytes.Equal(oid, p.OID[:]) && size == p.Size, nil
}

const treeThere = `SELECT 1 FROM trees WHERE pool_id=$1 AND tree_id=$2`

func (v *verifier) checkTrees(ctx context.Context) error {
	var ids []format.ID
	err := pages(ctx, v, `SELECT tree_id, git_id FROM trees WHERE pool_id=$1 AND tree_id>$2 ORDER BY tree_id LIMIT $3`,
		func(rows *sql.Rows) ([2][]byte, []byte, error) {
			var r [2][]byte
			err := rows.Scan(&r[0], &r[1])
			return r, r[0], err
		},
		func(r [2][]byte) error {
			ids = append(ids, format.ID(r[0]))
			v.trees[format.ID(r[0])] = format.GitID(r[1])
			return nil
		})
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		v.sum.Trees++
		ok, err := v.treeBytesOK(ctx, id)
		if err != nil {
			return err
		}
		if !ok {
			if err := v.faultIfThere(ctx, "tree_bytes", treeThere, id[:]); err != nil {
				return err
			}
		}
	}
	return nil
}

// treeBytesOK rebuilds a node from its bases and looks for each child.
func (v *verifier) treeBytesOK(ctx context.Context, id format.ID) (bool, error) {
	n, err := v.tree(ctx, v.pool, id)
	if damage(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if n.ID() != id || n.GitID() != v.trees[id] {
		return false, nil
	}
	// Another git id than that of its entries is right only for a received tree.
	if n.Received != nil {
		var one int
		err := v.db.Read.QueryRowContext(ctx, `SELECT 1 FROM git_trees WHERE pool_id=$1 AND git_id=$2`, v.pool[:], n.Received[:]).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	for _, e := range n.Entries {
		switch {
		case e.Mode == format.ModeSubmodule:
		case e.Mode < format.ModeSubmodule:
			b, err := v.blob(ctx, e.ID)
			if damage(err) {
				return false, nil
			}
			if err != nil || b.Git != e.Git || b.Size != e.Size {
				return false, err
			}
		default:
			git, known := v.trees[e.ID]
			if !known {
				var b []byte
				err := v.db.Read.QueryRowContext(ctx, `SELECT git_id FROM trees WHERE pool_id=$1 AND tree_id=$2`, v.pool[:], e.ID[:]).Scan(&b)
				if errors.Is(err, sql.ErrNoRows) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				git = format.GitID(b)
			}
			if git != e.Git {
				return false, nil
			}
		}
	}
	return true, nil
}

// blob is the row of a content, as format.Apply asks for it.
func (v *verifier) blob(ctx context.Context, id format.ID) (format.Blob, error) {
	if b, ok := v.contents[id]; ok {
		return format.Blob{Git: b.git, Size: b.size}, nil
	}
	var git []byte
	var size int64
	err := v.db.Read.QueryRowContext(ctx, `SELECT git_id, size FROM contents WHERE pool_id=$1 AND content_id=$2`,
		v.pool[:], id[:]).Scan(&git, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return format.Blob{}, format.ErrDamaged
	}
	if err != nil {
		return format.Blob{}, err
	}
	return format.Blob{Git: format.GitID(git), Size: uint64(size)}, nil
}

const changesetThere = `SELECT 1 FROM changesets WHERE pool_id=$1 AND changeset_id=$2`

// checkChangesets computes each changeset again, parents first.
func (v *verifier) checkChangesets(ctx context.Context) error {
	type key struct {
		id         format.ID
		generation int64
	}
	var keys []key
	err := pages(ctx, v, `SELECT changeset_id, generation FROM changesets
		WHERE pool_id=$1 AND changeset_id>$2 ORDER BY changeset_id LIMIT $3`,
		func(rows *sql.Rows) (key, []byte, error) {
			var id []byte
			var k key
			err := rows.Scan(&id, &k.generation)
			if err == nil {
				k.id = format.ID(id)
			}
			return k, id, err
		},
		func(k key) error {
			keys = append(keys, k)
			return nil
		})
	if err != nil {
		return err
	}
	slices.SortFunc(keys, func(a, b key) int { return int(a.generation - b.generation) })
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		v.sum.Changesets++
		ok, err := v.changesetBytes(ctx, k.id)
		if err != nil {
			return err
		}
		if !ok {
			if err := v.faultIfThere(ctx, "changeset_bytes", changesetThere, k.id[:]); err != nil {
				return err
			}
		}
	}
	return nil
}

// kept is the row of the table erased for an object, or nil.
func (v *verifier) kept(ctx context.Context, id format.ID) (*format.Proof, error) {
	var record []byte
	var salts [4][]byte
	err := v.db.Read.QueryRowContext(ctx, `SELECT record, tail_salt, changes_salt, git_tree_salt, signed_tail_salt
		FROM erased WHERE pool_id=$1 AND object_id=$2`, v.pool[:], id[:]).Scan(&record, &salts[0], &salts[1], &salts[2], &salts[3])
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p := &format.Proof{Record: record}
	for i, to := range []**format.Salt{&p.Salts.Tail, &p.Salts.Changes, &p.Salts.GitTree, &p.Salts.SignedTail} {
		if len(salts[i]) == len(format.Salt{}) {
			s := format.Salt(salts[i])
			*to = &s
		}
	}
	return p, nil
}

// changesetBytes compares the stored changes with the trees and computes all
// that is derived again. The chain is a rule about rows.
func (v *verifier) changesetBytes(ctx context.Context, id format.ID) (bool, error) {
	var tail, fix, git, tree []byte
	var generation, depth, committed int64
	err := v.db.Read.QueryRowContext(ctx, `SELECT tail, git_tree_fix, git_id, tree_id, generation, depth, committed_at
		FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, v.pool[:], id[:]).
		Scan(&tail, &fix, &git, &tree, &generation, &depth, &committed)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}

	c := &format.Changeset{Tail: tail}
	var parentGits []format.GitID
	var parentTree format.ID
	wantGeneration, wantDepth := int64(1), int64(1)
	err = each(ctx, v.db.Read, func(rows *sql.Rows) error {
		var id, git, tree []byte
		var generation, depth int64
		if err := rows.Scan(&id, &git, &tree, &generation, &depth); err != nil {
			return err
		}
		if len(c.Parents) == 0 {
			parentTree, wantDepth = format.ID(tree), depth+1
		}
		c.Parents = append(c.Parents, format.ID(id))
		parentGits = append(parentGits, format.GitID(git))
		wantGeneration = max(wantGeneration, generation+1)
		return nil
	}, `SELECT p.changeset_id, p.git_id, p.tree_id, p.generation, p.depth FROM changeset_parents e CROSS JOIN changesets p
		WHERE e.pool_id=$1 AND e.changeset_id=$2 AND p.pool_id=e.pool_id AND p.changeset_id=e.parent_id ORDER BY e.position`,
		v.pool[:], id[:])
	if err != nil {
		return false, err
	}
	err = each(ctx, v.db.Read, func(rows *sql.Rows) error {
		var path, content, submodule []byte
		var mode int64
		if err := rows.Scan(&path, &mode, &content, &submodule); err != nil {
			return err
		}
		change := format.Change{Path: path, Mode: format.Mode(mode)}
		copy(change.Blob[:], content)
		copy(change.Link[:], submodule)
		c.Changes = append(c.Changes, change)
		return nil
	}, `SELECT path, mode, content_id, submodule_id FROM changeset_files WHERE pool_id=$1 AND changeset_id=$2 ORDER BY path`,
		v.pool[:], id[:])
	if err != nil {
		return false, err
	}

	load := func(id format.ID) (*format.Node, error) { return v.tree(ctx, v.pool, id) }
	old := &format.Node{}
	if len(c.Parents) > 0 {
		old, err = load(parentTree)
		if damage(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	// Apply of the changes is not always the stored tree: an imported commit can
	// differ from its parent in the form of a tree only. So the changes must be
	// the exact difference, and the tree must have the form that the record says.
	root, err := load(format.ID(tree))
	var changes []format.Change
	if err == nil {
		changes, err = format.Diff(old, root, load)
	}
	if damage(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	sameChange := func(a, b format.Change) bool {
		return bytes.Equal(a.Path, b.Path) && a.Mode == b.Mode && a.Blob == b.Blob && a.Link == b.Link
	}
	if form := root.GitTree(); !slices.EqualFunc(changes, c.Changes, sameChange) ||
		(form == nil) != (fix == nil) || form != nil && !bytes.Equal(form[:], fix) {
		return false, nil
	}

	rootGit, ok := v.trees[format.ID(tree)]
	if !ok {
		rootGit = root.GitID() // the tree is newer than the list
	}
	if fix != nil {
		rootGit = format.GitID(fix)
		c.GitTree = &rootGit
	}
	kept, err := v.kept(ctx, id)
	if err != nil {
		return false, err
	}
	if _, err := c.Verify(id, v.key, kept); err != nil {
		return false, nil
	}
	at, err := committedAt(tail)
	want := format.GitHash("commit", format.CommitBytes(rootGit, parentGits, tail))
	return err == nil && at == committed && bytes.Equal(git, want[:]) && generation == wantGeneration && depth == wantDepth, nil
}

const tagThere = `SELECT 1 FROM tags WHERE pool_id=$1 AND tag_id=$2`

// checkTags computes the ids of tags and of received git trees again.
func (v *verifier) checkTags(ctx context.Context) error {
	type tag struct{ id, git, changeset, target, tail []byte }
	err := pages(ctx, v, `SELECT tag_id, git_id, changeset_id, target_tag_id, tail FROM tags
		WHERE pool_id=$1 AND tag_id>$2 ORDER BY tag_id LIMIT $3`,
		func(rows *sql.Rows) (tag, []byte, error) {
			var t tag
			err := rows.Scan(&t.id, &t.git, &t.changeset, &t.target, &t.tail)
			return t, t.id, err
		},
		func(t tag) error {
			v.sum.Tags++
			in := &format.Tag{Kind: format.TargetChangeset, Tail: t.tail}
			copy(in.Target[:], t.changeset)
			stmt := `SELECT git_id FROM changesets WHERE pool_id=$1 AND changeset_id=$2`
			if t.target != nil {
				in.Kind = format.TargetTag
				copy(in.Target[:], t.target)
				stmt = `SELECT git_id FROM tags WHERE pool_id=$1 AND tag_id=$2`
			}
			var target []byte
			err := v.db.Read.QueryRowContext(ctx, stmt, v.pool[:], in.Target[:]).Scan(&target)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			kept, err := v.kept(ctx, format.ID(t.id))
			if err != nil {
				return err
			}
			_, bad := in.Verify(format.ID(t.id), v.key, kept)
			if bad == nil && target != nil {
				want := format.GitHash("tag", format.TagBytes(format.GitID(target), in.Kind, t.tail))
				if bytes.Equal(t.git, want[:]) {
					return nil
				}
			}
			return v.faultIfThere(ctx, "tag_bytes", tagThere, t.id)
		})
	if err != nil {
		return err
	}
	type gitTree struct{ git, data []byte }
	return pages(ctx, v, `SELECT git_id, data FROM git_trees WHERE pool_id=$1 AND git_id>$2 ORDER BY git_id LIMIT $3`,
		func(rows *sql.Rows) (gitTree, []byte, error) {
			var t gitTree
			err := rows.Scan(&t.git, &t.data)
			return t, t.git, err
		},
		func(t gitTree) error {
			if got := format.GitHash("tree", t.data); bytes.Equal(got[:], t.git) {
				return nil
			}
			return v.faultIfThere(ctx, "tag_bytes", `SELECT 1 FROM git_trees WHERE pool_id=$1 AND git_id=$2`, t.git)
		})
}
