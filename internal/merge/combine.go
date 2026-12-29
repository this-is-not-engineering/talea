package merge

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// combine: docs/design/merging.md, "One function: combine". Step 2 builds
// rebase.

// How is a way to combine.
type How string

// Rebase puts each changeset of the chain on the new base.
const Rebase How = "rebase"

// Options is what a call of combine brings besides its changesets.
type Options struct {
	Caller      *access.Caller     // for the paths that its token allows
	Key         ed25519.PrivateKey // signs the new commits
	Name, Email string             // of the caller's account, for the committer line
	Time        int64              // of the call, in whole seconds
	Message     string             // a rebase keeps each message
	Into        string             // the branch; "" or 12 digits of a git id if onto is an id
	Resolve     []Resolve          // for the lowest changeset of the range
}

// Plan is what combine computed. Nothing of it is stored.
type Plan struct {
	New     []NewChangeset // in order; the last one is the head
	Mapping []store.Pair   // from, to; several from-ids may share one to-id
	Merged  []MergedFile   // contents were merged there

	charge int64 // of the text that resolve brought, for upload_bytes_per_day
}

// Head is what the range became on onto: onto itself if nothing of it is left.
func (p *Plan) Head(onto format.ID) format.ID {
	if n := len(p.Mapping); n > 0 {
		return p.Mapping[n-1].To
	}
	return onto
}

// NewChangeset is a changeset of a plan.
type NewChangeset struct {
	ID       format.ID
	Body     format.Changeset // parents, signed commit bytes, changes
	From     []format.ID      // its sources; each one becomes a row in rewrites
	Resolved int              // for rewrites.resolved_files
	Contents [][]byte         // new contents that the store must write
	objects  []*object        // the LFS objects of its new pointers

	root *format.Node
}

// MergedFile is a file of a new changeset whose content the server merged.
type MergedFile struct {
	Changeset format.ID
	Path      []byte
}

// MarshalJSON gives the path in the form of the API. A zero changeset is left
// out: a dry run of land does not know it.
func (f MergedFile) MarshalJSON() ([]byte, error) {
	out := map[string]any{"path": read.PathOut(f.Path)}
	if f.Changeset != (format.ID{}) {
		out["changeset_id"] = f.Changeset
	}
	return json.Marshal(out)
}

// The limits of one call (merging.md, "Merging the text of one file").
var maxMergedFiles = 2000 // a variable only for the tests

const (
	maxMergeFile   = 8 << 20
	maxMergedBytes = 64 << 20 // merged text and hunks together
	processesEach  = 4
)

// combiner is one run of combine.
type combiner struct {
	s    *store.Store
	repo *store.Repo
	pool format.RowID
	o    Options
	plan *Plan

	nodes    map[format.ID]*format.Node // trees that no row may hold
	contents map[format.ID][]byte       // merged and sent bytes, likewise
	objects  map[format.ID]*object      // by the pointer of a resolved large file
	dir      string                     // for git merge-file; "": not made yet
	files    int                        // texts merged
	kept     int                        // bytes of merged text and hunks
	partial  bool                       // work of source is left out or resolved
}

// link is one changeset of the chain.
type link struct {
	at *store.Readable
	h  *store.Header
}

// combine computes new changesets. It reads rows and contents and writes
// nothing. repo is the repository of the call, and it may show source, since and
// onto. A zero since means the chain down to what onto has. On a conflict it
// returns both: the plan then holds the finished changesets below the conflict.
func combine(ctx context.Context, s *store.Store, repo, pool format.RowID, how How, source, since, onto format.ID,
	o Options) (*Plan, *Conflict, error) {
	if how != Rebase {
		return nil, nil, badField("how", "how", "how is rebase")
	}
	r, err := s.RepoByID(ctx, repo)
	if err != nil {
		return nil, nil, err
	}
	at, err := s.Resolve(ctx, r, source.String())
	if err != nil {
		return nil, nil, revisionError(err, "source", "")
	}
	tip, err := s.Resolve(ctx, r, onto.String())
	if err != nil {
		return nil, nil, revisionError(err, "onto", "")
	}
	x := &combiner{s: s, repo: r, pool: pool, o: o, plan: &Plan{},
		nodes: map[format.ID]*format.Node{}, contents: map[format.ID][]byte{},
		objects: map[format.ID]*object{}}
	defer func() {
		if x.dir != "" {
			os.RemoveAll(x.dir)
		}
	}()

	chain, err := x.chain(ctx, at, since, onto)
	if err != nil {
		return nil, nil, err
	}
	if len(chain) == 0 {
		if len(o.Resolve) > 0 {
			return nil, nil, badField("resolve", "nothing_to_resolve", "onto has source already")
		}
		return x.plan, nil, nil
	}
	// Nothing to rewrite: the ids stay, merges included.
	if p := chain[0].h.Parents; len(o.Resolve) == 0 && len(p) > 0 && p[0].ID == onto {
		for _, l := range chain {
			x.plan.Mapping = append(x.plan.Mapping, store.Pair{From: l.at.ID(), To: l.at.ID()})
		}
		return x.plan, nil, nil
	}
	for _, l := range chain {
		if len(l.h.Parents) > 1 {
			return nil, nil, refuse(format.ErrInvalid, map[string]any{"reason": "chain_has_merge", "changeset_id": l.at.ID()},
				"%s is a merge, and a rebase cannot replay it: use merge or squash", l.at.ID().String()[:12])
		}
	}
	conflict, err := x.replay(ctx, chain, tip)
	if err != nil {
		return nil, nil, err
	}
	if err := x.checkResults(ctx, tip); err != nil {
		return nil, nil, err
	}
	return x.plan, conflict, nil
}

