package read

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"

	"znkr.io/diff"
	"znkr.io/diff/textdiff"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	maxCompared  = 1 << 20 // bytes of one side of a comparison
	fastLines    = 20_000  // both sides together
	maxDiffPaths = 200_000
	maxPairs     = 40_000 // deleted x added, to search renames by content
	maxContext   = 20
)

// comparison is how two texts are compared, in diff and in blame.
func comparison(x, y string) []textdiff.Option {
	options := []textdiff.Option{textdiff.IndentHeuristic()}
	// A protection: without it two files of one-letter lines take 20 s.
	if strings.Count(x, "\n")+strings.Count(y, "\n") > fastLines {
		options = append(options, diff.Fast())
	}
	return options
}

// content reads a content of a readable revision. It has at most maxCompared
// bytes: the caller knows its size.
func (r *Reader) content(ctx context.Context, at *store.Readable, id format.ID) (string, error) {
	f, _, err := r.store.OpenContent(ctx, at.Repo(), at.Pool(), id)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var b strings.Builder
	_, err = io.Copy(&b, io.LimitReader(f, maxCompared))
	return b.String(), err
}

func binaryText(s string) bool { return strings.IndexByte(s[:min(len(s), binaryHead)], 0) >= 0 }

// changedFile is one file of a comparison. An entry with mode 0 is absent.
type changedFile struct {
	path, oldPath []byte // oldPath is set for a rename
	old, new      format.Entry
	similarity    int
}

// fileAt is the entry of a file, link or submodule; else the zero entry. at nil:
// the empty tree.
func (r *Reader) fileAt(ctx context.Context, at *store.Readable, name []byte) (format.Entry, error) {
	if at == nil {
		return format.Entry{}, nil
	}
	e, err := r.store.Lookup(ctx, at, name)
	if errors.Is(err, access.ErrNotFound) || err == nil && e.Mode >= format.ModeDir {
		return format.Entry{}, nil
	}
	return e, err
}

// changed gives the two sides of each changed path.
func (r *Reader) changed(ctx context.Context, from, to *store.Readable, rows []format.Change) ([]changedFile, error) {
	if len(rows) > maxDiffPaths {
		return nil, fmt.Errorf("%w: more than %d files differ, compare two closer revisions", format.ErrTooLarge, maxDiffPaths)
	}
	out := make([]changedFile, 0, len(rows))
	for i, row := range rows {
		if i%256 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		old, err := r.fileAt(ctx, from, row.Path)
		if err != nil {
			return nil, err
		}
		now, err := r.fileAt(ctx, to, row.Path)
		if err != nil {
			return nil, err
		}
		if old.Mode != 0 || now.Mode != 0 {
			out = append(out, changedFile{path: row.Path, old: old, new: now})
		}
	}
	return out, nil
}

// treeDiff compares two whole trees and skips equal directories.
func (r *Reader) treeDiff(ctx context.Context, from, to *store.Readable) ([]format.Change, error) {
	load := func(id format.ID) (*format.Node, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		nodes, err := r.store.ReadTrees(ctx, to.Pool(), []format.ID{id})
		if err != nil {
			return nil, err
		}
		return nodes[0], nil
	}
	old, err := load(from.Tree())
	if err != nil {
		return nil, err
	}
	now, err := load(to.Tree())
	if err != nil {
		return nil, err
	}
	return format.Diff(old, now, load)
}

type textLine struct {
	hash  uint64
	bytes int
}

var lineSeed = maphash.MakeSeed()

// lineSet is the lines of a text in the order of their hashes.
func lineSet(s string) []textLine {
	var out []textLine
	for line := range strings.Lines(s) {
		out = append(out, textLine{maphash.String(lineSeed, line), len(line)})
	}
	slices.SortFunc(out, func(a, b textLine) int { return cmp.Compare(a.hash, b.hash) })
	return out
}

// common counts the bytes of the lines that stand in both.
func common(a, b []textLine) (n int) {
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i].hash < b[j].hash:
			i++
		case a[i].hash > b[j].hash:
			j++
		default:
			n += a[i].bytes
			i, j = i+1, j+1
		}
	}
	return n
}

