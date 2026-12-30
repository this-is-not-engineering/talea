package store

// The rewrite: new values beside the old ones (removal.md, "Step 7").

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strconv"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

const (
	rewriteBatch = 1000
	fewNew       = 100 // a round that finds fewer ends the rounds
	maxRounds    = 3
)

func newToken() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Store) contentBytes(ctx context.Context, pool format.RowID, id format.ID) ([]byte, error) {
	c := Content{pool: pool, ID: id}
	if err := s.db.Read.QueryRowContext(ctx, `SELECT file_name, size FROM contents WHERE pool_id=$1 AND content_id=$2`,
		pool[:], id[:]).Scan(&c.name, &c.Size); err != nil {
		return nil, fmt.Errorf("content %s: %w", id, err)
	}
	r, err := s.open(ctx, &c)
	if err != nil {
		return nil, disk(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	return b, disk(err)
}

// edited is old with the edits of a record, or nil when they were made from
// other bytes.
func edited(old []byte, edits []edit) []byte {
	at := 0
	for _, e := range edits {
		if e.At < at || e.Len < 0 || e.At+e.Len > len(old) {
			return nil
		}
		at = e.At + e.Len
	}
	return apply(old, edits)
}

// plainTail is a tail without what a removal that ran before may have dropped
// or added: after a restore it may have done so where the first run did not.
func plainTail(tail []byte, tag bool) []byte {
	// Of a tag a removal cuts only the signature at its end; its headers stay.
	if tag {
		tail = format.CutTagSignature(tail)
	} else {
		tail = format.Unsigned(tail)
	}
	return format.DropHeader(tail, "x-duplicate")
}

// recordedEdits gives the edits of the record of this removal. Only a removal
// that runs again after a restore has one when its new values are chosen.
func (s *Store) recordedEdits(ctx context.Context, id format.RowID) (map[string][]edit, error) {
	b, err := s.readObject(ctx, "removals/"+id.String()+".json")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f RemovalRecord
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%w: removals/%s: %w", format.ErrDamaged, id, err)
	}
	return f.Edits, nil
}

// madeBefore gives the targets that a removal of the same request has run in
// this pool, by their id. After a restore of a backup from before a split, both
// rows of a request run in one pool, and the edits of the second do not fit what
// the first has left. Only what the record of the first one edits counts: a text
// that only its search found there may not be all that the second takes.
func (s *Store) madeBefore(ctx context.Context, j *job) (map[string][]edit, error) {
	ids, err := rowIDs(ctx, s.db.Read, `SELECT removal_id FROM removals
		WHERE case_id=$1 AND pool_id=$2 AND removal_id<>$3 AND state='done'`, j.caseID[:], j.pool[:], j.id[:])
	out := map[string][]edit{}
	for _, id := range ids {
		edits, err := s.recordedEdits(ctx, id)
		if err != nil {
			return nil, err
		}
		maps.Copy(out, edits)
	}
	return out, err
}

// eraseMade takes along what a removal of the same request made of a content
// that this one erases whole: the mask of the other may keep text that goes.
// Both run in one pool after a restore of a backup from before a split.
func (s *Store) eraseMade(ctx context.Context, j *job) error {
	targets, err := removalTargets(ctx, s.db.Read, j.id)
	if err != nil {
		return err
	}
	for _, t := range targets {
		if t.kind != "content" || len(t.replacement) != len(format.ID{}) {
			continue
		}
		made, err := idList(ctx, s.db.Read, `SELECT x.replacement FROM removal_targets x
			JOIN removals m ON m.removal_id=x.removal_id
			WHERE m.case_id=$1 AND m.pool_id=$2 AND m.removal_id<>$3 AND m.state='done'
			AND x.pool_id=$2 AND x.kind='content' AND x.target_id=$4 AND x.replacement IS NOT NULL`,
			j.caseID[:], j.pool[:], j.id[:], t.id[:])
		if err != nil {
			return err
		}
		if len(made) == 0 {
			continue
		}
		to, err := s.contentBytes(ctx, j.pool, format.ID(t.replacement))
		if err != nil {
			return err
		}
		if !wholeContent.Match(to) {
			continue
		}
		for _, id := range made {
			old, err := s.contentBytes(ctx, j.pool, id)
			if errors.Is(err, sql.ErrNoRows) || err == nil && wholeContent.Match(old) {
				continue // gone, or it keeps nothing
			}
			if err != nil {
				return err
			}
			if err := s.update(ctx, func(tx *sql.Tx) error {
				if err := insertTarget(ctx, tx, j.id, j.pool, "content", id); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `UPDATE removal_targets SET replacement=$1 WHERE removal_id=$2
					AND pool_id=$3 AND kind='content' AND target_id=$4`, t.replacement, j.id[:], j.pool[:], id[:])
				return err
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// restoredTail is the new tail that the edits of a record give, or nil. misfit
// says that the record has edits which do not fit: then the tail goes whole,
// because one that was named has no literal that takes its text out.
func restoredTail(recorded map[string][]edit, id format.ID, old []byte, tag bool) (b []byte, misfit bool) {
	edits, has := recorded[id.String()]
	if has {
		b = edited(plainTail(old, tag), edits)
	}
	return b, has && b == nil
}

// replacements chooses the new value of each target that has none, and stores
// it: from here on a second run gives the same result.
func (s *Store) replacements(ctx context.Context, j *job) (targetSet, error) {
	targets, all, err := s.targetSet(ctx, s.db.Read, j.id)
	if err != nil {
		return nil, err
	}
	tags, err := poolTags(ctx, s.db.Read, j.pool)
	if err != nil {
		return nil, err
	}
	recorded, err := s.recordedEdits(ctx, j.id)
	if err != nil {
		return nil, err
	}
	before, err := s.madeBefore(ctx, j)
	if err != nil {
		return nil, err
	}
	set := func(tx *sql.Tx, t removalTarget, value []byte) error {
		targets[t.kind][t.id] = value
		_, err := tx.ExecContext(ctx, `UPDATE removal_targets SET replacement=$1
			WHERE removal_id=$2 AND pool_id=$3 AND kind=$4 AND target_id=$5`, value, j.id[:], j.pool[:], t.kind, t.id[:])
		return err
	}
	for _, t := range all {
		if t.replacement != nil || t.kind == "lfs" {
			continue
		}
		if _, made := before[t.id.String()]; made && (t.kind == "tail" || t.kind == "tag") {
			continue
		}
		whole := slices.Contains(j.req.Erase, t.id)
		var value []byte
		var content *Content
		switch t.kind {
		case "name":
			value = []byte("erased-" + newToken())
		case "tail":
			old, err := s.readText(ctx, "changeset", `SELECT tail FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, j.pool, t.id)
			if errors.Is(err, access.ErrNotFound) {
				continue // a restored target that the backup does not have, as a tag below
			}
			if err != nil {
				return nil, err
			}
			if b, misfit := restoredTail(recorded, t.id, old, t.kind == "tag"); b != nil {
				value = b
			} else if whole || misfit {
				value = erasedTail(old, nil, newToken())
			} else {
				value = maskedTail(old, j.ns, false, newToken())
			}
		case "tag":
			if tags[t.id] == nil {
				continue
			}
			old, err := s.readText(ctx, "tag", `SELECT tail FROM tags WHERE pool_id=$1 AND tag_id=$2`, j.pool, t.id)
			if err != nil {
				return nil, err
			}
			if b, misfit := restoredTail(recorded, t.id, old, t.kind == "tag"); b != nil {
				value = b
			} else if whole || misfit {
				value = erasedTail(old, j.ns.replace(headerLine(old, "tag")), newToken())
			} else {
				value = maskedTail(old, j.ns, true, newToken())
			}
		case "content":
			old, err := s.contentBytes(ctx, j.pool, t.id)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			var b []byte
			if whole || bytes.IndexByte(old, 0) >= 0 {
				// A mask of another length would break a binary file.
				b = []byte(wholeToken(newToken()))
			} else if b = j.ns.replace(old); bytes.Equal(b, old) {
				continue // nothing to mask: an old target of another block
			} else if targets.removes(sha256.Sum256(b)) {
				// The masked file would bring back a content that goes.
				b = []byte(wholeToken(newToken()))
			}
			if content, err = s.writeFile(ctx, j.pool, bytes.NewReader(b), int64(len(b)), nil); err != nil {
				return nil, disk(err)
			}
			value = content.ID[:]
		}
		unused := false
		err := s.update(ctx, func(tx *sql.Tx) error {
			if content != nil {
				used, err := s.insertContent(ctx, tx, j.pool, content)
				if err != nil {
					return err
				}
				unused = !used
			}
			return set(tx, t, value)
		})
		if err != nil {
			return nil, err
		}
		if unused {
			s.discard(true, content)
		}
	}
	return targets, nil
}

// rewrite is a row of removal_rewrites.
type rewrite struct {
	object             format.ID
	kind               string // commit, tag
	git                format.GitID
	tree               format.ID
	fix, tail, changes []byte
	record             []byte
	salts              [4][]byte
}

func rewrites(ctx context.Context, q querier, removal format.RowID) (map[format.ID]*rewrite, error) {
	out := map[format.ID]*rewrite{}
	err := each(ctx, q, func(rows *sql.Rows) error {
		var object, git, tree []byte
		w := &rewrite{}
		err := rows.Scan(&object, &w.kind, &git, &tree, &w.fix, &w.tail, &w.changes, &w.record,
			&w.salts[0], &w.salts[1], &w.salts[2], &w.salts[3])
		if err == nil {
			w.object, w.git = format.ID(object), format.GitID(git)
			if tree != nil {
				w.tree = format.ID(tree)
			}
			out[w.object] = w
		}
		return err
	}, `SELECT object_id, kind, new_git_id, new_tree_id, new_git_tree_fix, new_tail, new_changes, record,
		tail_salt, changes_salt, git_tree_salt, signed_tail_salt FROM removal_rewrites WHERE removal_id=$1`, removal[:])
	return out, err
}

func insertRewriteRow(ctx context.Context, tx *sql.Tx, removal format.RowID, w *rewrite) error {
	var tree []byte
	if w.kind == "commit" {
		tree = w.tree[:]
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO removal_rewrites (removal_id, object_id, kind, new_git_id, new_tree_id,
		new_git_tree_fix, new_tail, new_changes, record, tail_salt, changes_salt, git_tree_salt, signed_tail_salt)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT (removal_id, object_id) DO NOTHING`,
		removal[:], w.object[:], w.kind, w.git[:], tree, w.fix, w.tail, w.changes, w.record,
		w.salts[0], w.salts[1], w.salts[2], w.salts[3])
	return err
}

// keptProof is the row of erased for an object, or nil.
func keptProof(ctx context.Context, q querier, pool format.RowID, id format.ID) (*format.Proof, error) {
	v := func(b []byte) *format.Salt {
		if len(b) != len(format.Salt{}) {
			return nil
		}
		x := format.Salt(b)
		return &x
	}
	var record []byte
	var salts [4][]byte
	err := q.QueryRowContext(ctx, `SELECT record, tail_salt, changes_salt, git_tree_salt, signed_tail_salt
		FROM erased WHERE pool_id=$1 AND object_id=$2`, pool[:], id[:]).Scan(&record, &salts[0], &salts[1], &salts[2], &salts[3])
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p := &format.Proof{Record: record}
	p.Salts.Tail, p.Salts.Changes, p.Salts.GitTree, p.Salts.SignedTail = v(salts[0]), v(salts[1]), v(salts[2]), v(salts[3])
	return p, nil
}

// prove fills record and salts of w if a part of the object is erased.
func (w *rewrite) prove(before, after *format.Proof) {
	lost := func(a, b *format.Salt) bool { return a != nil && b == nil }
	a, b := before.Salts, after.Salts
	if !lost(a.Tail, b.Tail) && !lost(a.Changes, b.Changes) && !lost(a.GitTree, b.GitTree) && !lost(a.SignedTail, b.SignedTail) {
		return
	}
	w.record = after.Record
	for i, salt := range []*format.Salt{b.Tail, b.Changes, b.GitTree, b.SignedTail} {
		if salt != nil {
			w.salts[i] = salt[:]
		}
	}
}

func fileChanges(ctx context.Context, q querier, pool format.RowID, id format.ID) (out []format.Change, err error) {
	err = each(ctx, q, func(rows *sql.Rows) error {
		var c format.Change
		var mode int64
		var content, submodule []byte
		err := rows.Scan(&c.Path, &mode, &content, &submodule)
		if err == nil {
			c.Mode = format.Mode(mode)
			if content != nil {
				c.Blob = format.ID(content)
			}
			if submodule != nil {
				c.Link = format.GitID(submodule)
			}
			out = append(out, c)
		}
		return err
	}, `SELECT path, mode, content_id, submodule_id FROM changeset_files WHERE pool_id=$1 AND changeset_id=$2 ORDER BY path`,
		pool[:], id[:])
	return out, err
}

// rewriter is one round of the rewrite.
type rewriter struct {
	s       *Store
	j       *job
	ctx     context.Context
	g       *graph
	tags    map[format.ID]*poolTag
	targets targetSet
	changed map[format.ID]bool
	tagged  map[format.ID]bool
	done    map[format.ID]*rewrite
	ids     *oldIDs
	taken   map[format.GitID]bool
	key     []byte
	trees   *format.Rewriter
	fresh   map[format.ID]*format.Node // written and maybe not stored yet

	pending []*rewrite
	nodes   []*format.Node
	bases   map[format.ID]*format.Node
	made    int
}

func (r *rewriter) load(id format.ID) (*format.Node, error) {
	if n := r.fresh[id]; n != nil {
		return n, nil
	}
	return r.s.tree(r.ctx, r.j.pool, id)
}

func (s *Store) newRewriter(ctx context.Context, j *job, targets targetSet, g *graph,
	tags map[format.ID]*poolTag) (*rewriter, error) {
	r := &rewriter{s: s, j: j, ctx: ctx, targets: targets, g: g, tags: tags, ids: newOldIDs(), taken: map[format.GitID]bool{},
		fresh: map[format.ID]*format.Node{}, bases: map[format.ID]*format.Node{}}
	var err error
	if r.changed, r.tagged, err = s.affected(ctx, j.pool, r.g, r.tags, targets); err != nil {
		return nil, err
	}
	// A half-made pool that went since has nothing, so also no key is used. Rows
	// that were prepared for it would stop the switch.
	err = s.db.Read.QueryRowContext(ctx, `SELECT salt_key FROM pools WHERE pool_id=$1`, j.pool[:]).Scan(&r.key)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.update(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM removal_rewrites WHERE removal_id=$1`, j.id[:])
			return err
		})
	}
	if err != nil {
		return nil, err
	}
	if r.done, err = rewrites(ctx, s.db.Read, j.id); err != nil {
		return nil, err
	}
	for _, n := range r.g.order {
		r.ids.add(n.git)
		r.taken[n.git] = true
		if r.changed[n.id] {
			r.ids.to[n.git.String()] = ""
		}
	}
	for _, t := range r.tags {
		r.ids.add(t.git)
		r.taken[t.git] = true
		if r.tagged[t.id] {
			r.ids.to[t.git.String()] = ""
		}
	}
	r.ids.sort()
	for _, w := range r.done {
		r.taken[w.git] = true
		if n := r.g.nodes[w.object]; n != nil {
			r.ids.replace(n.git, w.git)
		} else if t := r.tags[w.object]; t != nil {
			r.ids.replace(t.git, w.git)
		}
	}
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var git []byte
		err := rows.Scan(&git)
		if err == nil {
			r.taken[format.GitID(git)] = true
		}
		return err
	}, `SELECT git_id FROM retired_git_ids WHERE pool_id=$1`, j.pool[:])
	if err != nil {
		return nil, err
	}
	blobs := map[format.ID]format.Blob{}
	r.trees = &format.Rewriter{
		Name: func(path []byte) []byte {
			name, _ := targets.name(path[bytes.LastIndexByte(path, '/')+1:])
			return name
		},
		Content: func(id format.ID) format.ID {
			if to := targets["content"][id]; len(to) == 32 {
				return format.ID(to)
			}
			return id
		},
		Load: r.load,
		Blob: func(id format.ID) (format.Blob, error) {
			if b, ok := blobs[id]; ok {
				return b, nil
			}
			var git []byte
			var b format.Blob
			err := s.db.Read.QueryRowContext(ctx, `SELECT git_id, size FROM contents WHERE pool_id=$1 AND content_id=$2`,
				j.pool[:], id[:]).Scan(&git, &b.Size)
			if err == nil {
				b.Git = format.GitID(git)
				blobs[id] = b
			}
			return b, err
		},
	}
	return r, nil
}

// flush stores the trees and rows that wait, in one transaction.
func (r *rewriter) flush() error {
	if len(r.pending) == 0 {
		return nil
	}
	err := r.s.update(r.ctx, func(tx *sql.Tx) error {
		for _, n := range sortedByID(r.nodes) {
			if err := insertTree(r.ctx, tx, r.j.pool, n, r.bases[n.ID()]); err != nil {
				return err
			}
		}
		for _, w := range r.pending {
			if err := insertRewriteRow(r.ctx, tx, r.j.id, w); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.made += len(r.pending)
	r.pending, r.nodes = nil, nil
	fault.Point("removal.rewrite")
	return nil
}

func (r *rewriter) add(w *rewrite) error {
	r.done[w.object] = w
	r.taken[w.git] = true
	r.pending = append(r.pending, w)
	if len(r.pending) >= rewriteBatch {
		return r.flush()
	}
	return nil
}

// newTree is the root tree that a changeset has after the rewrite.
func (r *rewriter) newTree(id format.ID) format.ID {
	if w := r.done[id]; w != nil {
		return w.tree
	}
	return r.g.nodes[id].tree
}

func (r *rewriter) tail(table, column string, id format.ID, replacement []byte) (old, new []byte, err error) {
	old, err = r.s.readText(r.ctx, table, `SELECT tail FROM `+table+` WHERE pool_id=$1 AND `+column+`=$2`, r.j.pool, id)
	if err != nil {
		return nil, nil, err
	}
	if new = old; replacement != nil {
		new = replacement
	}
	return old, withMessageExchanged(new, r.ids), nil
}

// distinct gives the tail a header if its git id is taken: two objects cannot
// share one (format.md, "Rewriting", rule 6).
func (r *rewriter) distinct(old format.GitID, tail []byte, hash func([]byte) format.GitID) ([]byte, format.GitID) {
	git := hash(tail)
	plain := format.DropHeader(tail, "x-duplicate")
	for n := 1; r.taken[git] && git != old; n++ {
		tail = format.AppendHeader(plain, "x-duplicate", []byte(strconv.Itoa(n)))
		git = hash(tail)
	}
	return tail, git
}

func (r *rewriter) commit(n *node) error {
	oldTail, tail, err := r.tail("changesets", "changeset_id", n.id, r.targets["tail"][n.id])
	if err != nil {
		return err
	}
	oldRoot, err := r.load(n.tree)
	if err != nil {
		return err
	}
	root, written, err := r.trees.Tree(oldRoot)
	if err != nil {
		return err
	}
	for _, w := range written {
		r.fresh[w.ID()] = w
	}
	parents := make([]format.GitID, len(n.parents))
	moved := false
	for i, p := range n.parents {
		parents[i] = r.g.nodes[p].git
		if w := r.done[p]; w != nil {
			moved = moved || w.git != parents[i]
			parents[i] = w.git
		}
	}
	var parentOld, parentNew *format.Node
	if len(n.parents) > 0 {
		if parentOld, err = r.load(r.g.nodes[n.parents[0]].tree); err != nil {
			return err
		}
		if parentNew, err = r.load(r.newTree(n.parents[0])); err != nil {
			return err
		}
	}
	changes, err := fileChanges(r.ctx, r.s.db.Read, r.j.pool, n.id)
	if err != nil {
		return err
	}
	next := changes
	if root.ID() != n.tree || parentNew != nil && parentNew.ID() != parentOld.ID() {
		if next, err = format.Diff(orEmpty(parentNew), root, r.load); err != nil {
			return err
		}
	}
	oldGitTree, gitTree := oldRoot.GitID(), root.GitID()
	if moved || gitTree != oldGitTree || !bytes.Equal(tail, oldTail) {
		tail = format.Unsigned(tail)
	}
	tail, git := r.distinct(n.git, tail, func(t []byte) format.GitID {
		return format.GitHash("commit", format.CommitBytes(gitTree, parents, t))
	})
	before, err := format.EncodeChanges(changes)
	if err != nil {
		return err
	}
	after, err := format.EncodeChanges(next)
	if err != nil {
		return err
	}
	if git == n.git && root.ID() == n.tree && bytes.Equal(tail, oldTail) && bytes.Equal(before, after) {
		return nil
	}
	w := &rewrite{object: n.id, kind: "commit", git: git, tree: root.ID()}
	if fix := root.GitTree(); fix != nil {
		w.fix = fix[:]
	}
	if !bytes.Equal(tail, oldTail) {
		w.tail = tail
	}
	if !bytes.Equal(before, after) {
		w.changes = after
	}
	var oldFix *format.GitID
	if n.fix != nil {
		x := format.GitID(n.fix)
		oldFix = &x
	}
	was := &format.Changeset{Parents: n.parents, Tail: oldTail, Changes: changes, GitTree: oldFix}
	kept, err := keptProof(r.ctx, r.s.db.Read, r.j.pool, n.id)
	if err != nil {
		return err
	}
	if kept == nil {
		if kept, err = was.Seal(r.key); err != nil {
			return err
		}
	}
	proof, err := was.Erase(r.key, kept, &format.Changeset{Parents: n.parents, Tail: tail, Changes: next, GitTree: root.GitTree()})
	if err != nil {
		return err
	}
	w.prove(kept, proof)
	dirs, bases, err := newDirs(root, parentNew, r.load)
	if err != nil {
		return err
	}
	r.nodes = append(r.nodes, dirs...)
	for id, base := range bases {
		r.bases[id] = base
	}
	r.ids.replace(n.git, git)
	return r.add(w)
}

// commits rewrites the affected changesets that have no row, each after its
// parents and after those whose old id its message names.
func (r *rewriter) commits() error {
	byGit := map[string]*node{}
	for _, n := range r.g.order {
		byGit[n.git.String()] = n
	}
	started := map[format.ID]bool{}
	for _, first := range r.g.order {
		if !r.changed[first.id] {
			continue
		}
		stack := []*node{first}
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			if r.done[n.id] != nil {
				stack = stack[:len(stack)-1]
				continue
			}
			var needs []*node
			for _, p := range n.parents {
				if r.changed[p] && r.done[p] == nil {
					needs = append(needs, r.g.nodes[p])
				}
			}
			// A short id can make a circle; then it stays.
			if !started[n.id] {
				started[n.id] = true
				_, tail, err := r.tail("changesets", "changeset_id", n.id, r.targets["tail"][n.id])
				if err != nil {
					return err
				}
				for _, id := range r.ids.named(message(tail)) {
					if other := byGit[id]; other != nil && other != n && r.done[other.id] == nil && !started[other.id] {
						needs = append(needs, other)
					}
				}
			}
			if len(needs) > 0 {
				stack = append(stack, needs...)
				continue
			}
			stack = stack[:len(stack)-1]
			if err := r.commit(n); err != nil {
				return fmt.Errorf("changeset %s: %w", n.id, err)
			}
			if r.done[n.id] == nil {
				r.done[n.id] = &rewrite{object: n.id, kind: "commit", git: n.git, tree: n.tree} // stays as it is
			}
		}
	}
	return r.flush()
}

func (r *rewriter) tag(t *poolTag) error {
	if r.done[t.id] != nil {
		return nil
	}
	target := format.Tag{Kind: format.TargetChangeset, Target: t.changeset}
	old := r.g.nodes[t.changeset].git
	gitTarget := old
	if t.target != nil {
		target = format.Tag{Kind: format.TargetTag, Target: *t.target}
		inner := r.tags[*t.target]
		if r.tagged[inner.id] {
			if err := r.tag(inner); err != nil {
				return err
			}
		}
		old, gitTarget = inner.git, inner.git
	}
	if w := r.done[target.Target]; w != nil {
		gitTarget = w.git
	}
	oldTail, tail, err := r.tail("tags", "tag_id", t.id, r.targets["tag"][t.id])
	if err != nil {
		return err
	}
	if gitTarget != old || !bytes.Equal(tail, oldTail) {
		tail = format.CutTagSignature(tail)
	}
	tail, git := r.distinct(t.git, tail, func(x []byte) format.GitID {
		return format.GitHash("tag", format.TagBytes(gitTarget, target.Kind, x))
	})
	if git == t.git && bytes.Equal(tail, oldTail) {
		return nil
	}
	w := &rewrite{object: t.id, kind: "tag", git: git}
	if !bytes.Equal(tail, oldTail) {
		w.tail = tail
	}
	was := target
	was.Tail = oldTail
	kept, err := keptProof(r.ctx, r.s.db.Read, r.j.pool, t.id)
	if err != nil {
		return err
	}
	if kept == nil {
		if kept, err = was.Seal(r.key); err != nil {
			return err
		}
	}
	next := target
	next.Tail = tail
	proof, err := was.Erase(r.key, kept, &next)
	if err != nil {
		return err
	}
	w.prove(kept, proof)
	r.ids.replace(t.git, git)
	return r.add(w)
}

// round searches what is new and rewrites what is affected and has no row. It
// gives the number of new rows.
func (s *Store) round(ctx context.Context, j *job) (int, error) {
	start := now() - scanSlack
	// Read before the search: all that gets a row here has been searched, or a
	// row would stay that keeps the old value. Tags first, so that each has its
	// changeset.
	tags, err := poolTags(ctx, s.db.Read, j.pool)
	if err != nil {
		return 0, err
	}
	g, err := s.graph(ctx, j.pool)
	if err != nil {
		return 0, err
	}
	j.seen = map[format.ID]bool{}
	if err := s.search(ctx, j, j.p.Since); err != nil {
		return 0, err
	}
	fault.Point("removal.searched")
	targets, err := s.replacements(ctx, j)
	if err != nil {
		return 0, err
	}
	r, err := s.newRewriter(ctx, j, targets, g, tags)
	if err != nil {
		return 0, err
	}
	if err := r.commits(); err != nil {
		return 0, err
	}
	for id := range r.tagged {
		if err := r.tag(r.tags[id]); err != nil {
			return 0, fmt.Errorf("tag %s: %w", id, err)
		}
	}
	if err := r.flush(); err != nil {
		return 0, err
	}
	j.p.Since = start
	return r.made, s.savePosition(ctx, j)
}

// rounds repeats round until it finds little, at most three times. It gives
// what the last one found.
func (s *Store) rounds(ctx context.Context, j *job) (found int, err error) {
	for range maxRounds {
		if found, err = s.round(ctx, j); err != nil || found < fewNew {
			break
		}
	}
	return found, err
}

// RemovalRewrite is the phase rewrite.
func (s *Store) RemovalRewrite(ctx context.Context, id format.RowID) error {
	j, err := s.loadJob(ctx, id)
	if err != nil || j.state != "running" || j.phase != "rewrite" {
		return err
	}
	if _, err := s.rounds(ctx, j); err != nil {
		return err
	}
	return s.setPhase(ctx, id, "rewrite", "copies")
}

func (s *Store) setPhase(ctx context.Context, id format.RowID, from, to string) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE removals SET phase=$1, last_error=NULL
			WHERE removal_id=$2 AND phase=$3 AND state='running'`, to, id[:], from)
		return err
	})
}

// RemovalHold is the phase hold: what the job cannot keep up with is refused
// until the switch.
func (s *Store) RemovalHold(ctx context.Context, id format.RowID) error {
	j, err := s.loadJob(ctx, id)
	if err != nil || j.state != "running" || j.phase != "copies" && j.phase != "hold" {
		return err
	}
	found, err := s.rounds(ctx, j)
	if err != nil || j.phase == "hold" || found < fewNew {
		return err
	}
	if err := s.hold(ctx, j); err != nil {
		return err
	}
	_, err = s.round(ctx, j)
	return err
}

func (s *Store) hold(ctx context.Context, j *job) error {
	// Open creates end while the pool is held; later ones see the phase.
	err := s.removalTx(ctx, func(tx *sql.Tx) error {
		if err := s.holdPool(ctx, tx, j.pool); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE removals SET phase='hold' WHERE removal_id=$1 AND state='running'`, j.id[:])
		return err
	})
	if err == nil {
		j.phase = "hold"
	}
	return err
}

// heldForRewrite refuses, in the phase hold, a new changeset that the switch
// would have to wait for: one on a parent that is being rewritten, one that
// holds a literal which nothing else keeps out, or one with the header
// x-duplicate, which is how somebody would take the next new git id. Also for
// a new annotated tag, whose parents are what it points to.
func heldForRewrite(ctx context.Context, tx *sql.Tx, pool format.RowID, parents []format.ID, tail []byte,
	changes []format.Change, x searched) error {
	var id, stored []byte
	var started int64
	err := tx.QueryRowContext(ctx, `SELECT removal_id, started_at, request FROM removals
		WHERE pool_id=$1 AND state='running' AND phase='hold'`, pool[:]).Scan(&id, &started, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	again := fmt.Errorf("%w: a removal is rewriting the parent: try again", db.ErrUnavailable)
	held := x.held
	if !bytes.Equal(id, x.running) {
		req, err := parseRequest(stored)
		if err != nil {
			return err
		}
		held = holdsText(req.needles(), tail, changes) || newVersion(req, changes)
	}
	if held || !bytes.Equal(format.DropHeader(tail, "x-duplicate"), tail) {
		return again
	}
	for _, p := range parents {
		// The parent, and behind it all that is newer than the start: such a one
		// may have no row yet and still build on one that has.
		var one int
		err := tx.QueryRowContext(ctx, `WITH RECURSIVE up(id) AS (
				SELECT changeset_id FROM changesets WHERE pool_id=$1 AND changeset_id=$2
				UNION SELECT p.parent_id FROM up
					JOIN changesets c ON c.pool_id=$1 AND c.changeset_id=up.id AND c.created_at>=$3
					JOIN changeset_parents p ON p.pool_id=c.pool_id AND p.changeset_id=c.changeset_id)
			SELECT 1 FROM (SELECT id FROM up UNION ALL SELECT $2) u
			JOIN removal_rewrites x ON x.removal_id=$4 AND x.object_id=u.id LIMIT 1`,
			pool[:], p[:], started-scanSlack, id).Scan(&one)
		if err == nil {
			return again
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

// holdsText says whether the message or a path that stays has one of the needles.
func holdsText(ns needles, tail []byte, changes []format.Change) bool {
	m := ns.matcher()
	return m.find(tail) >= 0 || slices.ContainsFunc(changes, func(c format.Change) bool {
		return c.Mode != format.ModeDeleted && m.find(c.Path) >= 0
	})
}