// chain is source and its first parents down to since, lowest first. Without
// since it ends above the first one that onto contains, or that landed on the
// branch as something that onto contains.
func (x *combiner) chain(ctx context.Context, at *store.Readable, since, onto format.ID) ([]link, error) {
	if has, err := x.s.Contains(ctx, x.pool, onto, at.ID()); has || err != nil {
		return nil, err
	}
	ref := x.o.Into
	if ref != "" && !strings.HasPrefix(ref, "refs/") {
		ref = "refs/heads/" + ref
	}
	var out []link
	for {
		if since != (format.ID{}) {
			if at.ID() == since {
				// What since leaves behind is missing from the result.
				has, err := x.there(ctx, since, onto, ref)
				if err != nil {
					return nil, err
				}
				x.partial = x.partial || !has
				break
			}
		} else if there, err := x.there(ctx, at.ID(), onto, ref); err != nil {
			return nil, err
		} else if there {
			break
		}
		h, err := x.s.Header(ctx, at)
		if err != nil {
			return nil, err
		}
		out = append(out, link{at, h})
		if len(h.Parents) == 0 {
			if since != (format.ID{}) {
				return nil, badField("since", "not_in_chain", "since is not on the first-parent chain of source")
			}
			break
		}
		if at, err = x.s.Ancestor(ctx, at, h.Parents[0].ID); err != nil {
			return nil, err
		}
	}
	slices.Reverse(out)
	return out, nil
}

// there tells whether onto has the work of a changeset.
func (x *combiner) there(ctx context.Context, id, onto format.ID, ref string) (bool, error) {
	if has, err := x.s.Contains(ctx, x.pool, onto, id); has || err != nil {
		return has, err
	}
	landed, err := x.s.LandedAs(ctx, x.repo.Access.ID, ref, id)
	if err != nil || landed == (format.ID{}) {
		return false, err
	}
	return x.s.Contains(ctx, x.pool, onto, landed)
}