type pair struct {
	d, a, score int
	sameName    bool
}

// renames joins deleted and added files (reading.md, "Renames"). exactOnly says
// that there were too many to compare contents.
func (r *Reader) renames(ctx context.Context, at *store.Readable, list []changedFile) (_ []changedFile, exactOnly bool, err error) {
	var deleted, added []int
	for i, c := range list {
		switch {
		case c.new.Mode == 0 && c.old.Mode != format.ModeSubmodule:
			deleted = append(deleted, i)
		case c.old.Mode == 0 && c.new.Mode != format.ModeSubmodule:
			added = append(added, i)
		}
	}
	used := make([]bool, len(list))
	join := func(d, a, similarity int) {
		used[d], used[a] = true, true
		list[a].oldPath, list[a].old, list[a].similarity = list[d].path, list[d].old, similarity
	}
	sameName := func(d, a int) bool { return path.Base(string(list[d].path)) == path.Base(string(list[a].path)) }
	// Equal content first; a link only becomes a link.
	type key struct {
		id   format.ID
		link bool
	}
	byContent := map[key][]int{}
	for _, d := range deleted {
		k := key{list[d].old.ID, list[d].old.Mode == format.ModeLink}
		byContent[k] = append(byContent[k], d)
	}
	for _, a := range added {
		k := key{list[a].new.ID, list[a].new.Mode == format.ModeLink}
		best := -1
		for i, d := range byContent[k] {
			if best < 0 || sameName(d, a) {
				best = i
			}
			if sameName(d, a) {
				break
			}
		}
		if best >= 0 {
			join(byContent[k][best], a, 100)
			byContent[k] = slices.Delete(byContent[k], best, best+1)
		}
	}
	rest := func(all []int) (out []int) {
		for _, i := range all {
			if !used[i] {
				out = append(out, i)
			}
		}
		return out
	}
	deleted, added = rest(deleted), rest(added)
	switch {
	case len(deleted) == 0 || len(added) == 0:
	case len(deleted)*len(added) > maxPairs:
		exactOnly = true
	default:
		sets := map[format.ID][]textLine{}
		set := func(id format.ID) ([]textLine, error) {
			if s, ok := sets[id]; ok {
				return s, nil
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			data, err := r.content(ctx, at, id)
			if errors.Is(err, store.ErrBlocked) {
				data, err = "", nil
			}
			if err != nil {
				return nil, err
			}
			sets[id] = lineSet(data)
			return sets[id], nil
		}
		// Only regular files are compared by content.
		file := func(e format.Entry) bool { return e.Mode != format.ModeLink && e.Size > 0 && e.Size <= maxCompared }
		var pairs []pair
		for _, d := range deleted {
			for _, a := range added {
				x, y := list[d].old, list[a].new
				small, large := min(x.Size, y.Size), max(x.Size, y.Size)
				if !file(x) || !file(y) || small*2 < large {
					continue
				}
				xs, err := set(x.ID)
				if err != nil {
					return nil, false, err
				}
				ys, err := set(y.ID)
				if err != nil {
					return nil, false, err
				}
				if score := int(uint64(common(xs, ys)) * 100 / large); score >= 50 {
					pairs = append(pairs, pair{d, a, score, sameName(d, a)})
				}
			}
		}
		slices.SortStableFunc(pairs, func(a, b pair) int {
			if a.score != b.score {
				return b.score - a.score
			}
			if a.sameName == b.sameName {
				return 0
			}
			if a.sameName {
				return -1
			}
			return 1
		})
		for _, p := range pairs {
			if !used[p.d] && !used[p.a] {
				join(p.d, p.a, p.score)
			}
		}
	}
	out := list[:0]
	for i, c := range list {
		// A deleted file that was joined is gone: its added side has it.
		if !(used[i] && c.new.Mode == 0) {
			out = append(out, c)
		}
	}
	return out, exactOnly, nil
}

// Diff is the input of diff.
type Diff struct {
	Repo      string `json:"repo"`
	Rev       string `json:"rev"`
	Base      string `json:"base,omitempty" jsonschema:"default: the first parent of rev"`
	MergeBase bool   `json:"merge_base,omitempty" jsonschema:"compare with the merge base of base and rev, as git's three dots"`
	Glob      string `json:"glob,omitempty"`
	Stat      bool   `json:"stat,omitempty" jsonschema:"only paths and line counts"`
	Context   *int   `json:"context,omitempty" jsonschema:"lines around a change, 0 to 20, default 3"`
	Cursor    string `json:"cursor,omitempty"`
	MaxBytes  int    `json:"max_bytes,omitempty"`
}

// DiffSide is one side of a changed file.
type DiffSide struct {
	Mode      string     `json:"mode"` // file, exec, link or submodule
	ContentID *format.ID `json:"content_id,omitempty"`
	Size      *uint64    `json:"size,omitempty"`
	LFS       *store.LFS `json:"lfs,omitempty"` // the side is a pointer
}

// Hunk is one run of changes. Text has git's lines: " ", "-" or "+" first.
type Hunk struct {
	OldStart int    `json:"old_start"`
	OldLines int    `json:"old_lines"`
	NewStart int    `json:"new_start"`
	NewLines int    `json:"new_lines"`
	Text     string `json:"text"`
}

// Submodule is the commit of a submodule on the two sides.
type Submodule struct {
	Old *format.GitID `json:"old,omitempty"`
	New *format.GitID `json:"new,omitempty"`
}

// DiffFile is one file of a diff.
type DiffFile struct {
	Path       string     `json:"path"`
	OldPath    string     `json:"old_path,omitempty"`
	Similarity int        `json:"similarity,omitempty"`
	Status     string     `json:"status"` // added, deleted, modified or renamed
	Old        *DiffSide  `json:"old,omitempty"`
	New        *DiffSide  `json:"new,omitempty"`
	Added      int        `json:"added"`
	Removed    int        `json:"removed"`
	Hunks      []Hunk     `json:"hunks,omitempty"`
	Omitted    string     `json:"omitted,omitempty"` // binary, lfs, too_large or blocked
	Submodule  *Submodule `json:"submodule,omitempty"`
	Lossy      bool       `json:"lossy,omitempty"`
}

// DiffOutput is the answer of diff.
type DiffOutput struct {
	BaseID       *format.ID `json:"base_id,omitempty"` // none: rev has no parent
	ChangesetID  format.ID  `json:"changeset_id"`
	Ref          string     `json:"ref,omitempty"`
	MergeBases   int        `json:"merge_bases,omitempty"` // only if there is more than one
	FilesChanged int        `json:"files_changed"`
	Files        []DiffFile `json:"files"`
	Renames      string     `json:"renames,omitempty"` // "exact_only"
	Cursor       string     `json:"cursor,omitempty"`
	head         head
}

func sideOf(e format.Entry) *DiffSide {
	switch e.Mode {
	case 0:
		return nil
	case format.ModeSubmodule:
		return &DiffSide{Mode: "submodule"}
	}
	s := &DiffSide{Mode: "file", ContentID: &e.ID, Size: &e.Size}
	switch e.Mode {
	case format.ModeExecutable:
		s.Mode = "exec"
	case format.ModeLink:
		s.Mode = "link"
	}
	return s
}

// compare fills the counts of a file and gives its hunks.
func (r *Reader) compare(ctx context.Context, at *store.Readable, c changedFile, around int, f *DiffFile) ([]textdiff.Hunk[string], error) {
	f.Path, f.Status, f.Old, f.New = PathOut(c.path), "modified", sideOf(c.old), sideOf(c.new)
	switch {
	case c.oldPath != nil:
		f.Status, f.OldPath, f.Similarity = "renamed", PathOut(c.oldPath), c.similarity
	case c.old.Mode == 0:
		f.Status = "added"
	case c.new.Mode == 0:
		f.Status = "deleted"
	}
	if c.old.Mode == format.ModeSubmodule || c.new.Mode == format.ModeSubmodule {
		s := &Submodule{}
		if c.old.Mode == format.ModeSubmodule {
			s.Old = &c.old.Git
		}
		if c.new.Mode == format.ModeSubmodule {
			s.New = &c.new.Git
		}
		f.Submodule = s
	}
	// A submodule side has no text: the other side is compared with nothing.
	var texts [2]string
	sides := [2]format.Entry{c.old, c.new}
	file := func(e format.Entry) bool { return e.Mode != 0 && e.Mode != format.ModeSubmodule }
	if file(c.old) && file(c.new) && c.old.ID == c.new.ID {
		return nil, nil // only the mode or the name changed
	}
	// Two pointers, or one that comes or goes, have no lines worth showing.
	others, pointers := 0, 0
	for i, side := range []*DiffSide{f.Old, f.New} {
		if !file(sides[i]) {
			continue
		}
		p, err := r.pointer(ctx, at, sides[i])
		if err != nil {
			return nil, err
		}
		if side.LFS = p; p != nil {
			pointers++
		} else {
			others++
		}
	}
	if pointers > 0 && others == 0 {
		f.Omitted = "lfs"
		return nil, nil
	}
	for i, e := range sides {
		if !file(e) {
			continue
		}
		if e.Size > maxCompared {
			f.Omitted = "too_large"
			return nil, nil
		}
		var err error
		texts[i], err = r.content(ctx, at, e.ID)
		if errors.Is(err, store.ErrBlocked) {
			f.Omitted = "blocked"
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if binaryText(texts[i]) {
			f.Omitted = "binary"
			return nil, nil
		}
	}
	hunks := textdiff.Hunks(texts[0], texts[1], append(comparison(texts[0], texts[1]), diff.Context(around))...)
	for _, h := range hunks {
		for _, e := range h.Edits {
			switch e.Op {
			case diff.Insert:
				f.Added++
			case diff.Delete:
				f.Removed++
			}
		}
	}
	return hunks, nil
}

// patchLine is an edit as git prints it.
func patchLine(e textdiff.Edit[string]) string {
	sign := " "
	switch e.Op {
	case diff.Insert:
		sign = "+"
	case diff.Delete:
		sign = "-"
	}
	if strings.HasSuffix(e.Line, "\n") {
		return sign + e.Line
	}
	return sign + e.Line + "\n\\ No newline at end of file\n"
}

// hunkText adds the hunks to a file, from the line after the first skip ones,
// until left is used. It returns the number of lines that are now sent and
// whether more are left. one: this answer has nothing yet, so one line goes in.
func hunkText(f *DiffFile, hunks []textdiff.Hunk[string], skip int, left *int, one, mcp bool) (sent int, more bool) {
	for _, h := range hunks {
		if skip >= len(h.Edits) {
			skip -= len(h.Edits)
			sent += len(h.Edits)
			continue
		}
		old, now := h.LineNoX, h.LineNoY
		out := Hunk{}
		var text strings.Builder
		for i, e := range h.Edits {
			if i < skip {
				if e.Op != diff.Insert {
					old++
				}
				if e.Op != diff.Delete {
					now++
				}
				continue
			}
			line := patchLine(e)
			// Long lines are cut for an agent only.
			if first, rest, _ := strings.Cut(line, "\n"); mcp && len(first) > longLine {
				line = cut([]byte(first), len(first), longLine) + "\n" + rest
			}
			line, bad := lossy(line)
			size := jsonBytes(line) - 2
			if mcp {
				size = len(show(line))
			}
			if size > *left && !(one && text.Len() == 0 && len(f.Hunks) == 0) {
				more = true
				break
			}
			*left -= size
			sent++
			f.Lossy = f.Lossy || bad
			text.WriteString(line)
			if e.Op != diff.Insert {
				out.OldLines++
			}
			if e.Op != diff.Delete {
				out.NewLines++
			}
		}
		sent += skip
		skip = 0
		if text.Len() > 0 {
			// As git counts: a side without lines names the line before it.
			out.OldStart, out.NewStart, out.Text = old, now, text.String()
			if out.OldLines > 0 {
				out.OldStart++
			}
			if out.NewLines > 0 {
				out.NewStart++
			}
			f.Hunks = append(f.Hunks, out)
			*left -= 40
		}
		if more {
			return sent, true
		}
	}
	return sent, false
}

// Diff is the operation diff.
func (r *Reader) Diff(ctx context.Context, c *access.Caller, in Diff) (out DiffOutput, err error) {
	late := clock().Add(callTime / 2)
	ctx, done := timed(ctx, &err)
	defer done()
	repo, err := r.store.OpenRepo(ctx, c, in.Repo, "read")
	if err != nil {
		return out, err
	}
	mcp := c.Via == "mcp"
	left, most := apiBytes, apiBytes
	if mcp {
		left, most = mcpBytes, mcpMaxBytes
	}
	around := 3
	if in.Context != nil {
		around = *in.Context
	}
	switch {
	case in.Rev == "":
		return out, fmt.Errorf("%w: rev is required", format.ErrInvalid)
	case in.MergeBase && in.Base == "":
		return out, fmt.Errorf("%w: merge_base needs base", format.ErrInvalid)
	case around < 0 || around > maxContext:
		return out, fmt.Errorf("%w: context is 0 to %d", format.ErrInvalid, maxContext)
	case in.MaxBytes < 0 || in.MaxBytes > most:
		return out, fmt.Errorf("%w: max_bytes is at most %d", format.ErrInvalid, most)
	}
	if in.MaxBytes > 0 {
		left = in.MaxBytes
	}
	var pattern *regexp.Regexp
	if in.Glob != "" {
		if pattern, _, err = globPattern(in.Glob); err != nil {
			return out, err
		}
	}
	// The position of a cursor: the id of base if there is one, the number of
	// patch lines sent and the path.
	bound := in
	bound.Rev, bound.MaxBytes, bound.Cursor = "", 0, ""
	var fromCursor, baseID format.ID
	var after []byte
	skip := 0
	if in.Cursor != "" {
		var position []byte
		if fromCursor, position, err = decodeCursor(in.Cursor, opDiff, bound); err != nil {
			return out, err
		}
		if in.Base != "" && len(position) >= len(baseID) {
			baseID, position = format.ID(position), position[len(baseID):]
		}
		n, size := binary.Uvarint(position)
		if size <= 0 || n > maxCompared+1 {
			return out, fmt.Errorf("%w: the cursor cannot be read", format.ErrInvalid)
		}
		skip, after = int(n), position[size:]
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
	out.ChangesetID, out.Files = at.ID(), []DiffFile{}
	if in.Cursor == "" {
		out.Ref = at.Ref()
	}
	if out.head, err = r.head(ctx, c, repo, at); err != nil {
		return DiffOutput{}, err
	}

	var from, base *store.Readable
	var rows []format.Change
	if in.Base == "" {
		parents, err := r.store.GraphRowsOf(ctx, at.Pool(), []format.ID{at.ID()})
		if err != nil {
			return DiffOutput{}, err
		}
		if len(parents) == 1 && len(parents[0].Parents) > 0 {
			if from, err = r.store.Ancestor(ctx, at, parents[0].Parents[0]); err != nil {
				return DiffOutput{}, err
			}
		}
		if rows, err = r.store.Changes(ctx, at); err != nil {
			return DiffOutput{}, err
		}
	} else {
		if base, err = r.resolveAt(ctx, repo, in.Base, in.Cursor != "", baseID); err != nil {
			return DiffOutput{}, err
		}
		from = base
		if in.MergeBase {
			bases, err := r.MergeBases(ctx, at, base)
			if err != nil {
				return DiffOutput{}, err
			}
			if len(bases) == 0 {
				return DiffOutput{}, fmt.Errorf("%w: no common history", format.ErrInvalid)
			}
			if len(bases) > 1 {
				out.MergeBases = len(bases)
			}
			if from, err = r.store.Ancestor(ctx, at, bases[0]); err != nil {
				return DiffOutput{}, err
			}
		}
		if rows, err = r.treeDiff(ctx, from, at); err != nil {
			return DiffOutput{}, err
		}
	}
	if from != nil {
		id := from.ID()
		out.BaseID = &id
	}
	list, err := r.changed(ctx, from, at, rows)
	if err != nil {
		return DiffOutput{}, err
	}
	list, exactOnly, err := r.renames(ctx, at, list)
	if err != nil {
		return DiffOutput{}, err
	}
	if exactOnly {
		out.Renames = "exact_only"
	}
	if pattern != nil {
		list = slices.DeleteFunc(list, func(c changedFile) bool {
			return !pattern.Match(c.path) && (c.oldPath == nil || !pattern.Match(c.oldPath))
		})
	}
	out.FilesChanged = len(list)

	position := func(sent int, name []byte) string {
		var p []byte
		if base != nil {
			id := base.ID()
			p = append(p, id[:]...)
		}
		p = binary.AppendUvarint(p, uint64(sent))
		return encodeCursor(opDiff, out.ChangesetID, bound, append(p, name...))
	}
	for _, change := range list {
		if bytes.Compare(change.path, after) < 0 {
			continue
		}
		lines := 0
		if bytes.Equal(change.path, after) {
			lines = skip
		}
		// Stop in time, with a cursor.
		if len(out.Files) > 0 && clock().After(late) {
			out.Cursor = position(lines, change.path)
			break
		}
		var f DiffFile
		hunks, err := r.compare(ctx, at, change, around, &f)
		if err != nil {
			return DiffOutput{}, err
		}
		size := jsonBytes(f) + 1
		if mcp {
			size = len(f.header()) + 1
		}
		if size > left && len(out.Files) > 0 {
			out.Cursor = position(lines, change.path)
			break
		}
		left -= size
		more := false
		if !in.Stat {
			lines, more = hunkText(&f, hunks, lines, &left, len(out.Files) == 0, mcp)
		}
		if more && len(f.Hunks) == 0 {
			out.Cursor = position(lines, change.path)
			break
		}
		out.Files = append(out.Files, f)
		if more {
			out.Cursor = position(lines, change.path)
			break
		}
	}
	return out, nil
}

var statusLetter = map[string]string{"added": "A", "deleted": "D", "modified": "M", "renamed": "R"}

// header is the line of a file in the text for an agent.
func (f DiffFile) header() string {
	s := "== " + statusLetter[f.Status] + " " + show(f.Path)
	if f.OldPath != "" {
		s += fmt.Sprintf(" from %s (%d%%)", show(f.OldPath), f.Similarity)
	}
	if f.Old != nil && f.New != nil && f.Old.Mode != f.New.Mode {
		s += "  mode " + f.Old.Mode + " to " + f.New.Mode
	}
	if m := f.Submodule; m != nil {
		s += "  submodule"
		if m.Old != nil {
			s += " was " + m.Old.String()
		}
		if m.New != nil {
			s += " now " + m.New.String()
		}
	}
	if f.Omitted != "" {
		return s + "  omitted: " + f.Omitted
	}
	return fmt.Sprintf("%s +%d -%d", s, f.Added, f.Removed)
}

// Text is the answer for an agent.
func (o DiffOutput) Text() string {
	var b strings.Builder
	o.head.write(&b, o.ChangesetID, o.Ref)
	if o.BaseID != nil {
		b.WriteString("== compared with " + o.BaseID.String())
		if o.MergeBases > 1 {
			fmt.Fprintf(&b, ", one of %d merge bases", o.MergeBases)
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "== %d files changed", o.FilesChanged)
	if o.Renames != "" {
		b.WriteString("  renames: " + o.Renames)
	}
	b.WriteByte('\n')
	for _, f := range o.Files {
		b.WriteString(f.header() + "\n")
		for _, h := range f.Hunks {
			fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
			for line := range strings.SplitSeq(strings.TrimSuffix(h.Text, "\n"), "\n") {
				b.WriteString(show(line) + "\n")
			}
		}
	}
	if o.Cursor != "" {
		b.WriteString("== more: cursor " + o.Cursor + "\n")
	} else {
		b.WriteString("== end of results\n")
	}
	return b.String()
}
