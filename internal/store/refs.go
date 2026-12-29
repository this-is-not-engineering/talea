package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// ref_list and ref_log (events.md), and the reads of syncCopy.

// page checks the limit and reads the cursor of a list.
func page(limit int, cursor string) (int, string, error) {
	at, err := base64.RawURLEncoding.DecodeString(cursor)
	switch {
	case limit < 0 || limit > 1000:
		return 0, "", fmt.Errorf("%w: limit is 1 to 1000", format.ErrInvalid)
	case err != nil || !isText(string(at)):
		return 0, "", fmt.Errorf("%w: the cursor cannot be read", format.ErrInvalid)
	case limit == 0:
		limit = 100
	}
	return limit, string(at), nil
}

func nextPage(at string) string { return base64.RawURLEncoding.EncodeToString([]byte(at)) }

// opened finds a repository, inside the transaction that reads it, and checks
// that c may read it.
func opened(ctx context.Context, tx *sql.Tx, c *access.Caller, name string) (repoRow, error) {
	r, err := findRepo(ctx, tx, name)
	if err != nil {
		return repoRow{}, err
	}
	if r.Mode == "deleted" || r.Mode == "purging" {
		return repoRow{}, noRepo()
	}
	return r, access.Require(ctx, tx, c, access.Ask{Right: "read"}, &r.Access, r.Name)
}

// RefListInput is the input of ref_list.
type RefListInput struct {
	Repo     string `json:"repo"`
	Prefix   string `json:"prefix,omitempty"`
	Contains string `json:"contains,omitempty" jsonschema:"only refs that contain this revision"`
	Limit    int    `json:"limit,omitempty"` // default 100, at most 1,000
	Cursor   string `json:"cursor,omitempty"`
}

// RefRow is one ref of ref_list.
type RefRow struct {
	Ref         string       `json:"ref"`
	ChangesetID format.ID    `json:"changeset_id"`
	GitID       format.GitID `json:"git_id"` // of the tag object for an annotated tag
	TagID       *format.ID   `json:"tag_id,omitempty"`
	MovedAt     int64        `json:"moved_at"`
	By          string       `json:"by"`
}

// RefListOutput is the output of ref_list.
type RefListOutput struct {
	Refs          []RefRow `json:"refs"`
	EventNo       int64    `json:"event_no"` // the shown one
	DefaultBranch string   `json:"default_branch"`
	Mode          string   `json:"mode"`
	Cursor        string   `json:"cursor,omitempty"`
}

// The changesets that have $6 in their history, over any parent, in pool $5.
const descendants = `WITH RECURSIVE d(id) AS (
    SELECT changeset_id FROM changesets WHERE pool_id=$5 AND changeset_id=$6
    UNION SELECT e.changeset_id FROM d CROSS JOIN changeset_parents e WHERE e.pool_id=$5 AND e.parent_id=d.id) `