// replay does the step of each changeset of the chain, on tip.
func (x *combiner) replay(ctx context.Context, chain []link, tip *store.Readable) (*Conflict, error) {
	onto, err := x.s.Header(ctx, tip)
	if err != nil {
		return nil, err
	}
	head, headGit := tip.ID(), onto.Git
	branch, err := x.node(ctx, tip.Tree())
	if err != nil {
		return nil, err
	}
	base := &format.Node{}
	if p := chain[0].h.Parents; len(p) > 0 {
		below, err := x.s.Ancestor(ctx, chain[0].at, p[0].ID)
		if err != nil {
			return nil, err
		}
		if base, err = x.node(ctx, below.Tree()); err != nil {
			return nil, err
		}
	}
	committer := format.Ident{Name: x.o.Name, Email: x.o.Email, Time: x.o.Time}
	for i, l := range chain {
		id := l.at.ID()
		st := &step{base: base, branch: branch, result: map[string]*format.Entry{},
			conflicts: map[string]*conflicted{}, merged: map[string]bool{}}
		if st.change, err = x.node(ctx, l.at.Tree()); err != nil {
			return nil, err
		}
		base = st.change
		if st.files, err = x.s.Changes(ctx, l.at); err != nil {
			return nil, err
		}
		if err := x.merge(ctx, st); err != nil {
			return nil, err
		}
		shape, err := x.structural(ctx, st)
		if err != nil {
			return nil, err
		}
		if i == 0 && len(x.o.Resolve) > 0 {
			if err := x.resolve(ctx, st, tip, shape); err != nil {
				return nil, err
			}
			x.partial = true
			if shape, err = x.structural(ctx, st); err != nil {
				return nil, err
			}
		}
		maps.Copy(st.conflicts, shape)
		if len(st.conflicts) > 0 {
			return x.conflict(ctx, st, l, tip.ID())
		}
		changes := st.changes()
		if len(changes) == 0 && len(st.files) > 0 { // nothing of it is left
			x.plan.Mapping = append(x.plan.Mapping, store.Pair{From: id, To: head})
			if n := len(x.plan.New); n > 0 {
				x.plan.New[n-1].From = append(x.plan.New[n-1].From, id)
			}
			continue
		}
		root, err := x.apply(ctx, branch, changes, st.result)
		if err != nil {
			return nil, err
		}
		tail, err := format.Restamp(l.h.Tail, committer)
		if err != nil {
			return nil, err
		}
		signature, err := access.Sign(x.o.Key, format.CommitBytes(root.GitID(), []format.GitID{headGit}, tail))
		if err != nil {
			return nil, err
		}
		// Once work is left out or resolved, this changeset and all above it may
		// lack it. resolved_files above 0 keeps land from counting them for
		// their sources (merging.md, "Security").
		resolved := 0
		if x.partial {
			resolved = max(1, len(x.o.Resolve))
		}
		n := NewChangeset{From: []format.ID{id}, Resolved: resolved, root: root, Body: format.Changeset{
			Parents: []format.ID{head}, Tail: format.AppendHeader(tail, "gpgsig", signature),
			GitTree: root.GitTree(), Changes: changes}}
		if n.ID, err = x.s.SealedID(ctx, x.pool, &n.Body); err != nil {
			return nil, err
		}
		for _, c := range changes {
			if o := x.objects[c.Blob]; o != nil && c.Mode != format.ModeDeleted {
				n.objects = append(n.objects, o)
			}
			if b := x.contents[c.Blob]; b != nil && c.Mode != format.ModeDeleted && c.Mode != format.ModeSubmodule {
				n.Contents = append(n.Contents, b)
			}
			if st.merged[string(c.Path)] {
				x.plan.Merged = append(x.plan.Merged, MergedFile{n.ID, c.Path})
			}
		}
		x.plan.New = append(x.plan.New, n)
		x.plan.Mapping = append(x.plan.Mapping, store.Pair{From: id, To: n.ID})
		headGit = format.GitHash("commit", format.CommitBytes(root.GitID(), []format.GitID{headGit}, n.Body.Tail))
		head, branch = n.ID, root
	}
	return nil, nil
}

// narrow tells whether the token of c names paths.
func narrow(c *access.Caller) bool {
	return slices.ContainsFunc(c.Layers, func(layer []access.ScopeItem) bool {
		return slices.ContainsFunc(layer, func(s access.ScopeItem) bool { return len(s.Paths) > 0 })
	})
}

// allowed refuses the call if its token does not allow write on one of paths.
func (x *combiner) allowed(ctx context.Context, paths [][]byte) error {
	if !narrow(x.o.Caller) || len(paths) == 0 {
		return nil
	}
	refused, err := x.s.Refused(ctx, x.o.Caller, x.repo.Access.ID, paths)
	if err != nil || len(refused) == 0 {
		return err
	}
	var out []string
	for _, p := range refused {
		out = append(out, read.PathOut(p))
	}
	d := map[string]any{"lacks": "token"}
	listPaths(d, out)
	return refuse(access.ErrDenied, d, "the token does not allow write on %s", shown(out[:1]))
}

// checkResults checks each path of a result whose entry differs both from onto
// and from every changeset that it was made from (access.md).
func (x *combiner) checkResults(ctx context.Context, tip *store.Readable) error {
	if !narrow(x.o.Caller) {
		return nil
	}
	onto, err := x.node(ctx, tip.Tree())
	if err != nil {
		return err
	}
	trees := map[format.ID]*format.Node{}
	var paths [][]byte
	for _, n := range x.plan.New {
		roots := []*format.Node{onto}
		for _, id := range n.From {
			if trees[id] == nil {
				from, err := x.s.Resolve(ctx, x.repo, id.String())
				if err != nil {
					return err
				}
				if trees[id], err = x.node(ctx, from.Tree()); err != nil {
					return err
				}
			}
			roots = append(roots, trees[id])
		}
	changes:
		for _, c := range n.Body.Changes {
			now, err := x.file(ctx, n.root, c.Path)
			if err != nil {
				return err
			}
			for _, root := range roots {
				e, err := x.file(ctx, root, c.Path)
				if err != nil {
					return err
				}
				if same(now, e) {
					continue changes
				}
			}
			paths = append(paths, c.Path)
		}
	}
	return x.allowed(ctx, paths)
}

