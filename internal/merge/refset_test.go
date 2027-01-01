package merge

import (
	"testing"
	"time"
)

// A call that is sent again with its request key answers with the move that was
// made, also for an annotated tag, which a second try writes anew.
func TestSetRefAgain(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		base := e.create(ChangesetCreate{Repo: "ana/shop", Message: "m",
			Changes: []Change{{Path: "a", Text: ptr("a")}}}).ChangesetID
		e.copies()
		call := RefSet{Repo: "ana/shop", Ref: "refs/tags/v1", To: ptr(base.String()),
			Tag: &NewTag{Message: "v1"}, RequestKey: "k"}
		first, err := e.m.SetRef(ctx, e.ana, call)
		e.must(err)
		time.Sleep(1100 * time.Millisecond) // the time of a tag is in seconds
		second, err := e.m.SetRef(ctx, e.ana, call)
		e.must(err)
		if first.New == nil || *first.New == base || second.New == nil || *second.New != *first.New ||
			second.MoveNo != first.MoveNo || second.MoveNo == 0 {
			t.Errorf("first %+v, second %+v", first, second)
		}

		// The ids of a resolved call are those of this moment, as text.
		at := "refs/tags/v1"
		r, err := e.m.ResolveRefSet(ctx, e.ana, RefSet{Repo: "ana/shop", Ref: "main", To: &at})
		e.must(err)
		if r.Repo != e.repo.ID.String() || r.Expect != nil || r.To == nil || *r.To != first.New.String() {
			t.Errorf("%+v", r)
		}
	})
}