// RefList is the operation ref_list, sorted by name.
func (s *Store) RefList(ctx context.Context, c *access.Caller, in RefListInput) (out RefListOutput, err error) {
	limit, after, err := page(in.Limit, in.Cursor)
	if err != nil {
		return out, err
	}
	if !isText(in.Prefix) {
		return out, fmt.Errorf("%w: the prefix cannot be read", format.ErrInvalid)
	}
	var holds *format.ID
	if in.Contains != "" {
		repo, err := s.OpenRepo(ctx, c, in.Repo, "read")
		if err != nil {
			return out, err
		}
		at, err := s.Resolve(ctx, repo, in.Contains)
		if err != nil {
			return out, err
		}
		id := at.ID()
		holds = &id
	}
	err = s.view(ctx, func(tx *sql.Tx) error {
		r, err := opened(ctx, tx, c, in.Repo)
		if err != nil {
			return err
		}
		out = RefListOutput{Refs: []RefRow{}, DefaultBranch: r.DefaultBranch, Mode: r.Mode}
		// Before the refs: a consumer that begins here misses no move.
		if err := tx.QueryRowContext(ctx, `SELECT event_shown FROM repos WHERE repo_id=$1`, r.Access.ID[:]).Scan(&out.EventNo); err != nil {
			return err
		}
		stmt := `SELECT r.name, r.changeset_id, r.tag_id, COALESCE(t.git_id, c.git_id), m.created_at, COALESCE(p.name,'')
			FROM refs r CROSS JOIN changesets c CROSS JOIN ref_moves m
			LEFT JOIN tags t ON t.pool_id=r.pool_id AND t.tag_id=r.tag_id
			LEFT JOIN principals p ON p.principal_id=m.principal_id
			WHERE c.pool_id=r.pool_id AND c.changeset_id=r.changeset_id AND m.repo_id=r.repo_id AND m.move_no=r.move_no
			  AND r.repo_id=$1 AND r.name>$2 AND r.name>=$3 AND r.name<$4`
		args := []any{r.Access.ID[:], after, in.Prefix, in.Prefix + "\U0010FFFF"}
		if holds != nil {
			if err := s.fixJoins(ctx, tx); err != nil {
				return err
			}
			stmt = descendants + strings.Replace(stmt, "FROM refs r", "FROM d CROSS JOIN refs r", 1) + ` AND r.changeset_id=d.id`
			args = append(args, r.Pool[:], holds[:])
		}
		args = append(args, limit+1)
		return each(ctx, tx, func(rows *sql.Rows) error {
			var row RefRow
			var changeset, tag, git []byte
			if err := rows.Scan(&row.Ref, &changeset, &tag, &git, &row.MovedAt, &row.By); err != nil {
				return err
			}
			if len(out.Refs) == limit { // one more exists
				out.Cursor = nextPage(out.Refs[limit-1].Ref)
				return nil
			}
			row.ChangesetID, row.GitID, row.TagID = format.ID(changeset), format.GitID(git), eitherID(tag, nil)
			out.Refs = append(out.Refs, row)
			return nil
		}, stmt+` ORDER BY r.name LIMIT $`+strconv.Itoa(len(args)), args...)
	})
	return out, err
}

// RefLogInput is the input of ref_log.
type RefLogInput struct {
	Repo   string `json:"repo"`
	Ref    string `json:"ref,omitempty"`
	Limit  int    `json:"limit,omitempty"` // default 100, at most 1,000
	Cursor string `json:"cursor,omitempty"`
}

// RefLogRow is one move of ref_log.
type RefLogRow struct {
	MoveNo     int64     `json:"move_no"`
	Ref        string    `json:"ref"`
	Old        *RefValue `json:"old"`
	New        *RefValue `json:"new"`
	Forced     bool      `json:"forced"`
	Via        string    `json:"via"`
	By         string    `json:"by"`
	ActingFor  string    `json:"acting_for"`
	LaunchedBy string    `json:"launched_by,omitempty"`
	At         int64     `json:"at"`
}

