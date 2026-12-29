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
	"regexp"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// combine: docs/design/merging.md, "One function: combine".

// How is a way to combine.
type How string

// The ways of merging.md.
const (
	Rebase How = "rebase" // each changeset of the chain on the new base
	Pick   How = "pick"   // as rebase, and a new change
	Squash How = "squash" // one changeset with one parent
	Merge  How = "merge"  // one changeset with two parents
	Revert How = "revert" // one changeset that undoes a range
)

// Options is what a call of combine brings besides its changesets.
type Options struct {
	Caller      *access.Caller     // for the paths that its token allows
	Key         ed25519.PrivateKey // signs the new commits
	Name, Email string             // of the caller's account, for the committer line
	Time        int64              // of the call, in whole seconds
	Message     string             // for squash, merge and revert; the others keep each message
	From        *store.Repo        // where source is, if not in the repository of the call
	Into        string             // the branch; "" or 12 digits of a git id if onto is an id
	Resolve     []Resolve          // for the lowest changeset of the range
}

// Plan is what combine computed. Nothing of it is stored.
type Plan struct {
	New     []NewChangeset // in order; the last one is the head
	Mapping []store.Pair   // from, to; several from-ids may share one to-id
	Merged  []MergedFile   // contents were merged there
	Note    string         // what the caller should know about a revert
	// Lost are changesets below source whose work a squash does not keep.
	Lost []format.ID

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
	s     *store.Store
	repo  *store.Repo
	from  *store.Repo // of source
	how   How
	graph *read.Reader
	pool  format.RowID
	o     Options
	plan  *Plan

	nodes    map[format.ID]*format.Node // trees that no row may hold
	contents map[format.ID][]byte       // merged and sent bytes, likewise
	objects  map[format.ID]*object      // by the pointer of a resolved large file
	dir      string                     // for git merge-file; "": not made yet
	files    int                        // texts merged
	kept     int                        // bytes of merged text and hunks
	inner    int                        // merges of merge bases
	partial  bool                       // work of source is left out or resolved
}

// link is one changeset of the chain.
type link struct {
	at *store.Readable
	h  *store.Header
}

// unit is one three-way step, and what it becomes.
type unit struct {
	at           link        // a conflict names it; its tail gives the author and message
	from         []format.ID // the changesets that the result stands for
	base, change *format.Node
	bad          map[string]bool // paths without a usable base
	files        []format.Change // what differs between base and change
	since        format.ID       // of the call that goes on after a conflict
	below        format.GitID    // of a revert: the parent of the lowest one
}

// combine computes new changesets. It reads rows and contents and writes
// nothing. repo is the repository of the call, and it may show onto; source and
// since are of o.From. A zero since is the default of how. On a conflict it
// returns both: the plan then holds the finished changesets below the conflict.
func (m *Merger) combine(ctx context.Context, repo, pool format.RowID, how How, source, since, onto format.ID,
	o Options) (*Plan, *Conflict, error) {
	s := m.store
	r, err := s.RepoByID(ctx, repo)
	if err != nil {
		return nil, nil, err
	}
	x := &combiner{s: s, repo: r, from: r, how: how, graph: m.graph, pool: pool, o: o, plan: &Plan{},
		nodes: map[format.ID]*format.Node{}, contents: map[format.ID][]byte{},
		objects: map[format.ID]*object{}}
	if o.From != nil {
		x.from = o.From
	}
	defer func() {
		if x.dir != "" {
			os.RemoveAll(x.dir)
		}
	}()
	at, err := s.Resolve(ctx, x.from, source.String())
	if err != nil {
		return nil, nil, revisionError(err, "source", "")
	}
	tip, err := s.Resolve(ctx, r, onto.String())
	if err != nil {
		return nil, nil, revisionError(err, "onto", "")
	}

	var units []*unit
	switch how {
	case Rebase, Pick:
		units, err = x.replayed(ctx, at, since, onto)
	case Squash, Merge:
		units, err = x.joined(ctx, at, tip)
	case Revert:
		units, err = x.undone(ctx, at, since)
	default:
		err = badField("how", "how", "how is rebase, pick, squash, merge or revert")
	}
	if err != nil {
		return nil, nil, err
	}
	if len(units) == 0 {
		if len(o.Resolve) > 0 {
			return nil, nil, badField("resolve", "nothing_to_resolve", "onto has source already")
		}
		return x.plan, nil, nil
	}
	// Nothing to rewrite: the ids stay, merges included.
	if p := units[0].at.h.Parents; how == Rebase && len(o.Resolve) == 0 && len(p) > 0 && p[0].ID == onto {
		for _, u := range units {
			x.plan.Mapping = append(x.plan.Mapping, store.Pair{From: u.at.at.ID(), To: u.at.at.ID()})
		}
		return x.plan, nil, nil
	}
	if how == Rebase {
		for _, u := range units {
			if l := u.at; len(l.h.Parents) > 1 {
				return nil, nil, refuse(format.ErrInvalid, map[string]any{"reason": "chain_has_merge", "changeset_id": l.at.ID()},
					"%s is a merge, and a rebase cannot replay it: use merge or squash", l.at.ID().String()[:12])
			}
		}
	}
	conflict, err := x.replay(ctx, units, tip)
	if err != nil {
		return nil, nil, err
	}
	if err := x.checkResults(ctx, tip); err != nil {
		return nil, nil, err
	}
	return x.plan, conflict, nil
}

