package read

import (
	"cmp"
	"container/heap"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	historyItemsMCP = 20
	historyItems    = 100
	maxHistory      = 1000
	idShown         = 16 // hex digits of an id in a list for an agent
)

var maxPathRows = 1_000_000 // a variable only for the tests

// pathIndex is the history of one path: the changesets whose entry differs from
// that of their first parent. For a directory these are the changesets with a
// row below it.
type pathIndex struct {
	v       view
	at      *store.Readable
	path    []byte
	dir     bool
	rows    map[int32]format.Change // of the path itself
	changed map[int32]bool
	nearest map[int32]int32
}

// index reads the rows of a path. A row of a changeset that is not in the graph
// is dropped: it cannot be an ancestor.
func (r *Reader) index(ctx context.Context, at *store.Readable, v view, path []byte) (*pathIndex, error) {
	rows, err := r.store.PathRows(ctx, at, path, maxPathRows)
	if err != nil {
		return nil, err
	}
	p := &pathIndex{v: v, at: at, path: path, rows: map[int32]format.Change{},
		changed: map[int32]bool{}, nearest: map[int32]int32{}}
	for _, row := range rows {
		n, ok := v.index(row.Changeset)
		if !ok {
			continue
		}
		p.changed[n] = true
		if string(row.Path) == string(path) {
			p.rows[n] = row.Change
		} else {
			p.dir = true
		}
	}
	return p, nil
}

// near is the changeset that made the entry that n has: n or the first one down
// its first parents with a row. -1: none.
func (p *pathIndex) near(n int32) int32 {
	var passed []int32
	for n >= 0 && !p.changed[n] {
		if found, ok := p.nearest[n]; ok {
			n = found
			break
		}
		passed = append(passed, n)
		if ps := p.v.parents(n); len(ps) > 0 {
			n = ps[0]
		} else {
			n = -1
		}
	}
	for _, m := range passed {
		p.nearest[m] = n
	}
	return n
}

// The entries of directories that histories compared. The next page asks for
// them again.
var entries struct {
	sync.Mutex
	m map[entryKey]format.Entry
}

type entryKey struct {
	pool      format.RowID
	changeset format.ID
	path      string
}

const maxEntries = 100_000

// entry is what the path is at n, which is a result of near. The zero entry:
// absent.
func (r *Reader) entry(ctx context.Context, p *pathIndex, n int32) (format.Entry, error) {
	if n < 0 {
		return format.Entry{}, nil
	}
	if !p.dir {
		row := p.rows[n]
		return format.Entry{Mode: row.Mode, ID: row.Blob, Git: row.Link}, nil
	}
	key := entryKey{p.at.Pool(), p.v.ids[n], string(p.path)}
	entries.Lock()
	e, ok := entries.m[key]
	entries.Unlock()
	if ok {
		return e, nil
	}
	at, err := r.store.Ancestor(ctx, p.at, key.changeset)
	if err != nil {
		return e, err
	}
	e, err = r.store.Lookup(ctx, at, p.path)
	if errors.Is(err, access.ErrNotFound) {
		e, err = format.Entry{}, nil
	}
	if err != nil {
		return e, err
	}
	e = format.Entry{Mode: e.Mode, ID: e.ID, Git: e.Git}
	entries.Lock()
	if len(entries.m) >= maxEntries || entries.m == nil {
		entries.m = map[entryKey]format.Entry{}
	}
	entries.m[key] = e
	entries.Unlock()
	return e, nil
}

func sameEntry(a, b format.Entry) bool { return a.Mode == b.Mode && a.ID == b.ID && a.Git == b.Git }

type queued struct {
	n    int32
	time int64
	seq  int
}

// byTime is the queue of git log: the newest committer time first, and on a tie
// the one that came first.
type byTime []queued

func (q byTime) Len() int { return len(q) }
func (q byTime) Less(i, j int) bool {
	return cmp.Or(cmp.Compare(q[j].time, q[i].time), cmp.Compare(q[i].seq, q[j].seq)) < 0
}
func (q byTime) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *byTime) Push(x any)   { *q = append(*q, x.(queued)) }
func (q *byTime) Pop() any {
	old := *q
	last := old[len(old)-1]
	*q = old[:len(old)-1]
	return last
}

// walk gives the changesets of a history one after the other.
type walk struct {
	r           *Reader
	v           view
	path        *pathIndex // nil: all changesets
	firstParent bool
	excluded    []bool // the ancestors of base
	queue       byTime
	seen        map[int32]bool
}

func (w *walk) push(n int32) {
	if w.path != nil && n >= 0 {
		n = w.path.near(n)
	}
	if n < 0 || w.seen[n] || int(n) < len(w.excluded) && w.excluded[n] {
		return
	}
	w.seen[n] = true
	heap.Push(&w.queue, queued{n, w.v.time[n], len(w.seen)})
}

