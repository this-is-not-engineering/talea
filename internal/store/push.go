package store

// What a push asks of the rows and writes beside them (git-side.md, "Push").

import (
	"context"
	"database/sql"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// RefNow is what a ref names now.
type RefNow struct {
	ID    format.ID    // the changeset, or the annotated tag: what a Move expects
	Head  format.ID    // the changeset
	Git   format.GitID // of ID, as git shows the ref
	Under format.GitID // of Head
}

// RefsNow gives every ref of repo.
func (s *Store) RefsNow(ctx context.Context, repo format.RowID) (map[string]RefNow, error) {
	return s.refsNow(ctx, "", repo[:])
}

// RefAt gives one ref of repo; ok false: there is none.
func (s *Store) RefAt(ctx context.Context, repo format.RowID, name string) (now RefNow, ok bool, err error) {
	out, err := s.refsNow(ctx, " AND r.name=$2", repo[:], name)
	now, ok = out[name]
	return now, ok, err
}

func (s *Store) refsNow(ctx context.Context, where string, args ...any) (map[string]RefNow, error) {
	out := map[string]RefNow{}
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var name string
		var head, under, tag, tagGit []byte
		if err := rows.Scan(&name, &head, &under, &tag, &tagGit); err != nil {
			return err
		}
		now := RefNow{ID: format.ID(head), Head: format.ID(head), Git: format.GitID(under), Under: format.GitID(under)}
		if tag != nil {
			now.ID, now.Git = format.ID(tag), format.GitID(tagGit)
		}
		out[name] = now
		return nil
	}, `SELECT r.name, r.changeset_id, c.git_id, r.tag_id, t.git_id FROM refs r
		JOIN changesets c ON c.pool_id=r.pool_id AND c.changeset_id=r.changeset_id
		LEFT JOIN tags t ON t.pool_id=r.pool_id AND t.tag_id=r.tag_id WHERE r.repo_id=$1`+where, args...)
	return out, err
}

// Pushed records who brought the changesets of a push: added are those that the
// repository did not have, tips the last changeset of each pushed ref, whose
// draft counts for the caller (git-side.md, step 4.7). What a review brings gets
// the names of changes.
func (s *Store) Pushed(ctx context.Context, repo format.RowID, c *access.Caller, added, tips []format.ID, reviews []Review) error {
	pool, err := poolOf(ctx, s.db.Read, repo)
	if err != nil {
		return err
	}
	var actingFor any
	if c.Label != "" {
		actingFor = c.Label
	}
	t := now()
	return s.db.Retry(ctx, func() error {
		return s.db.Tx(ctx, func(tx *sql.Tx) error {
			if len(reviews) > 0 {
				if err := s.db.LockPool(ctx, tx, pool); err != nil {
					return err
				}
				fresh, taken := map[format.ID]bool{}, map[[16]byte]bool{}
				for _, id := range added {
					fresh[id] = true
				}
				for _, r := range reviews {
					if err := nameReview(ctx, tx, repo, pool, r, fresh, taken); err != nil {
						return err
					}
				}
			}
			for _, id := range added {
				if _, err := tx.ExecContext(ctx, `INSERT INTO origins
					(pool_id, changeset_id, repo_id, principal_id, token_id, acting_for, launched_by, via, created_at)
					VALUES ($1,$2,$3,$4,$5,$6,$7,'git',$8) ON CONFLICT (pool_id, changeset_id, repo_id) DO NOTHING`,
					pool[:], id[:], repo[:], c.Principal[:], orNull(c.TokenID), actingFor, orNull(c.Launcher), t); err != nil {
					return err
				}
			}
			for _, id := range tips {
				if _, err := tx.ExecContext(ctx, `UPDATE drafts SET principal_id=$3
					WHERE repo_id=$1 AND changeset_id=$2 AND principal_id IS NULL`, repo[:], id[:], c.Principal[:]); err != nil {
					return err
				}
			}
			return nil
		})
	})
}
