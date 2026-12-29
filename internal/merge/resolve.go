package merge

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"strings"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// Resolving (merging.md, "Conflicts").

// Resolve decides one path of the lowest changeset. Edits and From are those of
// changeset_create.
type Resolve struct {
	Path        string    `json:"path"`
	Take        string    `json:"take,omitempty" jsonschema:"branch or change"`
	Hunks       []HunkFix `json:"hunks,omitempty" jsonschema:"each hunk once, with take or text"`
	Edits       []Edit    `json:"edits,omitempty"`
	Text        *string   `json:"text,omitempty"`
	ContentID   string    `json:"content_id,omitempty"`
	From        *From     `json:"from,omitempty"`
	SubmoduleID string    `json:"submodule_id,omitempty"`
	Delete      bool      `json:"delete,omitempty"`
	Mode        string    `json:"mode,omitempty"`
}

// HunkFix decides one hunk.
type HunkFix struct {
	N    int     `json:"n"`
	Take string  `json:"take,omitempty"`
	Text *string `json:"text,omitempty"`
}

// The reasons that only resolve has; the others are those of changeset_create.
var resolveReasons = map[string]string{
	"take":            "take is branch or change",
	"not_in_conflict": "the path is not in conflict: send its content, not take or hunks",
	"no_hunks":        "this conflict has no hunks",
	"hunks":           "name each hunk exactly once, with take or with text",
	"lossy_text":      "the file is not UTF-8, so a text cannot stand for bytes that were shown as U+FFFD: use take",
}

func resolveRefusal(faults []Fault) *Error {
	first := faults[0]
	text := reasons[first.Reason]
	if text == "" {
		text = resolveReasons[first.Reason]
	}
	message := read.PathOut([]byte(first.Path)) + ": " + text
	if len(faults) > 1 {
		message += fmt.Sprintf(" (and %d more)", len(faults)-1)
	}
	d := map[string]any{"field": "resolve"}
	listPaths(d, faults)
	return refuse(format.ErrInvalid, d, "%s", message)
}

