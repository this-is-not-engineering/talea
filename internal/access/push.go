package access

import (
	"context"
	"database/sql"
	"slices"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// MayPush is step 3 of the door for a push (git-side.md): the right write, or
// the right land on some ref. Which refs, is asked for each ref later.
func MayPush(ctx context.Context, tx *sql.Tx, c *Caller, r *Repo) (bool, error) {
	if signedIn(c) != nil {
		return false, nil
	}
	answer, err := May(ctx, tx, c, Ask{Right: "write"}, r)
	if err != nil || answer == Yes {
		return answer == Yes, err
	}
	places := repoPlaces(r)
	land := func(have string) bool { return implies(have, "land") }
	for _, layer := range c.Layers {
		if !slices.ContainsFunc(layer, func(s ScopeItem) bool {
			return slices.ContainsFunc(s.In, func(in string) bool { return slices.Contains(places, in) }) &&
				slices.ContainsFunc(s.Rights, land)
		}) {
			return false, nil
		}
	}
	grants, err := grantsAt(ctx, tx, c, places)
	return slices.ContainsFunc(grants, func(g grant) bool { return land(g.right) }), err
}

// AccountName is the name of an account, for a text that a person reads.
func AccountName(ctx context.Context, tx *sql.Tx, id format.RowID) (string, error) {
	a, err := accountByID(ctx, tx, id)
	if err != nil {
		return "", err
	}
	return a.name, nil
}
