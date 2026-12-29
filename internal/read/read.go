// Package read answers the questions about one revision: files, directories, a
// changeset and the drafts of a repository. docs/design/reading.md is the
// specification. Each operation asks the right to read the repository first and
// then takes a store.Readable, so a thing that is hidden and a thing that is
// missing give the same answer. The queries are in store.
package read

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// The limits of reading.md, "Size, time and cursors".
const (
	mcpBytes    = 24 << 10
	mcpMaxBytes = 256 << 10
	apiBytes    = 4 << 20
)

// Variables only for the tests.
var (
	callTime = 10 * time.Second
	clock    = time.Now
)

// Reader runs the read operations of one server.
type Reader struct {
	store  *store.Store
	graphs graphs
}

// New gives the reader of a store.
func New(s *store.Store) *Reader { return &Reader{store: s} }

// timed limits a call to callTime. The function that it returns is deferred and
// turns the error of a call that ran out of time into "unavailable".
func timed(ctx context.Context, err *error) (context.Context, func()) {
	ctx, cancel := context.WithTimeout(ctx, callTime)
	return ctx, func() {
		if *err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			*err = fmt.Errorf("%w: the call took too long", db.ErrUnavailable)
		}
		cancel()
	}
}

// open asks the right to read the repository and then resolves rev.
func (r *Reader) open(ctx context.Context, c *access.Caller, repo, rev string) (*store.Repo, *store.Readable, error) {
	found, err := r.store.OpenRepo(ctx, c, repo, "read")
	if err != nil {
		return nil, nil, err
	}
	at, err := r.store.Resolve(ctx, found, rev)
	return found, at, err
}

// resolveAt resolves rev, or the changeset of a cursor, which wins over rev and
// is checked like any id.
func (r *Reader) resolveAt(ctx context.Context, repo *store.Repo, rev string, cursor bool, id format.ID) (*store.Readable, error) {
	if !cursor {
		return r.store.Resolve(ctx, repo, rev)
	}
	at, err := r.store.ResolveParent(ctx, repo, id.String())
	if errors.Is(err, access.ErrNotFound) {
		err = fmt.Errorf("%w: the revision of the cursor is gone, start again", access.ErrNotFound)
	}
	return at, err
}

// head is what every text block says about the revision that was read.
type head struct {
	repo, draftOf string
	draft         bool
}

// head fills the fields that only the text for an agent needs.
func (r *Reader) head(ctx context.Context, c *access.Caller, repo *store.Repo, at *store.Readable) (h head, err error) {
	h.repo = repo.Name
	if c.Via == "mcp" && at.Ref() == "" {
		h.draftOf, h.draft, err = r.store.DraftOf(ctx, at)
	}
	return h, err
}

func (h head) write(b *strings.Builder, changeset format.ID, ref string) {
	fmt.Fprintf(b, "== repo %s  changeset %s", h.repo, changeset)
	if ref != "" {
		b.WriteString("  " + show(ref))
	}
	b.WriteByte('\n')
	if h.draft {
		writeDraft(b, h.draftOf)
		b.WriteByte('\n')
	}
}

func writeDraft(b *strings.Builder, by string) {
	b.WriteString("== draft")
	if by != "" {
		b.WriteString(" of " + show(by))
	}
	b.WriteString(", on no branch")
}

// hidden reports characters that a reader cannot see, or that move other text.
func hidden(r rune) bool {
	return r != '\t' && r != 0x200c && r != 0x200d && r != 0xfe0f && // needed in Persian text and in emoji
		unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp,
			unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// show makes the hidden characters of a text visible. Only text for an agent
// goes through it: /v1 returns text unchanged.
func show(s string) string {
	if !strings.ContainsFunc(s, hidden) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if hidden(r) {
			fmt.Fprintf(&b, "<U+%04X>", r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Show is show, for the other texts that an agent reads.
func Show(s string) string { return show(s) }

// lossy gives s as UTF-8, with U+FFFD for each bad byte.
func lossy(s string) (string, bool) {
	if utf8.ValidString(s) {
		return s, false
	}
	return string([]rune(s)), true
}

// PathOut is the form of a path in JSON. A path that is not clean UTF-8 begins
// with "/" and is percent encoded.
func PathOut(p []byte) string {
	s := string(p)
	if utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool { return r == '\t' || hidden(r) }) {
		return s
	}
	var b strings.Builder
	b.WriteByte('/')
	for _, c := range p {
		if c <= ' ' || c == '%' || c >= 0x7f {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// PathIn reads a path in either form. It does not check the path.
func PathIn(s string) ([]byte, error) {
	if !strings.HasPrefix(s, "/") {
		return []byte(s), nil
	}
	s, err := url.PathUnescape(s[1:])
	if err != nil {
		return nil, fmt.Errorf("%w: a path that begins with / is percent encoded", format.ErrInvalid)
	}
	return []byte(s), nil
}

// readPath is a path that a caller asks to read. ModeDeleted asks for the
// rules of every entry and no more, because an old name may be read.
func readPath(s string) ([]byte, error) {
	path, err := PathIn(s)
	if err != nil {
		return nil, err
	}
	return path, format.CheckPath(path, format.ModeDeleted)
}

// The operations that have cursors.
const (
	opDirList   = 1
	opDraftList = 2
	opHistory   = 3
	opDiff      = 4
	opSearch    = 5
)

const cursorHead = 2 + 32 + 8

// encodeCursor writes a position: format, operation, changeset, the start of the
// hash of the other inputs, position. inputs has no cursor, limit or rev.
func encodeCursor(op byte, changeset format.ID, inputs any, position []byte) string {
	data, _ := json.Marshal(inputs) // a struct of strings cannot fail
	sum := sha256.Sum256(data)
	b := append(append([]byte{1, op}, changeset[:]...), sum[:8]...)
	return base64.RawURLEncoding.EncodeToString(append(b, position...))
}

// decodeCursor gives a position and never a permission: the caller resolves the
// changeset again.
func decodeCursor(s string, op byte, inputs any) (format.ID, []byte, error) {
	var changeset format.ID
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) < cursorHead || len(b) > cursorHead+format.MaxPath+64 || b[0] != 1 || b[1] != op {
		return changeset, nil, fmt.Errorf("%w: the cursor cannot be read", format.ErrInvalid)
	}
	copy(changeset[:], b[2:])
	position := b[cursorHead:]
	if encodeCursor(op, changeset, inputs, position) != s {
		return changeset, nil, fmt.Errorf("%w: cursor belongs to another call", format.ErrInvalid)
	}
	return changeset, position, nil
}

// jsonBytes is the size that v has in a result of /v1.
func jsonBytes(v any) int {
	data, _ := json.Marshal(v)
	return len(data)
}
