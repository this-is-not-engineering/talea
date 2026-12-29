package merge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/read"
)

// The step for one changeset: a three-way merge of its first parent (base), the
// present head (branch) and itself (change).

type step struct {
	base, branch, change *format.Node
	files                []format.Change          // what the changeset changed
	result               map[string]*format.Entry // against branch; nil: deleted
	conflicts            map[string]*conflicted
	merged               map[string]bool // paths whose content the server merged
	bad                  map[string]bool // paths, with what is below, without a usable base
}

// conflicted is a path that both sides changed, and what is known of it.
type conflicted struct {
	kind                 string
	base, branch, change *format.Entry // nil: no file there
	mode                 format.Mode   // the merged mode; ModeDeleted: there is none

	attribute         string // the merge attribute of .gitattributes
	out               []byte // the merged content; kind "" only
	segs              []Seg  // the hunks of a text conflict
	crlf, lossy, lack bool   // line ends, bad bytes, no final newline
	deletedOn, other  string
}

// set makes e the entry of the result at p.
func (st *step) set(p string, branch, e *format.Entry) {
	if same(branch, e) {
		delete(st.result, p)
	} else {
		st.result[p] = e
	}
}

// merge fills the result and the conflicts of a step from the changed paths.
func (x *combiner) merge(ctx context.Context, st *step) error {
	var texts []*conflicted
	var paths []string
	files, err := x.withBad(ctx, st)
	if err != nil {
		return err
	}
	for _, f := range files {
		p := string(f.Path)
		var base, branch, change *format.Entry
		var err error
		if base, err = x.file(ctx, st.base, f.Path); err != nil {
			return err
		}
		if branch, err = x.file(ctx, st.branch, f.Path); err != nil {
			return err
		}
		if change, err = x.file(ctx, st.change, f.Path); err != nil {
			return err
		}
		k := &conflicted{base: base, branch: branch, change: change}
		// Without a base only two equal sides are clean.
		if under(st.bad, p) {
			if !same(branch, change) {
				k.base, k.kind = nil, "bases"
				st.conflicts[p] = k
			}
			continue
		}
		switch {
		case same(branch, base):
			st.set(p, branch, change)
			continue
		case same(change, base), same(branch, change):
			continue
		case regular(base) && regular(branch) && regular(change):
			if k.mode = branch.Mode; change.Mode != base.Mode {
				k.mode = change.Mode
			}
			switch {
			case branch.ID == base.ID:
				e := *change
				e.Mode = k.mode
				st.set(p, branch, &e)
			case change.ID == base.ID, branch.ID == change.ID:
				e := *branch
				e.Mode = k.mode
				st.set(p, branch, &e)
			default:
				texts, paths = append(texts, k), append(paths, p)
			}
			continue
		case base == nil && regular(branch) && regular(change):
			k.kind = "add_add"
			if branch.Mode == change.Mode {
				k.mode = branch.Mode
			}
			texts, paths = append(texts, k), append(paths, p)
			continue
		case branch == nil:
			k.kind, k.deletedOn = "delete_edit", "branch"
		case change == nil:
			k.kind, k.deletedOn = "delete_edit", "change"
		case branch.Mode == format.ModeSubmodule || change.Mode == format.ModeSubmodule ||
			base != nil && base.Mode == format.ModeSubmodule:
			k.kind = "submodule"
		default:
			k.kind = "link"
		}
		st.conflicts[p] = k
	}
	return x.mergeTexts(ctx, st, paths, texts)
}

