package read

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	maxPattern  = 1000 // bytes
	maxProgram  = 1000 // instructions
	searched    = 4 << 20
	scanPiece   = 64 << 10
	shownMatch  = 300 // bytes of a line, over MCP
	maxAround   = 5
	maxWords    = 8
	leastWord   = 3 // bytes
	readWorkers = 2
)

var searchTime = 2 * time.Second // a variable only for the tests

// Search is the input of search.
type Search struct {
	Repo       string `json:"repo"`
	Rev        string `json:"rev,omitempty"`
	Pattern    string `json:"pattern" jsonschema:"RE2 regular expression, matched within one line"`
	Literal    bool   `json:"literal,omitempty" jsonschema:"pattern is plain text"`
	IgnoreCase bool   `json:"ignore_case,omitempty"`
	Glob       string `json:"glob,omitempty" jsonschema:"only these files, such as src/**/*.go"`
	Context    int    `json:"context,omitempty" jsonschema:"lines around a match, 0 to 5"`
	FilesOnly  bool   `json:"files_only,omitempty" jsonschema:"only paths and the number of matching lines"`
	Cursor     string `json:"cursor,omitempty"`
}

// SearchLine is a matching line, or one around it.
type SearchLine struct {
	Line    int    `json:"line"`
	Text    string `json:"text"`
	Context bool   `json:"context,omitempty"`
}

// SearchFile is a file with matches: their lines, or their number.
type SearchFile struct {
	Path    string       `json:"path"`
	Lines   []SearchLine `json:"lines,omitempty"`
	Matches int          `json:"matches,omitempty"` // with files_only
}

// Skipped is a file that was not searched.
type Skipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"` // binary, too_large, blocked or unreadable
}

// SearchOutput is the answer of search. ScannedFiles counts from the first
// page on.
type SearchOutput struct {
	ChangesetID  format.ID    `json:"changeset_id"`
	Ref          string       `json:"ref,omitempty"`
	Files        []SearchFile `json:"files"`
	ScannedFiles int          `json:"scanned_files"`
	Skipped      []Skipped    `json:"skipped,omitempty"`
	Cursor       string       `json:"cursor,omitempty"`
	head         head
}

// matcher is a compiled pattern.
type matcher struct {
	re    *regexp.Regexp
	words [][]byte // every match has one of them; nil: unknown
	fold  bool     // the words are lower case, and are looked for in lower case
}

