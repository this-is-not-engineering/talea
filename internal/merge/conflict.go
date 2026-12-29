package merge

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"slices"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// The form of a conflict (merging.md, "Conflicts").

// Conflict is why a changeset cannot be combined.
type Conflict struct {
	How       How            `json:"how"`
	At        format.ID      `json:"at"`
	AtSubject string         `json:"at_subject"`
	Onto      format.ID      `json:"onto"`
	Done      []store.Pair   `json:"done"` // the operation fills in Done, Cursor and Next
	Conflicts []PathConflict `json:"conflicts"`
	Cursor    string         `json:"cursor,omitempty"`
	Next      Next           `json:"next"`

	since format.ID // first parent of At; zero: At is a root
}

// PathConflict is one path that needs a decision.
type PathConflict struct {
	Path      string `json:"path"`
	Kind      string `json:"kind"`
	Hunks     []Hunk `json:"hunks,omitempty"`
	DeletedOn string `json:"deleted_on,omitempty"` // "branch" or "change"
	MovedTo   string `json:"moved_to,omitempty"`
	OtherPath string `json:"other_path,omitempty"`
	Lossy     bool   `json:"lossy,omitempty"`
}

// Hunk is one place in a text that both sides changed.
type Hunk struct {
	N      int    `json:"n"`
	Line   int    `json:"line"`
	Before string `json:"before"`
	Base   string `json:"base"`
	Branch string `json:"branch"`
	Change string `json:"change"`
	After  string `json:"after"`
	Cut    bool   `json:"cut,omitempty"`
}

// Next is the call that goes on after a conflict.
type Next struct {
	Operation string  `json:"operation"`
	Arguments Combine `json:"arguments"`
	Text      string  `json:"text"`
}

const (
	hunkSide    = 4 << 10
	hunkContext = 3 // lines before and after
	// The room for conflicts in one answer. The text for an agent has at most
	// 24 KiB, /v1 4 MiB (reading.md).
	mcpConflicts = 20 << 10
	apiConflicts = 3 << 20
)

// shownText is a side of a hunk or its context as a string. A file with CRLF
// line ends is shown with plain line feeds, and bad bytes as U+FFFD.
func shownText(b []byte, crlf bool) (s string, cut bool) {
	if crlf {
		b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	}
	if len(b) > hunkSide {
		n := hunkSide
		for n > 0 && !utf8.RuneStart(b[n]) {
			n--
		}
		b, cut = b[:n], true
	}
	if utf8.Valid(b) {
		return string(b), cut
	}
	return string([]rune(string(b))), cut
}

// hunksOf gives the hunks of a merged text. line counts earlier hunks with their
// branch side.
func hunksOf(segs []Seg, crlf bool) (out []Hunk) {
	var view []byte // the merged file with the branch side of each hunk
	var at [][2]int // the range of each hunk in view
	var hunks []Seg
	for _, s := range segs {
		if !s.Conflict {
			view = append(view, s.Text...)
			continue
		}
		at = append(at, [2]int{len(view), len(view) + len(s.Branch)})
		view = append(view, s.Branch...)
		hunks = append(hunks, s)
	}
	line, counted := 1, 0
	for i, s := range hunks {
		from, to := at[i][0], at[i][1]
		line += bytes.Count(view[counted:from], []byte{'\n'})
		counted = from
		h := Hunk{N: i + 1, Line: line}
		h.Before, _ = shownText(view[lastLines(view[:from], hunkContext):from], crlf)
		h.After, _ = shownText(view[to:to+firstLines(view[to:], hunkContext)], crlf)
		var a, b, c bool
		h.Base, a = shownText(s.Base, crlf)
		h.Branch, b = shownText(s.Branch, crlf)
		h.Change, c = shownText(s.Change, crlf)
		h.Cut = a || b || c
		out = append(out, h)
	}
	return out
}

// lastLines is where the last n lines of b begin.
func lastLines(b []byte, n int) int {
	end := len(b)
	for ; n > 0 && end > 0; n-- {
		end = bytes.LastIndexByte(b[:end-1], '\n') + 1
	}
	return end
}

// firstLines is the length of the first n lines of b.
func firstLines(b []byte, n int) (size int) {
	for ; n > 0 && size < len(b); n-- {
		i := bytes.IndexByte(b[size:], '\n')
		if i < 0 {
			return len(b)
		}
		size += i + 1
	}
	return size
}

func jsonSize(v any) int {
	data, _ := json.Marshal(v) // structs of strings and ids
	return len(data)
}

// page leaves all paths and kinds, and the hunks from number skip on while they
// fit into size bytes. It gives the number of the first hunk that stayed out at
// the end; 0: none.
func page(conflicts []PathConflict, skip, size int) (next int) {
	for _, c := range conflicts {
		c.Hunks = nil
		size -= jsonSize(c)
	}
	number, shown := 0, 0
	for i := range conflicts {
		var keep []Hunk
		for _, h := range conflicts[i].Hunks {
			if number >= skip && next == 0 {
				// One hunk goes in every page, so that paging ends.
				if size -= jsonSize(h); size < 0 && shown > 0 {
					next = number
				} else {
					keep, shown = append(keep, h), shown+1
				}
			}
			number++
		}
		conflicts[i].Hunks = keep
	}
	return next
}

// A cursor is a position and never a permission (reading.md). Its operation byte
// stands apart from those of the read operations.
const opCombine = 64

func cursorHead(at format.ID, args Combine) []byte {
	args.Cursor, args.Resolve = "", nil
	data, _ := json.Marshal(args)
	sum := sha256.Sum256(data)
	return append(append([]byte{1, opCombine}, at[:]...), sum[:8]...)
}

func encodeCursor(at format.ID, args Combine, hunk int) string {
	return base64.RawURLEncoding.EncodeToString(binary.AppendUvarint(cursorHead(at, args), uint64(hunk)))
}

// decodeCursor gives the number of the first hunk to show.
func decodeCursor(s string, at format.ID, args Combine) (int, error) {
	head := cursorHead(at, args)
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil && bytes.HasPrefix(b, head) {
		if hunk, n := binary.Uvarint(b[len(head):]); n == len(b)-len(head) && hunk <= math.MaxInt32 {
			return int(hunk), nil
		}
	}
	return 0, badField("cursor", "cursor", "the cursor belongs to another call or cannot be read")
}

// conflictError is the answer "conflict" of changeset_combine and land. done are
// the finished changesets below At, args the call that goes on, via the door of
// the caller, skip the number of hunks that an earlier page showed.
func conflictError(c *Conflict, done []store.Pair, args Combine, via string, skip int) *Error {
	c.Done = append([]store.Pair{}, done...)
	size := apiConflicts
	if via == "mcp" {
		size = mcpConflicts
	}
	if next := page(c.Conflicts, skip, size); next > 0 {
		c.Cursor = encodeCursor(c.At, args, next)
	}
	c.Next = Next{"changeset_combine", args, "Send this call with resolve[] for each path. Then land the new head."}
	var paths []string
	for _, p := range c.Conflicts {
		paths = append(paths, p.Path)
	}
	details := map[string]any{"how": c.How, "at": c.At, "at_subject": c.AtSubject, "onto": c.Onto,
		"done": c.Done, "conflicts": c.Conflicts, "next": c.Next}
	if c.Cursor != "" {
		details["cursor"] = c.Cursor
	}
	return refuse(access.ErrConflict, details, "changeset %s conflicts in %s", c.At.String()[:12], shown(slices.Clip(paths)))
}
