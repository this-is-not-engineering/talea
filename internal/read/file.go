package read

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	maxFiles   = 20
	longLine   = 2000 // over MCP
	binaryHead = 8000 // git's rule: a NUL in so many first bytes
)

// FileRead is the input of file_read.
type FileRead struct {
	Repo     string    `json:"repo"`
	Rev      string    `json:"rev,omitempty"`
	Files    []FileReq `json:"files" jsonschema:"1 to 20"`
	LFS      bool      `json:"lfs,omitempty" jsonschema:"read the object behind an LFS pointer"`
	MaxBytes int       `json:"max_bytes,omitempty" jsonschema:"default 24576, up to 262144"`
}

// FileReq asks for one file or some of its lines.
type FileReq struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	MaxLines  int    `json:"max_lines,omitempty"`
}

// Error is what went wrong with one file of a call.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// File is one file of the answer of file_read.
type File struct {
	Path      string     `json:"path"`
	ContentID *format.ID `json:"content_id,omitempty"`
	Size      *int64     `json:"size,omitempty"`
	StartLine int        `json:"start_line,omitempty"`
	// Text has the bytes of the lines with their line ends.
	Text       string  `json:"text,omitempty"`
	NextLine   int     `json:"next_line,omitempty"`
	TotalLines *int    `json:"total_lines,omitempty"` // only if the end was reached
	Lossy      bool    `json:"lossy,omitempty"`
	EOL        string  `json:"eol,omitempty"` // "crlf": every line of the file ends so
	Omitted    string  `json:"omitted,omitempty"`
	Link       *string `json:"link,omitempty"`
	// LFS: the file is a pointer; with "lfs" the other fields but content_id
	// speak of its object.
	LFS   *store.LFS `json:"lfs,omitempty"`
	Error *Error     `json:"error,omitempty"`
}

// FileReadOutput is the answer of file_read.
type FileReadOutput struct {
	ChangesetID format.ID `json:"changeset_id"`
	Ref         string    `json:"ref,omitempty"`
	Files       []File    `json:"files"`
	head        head
}

// FileRead is the operation file_read.
func (r *Reader) FileRead(ctx context.Context, c *access.Caller, in FileRead) (out FileReadOutput, err error) {
	ctx, done := timed(ctx, &err)
	defer done()
	repo, at, err := r.open(ctx, c, in.Repo, in.Rev)
	if err != nil {
		return out, err
	}
	mcp := c.Via == "mcp"
	left, most := apiBytes, apiBytes
	if mcp {
		left, most = mcpBytes, mcpMaxBytes
	}
	if len(in.Files) == 0 || len(in.Files) > maxFiles {
		return out, fmt.Errorf("%w: files has 1 to %d entries", format.ErrInvalid, maxFiles)
	}
	if in.MaxBytes < 0 || in.MaxBytes > most {
		return out, fmt.Errorf("%w: max_bytes is at most %d", format.ErrInvalid, most)
	}
	if in.MaxBytes > 0 {
		left = in.MaxBytes
	}
	for _, f := range in.Files {
		if f.StartLine < 0 || f.MaxLines < 0 {
			return out, fmt.Errorf("%w: start_line and max_lines count from 1", format.ErrInvalid)
		}
	}
	left = max(0, left-200) // the first line of the text
	out.ChangesetID, out.Ref = at.ID(), at.Ref()
	if out.head, err = r.head(ctx, c, repo, at); err != nil {
		return FileReadOutput{}, err
	}
	for i, req := range in.Files {
		// What a small file does not use goes to the later ones.
		share := left / (len(in.Files) - i)
		f, used, err := r.file(ctx, at, req, share, mcp, in.LFS)
		if err != nil {
			return FileReadOutput{}, err
		}
		left = max(0, left-used)
		out.Files = append(out.Files, f)
	}
	return out, nil
}

// failed is the entry of a file that could not be read while the others can.
func failed(f File, code, message string) (File, int, error) {
	f.Error = &Error{code, message}
	return f, len(f.Path) + len(message) + 40, nil
}