// node reads a directory, from memory or from the store. Do not change it.
func (x *combiner) node(ctx context.Context, id format.ID) (*format.Node, error) {
	if n := x.nodes[id]; n != nil {
		return n, nil
	}
	n, err := x.s.ReadTrees(ctx, x.pool, []format.ID{id})
	if err != nil {
		return nil, err
	}
	return n[0], nil
}

// child is the entry of a name in a directory; nil: none.
func child(n *format.Node, name []byte) *format.Entry {
	i, ok := slices.BinarySearchFunc(n.Entries, name, func(e format.Entry, name []byte) int { return bytes.Compare(e.Name, name) })
	if !ok {
		return nil
	}
	return &n.Entries[i]
}

// lookup is what a tree holds at a path, a directory too; nil: nothing.
func (x *combiner) lookup(ctx context.Context, n *format.Node, path []byte) (*format.Entry, error) {
	for {
		name, rest, deeper := bytes.Cut(path, []byte{'/'})
		e := child(n, name)
		if e == nil || !deeper {
			return e, nil
		}
		if e.Mode < format.ModeDir {
			return nil, nil
		}
		var err error
		if n, err = x.node(ctx, e.ID); err != nil {
			return nil, err
		}
		path = rest
	}
}

// file is the entry of merging.md: mode and content, or nothing. A directory is
// nothing.
func (x *combiner) file(ctx context.Context, n *format.Node, path []byte) (*format.Entry, error) {
	e, err := x.lookup(ctx, n, path)
	if e != nil && e.Mode >= format.ModeDir {
		e = nil
	}
	return e, err
}

// below calls visit for each file below a directory, until it says stop.
func (x *combiner) below(ctx context.Context, dir format.ID, prefix string, visit func(path string, e *format.Entry) (stop bool)) (bool, error) {
	n, err := x.node(ctx, dir)
	if err != nil {
		return false, err
	}
	for i := range n.Entries {
		e := &n.Entries[i]
		p := prefix + "/" + string(e.Name)
		if e.Mode >= format.ModeDir {
			if stop, err := x.below(ctx, e.ID, p, visit); stop || err != nil {
				return stop, err
			}
		} else if visit(p, e) {
			return true, nil
		}
	}
	return false, nil
}

// same tells whether two entries are equal.
func same(a, b *format.Entry) bool {
	switch {
	case a == nil || b == nil:
		return a == b
	case a.Mode != b.Mode:
		return false
	case a.Mode == format.ModeSubmodule:
		return a.Git == b.Git
	}
	return a.ID == b.ID
}

func regular(e *format.Entry) bool {
	return e != nil && (e.Mode == format.ModeFile || e.Mode == format.ModeExecutable)
}

// apply gives the root of the new tree and keeps its new directories.
func (x *combiner) apply(ctx context.Context, root *format.Node, changes []format.Change, result map[string]*format.Entry) (*format.Node, error) {
	blobs := map[format.ID]format.Blob{}
	for _, e := range result {
		if e != nil && e.Mode != format.ModeSubmodule {
			blobs[e.ID] = format.Blob{Git: e.Git, Size: e.Size}
		}
	}
	root, written, err := format.Apply(root, changes, func(id format.ID) (*format.Node, error) { return x.node(ctx, id) },
		func(id format.ID) (format.Blob, error) {
			b, ok := blobs[id]
			if !ok {
				return b, errors.New("merge: a change without its content")
			}
			return b, nil
		})
	if err != nil {
		return nil, fmt.Errorf("combined tree: %w", err)
	}
	for _, n := range written {
		x.nodes[n.ID()] = n
	}
	return root, nil
}

// changes is the result of a step as the changes against the branch side.
func (st *step) changes() []format.Change {
	var out []format.Change
	for _, p := range slices.Sorted(maps.Keys(st.result)) {
		c := format.Change{Path: []byte(p)}
		switch e := st.result[p]; {
		case e == nil:
		case e.Mode == format.ModeSubmodule:
			c.Mode, c.Link = e.Mode, e.Git
		default:
			c.Mode, c.Blob = e.Mode, e.ID
		}
		out = append(out, c)
	}
	return out
}
