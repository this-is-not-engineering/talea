package read

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// RawFile is one file as GET …/raw/… sends it. The caller closes it.
type RawFile struct {
	io.ReadSeekCloser
	ChangesetID format.ID // for the header Talea-Changeset
	ContentID   format.ID // for the ETag
	Size        int64
	Link        bool // the bytes are the target of a symbolic link
	LFS         bool // the bytes are an LFS object, of up to 5 GiB
}

// Raw opens a file. path has the bytes of the URL, percent encoding undone. A
// blocked content gives an error before there is an id to compare an ETag with.
func (r *Reader) Raw(ctx context.Context, c *access.Caller, repo, rev string, path []byte, lfs bool) (_ *RawFile, err error) {
	ctx, done := timed(ctx, &err)
	defer done()
	_, at, err := r.open(ctx, c, repo, rev)
	if err != nil {
		return nil, err
	}
	if err := format.CheckPath(path, format.ModeDeleted); err != nil {
		return nil, err
	}
	e, err := r.store.Lookup(ctx, at, path)
	switch {
	case err != nil:
		return nil, err
	case e.Mode == format.ModeSubmodule:
		return nil, fmt.Errorf("%w: %s is a submodule at commit %s; its URL is in .gitmodules", format.ErrInvalid, PathOut(path), e.Git)
	case e.Mode >= format.ModeDir:
		return nil, fmt.Errorf("%w: %s is a directory", format.ErrInvalid, PathOut(path))
	}
	id, object := e.ID, false
	if lfs && e.Mode != format.ModeLink {
		p, err := r.pointer(ctx, at, e)
		if err != nil {
			return nil, err
		}
		if p != nil {
			if !p.Available {
				return nil, fmt.Errorf("%w: %s", access.ErrNotFound, noObject)
			}
			id, object = p.OID, true
		}
	}
	content, size, err := r.store.OpenContent(ctx, at.Repo(), at.Pool(), id)
	if err != nil {
		return nil, err
	}
	return &RawFile{ReadSeekCloser: content, ChangesetID: at.ID(), ContentID: id, Size: size, Link: e.Mode == format.ModeLink, LFS: object}, nil
}

// IsText reads the file to tell whether it is text in UTF-8, and goes back to
// the start.
func (f *RawFile) IsText() (bool, error) {
	in := bufio.NewReader(f)
	text := true
	for n := 0; text; {
		r, size, err := in.ReadRune()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false, err
		}
		text = !(r == utf8.RuneError && size == 1) && !(r == 0 && n < binaryHead)
		n += size
	}
	_, err := f.Seek(0, io.SeekStart)
	return text, err
}