// replayed is one step for each changeset of the chain.
func (x *combiner) replayed(ctx context.Context, at *store.Readable, since, onto format.ID) ([]*unit, error) {
	var chain []link
	var err error
	switch {
	case x.how == Pick && since == (format.ID{}): // only source
		var h *store.Header
		h, err = x.s.Header(ctx, at)
		chain = []link{{at, h}}
	case x.how == Pick:
		chain, err = x.span(ctx, at, since)
	default:
		chain, err = x.chain(ctx, at, since, onto)
	}
	if err != nil || len(chain) == 0 {
		return nil, err
	}
	base := &format.Node{}
	if p := chain[0].h.Parents; len(p) > 0 {
		if base, err = x.tree(ctx, chain[0].at, p[0].ID); err != nil {
			return nil, err
		}
	}
	var out []*unit
	for _, l := range chain {
		u := &unit{at: l, from: []format.ID{l.at.ID()}, base: base}
		if u.change, err = x.node(ctx, l.at.Tree()); err != nil {
			return nil, err
		}
		base = u.change
		if u.files, err = x.s.Changes(ctx, l.at); err != nil {
			return nil, err
		}
		if len(l.h.Parents) > 0 {
			u.since = l.h.Parents[0].ID
		}
		out = append(out, u)
	}
	return out, nil
}

// joined is the one step of squash and merge: from the merge base to source.
func (x *combiner) joined(ctx context.Context, at, tip *store.Readable) ([]*unit, error) {
	if has, err := x.s.Contains(ctx, x.pool, tip.ID(), at.ID()); has || err != nil {
		return nil, err
	}
	h, err := x.s.Header(ctx, at)
	if err != nil {
		return nil, err
	}
	base, err := x.baseOf(ctx, []*store.Readable{tip}, at)
	if err != nil {
		return nil, err
	}
	if base == nil {
		return nil, refuse(format.ErrInvalid, map[string]any{"reason": "unrelated"},
			"source and onto have no common history")
	}
	u := &unit{at: link{at, h}, from: []format.ID{at.ID()}, base: base.tree, bad: base.bad}
	if x.how == Squash {
		chain, err := x.chain(ctx, at, format.ID{}, tip.ID())
		if err != nil {
			return nil, err
		}
		if len(chain) > 0 {
			u.from = nil
			for _, l := range chain {
				u.from = append(u.from, l.at.ID())
			}
		}
	}
	if u.change, err = x.node(ctx, at.Tree()); err != nil {
		return nil, err
	}
	if x.how == Squash {
		if x.plan.Lost, err = x.lost(ctx, u.from, at, u.change); err != nil {
			return nil, err
		}
	}
	u.files, err = x.differ(ctx, u.base, u.change)
	return []*unit{u}, err
}

// lost gives those of ids, but not source itself, that changed a path which the
// tree of source holds otherwise: their land must not answer "already".
func (x *combiner) lost(ctx context.Context, ids []format.ID, source *store.Readable, tree *format.Node) ([]format.ID, error) {
	var out []format.ID
	for _, id := range ids {
		if id == source.ID() {
			continue
		}
		at, err := x.s.Ancestor(ctx, source, id)
		if err != nil {
			return nil, err
		}
		had, err := x.node(ctx, at.Tree())
		if err != nil {
			return nil, err
		}
		files, err := x.s.Changes(ctx, at)
		if err != nil {
			return nil, err
		}
		for _, c := range files {
			a, err := x.lookup(ctx, had, c.Path)
			if err != nil {
				return nil, err
			}
			b, err := x.lookup(ctx, tree, c.Path)
			if err != nil {
				return nil, err
			}
			if !same(a, b) {
				out = append(out, id)
				break
			}
		}
	}
	return out, nil
}

