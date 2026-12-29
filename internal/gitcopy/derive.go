package gitcopy

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// The git objects of what the rows hold (servers.md, "Opening the git copy",
// step 3).

// packCommits is how many commits one pack takes at most. A test sets it lower.
var packCommits = 10_000

// info is the repository as the rows have it now.
func (c *Copies) info(ctx context.Context, repo format.RowID) (out *store.Repo, err error) {
	err = c.DB.Retry(ctx, func() error {
		tx, err := c.DB.Read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		out, err = store.FindRepo(ctx, tx, repo.String())
		return err
	})
	return out, err
}

func (c *Copies) pool(ctx context.Context, repo format.RowID) (format.RowID, error) {
	r, err := c.info(ctx, repo)
	if err != nil {
		return format.RowID{}, err
	}
	return r.Pool, nil
}

// gitIDOf is the git id of a changeset or of an annotated tag.
func (c *Copies) gitIDOf(ctx context.Context, pool format.RowID, id format.ID) (format.GitID, error) {
	commit, err := c.Store.GitCommit(ctx, pool, id)
	if err == nil {
		return commit.Git, nil
	}
	tag, tagErr := c.Store.GitTag(ctx, pool, id)
	if tagErr != nil {
		return format.GitID{}, err
	}
	return tag.Git, nil
}

// present asks the copy which of these objects it has. A commit that it has
// came in one pack with all that it needs.
func present(ctx context.Context, dir string, ids []format.GitID) (map[format.GitID]bool, error) {
	var in strings.Builder
	for _, id := range ids {
		in.WriteString(id.String() + "\n")
	}
	var out bytes.Buffer
	err := Run(ctx, Command{GitDir: dir, Args: []string{"cat-file", "--batch-check=%(objectname) %(objecttype)"},
		Stdin: strings.NewReader(in.String()), Stdout: &out})
	if err != nil {
		return nil, err
	}
	have := map[format.GitID]bool{}
	for i, line := range slices.Collect(strings.Lines(out.String())) {
		if i < len(ids) && !strings.HasSuffix(line, " missing\n") {
			have[ids[i]] = true
		}
	}
	return have, nil
}

type tagOf struct {
	id format.ID
	*store.GitTag
}

// deriver is one run of derive.
type deriver struct {
	c          *Copies
	ctx        context.Context
	repo, pool format.RowID
	commits    map[format.ID]*store.GitCommit // rows read
	done       map[format.GitID]bool          // trees and blobs written
	add        Add                            // of the pack that is being written
}

