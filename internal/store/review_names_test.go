package store

import (
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// A long push names only its newest commits, over all of its refs, so that the
// lock of the pool is short.
func TestNameReviewLimit(t *testing.T) {
	defer func(n int) { maxNamed = n }(maxNamed)
	maxNamed = 2
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		var ids []format.ID
		var parents []format.ID
		for _, name := range []string{"a", "b", "c", "d"} {
			id := commit(t, s, repo, name, map[string]string{name: name}, parents...)
			ids, parents = append(ids, id), []format.ID{id}
		}
		exec(t, s, `DELETE FROM change_versions`)
		exec(t, s, `DELETE FROM changes`)
		must(t, s.Pushed(ctx, repo, ana, nil, nil, []Review{{Head: ids[3], Branch: main_},
			{Head: ids[1], Branch: "refs/heads/other"}}))
		for i, id := range ids {
			named := one[int](t, s, `SELECT count(*) FROM change_versions WHERE changeset_id=$1`, id[:])
			if want := map[bool]int{true: 1}[i >= 2]; named != want {
				t.Errorf("commit %d has %d names, want %d", i, named, want)
			}
		}
	})
}
