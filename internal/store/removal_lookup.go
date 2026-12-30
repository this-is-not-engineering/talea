package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

const maxLookup = 1000 // ids of one git_id_lookup

// GitIDLookupInput is the input of git_id_lookup.
type GitIDLookupInput struct {
	Repo string   `json:"repo"`
	IDs  []string `json:"ids" jsonschema:"at most 1,000 old or present git ids"`
}

// GitIDEntry is one id of the answer.
type GitIDEntry struct {
	ID    string        `json:"id"`
	NewID *format.GitID `json:"new_id,omitempty"`
}

// GitIDLookupOutput is the answer of git_id_lookup.
type GitIDLookupOutput struct {
	IDs []GitIDEntry `json:"ids"`
	// Unknown is how many of them were never here: they count against
	// unknown_ids_per_day.
	Unknown int `json:"-"`
}

// GitIDLookup gives the new ids of those that a removal replaced.
func (s *Store) GitIDLookup(ctx context.Context, c *access.Caller, in GitIDLookupInput) (GitIDLookupOutput, error) {
	out := GitIDLookupOutput{IDs: []GitIDEntry{}}
	if len(in.IDs) > maxLookup {
		return out, fmt.Errorf("%w: at most %d ids in one call", format.ErrInvalid, maxLookup)
	}
	repo, err := s.OpenRepo(ctx, c, in.Repo, "read")
	if err != nil {
		return out, err
	}
	for _, id := range in.IDs {
		var git format.GitID
		if err := git.UnmarshalText([]byte(id)); err != nil {
			return out, fmt.Errorf("%w: %.50q is not a git id of 40 hex digits", format.ErrInvalid, id)
		}
		entry := GitIDEntry{ID: id}
		var removed *RemovedError
		switch err := retired(ctx, s.db.Read, repo.Access.ID, repo.Pool, git); {
		case errors.As(err, &removed):
			if removed.New != (format.GitID{}) {
				entry.NewID = &removed.New
			}
		case err != nil:
			return out, err
		default:
			if _, _, err := s.GitObject(ctx, repo.Pool, git); errors.Is(err, access.ErrNotFound) {
				out.Unknown++
			} else if err != nil {
				return out, err
			}
		}
		out.IDs = append(out.IDs, entry)
	}
	return out, nil
}

// HasRetired says whether a removal has replaced git ids of the pool.
func (s *Store) HasRetired(ctx context.Context, pool format.RowID) (bool, error) {
	var n int
	err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM retired_git_ids WHERE pool_id=$1 LIMIT 1) r`,
		pool[:]).Scan(&n)
	return n > 0, err
}

// Retired gives a *RemovedError for a git id that a removal has replaced.
func (s *Store) Retired(ctx context.Context, repo, pool format.RowID, git format.GitID) error {
	return retired(ctx, s.db.Read, repo, pool, git)
}

// RemovedNames refuses a tree that has a text of an open removal in a path: what
// sends the whole tree would send the name, also before the scan has seen it.
func (s *Store) RemovedNames(ctx context.Context, r *Readable) error {
	ns, _, err := s.openNeedles(ctx, r.Repo(), r.Pool())
	if err != nil || len(ns) == 0 {
		return err
	}
	return s.Walk(ctx, r, nil, nil, func([]byte) bool { return true }, func(path []byte, _ format.Entry) error {
		if ns.in(path) {
			return ErrBlocked
		}
		return nil
	})
}

// HasOpenRemoval says whether a removal blocks something in the repository.
func (s *Store) HasOpenRemoval(ctx context.Context, repo, pool format.RowID) (bool, error) {
	var n int
	err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM removals
		WHERE pool_id=$1 AND state IN ('blocked','running') AND (repo_id IS NULL OR repo_id=$2)`, pool[:], repo[:]).Scan(&n)
	return n > 0, err
}