// resolve applies the answers of the caller to the step of the lowest
// changeset. shape holds the conflicts of the trees, and tip is the branch side.
func (x *combiner) resolve(ctx context.Context, st *step, tip *store.Readable, shape map[string]*conflicted) error {
	in := x.o.Resolve
	if len(in) > maxChanges {
		return tooLarge("changes", maxChanges, len(in), "")
	}
	edits := 0
	for _, r := range in {
		if len(r.Edits) > maxFileEdits {
			return tooLarge("edits_per_file", maxFileEdits, len(r.Edits), r.Path)
		}
		edits += len(r.Edits)
	}
	if edits > maxEdits {
		return tooLarge("edits", maxEdits, edits, "")
	}

	type take struct {
		path, side string
	}
	var takes []take
	var changes []Change                // the content forms and the hunks
	var paths [][]byte                  // all paths that resolve names
	assembled := map[string]hunksDone{} // by path
	seen := map[string]bool{}
	var faults []Fault
	for _, r := range in {
		fault := func(reason string) { faults = append(faults, Fault{Path: r.Path, Reason: reason}) }
		p, err := read.PathIn(r.Path)
		if err != nil || format.CheckPath(p, format.ModeDeleted) != nil {
			fault("path")
			continue
		}
		if seen[string(p)] {
			fault("path_twice")
			continue
		}
		seen[string(p)], paths = true, append(paths, p)
		forms := 0
		for _, sent := range []bool{r.Take != "", r.Hunks != nil, r.Edits != nil, r.Text != nil, r.ContentID != "",
			r.From != nil, r.SubmoduleID != "", r.Delete} {
			if sent {
				forms++
			}
		}
		k := st.conflicts[string(p)]
		if k == nil {
			k = shape[string(p)]
		}
		switch {
		case forms != 1:
			fault("one_form")
		case r.Take != "" && r.Take != "branch" && r.Take != "change":
			fault("take")
		case r.Take != "" && r.Mode != "":
			fault("mode")
		case (r.Take != "" || r.Hunks != nil) && k == nil:
			fault("not_in_conflict")
		case r.Take != "":
			takes = append(takes, take{string(p), r.Take})
		case r.Hunks != nil && k.segs == nil:
			fault("no_hunks")
		case r.Hunks != nil:
			data, reason := applyHunks(k, r.Hunks)
			if reason != "" {
				fault(reason)
				continue
			}
			assembled[string(p)] = hunksDone{data, k}
			changes = append(changes, Change{Path: r.Path, Text: new(string), Mode: r.Mode})
		default:
			changes = append(changes, Change{Path: r.Path, Edits: r.Edits, Text: r.Text, ContentID: r.ContentID,
				From: r.From, SubmoduleID: r.SubmoduleID, Delete: r.Delete, Mode: r.Mode})
		}
	}
	if err := x.allowed(ctx, paths); err != nil {
		return err
	}

	k, err := x.resolveContents(ctx, st, tip, shape, changes, assembled)
	if err != nil {
		return err
	}
	for _, c := range k.changes {
		faults = append(faults, c.faults...)
	}
	if len(faults) > 0 {
		return resolveRefusal(faults)
	}

	for _, t := range takes {
		if c := st.conflicts[t.path]; c != nil {
			e := c.branch
			if t.side == "change" {
				e = c.change
			}
			st.set(t.path, c.branch, e)
			delete(st.conflicts, t.path)
		} else if err := x.takeSide(ctx, st, t.path, t.side); err != nil {
			return err
		}
	}
	charged := map[format.ID]bool{}
	for _, c := range k.changes {
		p := string(c.path)
		var e *format.Entry
		switch c.mode {
		case format.ModeDeleted:
		case format.ModeSubmodule:
			e = &format.Entry{Mode: c.mode, Git: c.link}
		default:
			e = &format.Entry{Mode: c.mode, ID: c.id}
			if c.data != nil {
				_, e.Git = format.HashContent(c.data)
				e.Size, x.contents[c.id] = uint64(len(c.data)), c.data
				if c.object != nil {
					x.objects[c.id] = c.object
				}
				if (c.in.Text != nil || c.in.Edits != nil) && !charged[c.id] {
					charged[c.id] = true
					x.plan.charge += max(c.sentBytes(), minCharge)
				}
			} else {
				b, err := x.s.Blob(ctx, x.pool, c.id)
				if err != nil {
					return err
				}
				e.Git, e.Size = b.Git, b.Size
			}
		}
		branch, err := x.file(ctx, st.branch, c.path)
		if err != nil {
			return err
		}
		st.set(p, branch, e)
		delete(st.conflicts, p)
		delete(st.merged, p)
	}
	return nil
}

// hunksDone is a file that the hunks of a caller made.
type hunksDone struct {
	data []byte
	of   *conflicted
}

// applyHunks gives the file with the decided hunks, or why it cannot.
func applyHunks(k *conflicted, fixes []HunkFix) (data []byte, reason string) {
	n := 0
	for _, s := range k.segs {
		if s.Conflict {
			n++
		}
	}
	chosen := map[int]HunkFix{}
	for _, f := range fixes {
		_, twice := chosen[f.N]
		if twice || f.N < 1 || f.N > n || (f.Take == "") == (f.Text == nil) ||
			f.Take != "" && f.Take != "branch" && f.Take != "change" {
			return nil, "hunks"
		}
		if f.Text != nil && k.lossy && strings.ContainsRune(*f.Text, utf8.RuneError) {
			return nil, "lossy_text"
		}
		chosen[f.N] = f
	}
	if len(chosen) != n {
		return nil, "hunks"
	}
	data = assemble(k.segs, func(i int, s Seg) []byte {
		switch f := chosen[i]; {
		case f.Take == "branch":
			return s.Branch
		case f.Take == "change":
			return s.Change
		case k.crlf:
			return []byte(toCRLF(*f.Text))
		default:
			return []byte(*f.Text)
		}
	}, k.lack)
	if k.lack && k.crlf {
		data = bytes.TrimSuffix(data, []byte{'\r'})
	}
	return data, ""
}

