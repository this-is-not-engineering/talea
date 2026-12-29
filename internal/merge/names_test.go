package merge

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

func (e *env) changeOf(id format.ID) store.Change {
	e.t.Helper()
	out, err := e.s.ChangeGet(ctx, e.ana, store.ChangeGetInput{Repo: "ana/shop", ChangesetID: id.String()})
	e.must(err)
	return out
}

func versions(c store.Change) (out []format.ID) {
	for _, v := range c.Versions {
		out = append(out, v.ChangesetID)
	}
	return out
}

// merging.md, "The stable name of a change".
func TestChangeNames(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": lines(3, nil)})
		e.land(landIn(base))
		draft := func(message string, parent format.ID, name string) format.ID {
			call := in(parent, text(name, name+"\n"))
			call.Message = message
			return e.create(call).ChangesetID
		}

		// A label of the commit, then replaces without one.
		one := draft("one\n\nChange-Id: L1", base, "a")
		name := e.changeOf(one)
		if name.Label != "L1" || name.LandedID != nil || len(name.Versions) != 1 {
			t.Fatalf("%+v", name)
		}
		two := draft("two\n\nChange-Id: L1", base, "b")
		call := in(base, text("c", "c\n"))
		call.Replaces = two.String()
		three := e.create(call).ChangesetID
		if got := e.changeOf(one); got.ChangeID != name.ChangeID || !slices.Equal(versions(got), []format.ID{one, two, three}) {
			t.Fatalf("%+v", got)
		}

		// A pick is a new change, and the open one keeps the label.
		side := draft("side", base, "s")
		picked := e.made1(Pick, one, side, "")
		if got := e.changeOf(picked); got.ChangeID == name.ChangeID || got.Label != "" || len(got.On) != 1 {
			t.Errorf("pick: %+v", got)
		}

		// A stack on three; a land that rebases gives each a next version and
		// closes it.
		top := draft("top", three, "t")
		topName := e.changeOf(top).ChangeID
		if on := e.changeOf(top).On; len(on) != 1 || on[0] != (store.ChangeOn{ChangeID: name.ChangeID, Version: 3, Latest: 3}) {
			t.Errorf("on: %+v", on)
		}
		e.land(landIn(draft("other", base, "o")))
		out := e.land(landIn(top))
		low, high := out.Mapping[0].To, out.Mapping[1].To
		for id, want := range map[format.ID]string{low: name.ChangeID, high: topName} {
			if got := e.changeOf(id); got.ChangeID != want || got.LandedID == nil || *got.LandedID != id {
				t.Errorf("landed: %+v", got)
			}
		}
		again := in(base, text("d", "d\n"))
		again.Replaces = three.String()
		_, err := e.call(e.ana, again)
		var r *Error
		if !errors.As(err, &r) || r.Code != access.ErrConflict || r.Details["landed_id"] != low {
			t.Errorf("replaces a landed one: %v", err)
		}
		// The label of a landed change starts a new one.
		if got := e.changeOf(draft("new\n\nChange-Id: L1", high, "n")); got.ChangeID == name.ChangeID || got.Label != "L1" {
			t.Errorf("%+v", got)
		}

		// A squash is the next version of the source's change and closes the
		// lower one too; a merge closes the chain under it.
		tip := high
		for _, how := range []string{"squash", "merge"} {
			under := draft("under "+how, tip, "u"+how)
			over := draft("over "+how, under, "v"+how)
			underName, overName := e.changeOf(under).ChangeID, e.changeOf(over).ChangeID
			if how == "merge" {
				e.land(landIn(draft("moved", tip, "m")))
			}
			call := landIn(over)
			call.How = how
			if how == "squash" {
				call.Message = "both"
			}
			tip = e.land(call).New
			for _, id := range []format.ID{under, over} {
				got := e.changeOf(id)
				if (got.ChangeID != underName && got.ChangeID != overName) || got.LandedID == nil {
					t.Errorf("%s: %+v", how, got)
				}
			}
			if how == "squash" && e.changeOf(tip).ChangeID != overName {
				t.Errorf("squash: %+v", e.changeOf(tip))
			}
		}

		// The list, open and landed.
		open, err := e.s.ChangeList(ctx, e.ana, store.ChangeListInput{Repo: "ana/shop"})
		e.must(err)
		for _, c := range open.Changes {
			if c.LandedID != nil || c.ChangeID == name.ChangeID || c.Versions != nil {
				t.Errorf("open: %+v", c)
			}
		}
		for _, bad := range []store.ChangeGetInput{
			{Repo: "ana/shop"}, {Repo: "ana/shop", ChangeID: "x"}, {Repo: "ana/shop", ChangesetID: "1234"},
			{Repo: "ana/shop", ChangeID: name.ChangeID, ChangesetID: one.String()},
		} {
			if _, err := e.s.ChangeGet(ctx, e.ana, bad); !errors.Is(err, format.ErrInvalid) {
				t.Errorf("%+v: %v", bad, err)
			}
		}

		// Twenty drafts at once with one label are twenty versions.
		var wg sync.WaitGroup
		made := make([]format.ID, 20)
		for i := range made {
			wg.Go(func() {
				call := in(tip, text(fmt.Sprintf("p%d", i), "x\n"))
				call.Message = "p\n\nChange-Id: P"
				out, err := e.call(e.ana, call)
				if err != nil {
					t.Error(err)
				}
				made[i] = out.ChangesetID
			})
		}
		wg.Wait()
		if got := e.changeOf(made[0]); len(got.Versions) != 20 || got.Versions[19].Version != 20 {
			t.Errorf("%+v", got)
		}
	})
}
