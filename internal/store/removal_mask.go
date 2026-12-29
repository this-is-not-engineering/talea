package store

// Free text goes through one function on its way out of the server
// (removal.md, "Step 3: the block").

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/this-is-not-engineering/talea/internal/access"
)

// Mask is what the open removals of a repository change in an answer about it.
type Mask struct {
	text, encoded needles
	// Hidden is set when a removal hides the whole repository from its readers.
	Hidden error
}

// Text masks a text as it is.
func (m *Mask) Text(b []byte) []byte { return m.text.replace(b) }

// JSON masks a JSON text: the literals are looked for as it writes them.
func (m *Mask) JSON(b []byte) []byte { return m.encoded.replace(b) }

// MaskOf gives nil when no removal is open for the repository, or the caller
// cannot see it.
func (s *Store) MaskOf(ctx context.Context, c *access.Caller, repo string) (*Mask, error) {
	var open int
	err := s.db.Read.QueryRowContext(ctx, `SELECT COUNT(*) FROM removals WHERE state IN ('blocked','running')`).Scan(&open)
	if err != nil || open == 0 {
		return nil, err
	}
	found, err := s.OpenRepo(ctx, c, repo, "read")
	if errors.Is(err, access.ErrNotFound) || errors.Is(err, access.ErrDenied) {
		return nil, nil // the operation says it
	}
	if err != nil {
		return nil, err
	}
	m := &Mask{}
	ns, _, err := s.openNeedles(ctx, found.Access.ID, found.Pool)
	if errors.Is(err, ErrBlocked) {
		m.Hidden, err = err, nil
	}
	if err != nil {
		return nil, err
	}
	escaped := func(b []byte) []byte {
		out, _ := json.Marshal(string(b))
		return out[1 : len(out)-1]
	}
	for _, n := range ns {
		if n.lit == nil {
			continue
		}
		m.text = append(m.text, n)
		m.encoded = append(m.encoded, needle{lit: escaped(n.lit), mask: escaped(n.mask)})
	}
	if len(m.text) == 0 && m.Hidden == nil {
		return nil, nil
	}
	m.text.sort()
	m.encoded.sort()
	return m, nil
}
