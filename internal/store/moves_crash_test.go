package store

import (
	"encoding/hex"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// moveStep is the call in which the points of a move lie: one move of main with
// a request_key, and the events shown. next is the new tip in hex.
func moveStep(s *Store, next string) error {
	var repo, old []byte
	if err := s.db.Read.QueryRowContext(ctx, `SELECT repo_id, changeset_id FROM refs`).Scan(&repo, &old); err != nil {
		return err
	}
	b, err := hex.DecodeString(next)
	if err != nil {
		return err
	}
	call := callOf(format.RowID(repo), to(main_, format.ID(old), format.ID(b)))
	call.RequestKey = "a-17"
	out, err := s.MoveRefs(ctx, call)
	if err != nil {
		return err
	}
	return s.ShowEvents(ctx, call.Repo, call.Epoch, out[0].EventNo)
}

func TestMoveCrash(t *testing.T) {
	for _, point := range []string{"move.in_tx", "move.committed", "move.shown"} {
		t.Run(point, func(t *testing.T) {
			eachBackup(t, func(t *testing.T, s *Store, dsn string) {
				owner(t, s)
				repo, _ := newRepo(t, s, "r")
				a := commit(t, s, repo, "a", map[string]string{"f": "1"})
				b := commit(t, s, repo, "b", map[string]string{"f": "2"}, a)
				moveAll(t, s, callOf(repo, to(main_, format.ID{}, a)))
				call := callOf(repo, to(main_, a, b))
				call.RequestKey = "a-17"

				crash(t, point, dsn, s.dir, hex.EncodeToString(b[:]))

				shown := func() [2]int {
					return [2]int{one[int](t, s, `SELECT event_no FROM repos`), one[int](t, s, `SELECT event_shown FROM repos`)}
				}
				want := map[string]struct {
					tip   format.ID
					moves int
					shown [2]int
				}{
					"move.in_tx":     {a, 1, [2]int{1, 1}}, // nothing stays
					"move.committed": {b, 2, [2]int{2, 1}}, // a move that the git copy lacks
					"move.shown":     {b, 2, [2]int{2, 2}}, // all done, no answer sent
				}[point]
				if got := tipOf(t, s, repo, main_); got != want.tip || numbers(t, s, repo)[0] != want.moves || shown() != want.shown {
					t.Fatalf("after the kill: tip %s, rows %v, shown %v", got, numbers(t, s, repo), shown())
				}
				noFaults(t, s)
				// The caller repeats: the same key gives the same move, or the first.
				out, err := s.MoveRefs(ctx, call)
				must(t, err)
				if out[0] != (Moved{MoveNo: 2, EventNo: 2}) || numbers(t, s, repo)[0] != 2 {
					t.Errorf("the call again: %+v, rows %v", out, numbers(t, s, repo))
				}
				must(t, s.ShowEvents(ctx, repo, 1, 2))
				if shown() != [2]int{2, 2} {
					t.Errorf("after the repair: %v", shown())
				}
				noFaults(t, s)
			})
		})
	}
}