func newMatcher(pattern string, literal, ignoreCase bool) (*matcher, error) {
	bad := func(why string) error { return fmt.Errorf("%w: %s", format.ErrInvalid, why) }
	switch {
	case pattern == "" || len(pattern) > maxPattern:
		return nil, bad("pattern has 1 to 1000 bytes")
	case strings.Contains(pattern, "\n"):
		return nil, bad("a match never spans lines")
	}
	if literal {
		pattern = regexp.QuoteMeta(pattern)
	}
	expr := "(?m)(?:" + pattern + ")"
	if ignoreCase {
		expr = "(?i)" + expr
	}
	tree, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return nil, bad("the pattern is not a regular expression of RE2: " + strings.TrimPrefix(err.Error(), "error parsing regexp: "))
	}
	var walk func(*syntax.Regexp) error
	walk = func(t *syntax.Regexp) error {
		switch {
		case t.Op == syntax.OpBeginText || t.Op == syntax.OpEndText:
			return bad("use ^ and $")
		case t.Op == syntax.OpLiteral && slices.Contains(t.Rune, '\n'):
			return bad("a match never spans lines")
		}
		for _, sub := range t.Sub {
			if err := walk(sub); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(tree); err != nil {
		return nil, err
	}
	words, fold := fixedWords(tree)
	program, err := syntax.Compile(tree.Simplify())
	if err != nil || len(program.Inst) > maxProgram {
		return nil, bad("pattern too large")
	}
	m := &matcher{fold: fold || ignoreCase}
	if m.re, err = regexp.Compile(expr); err != nil {
		return nil, bad("pattern too large")
	}
	for _, w := range words {
		// shortcut: lower case is ASCII only, so a folded word with other
		// letters is not used and the expression alone runs.
		if len(w) < leastWord || m.fold && strings.ContainsFunc(w, func(r rune) bool { return r > unicode.MaxASCII }) {
			m.words = nil
			break
		}
		if m.fold {
			m.words = append(m.words, lower([]byte(w)))
		} else {
			m.words = append(m.words, []byte(w))
		}
	}
	return m, nil
}

// fixedWords gives a set of texts of which every match of the tree holds one;
// nil: there is no such set.
func fixedWords(t *syntax.Regexp) (words []string, fold bool) {
	switch t.Op {
	case syntax.OpLiteral:
		return []string{string(t.Rune)}, t.Flags&syntax.FoldCase != 0
	case syntax.OpCapture, syntax.OpPlus:
		return fixedWords(t.Sub[0])
	case syntax.OpRepeat:
		if t.Min > 0 {
			return fixedWords(t.Sub[0])
		}
	case syntax.OpConcat:
		// The part whose shortest word is longest.
		best := 0
		for _, sub := range t.Sub {
			w, f := fixedWords(sub)
			if len(w) == 0 {
				continue
			}
			shortest := math.MaxInt
			for _, s := range w {
				shortest = min(shortest, len(s))
			}
			if shortest > best {
				best, words, fold = shortest, w, f
			}
		}
	case syntax.OpAlternate:
		for _, sub := range t.Sub {
			w, f := fixedWords(sub)
			if len(w) == 0 || len(words)+len(w) > maxWords {
				return nil, false
			}
			words, fold = append(words, w...), fold || f
		}
	}
	return words, fold
}

// lower makes ASCII letters lower case and keeps every offset.
func lower(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		out[i] = c
	}
	return out
}

type match struct {
	line       int // from 1
	start, end int // of the line in the data
}

// piece searches the lines of data[from:to], which starts at the line number.
func (m *matcher) piece(data []byte, from, to, number int, found *[]match) {
	piece := data[from:to]
	look := piece
	if m.fold && m.words != nil {
		look = lower(piece)
	}
	next := make([]int, len(m.words)) // the next hit of each word
	for i := range next {
		next[i] = -1
	}
	counted := 0
	for off := 0; off < len(piece); {
		hit := off
		if m.words != nil {
			hit = len(piece)
			for i, w := range m.words {
				if next[i] < off {
					if at := bytes.Index(look[off:], w); at >= 0 {
						next[i] = off + at
					} else {
						next[i] = len(piece)
					}
				}
				hit = min(hit, next[i])
			}
			if hit == len(piece) {
				return
			}
		}
		start := bytes.LastIndexByte(piece[:hit], '\n') + 1
		end := len(piece)
		if i := bytes.IndexByte(piece[hit:], '\n'); i >= 0 {
			end = hit + i
		}
		number += bytes.Count(piece[counted:start], []byte{'\n'})
		counted = start
		// Only the first 64 KiB of a long line are searched.
		if line := piece[start:min(end, start+scanPiece)]; m.re.Match(line) {
			*found = append(*found, match{number, from + start, from + end})
		}
		off = end + 1
	}
}

// scan searches data from the line number first on. It stops between two pieces
// when stop says so, and returns the number of the next line; 0: the end.
func (m *matcher) scan(data []byte, first int, stop func() bool) (found []match, next int) {
	from, number := 0, 1
	for ; number < first && from < len(data); number++ {
		i := bytes.IndexByte(data[from:], '\n')
		if i < 0 {
			return nil, 0
		}
		from += i + 1
	}
	for from < len(data) {
		if stop() {
			return found, number
		}
		to := len(data)
		if to-from > scanPiece {
			if i := bytes.LastIndexByte(data[from:from+scanPiece], '\n'); i >= 0 {
				to = from + i + 1
			} else if i := bytes.IndexByte(data[from+scanPiece:], '\n'); i >= 0 {
				to = from + scanPiece + i + 1 // one long line
			}
		}
		m.piece(data, from, to, number, &found)
		number += bytes.Count(data[from:to], []byte{'\n'})
		from = to
	}
	return found, 0
}