// file reads one file in at most about share bytes of the answer. It returns the
// bytes that it used.
func (r *Reader) file(ctx context.Context, at *store.Readable, req FileReq, share int, mcp, lfs bool) (File, int, error) {
	f := File{Path: req.Path}
	path, err := readPath(req.Path)
	if err != nil {
		return failed(f, "invalid", strings.TrimPrefix(err.Error(), "invalid: "))
	}
	f.Path = PathOut(path)
	entry, err := r.store.Lookup(ctx, at, path)
	switch {
	case errors.Is(err, access.ErrNotFound):
		return failed(f, "not_found", "no such path at this revision")
	case err != nil:
		return f, 0, err
	case entry.Mode == format.ModeSubmodule:
		return failed(f, "invalid", fmt.Sprintf("%s is a submodule at commit %s; its URL is in .gitmodules", f.Path, entry.Git))
	case entry.Mode >= format.ModeDir:
		return failed(f, "invalid", f.Path+" is a directory")
	}
	size := int64(entry.Size)
	f.ContentID, f.Size = &entry.ID, &size
	// The lines of the server around the text.
	used := len(f.Path) + 160
	id := entry.ID
	if f.LFS, err = r.pointer(ctx, at, entry); err != nil {
		return f, 0, err
	}
	if f.LFS != nil {
		used += 120
		if lfs {
			if !f.LFS.Available {
				return failed(f, "not_found", noObject)
			}
			id, size = f.LFS.OID, f.LFS.Size
		}
	}
	content, stored, err := r.store.OpenContent(ctx, at.Repo(), at.Pool(), id)
	if errors.Is(err, store.ErrBlocked) {
		f.Omitted = "blocked"
		return f, used, nil
	}
	if err != nil {
		return r.unreadable(ctx, f, err)
	}
	defer content.Close()
	size = stored // a pointer only claims the size of its object
	in := bufio.NewReaderSize(content, 64<<10)
	if entry.Mode == format.ModeLink {
		target, err := io.ReadAll(io.LimitReader(in, format.MaxPath+1))
		if err != nil {
			return r.unreadable(ctx, f, err)
		}
		link := PathOut(target[:min(len(target), format.MaxPath)])
		f.Link = &link
		return f, used + len(link), nil
	}
	start, err := in.Peek(binaryHead)
	if err != nil && err != io.EOF {
		return r.unreadable(ctx, f, err)
	}
	if bytes.IndexByte(start, 0) >= 0 {
		f.Omitted = "binary"
		return f, used, nil
	}
	n, err := lines(ctx, in, req, share-used, mcp, &f)
	if err != nil {
		if ctx.Err() != nil {
			return f, 0, err
		}
		return r.unreadable(ctx, f, err)
	}
	return f, used + n, nil
}

// unreadable is a content that the store has a row for and cannot give. The log
// line is the alarm: the message for the caller has no path of the server.
func (r *Reader) unreadable(ctx context.Context, f File, err error) (File, int, error) {
	switch {
	case ctx.Err() != nil:
		return f, 0, err
	case errors.Is(err, access.ErrNotFound):
		return failed(f, "not_found", "no such path at this revision")
	}
	slog.ErrorContext(ctx, "a content cannot be read", "content_id", f.ContentID, "error", err)
	f.Text, f.StartLine, f.NextLine = "", 0, 0
	return failed(f, "unavailable", db.ErrUnavailable.Error()+": the content cannot be read now")
}

// nextLine reads one line and keeps its first keep bytes. n is the length
// without the line end.
func nextLine(in *bufio.Reader, keep int) (data []byte, n int, end string, err error) {
	var last [2]byte
	for {
		chunk, err := in.ReadSlice('\n')
		n += len(chunk)
		data = append(data, chunk[:min(len(chunk), keep-len(data))]...)
		switch len(chunk) {
		case 0:
		case 1:
			last = [2]byte{last[1], chunk[0]}
		default:
			last = [2]byte(chunk[len(chunk)-2:])
		}
		switch {
		case err == bufio.ErrBufferFull:
			continue
		case err == io.EOF && n == 0:
			return nil, 0, "", io.EOF
		case err != nil && err != io.EOF:
			return nil, 0, "", err
		}
		switch {
		case last[1] != '\n':
		case last[0] == '\r':
			n, end = n-2, "\r\n"
		default:
			n, end = n-1, "\n"
		}
		return data[:min(len(data), n)], n, end, nil
	}
}

// cut keeps at most keep bytes of a line of n bytes, not half a character, and
// says how much is left out.
func cut(data []byte, n, keep int) string {
	keep = min(keep, len(data))
	for range utf8.UTFMax - 1 {
		if r, size := utf8.DecodeLastRune(data[:keep]); r != utf8.RuneError || size != 1 {
			break
		}
		keep--
	}
	left := strconv.Itoa(n - keep)
	for i := len(left) - 3; i > 0; i -= 3 {
		left = left[:i] + "," + left[i:]
	}
	return string(data[:keep]) + " …[+" + left + " bytes]"
}

