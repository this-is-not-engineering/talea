package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// How a text becomes a changeset (reading.md, "Revisions"). The Resolve
// functions are the only way to a Readable, and every read of a revision takes
// one, so no handler can forget the check.

// Readable is a changeset that a repository may show.
type Readable struct {
	repo, pool    format.RowID
	id, tree, tag format.ID
	ref           string
}

// Repo is the repository that the changeset was resolved in.
func (r *Readable) Repo() format.RowID { return r.repo }

// Pool holds the objects of the changeset.
func (r *Readable) Pool() format.RowID { return r.pool }

// ID is the changeset.
func (r *Readable) ID() format.ID { return r.id }

// Tree is its root directory.
func (r *Readable) Tree() format.ID { return r.tree }

// Tag is the annotated tag that led to the changeset; zero: none.
func (r *Readable) Tag() format.ID { return r.tag }

// Ref is the full name of the ref that was read; "": the caller gave an id.
func (r *Readable) Ref() string { return r.ref }

// NotFullID is "invalid" with the reason "not_full_id": a write takes no short
// form. Full is the id that the caller may have meant; zero: none.
type NotFullID struct{ Full format.ID }

func (e *NotFullID) Error() string {
	if e.Full == (format.ID{}) {
		return fmt.Sprintf("%v: give the full changeset id, 64 hex digits", format.ErrInvalid)
	}
	return fmt.Sprintf("%v: give the full changeset id, %s", format.ErrInvalid, e.Full)
}

func (e *NotFullID) Is(target error) bool { return target == format.ErrInvalid }

const (
	shortest   = 16 // hex digits of the start of an id
	candidates = 20
)

func isHex(s string) bool { return strings.Trim(s, "0123456789abcdef") == "" }

func noRevision() error { return fmt.Errorf("%w: no such revision", access.ErrNotFound) }

// Resolve reads rev in a repository whose read right the caller has checked. ""
// is the default branch.
func (s *Store) Resolve(ctx context.Context, repo *Repo, rev string) (*Readable, error) {
	r, _, err := s.resolve(ctx, repo, rev)
	return r, err
}

// ResolveWrite is Resolve for a revision that a write names: it refuses the
// short form of an id, which may fit another changeset tomorrow.
func (s *Store) ResolveWrite(ctx context.Context, repo *Repo, rev string) (*Readable, error) {
	r, short, err := s.resolve(ctx, repo, rev)
	if err == nil && short {
		return nil, &NotFullID{Full: r.id}
	}
	return r, err
}

// ResolveParent takes only the full id of a changeset, as parent_id does.
func (s *Store) ResolveParent(ctx context.Context, repo *Repo, id string) (*Readable, error) {
	if len(id) == 64 && isHex(id) {
		var full format.ID
		hex.Decode(full[:], []byte(id))
		r, err := s.byID(ctx, repo, full)
		if errors.Is(err, access.ErrNotFound) || err == nil && r.tag != (format.ID{}) {
			return nil, noParent()
		}
		return r, err
	}
	refused := &NotFullID{}
	if len(id) >= shortest && len(id) < 64 && isHex(id) {
		r, err := s.byPrefix(ctx, repo, id)
		switch {
		case err == nil:
			refused.Full = r.id
		case !errors.Is(err, access.ErrNotFound) && !errors.Is(err, format.ErrInvalid):
			return nil, err
		}
	}
	return nil, refused
}

// resolve also tells whether rev was the short form of an id.
func (s *Store) resolve(ctx context.Context, repo *Repo, rev string) (*Readable, bool, error) {
	if rev == "" {
		r, err := s.byRef(ctx, repo, repo.DefaultBranch)
		if errors.Is(err, access.ErrNotFound) {
			err = fmt.Errorf("%w: %s has no changesets yet", access.ErrNotFound, strings.TrimPrefix(repo.DefaultBranch, "refs/heads/"))
		}
		return r, false, err
	}
	if !isText(rev) || len(rev) > 512 {
		return nil, false, noRevision()
	}
	hexDigits := isHex(rev)
	// found is true when a step settled the question.
	var out *Readable
	var err error
	found := func(r *Readable, e error) bool {
		if errors.Is(e, access.ErrNotFound) {
			return false
		}
		out, err = r, e
		return true
	}
	switch {
	case strings.HasPrefix(rev, "refs/") && found(s.byRef(ctx, repo, rev)):
	case hexDigits && len(rev) == 64 && found(s.byHexID(ctx, repo, rev)):
	case hexDigits && len(rev) == 40 && found(s.byGitID(ctx, repo, rev)):
	case found(s.byRef(ctx, repo, "refs/heads/"+rev)):
	case found(s.byRef(ctx, repo, "refs/tags/"+rev)):
	case hexDigits && len(rev) >= shortest && len(rev) < 64 && found(s.byPrefix(ctx, repo, rev)):
		return out, true, err
	case !hexDigits && len(rev) >= shortest && len(rev) <= 64 && isHex(strings.ToLower(rev)):
		return nil, false, fmt.Errorf("%w: an id is written in lower case", format.ErrInvalid)
	default:
		return nil, false, noRevision()
	}
	if hexDigits && len(rev) == 40 && err == nil && out == nil {
		var git format.GitID
		if e := git.UnmarshalText([]byte(rev)); e == nil {
			var removed *RemovedError
			if e := retired(ctx, s.db.Read, repo.Access.ID, repo.Pool, git); errors.As(e, &removed) {
				return nil, false, &ReplacedError{removed.Old, removed.New}
			} else if e != nil {
				return nil, false, e
			}
		}
	}
	if out == nil && err == nil {
		return nil, false, noRevision()
	}
	return out, false, err
}

