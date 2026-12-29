package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// change_get and change_list (merging.md, "What a review product needs").

// changePage is how many changes change_list gives at once.
const changePage = 100

// ChangeGetInput is the input of change_get.
type ChangeGetInput struct {
	Repo        string `json:"repo"`
	ChangeID    string `json:"change_id,omitempty"`
	ChangesetID string `json:"changeset_id,omitempty"`
}

// ChangeVersion is one changeset that a change had.
type ChangeVersion struct {
	Version     int64     `json:"version"`
	ChangesetID format.ID `json:"changeset_id"`
}

// ChangeOn is a parent that belongs to a change. A version below latest needs a
// restack.
type ChangeOn struct {
	ChangeID string `json:"change_id"`
	Version  int64  `json:"version"`
	Latest   int64  `json:"latest"`
}

// Change is one piece of work, whatever its changeset ids are.
type Change struct {
	ChangeID string          `json:"change_id"`
	Label    string          `json:"label,omitempty"`
	Target   string          `json:"target,omitempty"`
	LandedID *format.ID      `json:"landed_id,omitempty"`
	On       []ChangeOn      `json:"on,omitempty"`
	Versions []ChangeVersion `json:"versions,omitempty"`
}

// ChangeGet is the operation change_get. On stands for the changeset of the
// call, else for the newest version.
func (s *Store) ChangeGet(ctx context.Context, c *access.Caller, in ChangeGetInput) (out Change, err error) {
	if (in.ChangeID == "") == (in.ChangesetID == "") {
		return out, fmt.Errorf("%w: give change_id or changeset_id", format.ErrInvalid)
	}
	var changeset format.ID
	change, ok := format.ParseChangeName(in.ChangeID)
	if in.ChangeID != "" && !ok {
		return out, fmt.Errorf("%w: a change_id has 32 letters from k to z", format.ErrInvalid)
	}
	if in.ChangesetID != "" {
		b, err := hex.DecodeString(in.ChangesetID)
		if err != nil || len(b) != len(changeset) {
			return out, fmt.Errorf("%w: give the full changeset id", format.ErrInvalid)
		}
		changeset = format.ID(b)
	}
	none := fmt.Errorf("%w: no such change", access.ErrNotFound)
	err = s.view(ctx, func(tx *sql.Tx) error {
		r, err := opened(ctx, tx, c, in.Repo)
		if err != nil {
			return err
		}
		if in.ChangesetID != "" {
			have, err := changeOf(ctx, tx, r.Access.ID, r.Pool, changeset)
			if err != nil {
				return err
			}
			if have == nil {
				return none
			}
			change = have.id[:]
		}
		var landed []byte
		var label, target string
		err = tx.QueryRowContext(ctx, `SELECT label, target, landed_id FROM changes WHERE repo_id=$1 AND change_id=$2`,
			r.Access.ID[:], change).Scan(&label, &target, &landed)
		if errors.Is(err, sql.ErrNoRows) {
			return none
		}
		if err != nil {
			return err
		}
		out = Change{ChangeID: format.ChangeName(change), Label: label, Target: target, LandedID: idOrNil(landed)}
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var v ChangeVersion
			var id []byte
			err := rows.Scan(&v.Version, &id)
			if err == nil {
				v.ChangesetID = format.ID(id)
				out.Versions = append(out.Versions, v)
			}
			return err
		}, `SELECT version, changeset_id FROM change_versions WHERE repo_id=$1 AND change_id=$2 ORDER BY version`,
			r.Access.ID[:], change); err != nil {
			return err
		}
		if len(out.Versions) == 0 {
			return none // they expired; the daily job will delete the row
		}
		if in.ChangesetID == "" {
			changeset = out.Versions[len(out.Versions)-1].ChangesetID
		}
		out.On, err = standsOn(ctx, tx, r.Access.ID, r.Pool, changeset)
		return err
	})
	return out, err
}

func idOrNil(b []byte) *format.ID {
	if b == nil {
		return nil
	}
	id := format.ID(b)
	return &id
}

func standsOn(ctx context.Context, tx *sql.Tx, repo, pool format.RowID, changeset format.ID) (out []ChangeOn, err error) {
	err = each(ctx, tx, func(rows *sql.Rows) error {
		var id []byte
		var on ChangeOn
		err := rows.Scan(&id, &on.Version, &on.Latest)
		if err == nil {
			on.ChangeID = format.ChangeName(id)
			out = append(out, on)
		}
		return err
	}, `SELECT c.change_id, v.version, (SELECT max(n.version) FROM change_versions n WHERE n.repo_id=c.repo_id AND n.change_id=c.change_id)
		FROM changeset_parents p
		JOIN change_versions v ON v.pool_id=p.pool_id AND v.changeset_id=p.parent_id AND v.repo_id=$1
		JOIN changes c ON c.repo_id=v.repo_id AND c.change_id=v.change_id
		WHERE p.pool_id=$2 AND p.changeset_id=$3 ORDER BY p.position`, repo[:], pool[:], changeset[:])
	return out, err
}