// derive writes into the copy at dir what it lacks of the objects that the
// rows know under these git ids, and what they need. The caller knows that the
// repository may show them. fresh: the copy has nothing, so it is not asked.
func (c *Copies) derive(ctx context.Context, repo, pool format.RowID, dir string, ids []format.GitID, fresh bool) error {
	have := map[format.GitID]bool{}
	if !fresh {
		var err error
		if have, err = present(ctx, dir, ids); err != nil {
			return err
		}
	}
	d := &deriver{c: c, ctx: ctx, repo: repo, pool: pool, commits: map[format.ID]*store.GitCommit{}, done: map[format.GitID]bool{}}
	var roots []format.ID
	var tags []tagOf
	var others []func() error // files and directories that were asked for
	for _, git := range ids {
		if have[git] {
			continue
		}
		kind, id, err := c.Store.GitObject(ctx, pool, git)
		if err != nil {
			return err
		}
		switch kind {
		case "commit":
			roots = append(roots, id)
		case "tag":
			for {
				tag, err := c.Store.GitTag(ctx, pool, id)
				if err != nil {
					return err
				}
				tags = append(tags, tagOf{id, tag})
				if id = tag.Target; tag.Kind == format.TargetChangeset {
					break
				}
			}
			roots = append(roots, id)
		case "tree":
			others = append(others, func() error { return d.tree(id, git, nil) })
		case "blob":
			others = append(others, func() error { return d.blob(id, git) })
		}
	}
	order, err := d.missing(dir, roots, fresh)
	if err != nil {
		return err
	}
	for {
		batch := order[:min(packCommits, len(order))]
		order = order[len(batch):]
		last := len(order) == 0
		if err := WritePack(ctx, dir, func(add Add) error {
			d.add = add
			for _, commit := range batch {
				if err := d.commit(commit); err != nil {
					return err
				}
			}
			if !last {
				return nil
			}
			for _, tag := range tags {
				if err := d.tag(tag); err != nil {
					return err
				}
			}
			for _, write := range others {
				if err := write(); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("write the objects of %s: %w", repo, err)
		}
		if last {
			return nil
		}
	}
}

func (d *deriver) row(id format.ID) (*store.GitCommit, error) {
	if c := d.commits[id]; c != nil {
		return c, nil
	}
	c, err := d.c.Store.GitCommit(d.ctx, d.pool, id)
	if err == nil {
		d.commits[id] = c
	}
	return c, err
}

// missing walks the parents in the rows down to commits that the copy has. It
// gives the others, each after its parents.
//
// shortcut: one git process for each step of the walk, so as many as a branch
// has new commits. One cat-file that stays open when long branches are common.
func (d *deriver) missing(dir string, roots []format.ID, fresh bool) ([]*store.GitCommit, error) {
	lacks := map[format.ID]bool{}
	seen := map[format.ID]bool{}
	for level := roots; len(level) > 0; {
		var rows []*store.GitCommit
		var ids []format.GitID
		for _, id := range level {
			if seen[id] {
				continue
			}
			seen[id] = true
			row, err := d.row(id)
			if err != nil {
				return nil, err
			}
			rows, ids = append(rows, row), append(ids, row.Git)
		}
		have := map[format.GitID]bool{}
		if !fresh && len(ids) > 0 {
			var err error
			if have, err = present(d.ctx, dir, ids); err != nil {
				return nil, err
			}
		}
		level = nil
		for _, row := range rows {
			if have[row.Git] {
				continue
			}
			lacks[row.ID] = true
			for _, p := range row.Parents {
				level = append(level, p.ID)
			}
		}
	}
	// Parents first, without recursion: a history can be very long.
	var order []*store.GitCommit
	placed := map[format.ID]bool{}
	stack := slices.Clone(roots)
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		if !lacks[id] || placed[id] {
			stack = stack[:len(stack)-1]
			continue
		}
		row := d.commits[id]
		ready := true
		for _, p := range row.Parents {
			if lacks[p.ID] && !placed[p.ID] {
				stack, ready = append(stack, p.ID), false
			}
		}
		if ready {
			stack = stack[:len(stack)-1]
			placed[id] = true
			order = append(order, row)
		}
	}
	return order, nil
}

// put adds an object and makes sure that the rows gave the bytes of its id.
func (d *deriver) put(kind string, want format.GitID, body []byte) error {
	got, err := d.add(kind, int64(len(body)), bytes.NewReader(body))
	if err == nil && got != want {
		err = fmt.Errorf("%w: the %s %s is derived as %s", format.ErrDamaged, kind, want, got)
	}
	return err
}

func (d *deriver) commit(c *store.GitCommit) error {
	parents := make([]format.GitID, len(c.Parents))
	for i, p := range c.Parents {
		parents[i] = p.Git
	}
	// What the first parent has at the same path is in the copy already.
	var base *format.Node
	var had format.GitID
	if len(c.Parents) > 0 {
		parent, err := d.row(c.Parents[0].ID)
		if err != nil {
			return err
		}
		if base, err = d.node(parent.Tree); err != nil {
			return err
		}
		had = parent.GitTree
	}
	if c.GitTree != had {
		if err := d.tree(c.Tree, c.GitTree, base); err != nil {
			return err
		}
	}
	tail, err := d.c.Store.ReadTail(d.ctx, d.repo, d.pool, c.ID)
	if err != nil {
		return err
	}
	return d.put("commit", c.Git, format.CommitBytes(c.GitTree, parents, tail))
}

func (d *deriver) node(id format.ID) (*format.Node, error) {
	nodes, err := d.c.Store.ReadTrees(d.ctx, d.pool, []format.ID{id})
	if err != nil {
		return nil, err
	}
	return nodes[0], nil
}

// tree writes the directory and what it holds that base does not. base is the
// directory at the same path in the first parent, or nil.
func (d *deriver) tree(id format.ID, git format.GitID, base *format.Node) error {
	if d.done[git] {
		return nil
	}
	n, err := d.node(id)
	if err != nil {
		return err
	}
	for _, e := range n.Entries {
		var old *format.Entry
		if base != nil {
			if i, found := slices.BinarySearchFunc(base.Entries, e.Name, func(o format.Entry, name []byte) int {
				return bytes.Compare(o.Name, name)
			}); found {
				old = &base.Entries[i]
			}
		}
		switch {
		case e.Mode == format.ModeSubmodule || old != nil && old.Git == e.Git && old.Mode != format.ModeSubmodule:
		case e.Mode < format.ModeDir:
			err = d.blob(e.ID, e.Git)
		default:
			var before *format.Node
			if old != nil && old.Mode >= format.ModeDir {
				if before, err = d.node(old.ID); err != nil {
					return err
				}
			}
			err = d.tree(e.ID, e.Git, before)
		}
		if err != nil {
			return err
		}
	}
	body := n.StandardTree()
	if format.GitHash("tree", body) != git {
		if body, err = d.c.Store.GitTreeBytes(d.ctx, d.pool, git); err != nil {
			return err
		}
		if err := d.hollow(n, body); err != nil {
			return err
		}
	}
	if err := d.put("tree", git, body); err != nil {
		return err
	}
	d.done[git] = true
	return nil
}

// hollow writes the directories without a file at any depth that a received tree
// names. They are no entries of n; git_trees has their bytes.
func (d *deriver) hollow(n *format.Node, received []byte) error {
	entries, err := format.ParseTree(received)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Mode != format.ModeDir || d.done[e.Git] {
			continue
		}
		if _, found := slices.BinarySearchFunc(n.Entries, e.Name, func(o format.Entry, name []byte) int {
			return bytes.Compare(o.Name, name)
		}); found {
			continue
		}
		var body []byte
		if e.Git != format.GitHash("tree", nil) {
			if body, err = d.c.Store.GitTreeBytes(d.ctx, d.pool, e.Git); err != nil {
				return err
			}
		}
		if err := d.hollow(&format.Node{}, body); err != nil {
			return err
		}
		if err := d.put("tree", e.Git, body); err != nil {
			return err
		}
		d.done[e.Git] = true
	}
	return nil
}

func (d *deriver) blob(id format.ID, git format.GitID) error {
	if d.done[git] {
		return nil
	}
	r, size, err := d.c.Store.OpenContent(d.ctx, d.repo, d.pool, id)
	if err != nil {
		return err
	}
	defer r.Close()
	got, err := d.add("blob", size, r)
	if err == nil && got != git {
		err = fmt.Errorf("%w: the blob %s is read as %s", format.ErrDamaged, git, got)
	}
	d.done[git] = err == nil
	return err
}

func (d *deriver) tag(t tagOf) error {
	tail, err := d.c.Store.ReadTag(d.ctx, d.repo, d.pool, t.id)
	if err != nil {
		return err
	}
	return d.put("tag", t.Git, format.TagBytes(t.TargetGit, t.Kind, tail))
}
