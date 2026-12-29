package access

import (
	"context"
	"database/sql"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// JobCaller is the caller of a job that has no token, a follow or a mirror
// (access.md): the account itself, without layers. A *Refused says why it may
// not act any more.
func JobCaller(ctx context.Context, tx *sql.Tx, principal format.RowID) (*Caller, error) {
	a, why, err := active(ctx, tx, principal)
	if err != nil {
		return nil, err
	}
	if why != "" {
		return nil, &Refused{why}
	}
	return &Caller{Principal: principal, For: a.actsFor()}, nil
}