// resolveContents puts what the caller sent through the steps of
// changeset_create, with the branch side as the parent. The faults stay in the
// changes.
func (x *combiner) resolveContents(ctx context.Context, st *step, tip *store.Readable, shape map[string]*conflicted,
	in []Change, assembled map[string]hunksDone) (*call, error) {
	k := &call{m: &Merger{store: x.s}, repo: x.repo, parent: tip, byPath: map[string]*change{}, pointer: map[format.ID]*format.Pointer{}}
	if err := k.sources(ctx, in); err != nil {
		return nil, err
	}
	for _, c := range k.changes {
		k.checkForm(c)
	}
	for _, c := range k.changes {
		if !c.ok() {
			continue
		}
		p := string(c.path)
		branch, err := x.file(ctx, st.branch, c.path)
		if err != nil {
			return nil, err
		}
		// at and onto are fixed ids, so the base is what stands there.
		if branch != nil && branch.Mode <= format.ModeLink {
			c.in.BaseContentID = branch.ID.String()
		}
		var link bool // the mode became link here, so the target is not yet checked
		if h, ok := assembled[p]; ok {
			c.old, c.data = branch, h.data
			c.mode = defaultMode(h.of, format.ModeFile)
			if c.in.Mode != "" {
				c.mode = modes[c.in.Mode]
			}
			link = c.mode == format.ModeLink
		} else {
			if err := k.content(ctx, x.o.Caller, c); err != nil {
				return nil, err
			}
			of := st.conflicts[p]
			if of == nil {
				of = shape[p]
			}
			if c.ok() && of != nil && c.in.Mode == "" && c.mode != format.ModeDeleted && c.mode != format.ModeSubmodule {
				was := c.mode
				c.mode = defaultMode(of, was)
				link = c.mode == format.ModeLink && was != format.ModeLink
			}
		}
		if link {
			if err := k.checkLink(ctx, c); err != nil {
				return nil, err
			}
		}
	}
	if slow, err := k.convert(ctx); slow || err != nil {
		return k, err
	}
	for _, c := range k.changes {
		if c.ok() {
			if err := k.compare(ctx, c); err != nil {
				return nil, err
			}
		}
	}
	if err := k.names(ctx); err != nil {
		return nil, err
	}
	if err := k.pointers(ctx); err != nil {
		return nil, err
	}
	return k, k.strict(ctx)
}

// defaultMode is the merged mode of a conflict, else that of the branch side,
// else that of the change side.
func defaultMode(k *conflicted, otherwise format.Mode) format.Mode {
	for _, e := range []*format.Entry{{Mode: k.mode}, k.branch, k.change} {
		if e != nil && e.Mode != format.ModeDeleted && e.Mode <= format.ModeLink {
			return e.Mode
		}
	}
	return otherwise
}

// filesAt visits each file at or below a path.
func (x *combiner) filesAt(ctx context.Context, n *format.Node, p string, visit func(f string, e *format.Entry)) error {
	e, err := x.lookup(ctx, n, []byte(p))
	if err != nil || e == nil {
		return err
	}
	if e.Mode < format.ModeDir {
		visit(p, e)
		return nil
	}
	_, err = x.below(ctx, e.ID, p, func(f string, e *format.Entry) bool {
		visit(f, e)
		return false
	})
	return err
}

// takeSide settles a conflict of the trees: all at and below p is that of one
// side.
func (x *combiner) takeSide(ctx context.Context, st *step, p, side string) error {
	maps.DeleteFunc(st.result, func(f string, _ *format.Entry) bool { return f == p || strings.HasPrefix(f, p+"/") })
	if side == "branch" {
		return nil
	}
	if err := x.filesAt(ctx, st.branch, p, func(f string, _ *format.Entry) { st.result[f] = nil }); err != nil {
		return err
	}
	var files []string
	entries := map[string]*format.Entry{}
	if err := x.filesAt(ctx, st.change, p, func(f string, e *format.Entry) {
		files, entries[f] = append(files, f), e
	}); err != nil {
		return err
	}
	for _, f := range files {
		branch, err := x.file(ctx, st.branch, []byte(f))
		if err != nil {
			return err
		}
		st.set(f, branch, entries[f])
	}
	return nil
}
