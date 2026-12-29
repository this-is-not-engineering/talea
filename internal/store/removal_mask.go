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
	text needles
	// Hidden is set when a removal hides the whole repository from its readers.
	Hidden error
}

// Text masks a text as it is.
func (m *Mask) Text(b []byte) []byte { return m.text.replace(b) }

// JSON masks the strings of a JSON text, as they read when decoded. Numbers and
// the form of the text stay.
func (m *Mask) JSON(b []byte) []byte {
	var out []byte
	done := 0
	found := m.text.matcher()
	for i := 0; i < len(b); i++ {
		if b[i] != '"' {
			continue
		}
		end := i + 1
		for ; end < len(b) && b[end] != '"'; end++ {
			if b[end] == '\\' {
				end++
			}
		}
		if end >= len(b) {
			break
		}
		var s string
		if json.Unmarshal(b[i:end+1], &s) == nil && found.find([]byte(s)) >= 0 {
			masked, _ := json.Marshal(string(m.text.replace([]byte(s))))
			out = append(append(out, b[done:i]...), masked...)
			done = end + 1
		}
		i = end
	}
	if done == 0 {
		return b
	}
	return append(out, b[done:]...)
}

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
	// A restore has fingerprints and no literals.
	m.text = ns.sort()
	if len(m.text) == 0 && m.Hidden == nil {
		return nil, nil
	}
	return m, nil
}
