package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// DraftKeepInput is the input of draft_keep.
type DraftKeepInput struct {
	Repo        string    `json:"repo"`
	ChangesetID format.ID `json:"changeset_id"`
	Days        int       `json:"days"` // 1 to 90
}

// DraftKeepOutput is the output of draft_keep.
type DraftKeepOutput struct {
	ExpiresAt int64 `json:"expires_at"`
}

// DraftKeep is the operation draft_keep (storage.md): the draft and the drafts
// below it last at least this many days from now. None is shortened.
func (s *Store) DraftKeep(ctx context.Context, c *access.Caller, in DraftKeepInput) (out DraftKeepOutput, err error) {
	if in.Days < 1 || in.Days > 90 {
		return out, fmt.Errorf("%w: days is 1 to 90", format.ErrInvalid)
	}
	err = s.update(ctx, func(tx *sql.Tx) error {
		r, err := s.repoFor(ctx, tx, c, in.Repo, true, "write")
		switch {
		case err != nil:
			return err
		case r.Mode == "deleted" || r.Mode == "purging":
			return noRepo()
		case r.Mode == "archived":
			return &MoveError{Code: access.ErrDenied, Message: r.Name + " is archived", Details: map[string]any{"reason": "archived"}}
		}
		repo, t := r.Access.ID, now()
		if err := underRemoval(ctx, tx, repo); err != nil {
			return err
		}
		// A parent that is no draft is reached by a ref, and so is what is below it.
		if _, err := tx.ExecContext(ctx, `WITH RECURSIVE d(id) AS (
			SELECT changeset_id FROM drafts WHERE repo_id=$1 AND changeset_id=$2 AND expires_at>$4
			UNION SELECT p.parent_id FROM d
			  CROSS JOIN changeset_parents p CROSS JOIN drafts x
			  WHERE p.pool_id=$5 AND p.changeset_id=d.id AND x.repo_id=$1 AND x.changeset_id=p.parent_id)
			UPDATE drafts SET expires_at=$3 WHERE repo_id=$1 AND expires_at<$3 AND changeset_id IN (SELECT id FROM d)`,
			repo[:], in.ChangesetID[:], t+(time.Duration(in.Days)*24*time.Hour).Microseconds(), t, r.Pool[:]); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT expires_at FROM drafts WHERE repo_id=$1 AND changeset_id=$2 AND expires_at>$3`,
			repo[:], in.ChangesetID[:], t).Scan(&out.ExpiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: no such draft", access.ErrNotFound)
		}
		return err
	})
	return out, err
}