// ChangeListInput is the input of change_list.
type ChangeListInput struct {
	Repo   string `json:"repo"`
	State  string `json:"state,omitempty" jsonschema:"open (default) or landed"`
	Cursor string `json:"cursor,omitempty"`
}

// ChangeListOutput is the answer of change_list, newest first.
type ChangeListOutput struct {
	Changes []Change `json:"changes"`
	Cursor  string   `json:"cursor,omitempty"`
}

// ChangeList is the operation change_list: the changes without their versions.
func (s *Store) ChangeList(ctx context.Context, c *access.Caller, in ChangeListInput) (out ChangeListOutput, err error) {
	where := "IS NULL"
	switch in.State {
	case "", "open":
	case "landed":
		where = "IS NOT NULL"
	default:
		return out, fmt.Errorf("%w: state is open or landed", format.ErrInvalid)
	}
	// The cursor is the time and the id of the last change of the page before.
	before, last := int64(1<<63-1), []byte{}
	if in.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(in.Cursor)
		t, name, _ := strings.Cut(string(raw), " ")
		id, ok := format.ParseChangeName(name)
		n, numErr := strconv.ParseInt(t, 10, 64)
		if err != nil || numErr != nil || !ok {
			return out, fmt.Errorf("%w: the cursor cannot be read", format.ErrInvalid)
		}
		before, last = n, id
	}
	err = s.view(ctx, func(tx *sql.Tx) error {
		r, err := opened(ctx, tx, c, in.Repo)
		if err != nil {
			return err
		}
		out = ChangeListOutput{Changes: []Change{}}
		var times []int64
		var newest []format.ID
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var id, landed, version []byte
			var one Change
			var created int64
			if err := rows.Scan(&id, &one.Label, &one.Target, &landed, &created, &version); err != nil {
				return err
			}
			one.ChangeID, one.LandedID = format.ChangeName(id), idOrNil(landed)
			out.Changes, times, newest = append(out.Changes, one), append(times, created), append(newest, format.ID(version))
			return nil
		}, `SELECT c.change_id, c.label, c.target, c.landed_id, c.created_at, v.changeset_id FROM changes c
			JOIN change_versions v ON v.repo_id=c.repo_id AND v.change_id=c.change_id
			AND v.version=(SELECT max(n.version) FROM change_versions n WHERE n.repo_id=c.repo_id AND n.change_id=c.change_id)
			WHERE c.repo_id=$1 AND c.landed_id `+where+` AND (c.created_at<$2 OR (c.created_at=$2 AND c.change_id>$3))
			ORDER BY c.created_at DESC, c.change_id LIMIT $4`, r.Access.ID[:], before, last, changePage+1); err != nil {
			return err
		}
		if len(out.Changes) > changePage {
			out.Changes = out.Changes[:changePage]
			out.Cursor = nextPage(fmt.Sprintf("%d %s", times[changePage-1], out.Changes[changePage-1].ChangeID))
		}
		for i := range out.Changes {
			if out.Changes[i].On, err = standsOn(ctx, tx, r.Access.ID, r.Pool, newest[i]); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// ChangeRefs gives the git ids of the versions of a change that the repository
// may show, for refs/changes/<change_id>/<version>.
func (s *Store) ChangeRefs(ctx context.Context, repo format.RowID, change []byte) (map[int64]format.GitID, error) {
	var versions []int64
	var ids []format.GitID
	if err := s.view(ctx, func(tx *sql.Tx) error {
		versions, ids = nil, nil
		return each(ctx, tx, func(rows *sql.Rows) error {
			var v int64
			var git []byte
			err := rows.Scan(&v, &git)
			if err == nil {
				versions, ids = append(versions, v), append(ids, format.GitID(git))
			}
			return err
		}, `SELECT v.version, c.git_id FROM change_versions v
			JOIN changesets c ON c.pool_id=v.pool_id AND c.changeset_id=v.changeset_id
			WHERE v.repo_id=$1 AND v.change_id=$2`, repo[:], change)
	}); err != nil {
		return nil, err
	}
	may, err := s.Reachable(ctx, repo, ids)
	if err != nil {
		return nil, err
	}
	out := map[int64]format.GitID{}
	for i, v := range versions {
		if may[i] {
			out[v] = ids[i]
		}
	}
	return out, nil
}
