package read

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"znkr.io/diff"
	"znkr.io/diff/textdiff"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	blameLinesMCP  = 200
	renameSources  = 100
	blameCacheSize = 16 << 20
)

// Blame is the input of blame.
type Blame struct {
	Repo      string `json:"repo"`
	Rev       string `json:"rev,omitempty"`
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	MaxLines  int    `json:"max_lines,omitempty" jsonschema:"default 200"`
}

// BlameRange is a run of lines that one changeset last changed. SourceStart is
// the first of them in the file of that changeset.
type BlameRange struct {
	Start       int       `json:"start"`
	Lines       int       `json:"lines"`
	ChangesetID format.ID `json:"changeset_id"`
	Path        string    `json:"path"`
	SourceStart int       `json:"source_start"`
	Older       bool      `json:"older,omitempty"` // the time ran out: this changeset or one before it
}

// BlameChangeset is what is said of a changeset of a range. Author is a claim.
type BlameChangeset struct {
	Author      string `json:"author"`
	CommittedAt int64  `json:"committed_at"`
	Subject     string `json:"subject"`
}

// BlameOutput is the answer of blame.
type BlameOutput struct {
	ChangesetID format.ID                    `json:"changeset_id"`
	Ref         string                       `json:"ref,omitempty"`
	Path        string                       `json:"path"`
	Ranges      []BlameRange                 `json:"ranges"`
	Changesets  map[format.ID]BlameChangeset `json:"changesets"`
	NextLine    int                          `json:"next_line,omitempty"`
	head        head
}

// blamed is one asked line: where it is in the file of a changeset, and its
// place in the answer.
type blamed struct{ at, out int }

type suspect struct {
	n    int32
	path string
}

type owner struct {
	suspect
	line  int
	older bool
}

type blame struct {
	r       *Reader
	at      *store.Readable
	v       view
	paths   map[string]*pathIndex
	texts   map[format.ID]string
	cached  int
	pending map[suspect][]blamed
	owners  []owner
}

func (b *blame) index(ctx context.Context, name string) (*pathIndex, error) {
	if p := b.paths[name]; p != nil {
		return p, nil
	}
	p, err := b.r.index(ctx, b.at, b.v, []byte(name))
	if err == nil {
		b.paths[name] = p
	}
	return p, err
}

func isFile(c format.Change) bool { return c.Mode >= format.ModeFile && c.Mode <= format.ModeLink }

// text is the content of a row, or ok=false for one that is not compared: above
// 1 MiB or blocked.
func (b *blame) text(ctx context.Context, row format.Change) (_ string, ok bool, err error) {
	if t, ok := b.texts[row.Blob]; ok {
		return t, true, nil
	}
	f, size, err := b.r.store.OpenContent(ctx, b.at.Repo(), b.at.Pool(), row.Blob)
	if errors.Is(err, store.ErrBlocked) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	f.Close()
	if size > maxCompared {
		return "", false, nil
	}
	t, err := b.r.content(ctx, b.at, row.Blob)
	if err != nil {
		return "", false, err
	}
	if b.cached > blameCacheSize {
		clear(b.texts)
		b.cached = 0
	}
	b.texts[row.Blob], b.cached = t, b.cached+len(t)
	return t, true, nil
}

// pass gives the lines that stand in the old text to old, and returns the rest.
func (b *blame) pass(old suspect, oldText, text string, lines []blamed) (rest []blamed) {
	from := map[int]int{}
	for _, e := range textdiff.Edits(oldText, text, comparison(oldText, text)...) {
		if e.Op == diff.Match {
			from[e.LineNoY] = e.LineNoX
		}
	}
	for _, l := range lines {
		if at, ok := from[l.at]; ok {
			b.pending[old] = append(b.pending[old], blamed{at, l.out})
		} else {
			rest = append(rest, l)
		}
	}
	return rest
}

