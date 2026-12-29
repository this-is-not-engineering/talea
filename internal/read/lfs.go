package read

// A Git LFS pointer in history (large-files.md, "Reading a pointer through the
// tools"): the reads give the pointer, say that it is one, and give the object
// if the caller asks for it.

import (
	"context"
	"fmt"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const noObject = "the object of this pointer is not in this repository"

// pointer says whether e is a pointer file, and whether its object can be read.
// nil: it is not one.
func (r *Reader) pointer(ctx context.Context, at *store.Readable, e format.Entry) (*store.LFS, error) {
	// A pointer file is under 1024 bytes: no other file is looked for.
	if e.Mode != format.ModeFile && e.Mode != format.ModeExecutable || e.Size >= 1024 {
		return nil, nil
	}
	found, err := r.store.Pointers(ctx, at.Repo(), at.Pool(), []format.ID{e.ID})
	if p, ok := found[e.ID]; ok {
		return &p, err
	}
	return nil, err
}

// lfsNote is the text for an agent about a pointer.
func lfsNote(p *store.LFS) string {
	note := fmt.Sprintf("lfs object of %d bytes", p.Size)
	if !p.Available {
		note += ", not in this repository"
	}
	return note
}