// mergeTexts merges the contents of one step, some files at a time.
func (x *combiner) mergeTexts(ctx context.Context, st *step, paths []string, texts []*conflicted) error {
	if len(texts) == 0 {
		return nil
	}
	if x.files += len(texts); x.files > maxMergedFiles {
		return tooLarge("merged_files", maxMergedFiles, x.files, "")
	}
	if err := x.attributes(ctx, st.branch, paths, texts); err != nil {
		return err
	}
	if x.dir == "" {
		dir, err := os.MkdirTemp("", "tal-merge-*")
		if err != nil {
			return fmt.Errorf("%w: %w", db.ErrUnavailable, err)
		}
		x.dir = dir
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var kept atomic.Int64
	kept.Store(int64(x.kept))
	todo := make(chan *conflicted)
	var wg sync.WaitGroup
	for i := range min(processesEach, len(texts)) {
		dir := filepath.Join(x.dir, strconv.Itoa(i))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("%w: %w", db.ErrUnavailable, err)
		}
		wg.Go(func() {
			for k := range todo {
				if ctx.Err() != nil {
					continue
				}
				if err := x.mergeFile(ctx, dir, k); err != nil {
					stop(err)
					continue
				}
				size := len(k.out)
				for _, s := range k.segs {
					size += len(s.Text) + len(s.Base) + len(s.Branch) + len(s.Change)
				}
				if kept.Add(int64(size)) > maxMergedBytes {
					stop(tooLarge("merged_bytes", maxMergedBytes, 0, ""))
				}
			}
		})
	}
	for _, k := range texts {
		todo <- k
	}
	close(todo)
	wg.Wait()
	x.kept = int(kept.Load())
	if err := context.Cause(ctx); err != nil {
		return err
	}

	gitFiles := map[string][]byte{}
	for i, k := range texts {
		p := paths[i]
		if k.kind != "" {
			st.conflicts[p] = k
			continue
		}
		id, git := format.HashContent(k.out)
		x.contents[id] = k.out
		st.set(p, k.branch, &format.Entry{Mode: k.mode, ID: id, Git: git, Size: uint64(len(k.out))})
		st.merged[p] = true
		if gitcopy.IsGitFile([]byte(path.Base(p))) {
			gitFiles[p] = k.out
		}
	}
	return checkMergedGitFiles(ctx, gitFiles)
}

// checkMergedGitFiles puts merged .gitmodules and .gitattributes files under the
// same strict check as those that a caller sends.
func checkMergedGitFiles(ctx context.Context, files map[string][]byte) error {
	if len(files) == 0 {
		return nil
	}
	err := gitcopy.CheckGitFiles(ctx, files)
	var check *gitcopy.CheckError
	if !errors.As(err, &check) {
		return err
	}
	var faults []Fault
	for _, f := range check.Faults {
		p := f.Path
		if p == "" { // git named no file
			p = slices.Sorted(maps.Keys(files))[0]
		}
		faults = append(faults, Fault{Path: read.PathOut([]byte(p)), Reason: "git_check", Text: f.Line})
	}
	d := map[string]any{}
	listPaths(d, faults)
	return refuse(format.ErrInvalid, d, "%s: git refuses the merged file", faults[0].Path)
}

const lfsPointer = "version https://git-lfs.github.com/spec/"

// mergeFile merges one file, or says why it cannot.
func (x *combiner) mergeFile(ctx context.Context, dir string, k *conflicted) error {
	var v [3][]byte // base, branch, change
	text, large := true, false
	for i, e := range []*format.Entry{k.base, k.branch, k.change} {
		switch {
		case e == nil:
		case e.Size > maxMergeFile:
			large = true
			ok, err := x.isText(ctx, e.ID)
			if err != nil {
				return err
			}
			text = text && ok
		default:
			b, err := x.read(ctx, e.ID)
			if err != nil {
				return err
			}
			v[i] = b
			text = text && bytes.IndexByte(b, 0) < 0 && !bytes.HasPrefix(b, []byte(lfsPointer))
		}
	}
	fail := func(kind string) {
		if k.kind == "" { // add_add stays add_add
			k.kind = kind
		}
	}
	switch {
	case !text:
		fail("binary")
		return nil
	case large:
		fail("too_large")
		return nil
	case k.attribute == "unset" || k.attribute == "binary":
		fail("no_merge")
		return nil
	}
	union := k.attribute == "union" && k.mode != format.ModeDeleted // not for two modes
	segs, err := mergeText(ctx, dir, v[0], v[1], v[2], union)
	if errors.Is(err, errSlow) {
		fail("too_large")
		return nil
	}
	if err != nil {
		return err
	}
	lack := lacksNewline(v[0], v[1], v[2])
	clean := !slices.ContainsFunc(segs, func(s Seg) bool { return s.Conflict })
	switch {
	case clean && union:
		k.kind, k.out = "", assemble(segs, nil, lack)
	case clean && k.kind == "":
		k.out = assemble(segs, nil, lack)
	case clean: // add_add of one content with two modes
	default:
		fail("content")
		k.segs, k.lack, k.crlf = segs, lack, crlfFile(v[1])
		k.lossy = !utf8.Valid(v[0]) || !utf8.Valid(v[1]) || !utf8.Valid(v[2])
	}
	return nil
}