// ReplacedError is a git id of before a removal (removal.md, "What clients
// see").
type ReplacedError struct{ Old, New format.GitID }

func (e *ReplacedError) Error() string {
	out := e.Old.String() + " was replaced when data was removed"
	if e.New != (format.GitID{}) {
		out += "; its new id is " + e.New.String()
	}
	return out
}

func (e *ReplacedError) Unwrap() error { return access.ErrNotFound }

// load gives the Readable of a changeset that the repository may show.
func (s *Store) load(ctx context.Context, repo *Repo, id format.ID) (*Readable, error) {
	var tree []byte
	err := s.db.Read.QueryRowContext(ctx, `SELECT tree_id FROM changesets WHERE pool_id=$1 AND changeset_id=$2`,
		repo.Pool[:], id[:]).Scan(&tree)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noRevision()
	}
	if err != nil {
		return nil, err
	}
	return &Readable{repo: repo.Access.ID, pool: repo.Pool, id: id, tree: format.ID(tree)}, nil
}

// A ref of the repository is always readable.
func (s *Store) byRef(ctx context.Context, repo *Repo, name string) (*Readable, error) {
	var id, tag []byte
	err := s.db.Read.QueryRowContext(ctx, `SELECT changeset_id, tag_id FROM refs WHERE repo_id=$1 AND name=$2`,
		repo.Access.ID[:], name).Scan(&id, &tag)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noRevision()
	}
	if err != nil {
		return nil, err
	}
	r, err := s.load(ctx, repo, format.ID(id))
	if err != nil {
		return nil, err
	}
	r.ref = name
	if tag != nil {
		r.tag = format.ID(tag)
	}
	return r, nil
}

// byID takes the id of a changeset or of an annotated tag.
func (s *Store) byID(ctx context.Context, repo *Repo, id format.ID) (*Readable, error) {
	ok, err := readable(ctx, s.db.Read, repo.Pool, repo.Access.ID, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, noRevision()
	}
	r, err := s.load(ctx, repo, id)
	if !errors.Is(err, access.ErrNotFound) {
		return r, err
	}
	var target []byte
	err = s.db.Read.QueryRowContext(ctx, `SELECT changeset_id FROM tags WHERE pool_id=$1 AND tag_id=$2`, repo.Pool[:], id[:]).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noRevision()
	}
	if err != nil {
		return nil, err
	}
	if r, err = s.load(ctx, repo, format.ID(target)); err != nil {
		return nil, err
	}
	r.tag = id
	return r, nil
}

func (s *Store) byHexID(ctx context.Context, repo *Repo, rev string) (*Readable, error) {
	var id format.ID
	if _, err := hex.Decode(id[:], []byte(rev)); err != nil {
		return nil, noRevision()
	}
	return s.byID(ctx, repo, id)
}

func (s *Store) byGitID(ctx context.Context, repo *Repo, rev string) (*Readable, error) {
	var git format.GitID
	if _, err := hex.Decode(git[:], []byte(rev)); err != nil {
		return nil, noRevision()
	}
	var id []byte
	err := s.db.Read.QueryRowContext(ctx, `SELECT changeset_id FROM changesets WHERE pool_id=$1 AND git_id=$2
		UNION ALL SELECT tag_id FROM tags WHERE pool_id=$1 AND git_id=$2`, repo.Pool[:], git[:]).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noRevision()
	}
	if err != nil {
		return nil, err
	}
	return s.byID(ctx, repo, format.ID(id))
}

// byPrefix needs exactly one of the first 20 changesets with this start to be
// readable.
func (s *Store) byPrefix(ctx context.Context, repo *Repo, prefix string) (*Readable, error) {
	var low, high format.ID
	pad := 64 - len(prefix)
	if _, err := hex.Decode(low[:], []byte(prefix+strings.Repeat("0", pad))); err != nil {
		return nil, noRevision()
	}
	hex.Decode(high[:], []byte(prefix+strings.Repeat("f", pad)))
	var ids []format.ID
	if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			ids = append(ids, format.ID(id))
		}
		return err
	}, `SELECT changeset_id FROM changesets WHERE pool_id=$1 AND changeset_id>=$2 AND changeset_id<=$3
		ORDER BY changeset_id LIMIT $4`, repo.Pool[:], low[:], high[:], candidates); err != nil {
		return nil, err
	}
	var match []format.ID
	for _, id := range ids {
		ok, err := readable(ctx, s.db.Read, repo.Pool, repo.Access.ID, id)
		if err != nil {
			return nil, err
		}
		if ok {
			match = append(match, id)
		}
	}
	switch len(match) {
	case 0:
		return nil, noRevision()
	case 1:
		return s.load(ctx, repo, match[0])
	}
	return nil, fmt.Errorf("%w: more than one changeset begins with %s", format.ErrInvalid, prefix)
}