type searchItem struct {
	path  []byte
	entry format.Entry
	done  chan struct{} // closed when the three below are set
	data  []byte
	skip  string
	err   error
}

func (r *Reader) load(ctx context.Context, at *store.Readable, i *searchItem) {
	defer close(i.done)
	if i.entry.Size > searched {
		i.skip = "too_large"
		return
	}
	f, _, err := r.store.OpenContent(ctx, at.Repo(), at.Pool(), i.entry.ID)
	if err == nil {
		defer f.Close()
		i.data, err = io.ReadAll(io.LimitReader(f, searched))
	}
	switch {
	case errors.Is(err, store.ErrBlocked):
		i.skip = "blocked"
	case err != nil && ctx.Err() == nil && (errors.Is(err, db.ErrUnavailable) || errors.Is(err, format.ErrDamaged)):
		slog.ErrorContext(ctx, "a content cannot be read", "content_id", i.entry.ID, "error", err)
		i.skip = "unreadable"
	case err != nil:
		i.err = err
	case bytes.IndexByte(i.data[:min(len(i.data), binaryHead)], 0) >= 0:
		i.skip = "binary"
	}
}

// readAhead walks the files behind after that fit and loads them, two at a time,
// in path order. The function it returns stops it.
func (r *Reader) readAhead(ctx context.Context, at *store.Readable, first []byte, after []byte,
	pattern *regexp.Regexp, fixed string) (<-chan *searchItem, func() error) {
	ctx, cancel := context.WithCancel(ctx)
	items := make(chan *searchItem, readWorkers)
	work := make(chan *searchItem)
	var group sync.WaitGroup
	for range readWorkers {
		group.Go(func() {
			for i := range work {
				r.load(ctx, at, i)
			}
		})
	}
	var walkErr error
	send := func(path []byte, e format.Entry) error {
		if e.Mode != format.ModeFile && e.Mode != format.ModeExecutable || pattern != nil && !pattern.Match(path) {
			return nil
		}
		i := &searchItem{path: path, entry: e, done: make(chan struct{})}
		select {
		case work <- i:
		case <-ctx.Done():
			return fs.SkipAll
		}
		select {
		case items <- i:
		case <-ctx.Done():
			return fs.SkipAll
		}
		return nil
	}
	group.Go(func() {
		defer close(items)
		defer close(work)
		if first != nil {
			e, err := r.store.Lookup(ctx, at, first)
			if err == nil {
				err = send(first, e)
			}
			if err != nil {
				walkErr = err
				return
			}
		}
		enter := func(path []byte) bool {
			rel := string(path) + "/"
			return strings.HasPrefix(fixed, rel) || strings.HasPrefix(rel, fixed)
		}
		walkErr = r.store.Walk(ctx, at, nil, after, enter, send)
	})
	return items, func() error {
		cancel()
		for range items {
		}
		group.Wait()
		if errors.Is(walkErr, context.Canceled) {
			return nil
		}
		return walkErr
	}
}

// around cuts a line for an agent to 300 bytes around the match.
func (m *matcher) around(line []byte, mcp bool) string {
	line = line[:min(len(line), scanPiece)]
	if !mcp || len(line) <= shownMatch {
		s, _ := lossy(string(line))
		return s
	}
	from := 0
	if at := m.re.FindIndex(line); at != nil {
		from = max(0, min(at[0]-shownMatch/2, len(line)-shownMatch))
	}
	s := strings.ToValidUTF8(string(line[from:from+shownMatch]), "")
	if from > 0 {
		s = "…" + s
	}
	if from+shownMatch < len(line) {
		s += "…"
	}
	return s
}

