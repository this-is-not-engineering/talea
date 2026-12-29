package access

import (
	"context"
	"database/sql"
	"slices"
)

// Reporter answers May for check_report on one check name in many
// repositories. It is good for the transaction that made it and a short time
// after it: claim makes a new one for each try.
type Reporter struct {
	c      *Caller
	ask    Ask
	grants []scopedGrant
}

type scopedGrant struct{ scope, pattern string }

// MayReport loads the grants of the caller for check_report once. It follows
// the rules of May: a run under a shared identity may report nothing.
func MayReport(ctx context.Context, tx *sql.Tx, c *Caller, name string) (*Reporter, error) {
	r := &Reporter{c: c, ask: Ask{Right: "check_report", Arg: name}}
	if c == nil || c.Anonymous || c.Launcher != none {
		return r, nil
	}
	all, err := query(ctx, tx, func(rows *sql.Rows) (g scopedGrant, err error) {
		err = rows.Scan(&g.scope, &g.pattern)
		return
	}, `SELECT scope, pattern FROM grants
		WHERE (principal_id = $1 OR principal_id IN `+groupsOf+`)
		AND (expires_at IS NULL OR expires_at > $2) AND right_name = 'check_report'`, c.For[:], now())
	r.grants = slices.DeleteFunc(all, func(g scopedGrant) bool { return !Match(g.pattern, name) })
	return r, err
}

// Somewhere tells whether the account has a grant for the name at all, and
// every token of the chain lists it.
func (r *Reporter) Somewhere() bool {
	if len(r.grants) == 0 {
		return false
	}
	for _, layer := range r.c.Layers {
		if !slices.ContainsFunc(layer, func(s ScopeItem) bool {
			return slices.Contains(s.Rights, r.ask.Right) && matchAny(s.Checks, r.ask.Arg)
		}) {
			return false
		}
	}
	return true
}

// On is May(c, check_report name, repo).
func (r *Reporter) On(ctx context.Context, tx *sql.Tx, repo *Repo) (bool, error) {
	if !r.Somewhere() {
		return false, nil
	}
	// A fork of a private repository asks for more than the grants at hand.
	if repo.ForkedFrom != nil {
		answer, err := May(ctx, tx, r.c, r.ask, repo)
		return answer == Yes, err
	}
	places := repoPlaces(repo)
	return layersAllow(r.c.Layers, places, r.ask) &&
		slices.ContainsFunc(r.grants, func(g scopedGrant) bool { return slices.Contains(places, g.scope) }), nil
}
