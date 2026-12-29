package read

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// The commit graph (reading.md, "The graph"): ids, times and parents of a pool,
// and the questions about ancestry. It holds no right: a walk starts at a
// Readable and so meets only what the repository may show.

const (
	graphPerChangeset = 74 // bytes
	graphBatch        = 500
)

var graphLimit = 512 << 20 // a variable only for the tests

// view is the graph at one time. A parent has a smaller index than its child.
// Its slices only ever grow, so a walk needs no lock.
type view struct {
	ids  []format.ID
	time []int64 // committed_at
	off  []int32 // the parents of n are par[off[n]:off[n+1]], first parent first
	par  []int32
	g    *graph
}

func (v view) parents(n int32) []int32 { return v.par[v.off[n]:v.off[n+1]] }

// index is where a changeset stands, if it is in this view.
func (v view) index(id format.ID) (int32, bool) {
	v.g.mu.RLock()
	defer v.g.mu.RUnlock()
	n, ok := v.g.index(id)
	return n, ok && int(n) < len(v.ids)
}

type graph struct {
	pool  format.RowID
	ready chan struct{} // closed when the load ends
	err   error         // of the load
	used  uint64        // guarded by graphs.mu

	mu    sync.RWMutex // guards the three below
	v     view
	byID  []int32 // indexes of the load, sorted by id
	added map[format.ID]int32
}

// graphs holds one graph for each pool. The zero value is ready.
type graphs struct {
	mu    sync.Mutex
	pools map[format.RowID]*graph
	turn  uint64
}

// index is called with g.mu held.
func (g *graph) index(id format.ID) (int32, bool) {
	if n, ok := g.added[id]; ok {
		return n, true
	}
	i, ok := slices.BinarySearchFunc(g.byID, id, func(n int32, id format.ID) int {
		return bytes.Compare(g.v.ids[n][:], id[:])
	})
	if !ok {
		return 0, false
	}
	return g.byID[i], true
}

// append adds rows whose parents are in the graph or earlier in rows. It is
// called with g.mu held.
func (g *graph) append(row store.GraphRow, at func(format.ID) (int32, bool)) (int32, error) {
	n := int32(len(g.v.ids))
	for _, p := range row.Parents {
		i, ok := at(p)
		if !ok {
			return 0, fmt.Errorf("%w: the commit graph lacks a parent", db.ErrUnavailable)
		}
		g.v.par = append(g.v.par, i)
	}
	g.v.ids = append(g.v.ids, row.ID)
	g.v.time = append(g.v.time, row.Time)
	g.v.off = append(g.v.off, int32(len(g.v.par)))
	return n, nil
}

func (g *graph) load(ctx context.Context, s *store.Store) error {
	rows, err := s.GraphRows(ctx, g.pool)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.v.off, g.v.g = []int32{0}, g
	at := make(map[format.ID]int32, len(rows))
	for _, row := range rows {
		n, err := g.append(row, func(id format.ID) (int32, bool) { i, ok := at[id]; return i, ok })
		if err != nil {
			return err
		}
		at[row.ID] = n
	}
	g.byID = make([]int32, len(rows))
	for i := range g.byID {
		g.byID[i] = int32(i)
	}
	slices.SortFunc(g.byID, func(a, b int32) int { return bytes.Compare(g.v.ids[a][:], g.v.ids[b][:]) })
	return nil
}

// get gives the graph of a pool. One goroutine loads it, and it goes on when the
// caller that started it gives up.
func (c *graphs) get(ctx context.Context, s *store.Store, pool format.RowID) (*graph, error) {
	c.mu.Lock()
	g := c.pools[pool]
	if g == nil {
		if c.pools == nil {
			c.pools = map[format.RowID]*graph{}
		}
		g = &graph{pool: pool, ready: make(chan struct{}), added: map[format.ID]int32{}}
		c.pools[pool] = g
		go func(ctx context.Context) {
			g.err = g.load(ctx, s)
			if g.err != nil {
				c.mu.Lock()
				delete(c.pools, pool)
				c.mu.Unlock()
			}
			close(g.ready)
		}(context.WithoutCancel(ctx))
	}
	c.turn++
	g.used = c.turn
	c.mu.Unlock()
	select {
	case <-g.ready:
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: the commit graph is loading, try again", db.ErrUnavailable)
	}
	if g.err == nil {
		c.drop(g)
	}
	return g, g.err
}

// drop forgets the graphs that were used least while all of them are too large.
func (c *graphs) drop(keep *graph) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		total := 0
		var oldest *graph
		for _, g := range c.pools {
			select {
			case <-g.ready:
			default:
				continue
			}
			total += g.size() * graphPerChangeset
			if g != keep && (oldest == nil || g.used < oldest.used) {
				oldest = g
			}
		}
		if total <= graphLimit || oldest == nil {
			return
		}
		delete(c.pools, oldest.pool)
	}
}

func (g *graph) size() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.v.ids)
}

