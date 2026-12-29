package access

import (
	"context"
	"database/sql"
	"errors"
)

// MemberSetInput is the input of member_set.
type MemberSetInput struct {
	Group     string `json:"group"`
	Principal string `json:"principal"`
	Remove    bool   `json:"remove,omitempty"`
}

// MemberSetOutput is the row. Left lists what a removed person made that goes
// on without them.
type MemberSetOutput struct {
	Group     string      `json:"group"`
	Principal string      `json:"principal"`
	Left      []TokenInfo `json:"left,omitempty"`
	Trusts    []Trust     `json:"left_trusts,omitempty"`
}

// MemberSet is the operation member_set.
func MemberSet(ctx context.Context, tx *sql.Tx, c *Caller, in MemberSetInput) (MemberSetOutput, error) {
	var out MemberSetOutput
	if err := notInRun(c); err != nil {
		return out, err
	}
	g, err := accountByName(ctx, tx, in.Group)
	if err != nil {
		return out, err
	}
	if g.kind != "group" {
		return out, invalid("%s is not a group", g.name)
	}
	if err := mayChangeMembers(ctx, tx, c, g); err != nil {
		return out, err
	}
	a, err := accountByName(ctx, tx, in.Principal)
	if err != nil {
		return out, err
	}
	if a.kind != "person" && a.kind != "service" {
		return out, invalid("a member of a group is a person or a service")
	}
	out.Group, out.Principal = g.name, a.name
	if in.Remove {
		r, err := tx.ExecContext(ctx, `DELETE FROM group_members WHERE group_id = $1 AND principal_id = $2`, g.id[:], a.id[:])
		if err != nil {
			return out, err
		}
		if n, err := r.RowsAffected(); err != nil || n == 0 {
			return out, errors.Join(err, notFound("member"))
		}
		org := g.owner
		if org == none {
			org = g.id
		}
		if out.Left, err = left(ctx, tx, a.id, org); err != nil {
			return out, err
		}
		if out.Trusts, err = leftTrusts(ctx, tx, a.id, org); err != nil {
			return out, err
		}
	} else if err := exec(ctx, tx, `INSERT INTO group_members (group_id, principal_id, created_by, created_at)
		VALUES ($1, $2, $3, $4) ON CONFLICT (group_id, principal_id) DO NOTHING`, g.id[:], a.id[:], c.Principal[:], now()); err != nil {
		return out, err
	}
	return out, Record(ctx, tx, c, none, "member_set", in)
}

// mayChangeMembers: repo_admin on the group or on its owner, or
// principal_admin. A group with a grant on the server is for server_admin only,
// because its members get that right.
func mayChangeMembers(ctx context.Context, tx *sql.Tx, c *Caller, g *account) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM grants WHERE principal_id = $1 AND scope = 'server'
		AND (expires_at IS NULL OR expires_at > $2)`, g.id[:], now()).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return require(ctx, tx, c, "server_admin", serverPlaces(), g.name)
	}
	owner := g.owner
	if owner == none {
		owner = g.id
	}
	answer, err := has(ctx, tx, c, "repo_admin", ownerPlaces(owner))
	if err != nil || answer == Yes {
		return err
	}
	return require(ctx, tx, c, "principal_admin", serverPlaces(), g.name)
}
