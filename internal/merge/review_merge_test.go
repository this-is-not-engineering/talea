package merge

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// A squash that does not keep the work of a lower changeset does not count it
// as landed.
func TestSquashLowerNotLanded(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": "f\n"})
		e.land(landIn(base))
		squash := func(source format.ID) {
			call := landIn(source)
			call.How, call.Message = "squash", "m"
			e.land(call)
		}
		// The source replaces the work by other work.
		a := e.put(base, files{"f": "f\n", "work": "work\n"})
		c := e.put(a, files{"f": "f\n", "work": "work\n", "c": "c\n"})
		squash(e.put(a, files{"f": "f\n", "x": "x\n"}))
		e.land(landIn(c))
		e.wantTree(e.tip("main"), files{"f": "f\n", "x": "x\n", "c": "c\n", "work": "work\n"})

		// The source takes all of it back: the squash is empty.
		tip := e.tip("main")
		a = e.put(tip, files{"f": "f\n", "x": "x\n", "c": "c\n", "work": "work\n", "d": "d\n"})
		squash(e.put(a, files{"f": "f\n", "x": "x\n", "c": "c\n", "work": "work\n"}))
		if out := e.land(landIn(a)); out.Already {
			t.Errorf("already, but d is missing: %+v", out)
		}

		// The same by a draft of changeset_combine.
		tip = e.tip("main")
		have := e.tree(tip)
		have["g"] = "g\n"
		a = e.put(tip, have)
		delete(have, "g")
		have["h"] = "h\n"
		out := e.made1(Squash, e.put(a, have), tip, "m")
		e.land(landIn(out))
		if got := e.land(landIn(a)); got.Already {
			t.Errorf("already, but g is missing: %+v", got)
		}
	})
}

// A merge that was resolved does not make its source landed.
func TestResolvedMergeNotLanded(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": lines(3, nil)})
		e.land(landIn(base))
		tip := e.land(landIn(e.put(base, files{"f": lines(3, map[int]string{2: "branch"})}))).New
		lower := e.put(base, files{"f": lines(3, nil), "g": "g\n"})
		theirs := e.put(lower, files{"f": lines(3, map[int]string{2: "theirs"}), "g": "g\n"})
		out, err := e.run(e.ana, Combine{Repo: "ana/shop", How: "merge", Source: theirs.String(), Onto: tip.String(),
			Resolve: []Resolve{{Path: "f", Take: "branch"}}})
		e.must(err)
		// The branch moves, so the draft is merged once more.
		e.land(landIn(e.put(tip, files{"f": lines(3, map[int]string{2: "branch"}), "o": "o\n"})))
		call := landIn(out.Head)
		call.How, call.RequestKey = "merge", "k"
		e.land(call)
		// What the resolution may have left out has not landed: the names of
		// these changes stay open.
		for _, source := range []format.ID{theirs, lower} {
			if got := e.changeOf(source); got.LandedID != nil {
				t.Errorf("closed by the resolved merge: %+v", got)
			}
		}
		// The key of the merge does not answer for its source.
		keyed := landIn(theirs)
		keyed.RequestKey = "k"
		if r := e.refusedLand(e.ana, keyed, format.ErrInvalid); r.Details["reason"] != "request_key" {
			t.Errorf("details %v", r.Details)
		}
		for _, source := range []format.ID{theirs, lower} {
			r := e.refusedLand(e.ana, landIn(source), format.ErrInvalid)
			if r.Details["reason"] != "resolved_in_merge" {
				t.Errorf("details %v", r.Details)
			}
		}
		// What was on the branch before stays landed, and so does the draft.
		for _, source := range []format.ID{base, out.Head} {
			if again := e.land(landIn(source)); !again.Already {
				t.Errorf("%+v", again)
			}
		}
		fix := in(e.tip("main"), text("h", "h\n"))
		fix.Replaces = theirs.String()
		e.create(fix)
	})
}

// What was pushed to the branch itself has landed, also if a resolved merge of
// it arrives later.
func TestResolvedMergeOfBranch(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": lines(3, nil)})
		e.land(landIn(base))
		x := e.put(base, files{"f": lines(3, map[int]string{2: "x"})})
		_, err := e.m.SetRef(ctx, e.ana, RefSet{Repo: "ana/shop", Ref: "main", Expect: ptr(base.String()), To: ptr(x.String())})
		e.must(err)
		feature := e.put(base, files{"f": lines(3, map[int]string{2: "feature"})})
		out, err := e.run(e.ana, Combine{Repo: "ana/shop", How: "merge", Source: x.String(), Onto: feature.String(),
			Resolve: []Resolve{{Path: "f", Take: "branch"}}})
		e.must(err)
		call := landIn(out.Head)
		call.How = "merge"
		e.land(call)
		if again := e.land(landIn(x)); !again.Already {
			t.Errorf("%+v", again)
		}
	})
}