// read gives a content that the repository holds or that this call made.
func (x *combiner) read(ctx context.Context, id format.ID) ([]byte, error) {
	if b, ok := x.contents[id]; ok {
		return b, nil
	}
	r, _, err := x.s.OpenContent(ctx, x.repo.Access.ID, x.pool, id)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// isText looks through a content that is too large to hold.
func (x *combiner) isText(ctx context.Context, id format.ID) (bool, error) {
	r, _, err := x.s.OpenContent(ctx, x.repo.Access.ID, x.pool, id)
	if err != nil {
		return false, err
	}
	defer r.Close()
	b := make([]byte, 64<<10)
	for first := true; ; first = false {
		n, err := io.ReadFull(r, b)
		if bytes.IndexByte(b[:n], 0) >= 0 || first && bytes.HasPrefix(b[:n], []byte(lfsPointer)) {
			return false, nil
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// attributes reads the merge attribute of the paths from the .gitattributes files
// of the branch side.
func (x *combiner) attributes(ctx context.Context, branch *format.Node, paths []string, texts []*conflicted) error {
	files, size, seen := map[string][]byte{}, uint64(0), map[string]bool{}
	var names [][]byte
	for _, p := range paths {
		names = append(names, []byte(p))
		for end := 0; ; {
			dir := p[:max(end-1, 0)]
			if !seen[dir] {
				seen[dir] = true
				e, err := x.file(ctx, branch, []byte(p[:end]+attributesName))
				if err != nil {
					return err
				}
				if regular(e) {
					if size += e.Size; size > maxAttributes {
						return tooLarge("attributes_bytes", maxAttributes, 0, "")
					}
					if files[p[:end]+attributesName], err = x.read(ctx, e.ID); err != nil {
						return err
					}
				}
			}
			i := strings.IndexByte(p[end:], '/')
			if i < 0 {
				break
			}
			end += i + 1
		}
	}
	if len(files) == 0 {
		return nil
	}
	got, err := gitcopy.Attributes(ctx, files, names, "merge")
	var slow *gitcopy.SlowError
	if errors.As(err, &slow) {
		return refuse(format.ErrInvalid, map[string]any{"reason": "attributes_slow", "path": read.PathOut(slow.Path)},
			"git does not answer for the attributes of %s", read.PathOut(slow.Path))
	}
	if err != nil {
		return err
	}
	for i, k := range texts {
		k.attribute = got[i]["merge"]
	}
	return nil
}

// structural finds what the trees do not allow: a file where a directory stays,
// and, if nothing else is wrong, a new name that differs from another one only
// in case.
func (x *combiner) structural(ctx context.Context, st *step) (map[string]*conflicted, error) {
	out := map[string]*conflicted{}
	conflict := func(p, kind, other string) error {
		if st.conflicts[p] != nil || out[p] != nil {
			return nil
		}
		k := &conflicted{kind: kind, other: other}
		var err error
		for _, side := range []struct {
			e    **format.Entry
			tree *format.Node
		}{{&k.base, st.base}, {&k.branch, st.branch}, {&k.change, st.change}} {
			if *side.e, err = x.file(ctx, side.tree, []byte(p)); err != nil {
				return err
			}
		}
		out[p] = k
		return nil
	}
	added := slices.Sorted(maps.Keys(st.result))
	added = slices.DeleteFunc(added, func(p string) bool { return st.result[p] == nil })
	for _, p := range added {
		for i := range len(p) {
			if p[i] != '/' {
				continue
			}
			q := p[:i]
			e, set := st.result[q]
			if !set {
				var err error
				if e, err = x.file(ctx, st.branch, []byte(q)); err != nil {
					return nil, err
				}
			}
			if e != nil {
				if err := conflict(q, "file_dir", ""); err != nil {
					return nil, err
				}
			}
		}
		e, err := x.lookup(ctx, st.branch, []byte(p))
		if err != nil {
			return nil, err
		}
		if e == nil || e.Mode < format.ModeDir {
			continue
		}
		stays, err := x.below(ctx, e.ID, p, func(f string, _ *format.Entry) bool {
			now, set := st.result[f]
			return !set || now != nil
		})
		if err != nil {
			return nil, err
		}
		if stays {
			if err := conflict(p, "file_dir", ""); err != nil {
				return nil, err
			}
		}
	}
	if len(out) > 0 || len(st.conflicts) > 0 {
		return out, nil
	}

	root, err := x.apply(ctx, st.branch, st.changes(), st.result)
	if err != nil {
		return nil, err
	}
	folded := map[*format.Node]map[string][]string{}
	for _, p := range added {
		now, before := root, st.branch // before is nil below a new directory
		for l := range levels(p) {
			e := child(now, []byte(l.name))
			var old *format.Entry
			if before != nil {
				old = child(before, []byte(l.name))
			}
			if old == nil { // a new name
				names := folded[now]
				if names == nil {
					names = map[string][]string{}
					for _, n := range now.Entries {
						key := string(access.FoldPath(n.Name))
						names[key] = append(names[key], string(n.Name))
					}
					folded[now] = names
				}
				clash := names[string(access.FoldPath([]byte(l.name)))]
				if i := slices.IndexFunc(clash, func(o string) bool { return o != l.name }); i >= 0 {
					if err := conflict(p, "case", read.PathOut([]byte(path.Join(l.dir, clash[i])))); err != nil {
						return nil, err
					}
					break
				}
			}
			if e == nil || e.Mode < format.ModeDir {
				break
			}
			if now, err = x.node(ctx, e.ID); err != nil {
				return nil, err
			}
			before = nil
			if old != nil && old.Mode >= format.ModeDir {
				if before, err = x.node(ctx, old.ID); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// movedSearch bounds the search for where a deleted file went.
const movedSearch = 10000

// movedTo gives a file that the deleting side added with the content id; "":
// none. left counts the changed paths that may still be looked at.
func (x *combiner) movedTo(ctx context.Context, base, side *format.Node, prefix string, id format.ID, left *int) (string, error) {
	for i := range side.Entries {
		e := &side.Entries[i]
		old := child(base, e.Name)
		if old != nil && old.Mode == e.Mode && same(old, e) {
			continue
		}
		p := prefix + string(e.Name)
		if e.Mode >= format.ModeDir {
			from := &format.Node{}
			if old != nil && old.Mode >= format.ModeDir {
				var err error
				if from, err = x.node(ctx, old.ID); err != nil {
					return "", err
				}
			}
			to, err := x.node(ctx, e.ID)
			if err != nil {
				return "", err
			}
			if found, err := x.movedTo(ctx, from, to, p+"/", id, left); found != "" || err != nil {
				return found, err
			}
			continue
		}
		if *left--; *left < 0 {
			break
		}
		if (old == nil || old.Mode >= format.ModeDir) && regular(e) && e.ID == id {
			return p, nil
		}
	}
	return "", nil
}

// conflict is the answer for a step that has conflicts.
func (x *combiner) conflict(ctx context.Context, st *step, l link, onto format.ID) (*Conflict, error) {
	_, message, _ := bytes.Cut(l.h.Tail, []byte("\n\n"))
	subject, _, _ := strings.Cut(strings.ToValidUTF8(string(message), "\uFFFD"), "\n")
	c := &Conflict{How: x.how, At: l.at.ID(), AtSubject: clip(subject, 200), Onto: onto}
	for _, p := range slices.Sorted(maps.Keys(st.conflicts)) {
		k := st.conflicts[p]
		out := PathConflict{Path: read.PathOut([]byte(p)), Kind: k.kind, DeletedOn: k.deletedOn, OtherPath: k.other, Lossy: k.lossy}
		if k.segs != nil {
			out.Hunks = hunksOf(k.segs, k.crlf)
		}
		if k.kind == "delete_edit" && k.base != nil {
			side := st.change
			if k.deletedOn == "branch" {
				side = st.branch
			}
			left := movedSearch
			found, err := x.movedTo(ctx, st.base, side, "", k.base.ID, &left)
			if err != nil {
				return nil, err
			}
			if found != "" {
				out.MovedTo = read.PathOut([]byte(found))
			}
		}
		c.Conflicts = append(c.Conflicts, out)
	}
	return c, nil
}

// clip cuts s to at most n bytes, between two characters.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
