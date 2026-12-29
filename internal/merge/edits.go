package merge

import (
	"bytes"
	"slices"
	"strings"
	"unicode/utf8"
)

// Edit replaces Old, which stands exactly once in the parent's file, by New.
type Edit struct {
	Old string `json:"old"`
	New string `json:"new"`
}

// Fault is one entry of details.paths. writing.md, "Errors" has the reasons.
type Fault struct {
	Path   string `json:"path"` // as the caller sent it
	Reason string `json:"reason"`
	Edit   int    `json:"edit,omitempty"`  // number of the edit, from 1
	Lines  []int  `json:"lines,omitempty"` // for old_not_unique
	Other  string `json:"other,omitempty"` // for case_clash
	Text   string `json:"text,omitempty"`  // for git_check
}

// binaryHead is git's rule: a file with a NUL in its first bytes is binary.
const binaryHead = 8000

// ApplyEdits finds every old text in b, the parent's file, never in the result
// of another edit. It leaves Path of a fault empty. The caller fills it in.
func ApplyEdits(b []byte, edits []Edit) (out []byte, faults []Fault) {
	if bytes.IndexByte(b[:min(len(b), binaryHead)], 0) >= 0 {
		return nil, []Fault{{Reason: "binary"}}
	}
	crlf, text := crlfFile(b), utf8.Valid(b)
	type span struct {
		from, to, edit int
		new            string
	}
	var spans []span
	for i, e := range edits {
		old, next := e.Old, e.New
		if crlf {
			old, next = toCRLF(old), toCRLF(next)
		}
		f := Fault{Edit: i + 1}
		switch {
		case old == "":
			f.Reason = "old_empty"
		// The caller saw U+FFFD for each wrong byte of such a file.
		case strings.ContainsRune(old, '\uFFFD') || !text && strings.ContainsRune(next, '\uFFFD'):
			f.Reason = "replacement_character"
		default:
			switch at := places(b, []byte(old), 5); len(at) {
			case 0:
				f.Reason = "old_not_found"
			case 1:
				spans = append(spans, span{at[0], at[0] + len(old), i + 1, next})
				continue
			default:
				f.Reason = "old_not_unique"
				for _, p := range at {
					f.Lines = append(f.Lines, 1+bytes.Count(b[:p], []byte{'\n'}))
				}
			}
		}
		faults = append(faults, f)
	}
	slices.SortFunc(spans, func(a, b span) int { return a.from - b.from })
	// The spans may touch. They may not share a byte.
	for i := 1; i < len(spans); i++ {
		if spans[i].from < spans[i-1].to {
			faults = append(faults, Fault{Reason: "edits_overlap", Edit: max(spans[i].edit, spans[i-1].edit)})
			break
		}
	}
	if faults != nil {
		return nil, faults
	}
	out, done := []byte{}, 0
	for _, s := range spans {
		out = append(append(out, b[done:s.from]...), s.new...)
		done = s.to
	}
	return append(out, b[done:]...), nil
}

// places gives the first n starts of old in b, those that overlap included.
func places(b, old []byte, n int) (at []int) {
	for from := 0; len(at) < n; {
		i := bytes.Index(b[from:], old)
		if i < 0 {
			break
		}
		at = append(at, from+i)
		from += i + 1
	}
	return at
}

// crlfFile: every line of b ends in CRLF, and there is one. Such a file is shown
// with plain line feeds (reading.md).
func crlfFile(b []byte) bool {
	n := bytes.Count(b, []byte("\n"))
	return n > 0 && n == bytes.Count(b, []byte("\r\n"))
}

func toCRLF(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}
