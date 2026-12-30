package store

import (
	"errors"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// Every write of a home checks the epoch, and says ErrNotHome.
func TestOtherEpochIsNotHome(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		call := callOf(repo, to(main_, format.ID{}, a))
		moveAll(t, s, call)
		server := format.RowID{7}
		exec(t, s, `UPDATE homes SET server_id=$1`, server[:])

		call = callOf(repo, to("refs/heads/b", format.ID{}, a))
		call.Epoch = 9
		if _, err := s.MoveRefs(ctx, call); !errors.Is(err, ErrNotHome) {
			t.Error("move:", err)
		}
		if err := s.ShowEvents(ctx, repo, 9, 1); !errors.Is(err, ErrNotHome) {
			t.Error("events:", err)
		}
		added, err := s.AddSnapshot(ctx, Snapshot{ID: format.RowID{1}, Repo: repo, Epoch: 9}, server, 1)
		if added || !errors.Is(err, ErrNotHome) {
			t.Error("snapshot:", added, err)
		}
		// A removal that came first costs the snapshot only.
		added, err = s.AddSnapshot(ctx, Snapshot{ID: format.RowID{1}, Repo: repo, Epoch: 1, RemovalNo: 9}, server, 1)
		if added || err != nil {
			t.Error("snapshot after a removal:", added, err)
		}
	})
}
