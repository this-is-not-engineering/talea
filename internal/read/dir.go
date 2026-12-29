package read

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// DirList is the input of dir_list.
type DirList struct {
	Repo   string `json:"repo"`
	Rev    string `json:"rev,omitempty"`
	Path   string `json:"path,omitempty" jsonschema:"directory; default the root"`
	Glob   string `json:"glob,omitempty" jsonschema:"lists files at any depth below path, such as **/*_test.go"`
	Limit  int    `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

// Entry is one entry of a directory. Name is the name in the directory; with a
// glob, and for a name that needs the "/" form, it is the full path.
type Entry struct {
	Name        string        `json:"name"`
	Type        string        `json:"type"` // file, link, dir or submodule
	Size        *uint64       `json:"size,omitempty"`
	Executable  bool          `json:"executable,omitempty"`
	SubmoduleID *format.GitID `json:"submodule_id,omitempty"`
	LFS         *store.LFS    `json:"lfs,omitempty"` // the file is a pointer
}

// DirListOutput is the answer of dir_list.
type DirListOutput struct {
	ChangesetID format.ID `json:"changeset_id"`
	Ref         string    `json:"ref,omitempty"`
	Entries     []Entry   `json:"entries"`
	Cursor      string    `json:"cursor,omitempty"`
	head        head
}

// globPattern makes one RE2 expression of a glob. fixed is the directories
// that every match begins with.
func globPattern(glob string) (pattern *regexp.Regexp, fixed string, err error) {
	if len(glob) > format.MaxPath || !utf8.ValidString(glob) {
		return nil, "", fmt.Errorf("%w: glob has at most %d bytes of UTF-8", format.ErrInvalid, format.MaxPath)
	}
	var b strings.Builder
	b.WriteString(`(?s)\A`)
	for rest := glob; rest != ""; {
		switch {
		case strings.HasPrefix(rest, "**/"):
			b.WriteString(`(?:.*/)?`)
			rest = rest[3:]
		case rest == "**":
			b.WriteString(`.*`)
			rest = ""
		case rest[0] == '*':
			b.WriteString(`[^/]*`)
			rest = rest[1:]
		case rest[0] == '?':
			b.WriteString(`[^/]`)
			rest = rest[1:]
		default:
			_, n := utf8.DecodeRuneInString(rest)
			b.WriteString(regexp.QuoteMeta(rest[:n]))
			rest = rest[n:]
		}
	}
	b.WriteString(`\z`)
	if i := strings.IndexAny(glob, "*?"); i >= 0 {
		glob = glob[:i]
	}
	pattern, err = regexp.Compile(b.String())
	if err != nil {
		err = fmt.Errorf("%w: the glob is too large", format.ErrInvalid)
	}
	return pattern, glob[:strings.LastIndexByte(glob, '/')+1], err
}

// DirList is the operation dir_list.
func (r *Reader) DirList(ctx context.Context, c *access.Caller, in DirList) (out DirListOutput, err error) {
	start := clock()
	ctx, done := timed(ctx, &err)
	defer done()
	repo, err := r.store.OpenRepo(ctx, c, in.Repo, "read")
	if err != nil {
		return out, err
	}
	// The other inputs that a cursor is bound to.
	bound := in
	bound.Rev, bound.Limit, bound.Cursor = "", 0, ""
	rev := in.Rev
	var after []byte
	var fromCursor format.ID
	if in.Cursor != "" {
		if fromCursor, after, err = decodeCursor(in.Cursor, opDirList, bound); err != nil {
			return out, err
		}
	}
	mcp := c.Via == "mcp"
	left := apiBytes
	if mcp {
		left = mcpBytes
	}
	if in.Limit < 0 {
		return out, fmt.Errorf("%w: limit counts from 1", format.ErrInvalid)
	}
	var dir []byte
	if in.Path != "" && in.Path != "/" {
		if dir, err = readPath(strings.TrimSuffix(in.Path, "/")); err != nil {
			return out, err
		}
	}
	var pattern *regexp.Regexp
	var fixed string
	if in.Glob != "" {
		if pattern, fixed, err = globPattern(in.Glob); err != nil {
			return out, err
		}
	}
	at, err := r.resolveAt(ctx, repo, rev, in.Cursor != "", fromCursor)
	if err != nil {
		return out, err
	}
	out.ChangesetID, out.Entries = at.ID(), []Entry{}
	if in.Cursor == "" {
		out.Ref = at.Ref()
	}
	if out.head, err = r.head(ctx, c, repo, at); err != nil {
		return DirListOutput{}, err
	}
	below := 0 // bytes of the paths that are dir and its "/"
	if len(dir) > 0 {
		below = len(dir) + 1
	}
	var enter func([]byte) bool
	if pattern != nil {
		enter = func(path []byte) bool {
			rel := string(path[below:]) + "/"
			return strings.HasPrefix(fixed, rel) || strings.HasPrefix(rel, fixed)
		}
	}
	// The walk stops early, so that there is time to answer.
	late, seen, more := start.Add(callTime*9/10), 0, false
	err = r.store.Walk(ctx, at, dir, after, enter, func(path []byte, e format.Entry) error {
		// One entry at least, so that each call moves on.
		if seen > 0 && clock().After(late) {
			more = true
			return fs.SkipAll
		}
		seen++
		isDir := e.Mode >= format.ModeDir
		if pattern == nil || !isDir && pattern.Match(path[below:]) {
			item := entryOf(e)
			if item.LFS, err = r.pointer(ctx, at, e); err != nil {
				return err
			}
			item.Name = PathOut(path)
			if pattern == nil && item.Name == string(path) {
				item.Name = item.Name[below:]
			}
			size := jsonBytes(item) + 1
			if mcp {
				size = len(item.line()) + 1
			}
			if in.Limit > 0 && len(out.Entries) == in.Limit || size > left && len(out.Entries) > 0 {
				more = true
				return fs.SkipAll
			}
			left -= size
			out.Entries = append(out.Entries, item)
		}
		after = append(after[:0:0], path...)
		if isDir {
			after = append(after, '/')
		}
		return nil
	})
	switch {
	case err == nil:
	// What was found is an answer, and the cursor goes on from there.
	case errors.Is(ctx.Err(), context.DeadlineExceeded) && seen > 0:
		more, err = true, nil
	default:
		return DirListOutput{}, err
	}
	if more {
		out.Cursor = encodeCursor(opDirList, out.ChangesetID, bound, after)
	}
	return out, nil
}

func entryOf(e format.Entry) Entry {
	item := Entry{Type: "file", Executable: e.Mode == format.ModeExecutable}
	switch {
	case e.Mode >= format.ModeDir:
		item.Type = "dir"
	case e.Mode == format.ModeSubmodule:
		item.Type, item.SubmoduleID = "submodule", &e.Git
	default:
		if e.Mode == format.ModeLink {
			item.Type = "link"
		}
		item.Size = &e.Size
	}
	return item
}

// line is the entry in the text for an agent.
func (e Entry) line() string {
	s := "== " + show(e.Name)
	switch e.Type {
	case "dir":
		return s + "/"
	case "submodule":
		return s + "  submodule at " + e.SubmoduleID.String()
	case "link":
		s += "  link"
	}
	s = fmt.Sprintf("%s  %d bytes", s, *e.Size)
	if e.LFS != nil {
		s += "  " + lfsNote(e.LFS)
	}
	if e.Executable {
		s += "  executable"
	}
	return s
}

// Text is the answer for an agent.
func (o DirListOutput) Text() string {
	var b strings.Builder
	o.head.write(&b, o.ChangesetID, o.Ref)
	for _, e := range o.Entries {
		b.WriteString(e.line() + "\n")
	}
	switch {
	case o.Cursor == "" && len(o.Entries) == 0:
		b.WriteString("== no entries\n")
	case o.Cursor == "":
		b.WriteString("== end of results\n")
	case len(o.Entries) == 0:
		b.WriteString("== no match yet; more to scan, cursor " + o.Cursor + "\n")
	default:
		b.WriteString("== more: cursor " + o.Cursor + "\n")
	}
	return b.String()
}