// undone is the one step of revert: from source back to since.
func (x *combiner) undone(ctx context.Context, at *store.Readable, since format.ID) ([]*unit, error) {
	var chain []link
	var err error
	if since == (format.ID{}) {
		var h *store.Header
		h, err = x.s.Header(ctx, at)
		chain = []link{{at, h}}
	} else {
		chain, err = x.span(ctx, at, since)
	}
	if err != nil || len(chain) == 0 {
		return nil, err
	}
	top := chain[len(chain)-1]
	u := &unit{at: top, since: since, change: &format.Node{}}
	for _, l := range chain {
		u.from = append(u.from, l.at.ID())
		if len(l.h.Parents) > 1 {
			x.plan.Note = "a second merge of the same branch brings only its new commits: revert this revert first"
		}
	}
	if u.base, err = x.node(ctx, at.Tree()); err != nil {
		return nil, err
	}
	if p := chain[0].h.Parents; len(p) > 0 {
		u.below = p[0].Git
		if u.change, err = x.tree(ctx, chain[0].at, p[0].ID); err != nil {
			return nil, err
		}
	}
	u.files, err = x.differ(ctx, u.base, u.change)
	return []*unit{u}, err
}

// tree is the root directory of an ancestor of at.
func (x *combiner) tree(ctx context.Context, at *store.Readable, id format.ID) (*format.Node, error) {
	below, err := x.s.Ancestor(ctx, at, id)
	if err != nil {
		return nil, err
	}
	return x.node(ctx, below.Tree())
}

// differ gives the changes from one tree to another.
func (x *combiner) differ(ctx context.Context, old, new *format.Node) ([]format.Change, error) {
	return format.Diff(old, new, func(id format.ID) (*format.Node, error) { return x.node(ctx, id) })
}

// span is the chain from source down to since, which is left out, lowest first.
func (x *combiner) span(ctx context.Context, at *store.Readable, since format.ID) ([]link, error) {
	return x.walk(ctx, at, since, func(format.ID) (bool, error) { return false, nil })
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
	if since == (format.ID{}) {
		return x.walk(ctx, at, since, func(id format.ID) (bool, error) { return x.there(ctx, id, onto, ref) })
	}
	out, err := x.span(ctx, at, since)
	if err != nil {
		return nil, err
	}
	// What since leaves behind is missing from the result.
	has, err := x.there(ctx, since, onto, ref)
	x.partial = x.partial || !has
	return out, err
}