// lines gives the matches of a file with the lines around them, until left is
// used. rest is the line of the first match that did not fit; 0: all did.
func (m *matcher) lines(data []byte, found []match, around int, left *int, one, mcp bool) (out []SearchLine, rest int) {
	done := 0 // the last line that is in out
	for i, f := range found {
		var group []SearchLine
		// The lines before, from the text above the match.
		start, number := f.start, f.line
		for number > f.line-around && number-1 > done && start > 0 {
			start = bytes.LastIndexByte(data[:start-1], '\n') + 1
			number--
			end := start + bytes.IndexByte(data[start:], '\n')
			group = append(group, SearchLine{Line: number, Text: m.around(data[start:end], mcp), Context: true})
		}
		slices.Reverse(group)
		group = append(group, SearchLine{Line: f.line, Text: m.around(data[f.start:f.end], mcp)})
		end, last := f.end, f.line
		for last < f.line+around && end+1 < len(data) && (i+1 == len(found) || last+1 < found[i+1].line) {
			start := end + 1
			end = len(data)
			if j := bytes.IndexByte(data[start:], '\n'); j >= 0 {
				end = start + j
			}
			last++
			group = append(group, SearchLine{Line: last, Text: m.around(data[start:end], mcp), Context: true})
		}
		size := 0
		for _, l := range group {
			if mcp {
				size += len(show(l.Text)) + 10
			} else {
				size += jsonBytes(l) + 1
			}
		}
		if size > *left && !(one && len(out) == 0) {
			return out, f.line
		}
		*left -= size
		out, done = append(out, group...), last
	}
	return out, 0
}

