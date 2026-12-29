package store

import (
	"context"
	"database/sql"
	"errors"
)

// DraftOf tells whether a changeset is a draft that no ref reaches, and which
// account sent it to this repository ("": nobody did). A text for an agent says
// so (reading.md, "Marking text from others").
func (s *Store) DraftOf(ctx context.Context, r *Readable) (by string, draft bool, err error) {
	err = s.db.Read.QueryRowContext(ctx, `SELECT COALESCE(p.name,'') FROM drafts d
		JOIN changesets c ON c.pool_id=d.pool_id AND c.changeset_id=d.changeset_id
		LEFT JOIN origins o ON o.pool_id=d.pool_id AND o.changeset_id=d.changeset_id AND o.repo_id=d.repo_id
		LEFT JOIN principals p ON p.principal_id=o.principal_id
		WHERE d.repo_id=$1 AND d.changeset_id=$2 AND d.expires_at>$3
		AND NOT EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=d.repo_id AND h.chain_id=c.chain_id AND h.depth>=c.depth)`,
		r.repo[:], r.id[:], now()).Scan(&by)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return by, err == nil, err
}