// walk goes down the first parents from at, to since or to the first one that
// there accepts, and gives what is above it, lowest first.
func (x *combiner) walk(ctx context.Context, at *store.Readable, since format.ID, there func(format.ID) (bool, error)) ([]link, error) {
	var out []link
	for at.ID() != since {
		if done, err := there(at.ID()); err != nil {
			return nil, err
		} else if done {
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

// replay does the step of each unit, on tip.
func (x *combiner) replay(ctx context.Context, units []*unit, tip *store.Readable) (*Conflict, error) {
	onto, err := x.s.Header(ctx, tip)
	if err != nil {
		return nil, err
	}
	head, headGit := tip.ID(), onto.Git
	branch, err := x.node(ctx, tip.Tree())
	if err != nil {
		return nil, err
	}
	into := strings.TrimPrefix(x.o.Into, "refs/heads/")
	if into == "" {
		into = onto.Git.String()[:12]
	}
	for i, u := range units {
		st := &step{base: u.base, branch: branch, change: u.change, files: u.files, bad: u.bad,
			result: map[string]*format.Entry{}, conflicts: map[string]*conflicted{}, merged: map[string]bool{}}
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
			c, err := x.conflict(ctx, st, u.at, tip.ID())
			if c != nil {
				c.since = u.since
			}
			return c, err
		}
		changes := st.changes()
		// Nothing of it is left. A merge is made all the same: it records what
		// it brought in.
		if len(changes) == 0 && len(st.files) > 0 && x.how != Merge {
			for _, id := range u.from {
				x.plan.Mapping = append(x.plan.Mapping, store.Pair{From: id, To: head})
			}
			if n := len(x.plan.New); n > 0 {
				x.plan.New[n-1].From = append(x.plan.New[n-1].From, u.from...)
			}
			continue
		}
		root, err := x.apply(ctx, branch, changes, st.result)
		if err != nil {
			return nil, err
		}
		tail, err := x.tail(u, into)
		if err != nil {
			return nil, err
		}
		parents, gits := []format.ID{head}, []format.GitID{headGit}
		if x.how == Merge {
			parents, gits = append(parents, u.at.at.ID()), append(gits, u.at.h.Git)
		}
		signature, err := access.Sign(x.o.Key, format.CommitBytes(root.GitID(), gits, tail))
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
		n := NewChangeset{From: slices.Clone(u.from), Resolved: resolved, root: root, Body: format.Changeset{
			Parents: parents, Tail: format.AppendHeader(tail, "gpgsig", signature),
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
		for _, id := range u.from {
			x.plan.Mapping = append(x.plan.Mapping, store.Pair{From: id, To: n.ID})
		}
		headGit = format.GitHash("commit", format.CommitBytes(root.GitID(), gits, n.Body.Tail))
		head, branch = n.ID, root
	}
	return nil, nil
}

// tail is the git commit of a unit from "author " on, without the signature
// (merging.md, "The commit bytes of a new changeset").
func (x *combiner) tail(u *unit, into string) ([]byte, error) {
	me := format.Ident{Name: x.o.Name, Email: x.o.Email, Time: x.o.Time}
	h := u.at.h
	_, message, _ := bytes.Cut(h.Tail, []byte("\n\n"))
	subject, _, _ := strings.Cut(strings.ToValidUTF8(string(message), "\uFFFD"), "\n")
	text := x.o.Message
	switch x.how {
	case Rebase:
		return format.Restamp(h.Tail, me)
	case Pick:
		tail, err := format.Restamp(h.Tail, me)
		if err != nil {
			return nil, err
		}
		return picked(format.DropHeader(tail, "change-id"), h.Git), nil
	case Squash:
		return format.SquashTail(h.Tail, me, text)
	case Merge:
		if text == "" {
			text = fmt.Sprintf("Merge %s into %s\n\n%s", h.Git.String()[:12], into, clip(subject, 200))
		}
	case Revert:
		if text == "" {
			title := `Revert "` + clip(subject, 200) + `"`
			// git's word for the revert of a revert.
			if of, ok := strings.CutPrefix(subject, `Revert "`); ok && !strings.HasPrefix(of, `Revert "`) {
				title = `Reapply "` + clip(of, 200)
			}
			text = fmt.Sprintf("%s\n\nThis reverts commit %s", title, h.Git)
			switch {
			case len(u.from) > 1:
				text = fmt.Sprintf("%s\n\nThis reverts commits %s..%s", title, u.below, h.Git)
			case len(h.Parents) > 1:
				text += fmt.Sprintf(", reversing changes made to %s", h.Parents[0].Git)
			}
			text += "."
		}
	}
	return format.NewTail(me, me, text)
}

// picked adds git's line of cherry-pick -x: below the trailers if the message
// ends with them, else after an empty line.
func picked(tail []byte, from format.GitID) []byte {
	head, message, _ := bytes.Cut(tail, []byte("\n\n"))
	body := strings.TrimRight(string(message), "\n")
	sep := "\n\n"
	if i := strings.LastIndex(body, "\n\n"); i >= 0 && !slices.ContainsFunc(strings.Split(body[i+2:], "\n"),
		func(line string) bool { return !trailerLine.MatchString(line) }) {
		sep = "\n"
	}
	return fmt.Appendf(slices.Clip(head), "\n\n%s%s(cherry picked from commit %s)\n", body, sep, from)
}

var trailerLine = regexp.MustCompile(`^([A-Za-z0-9-]+: |\(cherry picked from commit )`)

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
		from := n.From
		if x.how == Revert {
			// Old entries are what a revert writes: they are no excuse.
			from = nil
		}
		for _, id := range from {
			if trees[id] == nil {
				from, err := x.s.Resolve(ctx, x.from, id.String())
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
