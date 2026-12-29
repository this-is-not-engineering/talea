package gitcopy

import (
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// removalJobs runs the jobs of removals that are due.
func (e *served) removalJobs() {
	e.t.Helper()
	for {
		j, err := e.s.TakeJob(bg, RemovalKinds...)
		e.must(err)
		if j == nil {
			return
		}
		e.must(e.s.RunJob(bg, j, e.c.Removal))
	}
}

// block is removal_create with a literal, and the scan.
func (e *served) block(literal string) format.RowID {
	e.t.Helper()
	made, err := e.s.RemovalCreate(bg, e.ana, store.RemovalCreateInput{Repo: "ana/app",
		Literals: []store.RemovalLiteral{{Find: literal}}})
	e.must(err)
	e.removalJobs()
	return made.RemovalID
}

func (e *served) startRemoval(id format.RowID) {
	e.t.Helper()
	got, err := e.s.RemovalGet(bg, e.ana, store.RemovalRef{RemovalID: id})
	e.must(err)
	if got.PlanID == nil {
		e.t.Fatalf("no plan: %+v", got)
	}
	_, err = e.s.RemovalStart(bg, e.ana, store.RemovalStartInput{RemovalID: id, PlanID: *got.PlanID})
	e.must(err)
}

func (e *served) removalDone(id format.RowID) {
	e.t.Helper()
	got, err := e.s.RemovalGet(bg, e.ana, store.RemovalRef{RemovalID: id})
	e.must(err)
	if got.State != "done" {
		e.t.Fatalf("the removal is %s %s: %s", got.State, got.Phase, got.LastError)
	}
}

// A land between the repair of the new copy and its check does not fail the
// removal.
func TestRemovalLandWhileOpening(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "leaked-0123456789-abcdefgh"
		repo := e.repo("ana/app")
		tip := e.commit(repo, "one", map[string]string{"s.env": "S=" + secret})
		e.set(repo, "refs/heads/main", format.ID{}, tip)
		trimmed(t, t.TempDir(), "clone", "--quiet", e.url("ana/app"), "was")
		id := e.block(secret)
		e.startRemoval(id)
		next := e.commit(repo, "meanwhile", map[string]string{"s.env": "S=", "l": "x"}, tip)
		landed := false
		// The hook runs in a goroutine of the copy: it must not end it with Fatal.
		fault.Hook = func(point string) {
			if point != "removal.open_repaired" || landed {
				return
			}
			landed = true
			epoch, err := e.s.Epoch(bg, repo, e.server)
			if err == nil {
				_, err = e.s.MoveRefs(bg, store.MoveCall{Repo: repo, Caller: e.ana, Epoch: epoch, Via: "ref_set",
					Moves: []store.Move{move("refs/heads/main", tip, next)}})
			}
			if err != nil {
				t.Error(err)
			}
		}
		defer func() { fault.Hook = nil }()
		e.removalJobs()
		if !landed {
			t.Fatal("the point was not reached")
		}
		e.removalDone(id)
		dir := t.TempDir()
		trimmed(t, dir, "clone", "--quiet", e.url("ana/app"), "now")
		if log := trimmed(t, dir+"/now", "log", "--format=%s", "origin/main"); !strings.HasPrefix(log, "meanwhile") {
			t.Errorf("the log after the removal: %q", log)
		}
	})
}