// cost is what a line takes of the size limit.
func cost(line, end string, number int, mcp bool) int {
	if !mcp {
		return jsonBytes(line+end) - 2
	}
	c := len(show(line)) + len(strconv.Itoa(number)) + 2
	if end == "\r\n" {
		c += len("<U+000D>") // shown only if the file has mixed line ends
	}
	return c
}

// lines fills the text of a file and what goes with it.
func lines(ctx context.Context, in *bufio.Reader, req FileReq, budget int, mcp bool, f *File) (int, error) {
	first := max(req.StartLine, 1)
	f.StartLine = first
	var text strings.Builder
	used, number, taken := 0, 0, 0
	stopped := false
	crlf, bare := false, false // line ends seen
	for {
		if number%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		keep := 0
		if !stopped && number+1 >= first {
			keep = max(budget, 0) + 256
		}
		data, n, end, err := nextLine(in, keep)
		if err == io.EOF {
			total := number
			f.TotalLines = &total
			break
		}
		if err != nil {
			return 0, err
		}
		number++
		crlf, bare = crlf || end == "\r\n", bare || end == "\n"
		if !stopped && number >= first {
			full := req.MaxLines > 0 && taken == req.MaxLines
			if !full {
				most := len(data)
				// One line that is asked for alone is cut only at the size limit.
				if mcp && req.MaxLines != 1 && n > longLine {
					most = min(most, longLine)
				}
				shorten := func() (string, bool) {
					if most < n {
						return lossy(cut(data, n, most))
					}
					return lossy(string(data))
				}
				line, bad := shorten()
				c := cost(line, end, number, mcp)
				// The first line is cut until it fits, so that a call moves on.
				for c > budget-used && taken == 0 && most > 32 {
					most = max(32, most*3/4)
					line, bad = shorten()
					c = cost(line, end, number, mcp)
				}
				if c > budget-used && taken > 0 {
					full = true
				} else {
					text.WriteString(line + end)
					used += c
					taken++
					f.Lossy = f.Lossy || bad
				}
			}
			if full {
				stopped = true
				f.NextLine = number
			}
		}
		// Whether every line ends in CRLF is a fact of the whole file.
		if stopped && (bare || !crlf) {
			break
		}
	}
	f.Text = text.String()
	if crlf && !bare {
		f.EOL = "crlf"
	}
	return used, nil
}

// Text is the answer for an agent.
func (o FileReadOutput) Text() string {
	var b strings.Builder
	o.head.write(&b, o.ChangesetID, o.Ref)
	for _, f := range o.Files {
		b.WriteString("== " + show(f.Path))
		if f.Error == nil && f.LFS != nil {
			b.WriteString("  " + lfsNote(f.LFS))
		}
		switch {
		case f.Error != nil:
			fmt.Fprintf(&b, "  %s: %s\n", f.Error.Code, show(strings.TrimPrefix(f.Error.Message, f.Error.Code+": ")))
			continue
		case f.Omitted != "":
			fmt.Fprintf(&b, "  omitted: %s, %d bytes  content %s\n", f.Omitted, *f.Size, f.ContentID)
			continue
		case f.Link != nil:
			fmt.Fprintf(&b, "  link to %s  content %s\n", show(*f.Link), f.ContentID)
			continue
		}
		var shown []string
		if f.Text != "" {
			shown = strings.Split(strings.TrimSuffix(f.Text, "\n"), "\n")
		}
		if len(shown) > 0 {
			fmt.Fprintf(&b, "  lines %d-%d", f.StartLine, f.StartLine+len(shown)-1)
		} else {
			b.WriteString("  no lines")
		}
		if f.TotalLines != nil {
			fmt.Fprintf(&b, " of %d", *f.TotalLines)
		}
		if f.EOL != "" {
			b.WriteString("  eol " + f.EOL)
		}
		if f.Lossy {
			b.WriteString("  lossy")
		}
		fmt.Fprintf(&b, "  content %s\n", f.ContentID)
		for i, line := range shown {
			if f.EOL == "crlf" && (i < len(shown)-1 || strings.HasSuffix(f.Text, "\n")) {
				line = strings.TrimSuffix(line, "\r")
			}
			fmt.Fprintf(&b, "%d\t%s\n", f.StartLine+i, show(line))
		}
		if f.NextLine > 0 {
			fmt.Fprintf(&b, "== more: start_line %d\n", f.NextLine)
		}
	}
	return b.String()
}
