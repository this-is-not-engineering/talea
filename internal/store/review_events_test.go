package store

import (
	"errors"
	"slices"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
)

// events.md, "Repositories", Delete: events stays, so that consumers see the
// last event. After the purge began it is not_found, as everything is.
func TestEventsOfDeletedRepository(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		_, err := s.RuleSet(ctx, ana, RuleSetInput{Repo: "ana/r", BranchRule: BranchRule{Ref: main_, Check: "a"}})
		must(t, err)
		exec(t, s, `UPDATE repos SET mode='deleted' WHERE repo_id=$1`, repo[:])
		for _, name := range []string{"ana/r", repo.String()} {
			if got := seen(t, s, EventsInput{Repo: name}); !slices.Equal(got, []int64{1}) {
				t.Errorf("%s: %v", name, got)
			}
		}
		exec(t, s, `UPDATE repos SET mode='purging' WHERE repo_id=$1`, repo[:])
		if _, err := s.Events(ctx, ana, EventsInput{Repo: "ana/r"}); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("purging: %v", err)
		}
	})
}