// next is the next changeset to report; -1: no more. late stops a walk that
// takes too long.
func (w *walk) next(ctx context.Context, late time.Time) (int32, error) {
next:
	for steps := 0; len(w.queue) > 0; steps++ {
		if steps%256 == 255 && (ctx.Err() != nil || clock().After(late)) {
			return -1, fmt.Errorf("%w: the history takes too long, name a deeper path", format.ErrTooLarge)
		}
		n := heap.Pop(&w.queue).(queued).n
		parents := w.v.parents(n)
		if w.firstParent {
			parents = parents[:min(len(parents), 1)]
		}
		// A merge that has the same entry as a parent is not shown, and only
		// that parent is followed. A changeset without a row for the path has
		// the entry of its first parent, so n differs from that one.
		if w.path != nil && len(parents) > 1 {
			own, err := w.r.entry(ctx, w.path, n)
			if err != nil {
				return -1, err
			}
			for _, p := range parents[1:] {
				other, err := w.r.entry(ctx, w.path, w.path.near(p))
				if err != nil {
					return -1, err
				}
				if sameEntry(own, other) {
					w.push(p)
					continue next
				}
			}
		}
		for _, p := range parents {
			w.push(p)
		}
		return n, nil
	}
	return -1, nil
}

// History is the input of history.
type History struct {
	Repo        string `json:"repo"`
	Rev         string `json:"rev,omitempty"`
	Path        string `json:"path,omitempty" jsonschema:"file or directory"`
	Base        string `json:"base,omitempty" jsonschema:"leave out what this revision contains: the commits of a branch or stack"`
	FirstParent bool   `json:"first_parent,omitempty"`
	Limit       int    `json:"limit,omitempty" jsonschema:"default 20"`
	Cursor      string `json:"cursor,omitempty"`
}

// HistoryItem is one changeset of a list. By is the verified account; an import
// has none. A changeset whose text a removal blocks has no author, committer or
// subject.
type HistoryItem struct {
	Commit
	Subject string `json:"subject"`
	By      string `json:"by,omitempty"`
}

// RenamedFrom is where the path of a history came from.
type RenamedFrom struct {
	Path       string `json:"path"`
	Similarity int    `json:"similarity"`
}

// HistoryOutput is the answer of history.
type HistoryOutput struct {
	ChangesetID format.ID     `json:"changeset_id"`
	Ref         string        `json:"ref,omitempty"`
	Items       []HistoryItem `json:"items"`
	RenamedFrom *RenamedFrom  `json:"renamed_from,omitempty"`
	Cursor      string        `json:"cursor,omitempty"`
	head        head
}

// item reads one changeset below at.
func (r *Reader) item(ctx context.Context, at *store.Readable, v view, n int32) (HistoryItem, error) {
	i, err := r.store.Item(ctx, at, v.ids[n])
	if err != nil {
		return HistoryItem{}, err
	}
	h := &store.Header{Git: i.Git, Tail: i.Tail, CommittedAt: i.CommittedAt}
	for _, p := range v.parents(n) {
		h.Parents = append(h.Parents, store.Parent{ID: v.ids[p]})
	}
	out := HistoryItem{By: i.By}
	var message string
	out.Commit, message, _ = commit(v.ids[n], h)
	subject, _, _ := strings.Cut(message, "\n")
	out.Subject = clip(subject, maxSubject)
	return out, nil
}

// line is the item in the text for an agent. The verified account comes before
// the author, which is a claim.
func (i HistoryItem) line() string {
	by := "-"
	if i.By != "" {
		by = show(i.By)
	}
	return fmt.Sprintf("%s  %s  by %s  %s  %s", i.ChangesetID.String()[:idShown], day(i.CommittedAt), by, name(i.Author), show(i.Subject))
}

func day(micro int64) string { return time.UnixMicro(micro).UTC().Format(time.DateOnly) }

