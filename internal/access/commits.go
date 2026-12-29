package access

import (
	"context"
	"database/sql"
	"strings"
)

// PushCommitters is the rule for pushed commits (access.md, "Emails and SSH
// keys"): allowed tells whether the caller may push a commit with this committer
// address. It is for each commit that the repository does not have yet. In a
// fork, the caller of this function leaves out before that the commits that the
// source already shows to c. allowed makes no database call.
func PushCommitters(ctx context.Context, tx *sql.Tx, c *Caller, r *Repo) (allowed func(address string) bool, err error) {
	none := func(string) bool { return false }
	if signedIn(c) != nil {
		return none, nil
	}
	answer, err := May(ctx, tx, c, Ask{Right: "push_others"}, r)
	if err != nil {
		return none, err
	}
	if answer == Yes {
		return func(string) bool { return true }, nil
	}
	own := map[string]bool{}
	// For an agent, the addresses of its owner count as well.
	for _, id := range [][]byte{c.Principal[:], c.For[:]} {
		a, err := accountByID(ctx, tx, rowID(id))
		if err != nil {
			return none, err
		}
		if Host != "" {
			own[a.name+"@users."+Host] = true
		}
		emails, err := query(ctx, tx, func(r *sql.Rows) (s string, err error) {
			err = r.Scan(&s)
			return
		}, `SELECT email FROM emails WHERE principal_id = $1`, id)
		if err != nil {
			return none, err
		}
		for _, e := range emails {
			own[e] = true
		}
	}
	return func(address string) bool { return own[strings.ToLower(address)] }, nil
}