// source looks for the file that n renamed to the file of row: equal content
// first, then the same name without its extension, then by path.
func (b *blame) source(ctx context.Context, s suspect, parent int32, row format.Change, text string) (suspect, string, bool, error) {
	var none suspect
	to, err := b.r.store.Ancestor(ctx, b.at, b.v.ids[s.n])
	if err != nil {
		return none, "", false, err
	}
	from, err := b.r.store.Ancestor(ctx, b.at, b.v.ids[parent])
	if err != nil {
		return none, "", false, err
	}
	rows, err := b.r.store.Changes(ctx, to)
	if err != nil {
		return none, "", false, err
	}
	stem := func(p string) string { return strings.TrimSuffix(path.Base(p), path.Ext(p)) }
	type candidate struct {
		path  string
		entry format.Entry
		rank  int
	}
	var all []candidate
	for _, r := range rows {
		if r.Mode != format.ModeDeleted {
			continue
		}
		e, err := b.r.fileAt(ctx, from, r.Path)
		if err != nil {
			return none, "", false, err
		}
		if e.Mode == 0 || e.Mode == format.ModeSubmodule {
			continue
		}
		c := candidate{path: string(r.Path), entry: e, rank: 2}
		switch {
		case e.ID == row.Blob:
			c.rank = 0
		case stem(c.path) == stem(s.path):
			c.rank = 1
		}
		all = append(all, c)
	}
	slices.SortStableFunc(all, func(a, b candidate) int { return cmp.Compare(a.rank, b.rank) })
	var own []textLine
	best, score := "", 49
	for _, c := range all[:min(len(all), renameSources)] {
		if c.entry.ID == row.Blob {
			best = c.path
			break
		}
		small, large := min(c.entry.Size, uint64(len(text))), max(c.entry.Size, uint64(len(text)))
		if large > maxCompared || small == 0 || small*2 < large {
			continue
		}
		t, ok, err := b.text(ctx, format.Change{Blob: c.entry.ID})
		if err != nil {
			return none, "", false, err
		}
		if !ok {
			continue
		}
		if own == nil {
			own = lineSet(text)
		}
		if n := int(uint64(common(lineSet(t), own)) * 100 / large); n > score {
			best, score = c.path, n
		}
	}
	if best == "" {
		return none, "", false, nil
	}
	p, err := b.index(ctx, best)
	if err != nil {
		return none, "", false, err
	}
	n := p.near(parent)
	if n < 0 || !isFile(p.rows[n]) {
		return none, "", false, nil
	}
	t, ok, err := b.text(ctx, p.rows[n])
	return suspect{n, best}, t, ok, err
}

// step settles the lines of one suspect: they go to the parents, or stay here.
func (b *blame) step(ctx context.Context, s suspect, lines []blamed) error {
	p, err := b.index(ctx, s.path)
	if err != nil {
		return err
	}
	row, parents := p.rows[s.n], b.v.parents(s.n)
	before := make([]suspect, len(parents))
	rows := make([]format.Change, len(parents))
	for i, parent := range parents {
		before[i] = suspect{p.near(parent), s.path}
		if before[i].n >= 0 {
			rows[i] = p.rows[before[i].n]
		}
		// A parent with the same content takes all lines.
		if isFile(rows[i]) && rows[i].Blob == row.Blob {
			b.pending[before[i]] = append(b.pending[before[i]], lines...)
			return nil
		}
	}
	text, ok, err := b.text(ctx, row)
	if err != nil {
		return err
	}
	for i := 0; ok && i < len(parents) && len(lines) > 0; i++ {
		switch {
		case isFile(rows[i]):
			old, compared, err := b.text(ctx, rows[i])
			if err != nil {
				return err
			}
			if compared {
				lines = b.pass(before[i], old, text, lines)
			}
		case len(parents) == 1:
			from, old, found, err := b.source(ctx, s, parents[0], row, text)
			if err != nil {
				return err
			}
			if found {
				lines = b.pass(from, old, text, lines)
			}
		}
	}
	for _, l := range lines {
		b.owners[l.out] = owner{suspect: s, line: l.at}
	}
	return nil
}