// Search is the operation search.
func (r *Reader) Search(ctx context.Context, c *access.Caller, in Search) (out SearchOutput, err error) {
	late := clock().Add(searchTime)
	ctx, done := timed(ctx, &err)
	defer done()
	repo, err := r.store.OpenRepo(ctx, c, in.Repo, "read")
	if err != nil {
		return out, err
	}
	if in.Context < 0 || in.Context > maxAround {
		return out, fmt.Errorf("%w: context is 0 to %d", format.ErrInvalid, maxAround)
	}
	m, err := newMatcher(in.Pattern, in.Literal, in.IgnoreCase)
	if err != nil {
		return out, err
	}
	var pattern *regexp.Regexp
	var fixed string
	if in.Glob != "" {
		if pattern, fixed, err = globPattern(in.Glob); err != nil {
			return out, err
		}
	}
	// The position of a cursor: the files scanned, the next line of the file (0:
	// the file is done), its matches so far and its path.
	bound := in
	bound.Rev, bound.Cursor = "", ""
	var fromCursor format.ID
	var last []byte
	scanned, line, counted := 0, 0, 0
	if in.Cursor != "" {
		var position []byte
		if fromCursor, position, err = decodeCursor(in.Cursor, opSearch, bound); err != nil {
			return out, err
		}
		var numbers [3]int
		for i := range numbers {
			n, size := binary.Uvarint(position)
			if size <= 0 || n > math.MaxInt32 {
				return out, fmt.Errorf("%w: the cursor cannot be read", format.ErrInvalid)
			}
			numbers[i], position = int(n), position[size:]
		}
		scanned, line, counted, last = numbers[0], numbers[1], numbers[2], position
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
	out = SearchOutput{ChangesetID: at.ID(), Files: []SearchFile{}}
	if in.Cursor == "" {
		out.Ref = at.Ref()
	}
	if out.head, err = r.head(ctx, c, repo, at); err != nil {
		return SearchOutput{}, err
	}
	mcp := c.Via == "mcp"
	left := apiBytes
	if mcp {
		left = mcpBytes
	}
	var first []byte
	if line > 0 {
		first = last
	}
	items, stop := r.readAhead(ctx, at, first, last, pattern, fixed)
	more := false
	progress := false
	// The time is checked before each piece, but one piece is always searched.
	over := func() bool {
		if !progress {
			progress = true
			return false
		}
		return clock().After(late) || ctx.Err() != nil
	}
	var failed error
	for i := range items {
		<-i.done
		if i.err != nil {
			failed = i.err
			break
		}
		from := 1
		if line > 0 && bytes.Equal(i.path, first) {
			from = line
		} else {
			counted = 0
		}
		if progress && (clock().After(late) || left <= 0) {
			more = true
			break
		}
		if i.skip != "" {
			progress = true
			scanned++
			out.Skipped = append(out.Skipped, Skipped{PathOut(i.path), i.skip})
			left -= len(i.path) + 40
			last, line = i.path, 0
			continue
		}
		found, next := m.scan(i.data, from, over)
		f := SearchFile{Path: PathOut(i.path)}
		rest := 0
		switch {
		case in.FilesOnly:
			counted += len(found)
			if next == 0 && counted > 0 {
				f.Matches = counted
				size := len(f.Path) + 30
				if size > left && len(out.Files) > 0 {
					more = true
				} else {
					left -= size
					out.Files = append(out.Files, f)
				}
			}
		case len(found) > 0:
			left -= len(f.Path) + 20
			f.Lines, rest = m.lines(i.data, found, in.Context, &left, len(out.Files) == 0, mcp)
			if len(f.Lines) > 0 {
				out.Files = append(out.Files, f)
			}
		}
		if more {
			break // the file is searched again
		}
		if rest > 0 {
			next = rest
		}
		if next > 0 {
			more, last, line = true, i.path, next
			break
		}
		scanned++
		last, line, counted = i.path, 0, 0
	}
	walkErr := stop()
	// The call ran out of time between two files: what was found is an answer.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) && progress {
		more, failed, walkErr = true, nil, nil
	}
	if err := cmp.Or(failed, walkErr, ctx.Err()); err != nil && !more {
		return SearchOutput{}, err
	}
	out.ScannedFiles = scanned
	if more {
		position := binary.AppendUvarint(nil, uint64(scanned))
		position = binary.AppendUvarint(position, uint64(line))
		position = binary.AppendUvarint(position, uint64(counted))
		out.Cursor = encodeCursor(opSearch, out.ChangesetID, bound, append(position, last...))
	}
	return out, nil
}

func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// Text is the answer for an agent.
func (o SearchOutput) Text() string {
	var head strings.Builder
	o.head.write(&head, o.ChangesetID, o.Ref)
	var b strings.Builder
	b.WriteString(strings.Replace(head.String(), "\n", "  "+thousands(o.ScannedFiles)+" files scanned\n", 1))
	for _, f := range o.Files {
		if f.Matches > 0 {
			fmt.Fprintf(&b, "== %s  matching lines: %d\n", show(f.Path), f.Matches)
			continue
		}
		b.WriteString("== " + show(f.Path) + "\n")
		for _, l := range f.Lines {
			mark := ""
			if l.Context {
				mark = "-"
			}
			fmt.Fprintf(&b, "%d%s\t%s\n", l.Line, mark, show(strings.TrimSuffix(l.Text, "\r")))
		}
	}
	for _, s := range o.Skipped {
		fmt.Fprintf(&b, "== skipped %s: %s\n", show(s.Path), s.Reason)
	}
	switch {
	case o.Cursor == "" && len(o.Files) == 0:
		b.WriteString("== no match\n")
	case o.Cursor == "":
		b.WriteString("== end of results\n")
	case len(o.Files) == 0:
		b.WriteString("== no match in the first " + thousands(o.ScannedFiles) + " files; more to scan, cursor " + o.Cursor + "\n")
	default:
		b.WriteString("== more: cursor " + o.Cursor + "\n")
	}
	return b.String()
}