// History is the operation history: newest first, with the rules of git log.
func (r *Reader) History(ctx context.Context, c *access.Caller, in History) (out HistoryOutput, err error) {
	late := clock().Add(callTime * 9 / 10)
	ctx, done := timed(ctx, &err)
	defer done()
	repo, err := r.store.OpenRepo(ctx, c, in.Repo, "read")
	if err != nil {
		return out, err
	}
	if in.Limit < 0 || in.Limit > maxHistory {
		return out, fmt.Errorf("%w: limit is 1 to %d", format.ErrInvalid, maxHistory)
	}
	mcp := c.Via == "mcp"
	limit, left := in.Limit, apiBytes
	if mcp {
		left = mcpBytes
	}
	if limit == 0 && mcp {
		limit = historyItemsMCP
	} else if limit == 0 {
		limit = historyItems
	}
	var path []byte
	if in.Path != "" && in.Path != "/" {
		if path, err = readPath(strings.TrimSuffix(in.Path, "/")); err != nil {
			return out, err
		}
	}
	// The position of a cursor: the id of base if there is one, and the number
	// of items sent.
	bound := in
	bound.Rev, bound.Limit, bound.Cursor = "", 0, ""
	var fromCursor, baseID format.ID
	sent := 0
	if in.Cursor != "" {
		var position []byte
		if fromCursor, position, err = decodeCursor(in.Cursor, opHistory, bound); err != nil {
			return out, err
		}
		if in.Base != "" && len(position) >= len(baseID) {
			baseID, position = format.ID(position), position[len(baseID):]
		}
		n, size := binary.Uvarint(position)
		if size <= 0 || size != len(position) || n > 1<<31 {
			return out, fmt.Errorf("%w: the cursor cannot be read", format.ErrInvalid)
		}
		sent = int(n)
	}
	release, err := takeHeavy(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	at, err := r.resolveAt(ctx, repo, in.Rev, in.Cursor != "", fromCursor)
	if err != nil {
		return out, err
	}
	var base []format.ID
	if in.Base != "" {
		b, err := r.resolveAt(ctx, repo, in.Base, in.Cursor != "", baseID)
		if err != nil {
			return out, err
		}
		base = []format.ID{b.ID()}
	}
	out.ChangesetID, out.Items = at.ID(), []HistoryItem{}
	if in.Cursor == "" {
		out.Ref = at.Ref()
	}
	if out.head, err = r.head(ctx, c, repo, at); err != nil {
		return HistoryOutput{}, err
	}
	v, n, err := r.graphOf(ctx, at, base...)
	if err != nil {
		return HistoryOutput{}, err
	}
	w := &walk{r: r, v: v, firstParent: in.FirstParent, seen: map[int32]bool{}}
	if base != nil {
		w.excluded = v.ancestors(n[1])
	}
	if path != nil {
		if w.path, err = r.index(ctx, at, v, path); err != nil {
			return HistoryOutput{}, err
		}
	}
	w.push(n[0])
	last, more := int32(-1), false
	for reported := 0; ; reported++ {
		m, err := w.next(ctx, late)
		if err != nil {
			return HistoryOutput{}, err
		}
		if m < 0 {
			break
		}
		if reported < sent {
			continue
		}
		if len(out.Items) == limit {
			more = true
			break
		}
		item, err := r.item(ctx, at, v, m)
		if err != nil {
			return HistoryOutput{}, err
		}
		size := jsonBytes(item) + 1
		if mcp {
			size = len(item.line()) + 1
		}
		if size > left && len(out.Items) > 0 {
			more = true
			break
		}
		left -= size
		last = m
		out.Items = append(out.Items, item)
	}
	if more {
		var position []byte
		if base != nil {
			position = append(position, base[0][:]...)
		}
		position = binary.AppendUvarint(position, uint64(sent+len(out.Items)))
		out.Cursor = encodeCursor(opHistory, out.ChangesetID, bound, position)
	} else if last >= 0 && w.path != nil && !w.path.dir {
		if out.RenamedFrom, err = r.renamedFrom(ctx, w.path, last); err != nil {
			return HistoryOutput{}, err
		}
	}
	return out, nil
}

// renamedFrom looks for the file that n, the oldest item, turned into the path.
// nil: n did not add the file, or nothing fits.
func (r *Reader) renamedFrom(ctx context.Context, p *pathIndex, n int32) (*RenamedFrom, error) {
	parents := p.v.parents(n)
	if p.rows[n].Mode == format.ModeDeleted || len(parents) == 0 {
		return nil, nil
	}
	before, err := r.entry(ctx, p, p.near(parents[0]))
	if err != nil || before.Mode != format.ModeDeleted {
		return nil, err
	}
	to, err := r.store.Ancestor(ctx, p.at, p.v.ids[n])
	if err != nil {
		return nil, err
	}
	from, err := r.store.Ancestor(ctx, p.at, p.v.ids[parents[0]])
	if err != nil {
		return nil, err
	}
	rows, err := r.store.Changes(ctx, to)
	if err != nil {
		return nil, err
	}
	// Only the deleted files and the path itself take part.
	keep := rows[:0]
	for _, row := range rows {
		if row.Mode == format.ModeDeleted || string(row.Path) == string(p.path) {
			keep = append(keep, row)
		}
	}
	list, err := r.changed(ctx, from, to, keep)
	if err != nil {
		return nil, err
	}
	if list, _, err = r.renames(ctx, to, list); err != nil {
		return nil, err
	}
	for _, c := range list {
		if c.oldPath != nil {
			return &RenamedFrom{Path: PathOut(c.oldPath), Similarity: c.similarity}, nil
		}
	}
	return nil, nil
}

// Text is the answer for an agent.
func (o HistoryOutput) Text() string {
	var b strings.Builder
	o.head.write(&b, o.ChangesetID, o.Ref)
	for _, i := range o.Items {
		b.WriteString(i.line() + "\n")
	}
	if o.RenamedFrom != nil {
		fmt.Fprintf(&b, "== renamed from %s, %d%% the same: ask again with that path and rev set to the parent of the oldest item\n",
			show(o.RenamedFrom.Path), o.RenamedFrom.Similarity)
	}
	switch {
	case o.Cursor != "":
		b.WriteString("== more: cursor " + o.Cursor + "\n")
	case len(o.Items) == 0:
		b.WriteString("== no changesets\n")
	default:
		b.WriteString("== end of results\n")
	}
	return b.String()
}
