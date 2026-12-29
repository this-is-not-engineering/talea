package merge

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// runner is an account that may claim and report "test" on ana/shop.
func (e *env) runner() *access.Caller {
	e.t.Helper()
	c := e.account("service", "runner", nil)
	c.TokenID = format.RowID{9}
	e.tx(func(tx *sql.Tx) error {
		_, err := access.GrantSet(ctx, e.d, tx, e.ana, access.GrantSetInput{Principal: "runner", In: "ana/shop", Right: "check_report", Pattern: "test"})
		return err
	})
	return c
}

func (e *env) passNext(run *access.Caller, want format.ID) {
	e.t.Helper()
	claimed, err := e.s.Claim(ctx, run, store.ClaimInput{Name: "test", Minutes: 5})
	e.must(err)
	if claimed.Job == nil || claimed.Job.ChangesetID != want {
		e.t.Fatalf("job %+v, want %s", claimed.Job, want)
	}
	_, err = e.s.CheckSet(ctx, run, store.CheckSetInput{Repo: "ana/shop", ChangesetID: want.String(), Name: "test", State: "pass"})
	e.must(err)
}

// A land waits for its checks, then lands what was tested; after the branch
// moved, a result on the new tip is asked for.
func TestLandAfterChecks(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"a": "1\n"})
		e.land(landIn(base))
		tip := e.land(landIn(e.put(base, files{"a": "1\n", "b": "2\n"}))).New
		rule := store.RuleSetInput{Repo: "ana/shop", BranchRule: store.BranchRule{Ref: "refs/heads/main", Check: "test", OnResult: true}}
		_, err := e.s.RuleSet(ctx, e.ana, rule)
		e.must(err)
		run := e.runner()

		source := e.put(base, files{"a": "1\n", "c": "3\n"})
		first := e.notLanded(e.ana, landIn(source), store.ErrChecksMissing)
		candidate := first.Details["candidate"].(format.ID)
		if got := first.Details["on_source"].([]string); len(got) != 0 {
			t.Error("on_result asks the candidate, not", got)
		}
		e.passNext(run, candidate)
		list, err := e.s.CheckList(ctx, e.ana, store.CheckListInput{Repo: "ana/shop", Rev: candidate.String(), Ref: "main", WaitS: 5})
		e.must(err)
		if len(list.Missing) != 0 || len(list.Checks) != 1 || list.Checks[0].State != "pass" {
			t.Errorf("check_list %+v", list)
		}

		// The branch moves after the check.
		other := e.put(tip, files{"a": "1\n", "b": "2\n", "d": "4\n"})
		e.notLanded(e.ana, landIn(other), store.ErrChecksMissing)
		e.passNext(run, other)
		tip = e.land(landIn(other)).New
		second := e.notLanded(e.ana, landIn(source), store.ErrChecksMissing)
		next := second.Details["candidate"].(format.ID)
		if next == candidate || e.tip("main") != tip {
			t.Fatal("a result for an older tip let a land through")
		}
		e.passNext(run, next)
		if out := e.land(landIn(source)); out.New != next {
			t.Errorf("landed %s, tested %s", out.New, next)
		}
	})
}

// A dry run compares the changesets that it did not store with their sources.
func TestLandCheckOfSource(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"a": "1\n"})
		e.land(landIn(base))
		e.land(landIn(e.put(base, files{"a": "1\n", "b": "2\n"})))
		source := e.put(base, files{"a": "1\n", "c": "3\n"})
		_, err := e.s.RuleSet(ctx, e.ana, store.RuleSetInput{Repo: "ana/shop", BranchRule: store.BranchRule{Ref: "refs/heads/main", Check: "test"}})
		e.must(err)

		dry := landIn(source)
		dry.DryRun = true
		r := e.refusedLand(e.ana, dry, store.ErrChecksMissing)
		if got := r.Details["on_source"].([]string); !slices.Equal(got, []string{"test"}) {
			t.Error("dry run: on_source", got)
		}
		run := e.runner()
		_, err = e.s.CheckSet(ctx, run, store.CheckSetInput{Repo: "ana/shop", ChangesetID: source.String(), Name: "test", State: "pass"})
		e.must(err)
		if _, err := e.tryLand(e.ana, dry); err != nil {
			t.Error("dry run after the pass:", err)
		}
		out := e.land(landIn(source))
		if out.New == source {
			t.Error("the source was not rebased")
		}
	})
}

// The candidate of a squash is used again, and a squash with another message is
// another one.
func TestLandSquashAfterChecks(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"a": "1\n"})
		e.land(landIn(base))
		_, err := e.s.RuleSet(ctx, e.ana, store.RuleSetInput{Repo: "ana/shop",
			BranchRule: store.BranchRule{Ref: "refs/heads/main", Check: "test", OnResult: true}})
		e.must(err)
		run := e.runner()
		source := e.put(base, files{"a": "1\n", "c": "3\n"})
		call := landIn(source)
		call.How, call.Message = "squash", "one"
		candidate := e.notLanded(e.ana, call, store.ErrChecksMissing).Details["candidate"].(format.ID)
		other := call
		other.Message = "two"
		if e.notLanded(e.ana, other, store.ErrChecksMissing).Details["candidate"].(format.ID) == candidate {
			t.Error("another message, the same candidate")
		}
		e.passNext(run, candidate)
		if out := e.land(call); out.New != candidate {
			t.Errorf("landed %s, tested %s", out.New, candidate)
		}
	})
}