// missing gives the ids that the graph does not have.
func (g *graph) missing(ids []format.ID) (out []format.ID) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, id := range ids {
		if _, ok := g.index(id); !ok {
			out = append(out, id)
		}
	}
	return out
}

// extend reads changesets that were added after the load, with their unknown
// ancestors.
func (g *graph) extend(ctx context.Context, s *store.Store, ids []format.ID) error {
	todo := g.missing(ids)
	seen := map[format.ID]bool{}
	for _, id := range todo {
		seen[id] = true
	}
	var found []store.GraphRow
	for len(todo) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch := todo[:min(len(todo), graphBatch)]
		todo = todo[len(batch):]
		rows, err := s.GraphRowsOf(ctx, g.pool, batch)
		if err != nil {
			return err
		}
		if len(rows) < len(batch) {
			return fmt.Errorf("%w: no such revision", access.ErrNotFound)
		}
		var parents []format.ID
		for _, row := range rows {
			found = append(found, row)
			for _, p := range row.Parents {
				if !seen[p] {
					seen[p] = true
					parents = append(parents, p)
				}
			}
		}
		todo = append(todo, g.missing(parents)...)
	}
	if len(found) == 0 {
		return nil
	}
	slices.SortFunc(found, func(a, b store.GraphRow) int { return cmp.Compare(a.Generation, b.Generation) })
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, row := range found {
		if _, ok := g.index(row.ID); ok {
			continue // another call was faster
		}
		n, err := g.append(row, g.index)
		if err != nil {
			return err
		}
		g.added[row.ID] = n
	}
	return nil
}

