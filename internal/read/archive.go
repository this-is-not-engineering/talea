package read

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// Archive is one revision as GET …/archive/<rev>.tar sends it.
type Archive struct {
	ChangesetID format.ID
	ETag        string // without quotes

	r    *Reader
	at   *store.Readable
	time time.Time
	lfs  bool // objects in place of pointers
}

// Archive opens a revision. Nothing is written yet, so the caller can still
// answer with an error or with 304.
func (r *Reader) Archive(ctx context.Context, c *access.Caller, repo, rev string, lfs bool) (_ *Archive, err error) {
	ctx, done := timed(ctx, &err)
	defer done()
	_, at, err := r.open(ctx, c, repo, rev)
	if err != nil {
		return nil, err
	}
	item, err := r.store.Item(ctx, at, at.ID())
	if err != nil {
		return nil, err
	}
	if err := r.store.RemovedNames(ctx, at); err != nil {
		return nil, err
	}
	removals, err := r.store.RemovalNo(ctx, at.Repo())
	if err != nil {
		return nil, err
	}
	// The number is needed because a removal changes bytes under the same id.
	a := &Archive{ChangesetID: at.ID(), ETag: fmt.Sprintf("tar1-%s-%d", at.ID(), removals),
		r: r, at: at, time: time.UnixMicro(item.CommittedAt).UTC(), lfs: lfs}
	if lfs {
		a.ETag = "" // an object that was missing can arrive later
	}
	return a, nil
}

// Write streams a tar of all files in path order. After an error the tar has no
// end: the caller must break the connection (http.ErrAbortHandler), because a
// test on half of the files means nothing.
func (a *Archive) Write(ctx context.Context, w io.Writer) error {
	out := tar.NewWriter(w)
	err := a.r.store.Walk(ctx, a.at, nil, nil, func([]byte) bool { return true }, func(path []byte, e format.Entry) error {
		h := &tar.Header{Name: string(path), ModTime: a.time, Mode: 0o644, Typeflag: tar.TypeReg}
		switch {
		case e.Mode >= format.ModeDir:
			return nil
		case e.Mode == format.ModeSubmodule:
			h.Name, h.Mode, h.Typeflag = h.Name+"/", 0o755, tar.TypeDir
			return out.WriteHeader(h)
		}
		id := e.ID
		if a.lfs {
			p, err := a.r.pointer(ctx, a.at, e)
			if err != nil {
				return err
			}
			if p != nil && p.Available {
				id = p.OID
			}
		}
		content, size, err := a.r.store.OpenContent(ctx, a.at.Repo(), a.at.Pool(), id)
		if err != nil {
			return err
		}
		defer content.Close()
		switch e.Mode {
		case format.ModeExecutable:
			h.Mode = 0o755
		case format.ModeLink:
			target, err := io.ReadAll(io.LimitReader(content, format.MaxPath+1))
			if err != nil {
				return err
			}
			h.Typeflag, h.Linkname, h.Mode = tar.TypeSymlink, string(target), 0o777
			return out.WriteHeader(h)
		}
		h.Size = size
		if err := out.WriteHeader(h); err != nil {
			return err
		}
		n, err := io.Copy(out, content)
		if err == nil && n != size {
			err = fmt.Errorf("%w: content %s is short", format.ErrDamaged, e.ID)
		}
		return err
	})
	if err != nil {
		return err
	}
	return out.Close()
}