// A branch that gains a stack by a merge closes all of it, also what another
// branch reached before.
func TestMergeClosesStack(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": "f\n"})
		e.land(landIn(base))
		a := e.put(base, files{"f": "f\n", "a": "a\n"})
		b := e.put(a, files{"f": "f\n", "a": "a\n", "b": "b\n"})
		_, err := e.m.SetRef(ctx, e.ana, RefSet{Repo: "ana/shop", Ref: "develop", To: ptr(b.String())})
		e.must(err)
		e.land(landIn(e.put(base, files{"f": "f\n", "m": "m\n"})))
		call := landIn(b)
		call.How = "merge"
		e.land(call)
		for _, id := range []format.ID{a, b} {
			if got := e.changeOf(id); got.LandedID == nil {
				t.Errorf("open: %+v", got)
			}
		}
	})
}

// A push on top of what has landed rebased does not name it again.
func TestReviewStopsAtLanded(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": "f\n"})
		e.land(landIn(base))
		a := e.put(base, files{"f": "f\n", "a": "a\n"})
		// As git would have brought it to a topic branch: without a name.
		e.tx(func(tx *sql.Tx) error {
			for _, stmt := range []string{`DELETE FROM change_versions`, `DELETE FROM changes`} {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return err
				}
			}
			return nil
		})
		e.land(landIn(e.put(base, files{"f": "f\n", "m": "m\n"})))
		e.land(landIn(a))
		b := e.put(a, files{"f": "f\n", "a": "a\n", "b": "b\n"})
		e.must(e.s.Pushed(ctx, e.repo.ID, e.ana, nil, nil, []store.Review{{Head: b, Branch: "refs/heads/main"}}))
		list, err := e.s.ChangeList(ctx, e.ana, store.ChangeListInput{Repo: "ana/shop"})
		e.must(err)
		if len(list.Changes) != 1 {
			t.Fatalf("%+v", list.Changes)
		}
	})
}