// graphOf gives the graph of the pool of at with these changesets in it, and
// their indexes: at first, then more.
func (r *Reader) graphOf(ctx context.Context, at *store.Readable, more ...format.ID) (view, []int32, error) {
	g, err := r.graphs.get(ctx, r.store, at.Pool())
	if err != nil {
		return view{}, nil, err
	}
	ids := append([]format.ID{at.ID()}, more...)
	if err := g.extend(ctx, r.store, ids); err != nil {
		return view{}, nil, err
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	found := make([]int32, len(ids))
	for i, id := range ids {
		found[i], _ = g.index(id)
	}
	return g.v, found, nil
}

// ancestors marks n and all its ancestors.
func (v view) ancestors(n int32) []bool {
	in := make([]bool, n+1)
	in[n] = true
	for i := n; i >= 0; i-- {
		if in[i] {
			for _, p := range v.parents(i) {
				in[p] = true
			}
		}
	}
	return in
}

// paint walks down from a and b. It gives their merge bases and how many
// changesets only one of the two has.
func (v view) paint(a []int32, b int32) (bases []int32, onlyA, onlyB int) {
	const fromA, fromB, stale = 1, 2, 4 // stale: below a merge base
	top := max(slices.Max(a), b)
	flags := make([]uint8, top+1)
	pending := 0 // marked, not yet visited, not stale
	mark := func(n int32, f uint8) {
		old := flags[n]
		flags[n] |= f
		switch {
		case old == 0 && f&stale == 0:
			pending++
		case old != 0 && old&stale == 0 && f&stale != 0:
			pending--
		}
	}
	for _, n := range a {
		mark(n, fromA)
	}
	mark(b, fromB)
	for n := top; n >= 0 && pending > 0; n-- {
		f := flags[n]
		if f == 0 {
			continue
		}
		if f&stale == 0 {
			pending--
			switch f {
			case fromA:
				onlyA++
			case fromB:
				onlyB++
			default:
				bases = append(bases, n)
				f |= stale
			}
		}
		for _, p := range v.parents(n) {
			mark(p, f)
		}
	}
	return bases, onlyA, onlyB
}

// bestFirst orders merge bases: the highest generation first, then the smallest
// id.
func (r *Reader) bestFirst(ctx context.Context, pool format.RowID, ids []format.ID) error {
	if len(ids) < 2 {
		return nil
	}
	generation := map[format.ID]int64{}
	for rest := ids; len(rest) > 0; rest = rest[min(len(rest), graphBatch):] {
		rows, err := r.store.GraphRowsOf(ctx, pool, rest[:min(len(rest), graphBatch)])
		if err != nil {
			return err
		}
		for _, row := range rows {
			generation[row.ID] = row.Generation
		}
	}
	slices.SortFunc(ids, func(a, b format.ID) int {
		return cmp.Or(cmp.Compare(generation[b], generation[a]), bytes.Compare(a[:], b[:]))
	})
	return nil
}

// relate gives the merge bases of two changesets of one pool, the best first,
// and the counts of those that only one side has.
func (r *Reader) relate(ctx context.Context, a, b *store.Readable) (bases []format.ID, onlyA, onlyB int, err error) {
	if a.Pool() != b.Pool() {
		return nil, 0, 0, fmt.Errorf("%w: the two revisions are of different pools", format.ErrInvalid)
	}
	v, at, err := r.graphOf(ctx, a, b.ID())
	if err != nil {
		return nil, 0, 0, err
	}
	found, onlyA, onlyB := v.paint(at[:1], at[1])
	bases = []format.ID{}
	for _, n := range found {
		bases = append(bases, v.ids[n])
	}
	return bases, onlyA, onlyB, r.bestFirst(ctx, a.Pool(), bases)
}

// MergeBases gives the merge bases of two changesets of one pool: the highest
// generation first, then the smallest id. None: they have no common history.
func (r *Reader) MergeBases(ctx context.Context, a, b *store.Readable) ([]format.ID, error) {
	bases, _, _, err := r.relate(ctx, a, b)
	return bases, err
}

// Ancestry is the input of ancestry, which is not an MCP tool.
type Ancestry struct {
	Repo string `json:"repo"`
	A    string `json:"a"`
	B    string `json:"b"`
}

// AncestryOutput is the answer of ancestry.
type AncestryOutput struct {
	Relation   string      `json:"relation"` // same, a_in_b, b_in_a, diverged or unrelated
	MergeBases []format.ID `json:"merge_bases"`
	OnlyA      int         `json:"only_a"`
	OnlyB      int         `json:"only_b"`
}

// Text is the answer for a person.
func (o AncestryOutput) Text() string {
	s := fmt.Sprintf("== %s  only a %d  only b %d\n", o.Relation, o.OnlyA, o.OnlyB)
	for _, b := range o.MergeBases {
		s += "== merge base " + b.String() + "\n"
	}
	return s
}

// Ancestry is the operation ancestry.
func (r *Reader) Ancestry(ctx context.Context, c *access.Caller, in Ancestry) (out AncestryOutput, err error) {
	ctx, done := timed(ctx, &err)
	defer done()
	repo, err := r.store.OpenRepo(ctx, c, in.Repo, "read")
	if err != nil {
		return out, err
	}
	if in.A == "" || in.B == "" {
		return out, fmt.Errorf("%w: a and b are required", format.ErrInvalid)
	}
	a, err := r.store.Resolve(ctx, repo, in.A)
	if err != nil {
		return out, err
	}
	b, err := r.store.Resolve(ctx, repo, in.B)
	if err != nil {
		return out, err
	}
	bases, onlyA, onlyB, err := r.relate(ctx, a, b)
	if err != nil {
		return out, err
	}
	out = AncestryOutput{MergeBases: bases, OnlyA: onlyA, OnlyB: onlyB}
	switch {
	case a.ID() == b.ID():
		out.Relation = "same"
	case len(bases) == 0:
		out.Relation = "unrelated"
	case onlyA == 0:
		out.Relation = "a_in_b"
	case onlyB == 0:
		out.Relation = "b_in_a"
	default:
		out.Relation = "diverged"
	}
	return out, nil
}

// heavy lets as many heavy calls run at once in one server as it has
// processors.
var (
	heavy     = make(chan struct{}, runtime.NumCPU())
	heavyWait = 2 * time.Second // a variable only for the tests
)

// takeHeavy is for search, diff, blame and history. The function that it
// returns gives the place back.
func takeHeavy(ctx context.Context) (func(), error) {
	wait := time.NewTimer(heavyWait)
	defer wait.Stop()
	select {
	case heavy <- struct{}{}:
		return func() { <-heavy }, nil
	case <-ctx.Done():
	case <-wait.C:
	}
	return nil, fmt.Errorf("%w: the server is busy, try again in a few seconds", db.ErrUnavailable)
}

// BasesOf gives the merge bases of other and a commit that has all of heads as
// its parents: the lowest generation first, then the smallest id (merging.md,
// "Several merge bases"). All are of one pool. None: no common history.
func (r *Reader) BasesOf(ctx context.Context, heads []*store.Readable, other *store.Readable) ([]format.ID, error) {
	ids := []format.ID{other.ID()}
	for _, h := range heads {
		if h.Pool() != other.Pool() {
			return nil, fmt.Errorf("%w: the two revisions are of different pools", format.ErrInvalid)
		}
		ids = append(ids, h.ID())
	}
	v, at, err := r.graphOf(ctx, other, ids[1:]...)
	if err != nil {
		return nil, err
	}
	found, _, _ := v.paint(at[1:], at[0])
	var bases []format.ID
	for _, n := range found {
		bases = append(bases, v.ids[n])
	}
	generation := map[format.ID]int64{}
	for rest := bases; len(rest) > 0; rest = rest[min(len(rest), graphBatch):] {
		rows, err := r.store.GraphRowsOf(ctx, other.Pool(), rest[:min(len(rest), graphBatch)])
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			generation[row.ID] = row.Generation
		}
	}
	slices.SortFunc(bases, func(a, b format.ID) int {
		return cmp.Or(cmp.Compare(generation[a], generation[b]), bytes.Compare(a[:], b[:]))
	})
	return bases, nil
}