// countLines counts as file_read does: a last line needs no line end.
func countLines(s string) int {
	n := strings.Count(s, "\n")
	if s != "" && !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// Blame is the operation blame.
func (r *Reader) Blame(ctx context.Context, c *access.Caller, in Blame) (out BlameOutput, err error) {
	late := clock().Add(callTime * 8 / 10)
	ctx, done := timed(ctx, &err)
	defer done()
	repo, err := r.store.OpenRepo(ctx, c, in.Repo, "read")
	if err != nil {
		return out, err
	}
	if in.StartLine < 0 || in.MaxLines < 0 {
		return out, fmt.Errorf("%w: start_line and max_lines count from 1", format.ErrInvalid)
	}
	name, err := readPath(in.Path)
	if err != nil {
		return out, err
	}
	release, err := takeHeavy(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	at, err := r.store.Resolve(ctx, repo, in.Rev)
	if err != nil {
		return out, err
	}
	e, err := r.store.Lookup(ctx, at, name)
	switch {
	case err != nil:
		return out, err
	case e.Mode == format.ModeSubmodule || e.Mode >= format.ModeDir:
		return out, fmt.Errorf("%w: %s is not a file", format.ErrInvalid, PathOut(name))
	case e.Size > maxCompared:
		return out, fmt.Errorf("%w: blame reads files of at most 1 MiB", format.ErrTooLarge)
	}
	// A blocked file answers as in the other reads, not with lines of one owner.
	f, _, err := r.store.OpenContent(ctx, at.Repo(), at.Pool(), e.ID)
	if err != nil {
		return out, err
	}
	f.Close()
	text, err := r.content(ctx, at, e.ID)
	if err != nil {
		return out, err
	}
	mcp := c.Via == "mcp"
	left, most := apiBytes, in.MaxLines
	if mcp {
		left = mcpBytes
		if most == 0 {
			most = blameLinesMCP
		}
	}
	total := countLines(text)
	first := max(in.StartLine, 1) - 1
	end := total
	if most > 0 && first+most < total {
		end = first + most
	}
	out = BlameOutput{ChangesetID: at.ID(), Ref: at.Ref(), Path: PathOut(name),
		Ranges: []BlameRange{}, Changesets: map[format.ID]BlameChangeset{}}
	if out.head, err = r.head(ctx, c, repo, at); err != nil {
		return BlameOutput{}, err
	}
	if first >= end {
		return out, nil
	}
	v, n, err := r.graphOf(ctx, at)
	if err != nil {
		return BlameOutput{}, err
	}
	b := &blame{r: r, at: at, v: v, paths: map[string]*pathIndex{}, texts: map[format.ID]string{e.ID: text},
		pending: map[suspect][]blamed{}, owners: make([]owner, end-first)}
	p, err := b.index(ctx, string(name))
	if err != nil {
		return BlameOutput{}, err
	}
	start := suspect{p.near(n[0]), string(name)}
	if start.n < 0 || !isFile(p.rows[start.n]) {
		return BlameOutput{}, errors.New("blame: the history of the path does not lead to its entry")
	}
	for i := first; i < end; i++ {
		b.pending[start] = append(b.pending[start], blamed{i, i - first})
	}
	for steps := 0; len(b.pending) > 0; steps++ {
		// The newest changeset first: then all its children have passed their
		// lines to it.
		s := suspect{n: -1}
		for k := range b.pending {
			if k.n > s.n || k.n == s.n && k.path < s.path {
				s = k
			}
		}
		lines := b.pending[s]
		delete(b.pending, s)
		if steps > 0 && clock().After(late) {
			for _, l := range lines {
				b.owners[l.out] = owner{s, l.at, true}
			}
			continue
		}
		if err := b.step(ctx, s, lines); err != nil {
			return BlameOutput{}, err
		}
	}

	for i, o := range b.owners {
		id, from := v.ids[o.n], PathOut([]byte(o.path))
		if k := len(out.Ranges) - 1; k >= 0 {
			g := &out.Ranges[k]
			if g.ChangesetID == id && g.Path == from && g.Older == o.older && g.SourceStart+g.Lines == o.line+1 {
				g.Lines++
				continue
			}
		}
		g := BlameRange{Start: first + i + 1, Lines: 1, ChangesetID: id, Path: from, SourceStart: o.line + 1, Older: o.older}
		out.Ranges = append(out.Ranges, g)
	}
	if end < total {
		out.NextLine = end + 1
	}
	for i, g := range out.Ranges {
		size := jsonBytes(g) + 1
		if mcp {
			size = len(g.Path) + 100
		}
		said, known := out.Changesets[g.ChangesetID]
		if !known {
			m, _ := v.index(g.ChangesetID)
			item, err := r.item(ctx, at, v, m)
			if err != nil {
				return BlameOutput{}, err
			}
			said = BlameChangeset{Author: item.Author, CommittedAt: item.CommittedAt, Subject: item.Subject}
			size += jsonBytes(said)
		}
		if size > left && i > 0 {
			out.Ranges, out.NextLine = out.Ranges[:i], g.Start
			break
		}
		left -= size
		out.Changesets[g.ChangesetID] = said
	}
	return out, nil
}

// Text is the answer for an agent.
func (o BlameOutput) Text() string {
	var b strings.Builder
	o.head.write(&b, o.ChangesetID, o.Ref)
	b.WriteString("== " + show(o.Path) + "\n")
	for _, g := range o.Ranges {
		c := o.Changesets[g.ChangesetID]
		fmt.Fprintf(&b, "%d-%d\t%s  %s  %s  %s", g.Start, g.Start+g.Lines-1, g.ChangesetID.String()[:idShown],
			day(c.CommittedAt), name(c.Author), show(c.Subject))
		if g.Path != o.Path {
			fmt.Fprintf(&b, "  (line %d of %s)", g.SourceStart, show(g.Path))
		}
		if g.Older {
			b.WriteString("  or older")
		}
		b.WriteByte('\n')
	}
	if o.NextLine > 0 {
		fmt.Fprintf(&b, "== more: start_line %d\n", o.NextLine)
	}
	return b.String()
}