// RefLog is the operation ref_log, newest first. next is "" on the last page.
func (s *Store) RefLog(ctx context.Context, c *access.Caller, in RefLogInput) (moves []RefLogRow, next string, err error) {
	limit, at, err := page(in.Limit, in.Cursor)
	if err != nil {
		return nil, "", err
	}
	before := int64(1<<63 - 1)
	if at != "" {
		if before, err = strconv.ParseInt(at, 10, 64); err != nil {
			return nil, "", fmt.Errorf("%w: the cursor cannot be read", format.ErrInvalid)
		}
	}
	if !isText(in.Ref) {
		return nil, "", fmt.Errorf("%w: the ref cannot be read", format.ErrInvalid)
	}
	err = s.view(ctx, func(tx *sql.Tx) error {
		r, err := opened(ctx, tx, c, in.Repo)
		if err != nil {
			return err
		}
		moves, next = []RefLogRow{}, ""
		stmt := `SELECT m.move_no, m.ref, m.old_id, m.old_tag_id, COALESCE(ot.git_id, o.git_id), m.new_id, m.new_tag_id,
			COALESCE(nt.git_id, n.git_id), m.forced, m.via, COALESCE(p.name,''), COALESCE(m.acting_for,''), COALESCE(l.name,''), m.created_at
			FROM ref_moves m
			LEFT JOIN changesets o ON o.pool_id=$2 AND o.changeset_id=m.old_id
			LEFT JOIN changesets n ON n.pool_id=$2 AND n.changeset_id=m.new_id
			LEFT JOIN tags ot ON ot.pool_id=$2 AND ot.tag_id=m.old_tag_id
			LEFT JOIN tags nt ON nt.pool_id=$2 AND nt.tag_id=m.new_tag_id
			LEFT JOIN principals p ON p.principal_id=m.principal_id
			LEFT JOIN principals l ON l.principal_id=m.launched_by
			WHERE m.repo_id=$1 AND m.move_no<$3`
		args := []any{r.Access.ID[:], r.Pool[:], before, limit + 1}
		if in.Ref != "" {
			stmt, args = stmt+` AND m.ref=$5`, append(args, in.Ref)
		}
		return each(ctx, tx, func(rows *sql.Rows) error {
			var m RefLogRow
			var oldID, oldTag, oldGit, newID, newTag, newGit []byte
			var forced int
			if err := rows.Scan(&m.MoveNo, &m.Ref, &oldID, &oldTag, &oldGit, &newID, &newTag, &newGit,
				&forced, &m.Via, &m.By, &m.ActingFor, &m.LaunchedBy, &m.At); err != nil {
				return err
			}
			if len(moves) == limit {
				next = nextPage(strconv.FormatInt(moves[limit-1].MoveNo, 10))
				return nil
			}
			value := func(id, tag, git []byte) *RefValue {
				if id == nil {
					return nil
				}
				v := &RefValue{ChangesetID: format.ID(id), TagID: eitherID(tag, nil)}
				if git != nil {
					g := format.GitID(git)
					v.GitID = &g
				}
				return v
			}
			m.Old, m.New, m.Forced = value(oldID, oldTag, oldGit), value(newID, newTag, newGit), forced != 0
			moves = append(moves, m)
			return nil
		}, stmt+` ORDER BY m.move_no DESC LIMIT $4`, args...)
	})
	if err != nil {
		return nil, "", err
	}
	return moves, next, nil
}

// RefTips gives every branch and tag with the object that git shows for it: the
// repair of a git copy compares them. The caller has read event_no first.
func (s *Store) RefTips(ctx context.Context, repo format.RowID) (map[string]format.GitID, error) {
	tips := map[string]format.GitID{}
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var name string
		var git []byte
		err := rows.Scan(&name, &git)
		if err == nil {
			tips[name] = format.GitID(git)
		}
		return err
	}, `SELECT r.name, COALESCE(t.git_id, c.git_id) FROM refs r CROSS JOIN changesets c
		LEFT JOIN tags t ON t.pool_id=r.pool_id AND t.tag_id=r.tag_id
		WHERE c.pool_id=r.pool_id AND c.changeset_id=r.changeset_id AND r.repo_id=$1`, repo[:])
	return tips, err
}

// Behind gives the repositories of this home whose git copy may lack a move.
func (s *Store) Behind(ctx context.Context, server format.RowID) (repos []format.RowID, err error) {
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			repos = append(repos, format.RowID(id))
		}
		return err
	}, `SELECT r.repo_id FROM repos r JOIN homes h ON h.repo_id=r.repo_id
		WHERE h.server_id=$1 AND r.event_shown<r.event_no AND r.mode<>'purging'`, server[:])
	return repos, err
}

// Epoch is the epoch of the home, for the callers of MoveRefs and ShowEvents.
// Another server is the home: unavailable.
func (s *Store) Epoch(ctx context.Context, repo, server format.RowID) (epoch int64, err error) {
	err = s.db.Read.QueryRowContext(ctx, `SELECT epoch FROM homes WHERE repo_id=$1 AND server_id=$2`, repo[:], server[:]).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: this server is not the home of the repository", db.ErrUnavailable)
	}
	return epoch, err
}
