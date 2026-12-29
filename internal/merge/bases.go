package merge

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// Several merge bases are merged first, and the result is the base. It exists
// only in memory (merging.md, "Several merge bases").

const maxInnerMerges = 100

// virtual is a merged base. bad are the paths that conflicted in the merges that
// made it: they have no usable content.
type virtual struct {
	tree *format.Node
	bad  map[string]bool
}

// baseOf gives the base of other and a commit that has all of heads as parents;
// nil: no common history.
func (x *combiner) baseOf(ctx context.Context, heads []*store.Readable, other *store.Readable) (*virtual, error) {
	ids, err := x.graph.BasesOf(ctx, heads, other)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	v := &virtual{bad: map[string]bool{}}
	var parents []*store.Readable
	for _, id := range ids {
		next, err := x.s.Ancestor(ctx, other, id)
		if err != nil {
			return nil, err
		}
		tree, err := x.node(ctx, next.Tree())
		if err != nil {
			return nil, err
		}
		if parents == nil {
			v.tree, parents = tree, []*store.Readable{next}
			continue
		}
		if x.inner++; x.inner > maxInnerMerges {
			return nil, refuse(format.ErrInvalid, map[string]any{"reason": "too_many_bases"},
				"source and onto have too many merge bases")
		}
		base, err := x.baseOf(ctx, parents, next)
		if err != nil {
			return nil, err
		}
		if base == nil {
			base = &virtual{tree: &format.Node{}}
		}
		if v, err = x.mergeBases(ctx, base, v, tree); err != nil {
			return nil, err
		}
		parents = append(parents, next)
	}
	return v, nil
}

// mergeBases is one inner merge: a step whose conflicts only mark their paths.
func (x *combiner) mergeBases(ctx context.Context, base, v *virtual, other *format.Node) (*virtual, error) {
	files, err := x.differ(ctx, base.tree, other)
	if err != nil {
		return nil, err
	}
	out := &virtual{bad: maps.Clone(v.bad)} // what has no content stays so
	st := &step{base: base.tree, branch: v.tree, change: other, files: files, bad: base.bad,
		result: map[string]*format.Entry{}, conflicts: map[string]*conflicted{}, merged: map[string]bool{}}
	if err := x.merge(ctx, st); err != nil {
		return nil, err
	}
	shape, err := x.structural(ctx, st)
	if err != nil {
		return nil, err
	}
	maps.Copy(st.conflicts, shape)
	for p := range st.conflicts {
		out.bad[p] = true
		maps.DeleteFunc(st.result, func(f string, _ *format.Entry) bool { return f == p || strings.HasPrefix(f, p+"/") })
	}
	out.tree, err = x.apply(ctx, v.tree, st.changes(), st.result)
	return out, err
}

// under tells whether p or a directory above it is in the set.
func under(set map[string]bool, p string) bool {
	for len(set) > 0 && p != "" {
		if set[p] {
			return true
		}
		p = p[:max(strings.LastIndexByte(p, '/'), 0)]
	}
	return false
}

// withBad adds to the changed paths the files at the paths without a base: the
// two sides must be compared there, whatever the base tree holds.
func (x *combiner) withBad(ctx context.Context, st *step) ([]format.Change, error) {
	if len(st.bad) == 0 {
		return st.files, nil
	}
	all := map[string]bool{}
	for _, f := range st.files {
		all[string(f.Path)] = true
	}
	for p := range st.bad {
		for _, tree := range []*format.Node{st.base, st.branch, st.change} {
			if err := x.filesAt(ctx, tree, p, func(f string, _ *format.Entry) { all[f] = true }); err != nil {
				return nil, err
			}
		}
	}
	var out []format.Change
	for _, p := range slices.Sorted(maps.Keys(all)) {
		out = append(out, format.Change{Path: []byte(p)})
	}
	return out, nil
}