// The record of a resolved merge outlives the fork that made it.
func TestResolvedMergeOfPurgedFork(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": lines(3, nil)})
		e.land(landIn(base))
		tip := e.land(landIn(e.put(base, files{"f": lines(3, map[int]string{2: "branch"})}))).New
		_, err := e.s.RepoFork(ctx, e.ana, format.RowID{}, store.RepoForkInput{Repo: "ana/shop", To: "ana/fork"})
		e.must(err)
		call := in(base, text("f", lines(3, map[int]string{2: "theirs"})).base(lines(3, nil)))
		call.Repo = "ana/fork"
		theirs := e.create(call).ChangesetID
		out, err := e.run(e.ana, Combine{Repo: "ana/fork", How: "merge", Source: theirs.String(), Onto: tip.String(),
			Resolve: []Resolve{{Path: "f", Take: "branch"}}})
		e.must(err)
		land := landIn(out.Head)
		land.SourceRepo = "ana/fork"
		e.land(land)

		_, err = e.s.RepoDelete(ctx, e.ana, store.RepoGetInput{Repo: "ana/fork"})
		e.must(err)
		e.tx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE jobs SET run_after=0 WHERE kind='purge_repo'`)
			return err
		})
		j, err := e.s.TakeJob(ctx, "purge_repo")
		e.must(err)
		gone, _, err := e.s.PurgeRepo(ctx, j)
		if e.must(err); !gone {
			t.Fatal("not purged")
		}
		r := e.refusedLand(e.ana, landIn(theirs), format.ErrInvalid)
		if r.Details["reason"] != "resolved_in_merge" {
			t.Errorf("details %v", r.Details)
		}
	})
}

// Only a move of its target closes a change, and every such move does.
func TestChangeClosedByTarget(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": "f\n"})
		e.land(landIn(base))
		draft := e.put(base, files{"f": "f\n", "a": "a\n"})

		eve := e.account("person", "eve", nil)
		e.grant("eve", "write")
		e.tx(func(tx *sql.Tx) error {
			_, err := access.GrantSet(ctx, e.d, tx, e.ana, access.GrantSetInput{Principal: "eve", In: "ana/shop",
				Right: "land", Pattern: "refs/heads/eve/*"})
			return err
		})
		set := func(c *access.Caller, ref string, expect *string, to format.ID) {
			_, err := e.m.SetRef(ctx, c, RefSet{Repo: "ana/shop", Ref: ref, Expect: expect, To: ptr(to.String())})
			e.must(err)
		}
		set(eve, "eve/x", nil, base)
		call := landIn(draft)
		call.Ref = "eve/x"
		_, err := e.tryLand(eve, call)
		e.must(err)
		if got := e.changeOf(draft); got.LandedID != nil {
			t.Fatalf("closed by a land on another branch: %+v", got)
		}
		// main gets what eve/x has already: no changeset is new to the repository.
		set(e.ana, "main", ptr(base.String()), draft)
		if got := e.changeOf(draft); got.LandedID == nil || *got.LandedID != draft {
			t.Errorf("open after ref_set of main: %+v", got)
		}
		// And a changeset that is new to the repository.
		next := e.put(draft, files{"f": "f\n", "a": "a\n", "b": "b\n"})
		set(e.ana, "main", ptr(draft.String()), next)
		if got := e.changeOf(next); got.LandedID == nil {
			t.Errorf("open after ref_set of main: %+v", got)
		}
	})
}

// A request_key belongs to one source.
func TestRequestKeyOneSource(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"a": "1\n"})
		e.land(landIn(base))
		one := e.put(base, files{"a": "1\n", "one": "1\n"})
		two := e.put(base, files{"a": "1\n", "two": "2\n"})
		call := landIn(one)
		call.RequestKey = "k"
		e.land(call)
		if again := e.land(call); !again.Already {
			t.Errorf("%+v", again)
		}
		call.Source = two.String()
		r := e.refusedLand(e.ana, call, format.ErrInvalid)
		if r.Details["reason"] != "request_key" {
			t.Errorf("details %v", r.Details)
		}
	})
}

// A revert of a range does not pass the path limits of a token.
func TestRevertRangePaths(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		base := e.put(root, files{"docs/a": "a\n", "src/x": "x\n"})
		one := e.put(base, files{"docs/a": "b\n", "src/x": "x\n"})
		two := e.put(one, files{"docs/a": "b\n", "src/x": "y\n"})
		var narrow *access.Caller
		e.tx(func(tx *sql.Tx) error {
			made, err := access.TokenCreate(ctx, tx, e.ana, access.TokenCreateInput{Label: "narrow", Seconds: 600,
				Scope: []access.ScopeItem{{In: []string{"*"}, Rights: []string{"read", "write"}, Paths: []string{"docs"}}}})
			if err != nil {
				return err
			}
			narrow, err = access.Resolve(ctx, tx, access.Credential{Token: made.Token}, "mcp")
			return err
		})
		call := Combine{Repo: "ana/shop", How: "revert", Source: two.String(), Since: base.String(), Onto: two.String()}
		_, err := e.run(narrow, call)
		if !errors.Is(err, access.ErrDenied) {
			t.Errorf("got %v", err)
		}
	})
}

// The text of a revert is git's.
func TestRevertText(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		base := e.put(root, files{"f": "f\n"})
		call := in(base, text("g", "g\n"))
		call.Message = `say "hi" to C:\x`
		one := e.create(call).ChangesetID
		subject := func(id format.ID) string {
			h, err := e.s.Header(ctx, e.readable("ana/shop", id))
			e.must(err)
			_, message, _ := bytes.Cut(h.Tail, []byte("\n\n"))
			s, _, _ := strings.Cut(string(message), "\n")
			return s
		}
		back := e.made1(Revert, one, one, "")
		if got := subject(back); got != `Revert "say "hi" to C:\x"` {
			t.Errorf("%s", got)
		}
		again := e.made1(Revert, back, back, "")
		if got := subject(again); got != `Reapply "say "hi" to C:\x"` {
			t.Errorf("%s", got)
		}
	})
}

// A push names only the first-parent chain above its branch, also what the
// repository had before.
func TestReviewNamesAboveTarget(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": "f\n"})
		e.land(landIn(base))
		a := e.put(base, files{"f": "f\n", "a": "a\n"})
		b := e.put(a, files{"f": "f\n", "a": "a\n", "b": "b\n"})
		// As git would have brought them to a topic branch: without names.
		e.tx(func(tx *sql.Tx) error {
			for _, stmt := range []string{`DELETE FROM change_versions`, `DELETE FROM changes`} {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return err
				}
			}
			return nil
		})
		e.must(e.s.Pushed(ctx, e.repo.ID, e.ana, nil, nil, []store.Review{{Head: b, Branch: "refs/heads/main"}}))
		list, err := e.s.ChangeList(ctx, e.ana, store.ChangeListInput{Repo: "ana/shop"})
		e.must(err)
		if len(list.Changes) != 2 {
			t.Fatalf("%+v", list.Changes)
		}
		e.changeOf(a)
		e.changeOf(b)
	})
}

// merging.md, "Tests that prove it", 18: too many merged bytes refuse the call,
// and nothing is written.
func TestCombineMemory(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		const paths = 40
		middle := strings.Repeat(strings.Repeat("x", 63)+"\n", 2<<20/64)
		changed := func(parent format.ID, first, last string) format.ID {
			call := in(parent)
			for i := range paths {
				call.Changes = append(call.Changes, text(fmt.Sprintf("f%d", i), fmt.Sprintf("%s %d\n", first, i)+middle+last+"\n"))
			}
			if parent != root {
				for i := range call.Changes {
					id, _ := format.HashContent([]byte(fmt.Sprintf("top %d\n", i) + middle + "end\n"))
					call.Changes[i].BaseContentID = id.String()
				}
			}
			return e.create(call).ChangesetID
		}
		base := changed(root, "top", "end")
		onto, source := changed(base, "TOP", "end"), changed(base, "top", "END")
		drafts, files := e.drafts(), e.files()
		_, err := e.how(Rebase, source, onto, "")
		var r *Error
		if !errors.As(err, &r) || r.Code != format.ErrTooLarge || r.Details["limit"] != "merged_bytes" {
			t.Fatalf("got %v", err)
		}
		if e.drafts() != drafts || e.files() != files {
			t.Error("the refused call wrote")
		}
	})
}
