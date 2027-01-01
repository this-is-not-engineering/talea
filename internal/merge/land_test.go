package merge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// gitCopies stands for the git copies: it shows the events as syncCopy does.
type gitCopies struct {
	s       *store.Store
	mu      sync.Mutex
	brought []format.ID
	broken  bool
	during  func() // runs in Bring: between the plan and the move
}

func (g *gitCopies) Bring(_ context.Context, _ format.RowID, _ bool, ids ...format.ID) (func(), error) {
	g.mu.Lock()
	g.brought = append(g.brought, ids...)
	during := g.during
	g.mu.Unlock()
	if during != nil {
		during()
	}
	return nil, nil
}

func (g *gitCopies) Sync(ctx context.Context, repo format.RowID, _ int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.broken {
		return errors.New("no space left")
	}
	last, _, _, err := g.s.Hidden(ctx, repo)
	if err != nil {
		return err
	}
	return g.s.ShowEvents(ctx, repo, 1, last)
}

var testServer = format.RowID{1}

// copies makes the merger of e the home of the repository, with copies.
func (e *env) copies() *gitCopies {
	e.tx(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE homes SET server_id=$1`, testServer[:])
		return err
	})
	g := &gitCopies{s: e.s}
	e.m.AtHome(testServer, g)
	return g
}

func landIn(source format.ID) Land {
	return Land{Repo: "ana/shop", Ref: "main", Source: source.String()}
}

func (e *env) tryLand(c *access.Caller, call Land) (LandOutput, error) {
	out, err := e.m.Land(ctx, c, call)
	out.Cleanup()
	return out, err
}

func (e *env) land(call Land) LandOutput {
	e.t.Helper()
	out, err := e.tryLand(e.ana, call)
	if err != nil {
		var r *Error
		if errors.As(err, &r) {
			e.t.Fatalf("%v: %+v", err, r.Details)
		}
		e.t.Fatal(err)
	}
	return out
}

// written is what a refused call and a dry run must leave as it was.
func (e *env) written() string {
	e.t.Helper()
	var moves, events int64
	e.must(e.d.Read.QueryRowContext(ctx, `SELECT move_no, event_no FROM repos WHERE repo_id=$1`, e.repo.ID[:]).Scan(&moves, &events))
	return fmt.Sprintf("%d drafts, %d files, move %d, event %d", e.drafts(), e.files(), moves, events)
}

// notLanded wants the call to fail with this code.
func (e *env) notLanded(c *access.Caller, call Land, code error) *Error {
	e.t.Helper()
	_, err := e.tryLand(c, call)
	var r *Error
	if !errors.As(err, &r) || !errors.Is(err, code) {
		e.t.Fatalf("got %v, want %v", err, code)
	}
	return r
}

// refusedLand is notLanded, and nothing was written.
func (e *env) refusedLand(c *access.Caller, call Land, code error) *Error {
	e.t.Helper()
	before := e.written()
	r := e.notLanded(c, call, code)
	if after := e.written(); after != before {
		e.t.Errorf("a refused call wrote: %s, before %s", after, before)
	}
	return r
}

func (e *env) tip(ref string) format.ID {
	e.t.Helper()
	repo, err := e.s.OpenRepo(ctx, e.ana, "ana/shop", "read")
	e.must(err)
	at, err := e.s.Resolve(ctx, repo, "refs/heads/"+ref)
	e.must(err)
	return at.ID()
}

// history is the first-parent chain of a branch, newest first.
func (e *env) history(ref string) (out []format.ID) {
	e.t.Helper()
	for id := e.tip(ref); ; {
		out = append(out, id)
		h, err := e.s.Header(ctx, e.readable("ana/shop", id))
		e.must(err)
		if len(h.Parents) == 0 {
			return out
		}
		id = h.Parents[0].ID
	}
}

// branch makes or moves a branch without a land.
func (e *env) branch(name string, old, to format.ID) {
	e.t.Helper()
	move := store.Move{Ref: "refs/heads/" + name, New: &to, Force: true}
	if old != root {
		move.Old = &old
	}
	_, err := e.s.MoveRefs(ctx, store.MoveCall{Repo: e.repo.ID, Caller: e.ana, Epoch: 1, Via: "ref_set",
		Atomic: true, Moves: []store.Move{move}})
	e.must(err)
}

func (e *env) shownAll() {
	e.t.Helper()
	last, shown, _, err := e.s.Hidden(ctx, e.repo.ID)
	e.must(err)
	if last != shown {
		e.t.Errorf("events up to %d, shown up to %d", last, shown)
	}
}

func pairs(p ...format.ID) (out []LandedPair) {
	for i := 0; i < len(p); i += 2 {
		out = append(out, LandedPair{p[i], p[i+1]})
	}
	return out
}

func TestLand(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		g := e.copies()
		// The first land creates the default branch and keeps the ids.
		a := e.put(root, files{"a": "1\n"})
		b := e.put(a, files{"a": "1\n", "b": "2\n"})
		first := e.land(landIn(b))
		if first.Old != nil || first.New != b || first.Already || first.MoveNo != 1 || first.EventNo == 0 || first.CopyBehind ||
			!slices.Equal(first.Mapping, pairs(a, a, b, b)) {
			t.Fatalf("first land: %+v", first)
		}
		e.shownAll()

		// On the tip: nothing is rewritten.
		c := e.put(b, files{"a": "1\n", "b": "2\n", "c": "3\n"})
		if out := e.land(landIn(c)); out.New != c || *out.Old != b || !slices.Equal(out.Mapping, pairs(c, c)) {
			t.Fatalf("land on the tip: %+v", out)
		}

		// Below the tip: the chain is rebased.
		d := e.put(b, files{"a": "1\n", "b": "2\n", "d": "4\n"})
		f := e.put(d, files{"a": "1\n", "b": "2\n", "d": "4\n", "f": "5\n"})
		out := e.land(landIn(f))
		if out.New == f || *out.Old != c || len(out.Mapping) != 2 || out.Mapping[0].From != d || out.Mapping[1] != (LandedPair{f, out.New}) {
			t.Fatalf("rebase: %+v", out)
		}
		e.wantTree(out.New, files{"a": "1\n", "b": "2\n", "c": "3\n", "d": "4\n", "f": "5\n"})
		h, err := e.s.Header(ctx, e.readable("ana/shop", out.New))
		e.must(err)
		was, err := e.s.Header(ctx, e.readable("ana/shop", f))
		e.must(err)
		if h.Git != out.NewGitID || len(was.Landed) != 1 {
			t.Errorf("answer %+v, git %s, landed %v", out, h.Git, was.Landed)
		}
		if got, want := e.history("main"), []format.ID{out.New, out.Mapping[0].To, c, b, a}; !slices.Equal(got, want) {
			t.Errorf("history %v, want %v", got, want)
		}
		if g.brought[len(g.brought)-1] != out.New {
			t.Errorf("objects of %v", g.brought)
		}
		if !strings.Contains(out.Text(), "== landed: main is now "+out.New.String()) {
			t.Errorf("text %q", out.Text())
		}

		// What has landed does not land again, by source, by a part of it, or
		// because the branch contains it.
		before := e.written()
		for _, call := range []struct {
			source, new format.ID
			mapping     []LandedPair
		}{
			{f, out.New, out.Mapping},
			{d, out.Mapping[0].To, pairs(d, out.Mapping[0].To)},
			{a, a, pairs(a, a)},
			{out.New, out.New, nil},
		} {
			again := e.land(landIn(call.source))
			if !again.Already || again.New != call.new || !slices.Equal(again.Mapping, call.mapping) {
				t.Errorf("again %s: %+v", call.source, again)
			}
		}
		if after := e.written(); after != before {
			t.Errorf("landing again wrote: %s, before %s", after, before)
		}
		if again := e.land(landIn(f)); again.MoveNo != out.MoveNo || again.EventNo != out.EventNo || *again.Old != c {
			t.Errorf("the old result: %+v", again)
		}

		// The lower part of a stack lands, then the rest: only the rest is new.
		low := e.put(b, files{"a": "1\n", "b": "2\n", "low": "l\n"})
		high := e.put(low, files{"a": "1\n", "b": "2\n", "low": "l\n", "high": "h\n"})
		lowOn, highOn := e.land(landIn(low)), e.land(landIn(high))
		if len(highOn.Mapping) != 1 || highOn.Mapping[0].From != high || *highOn.Old != lowOn.New || e.history("main")[1] != lowOn.New {
			t.Fatalf("the rest of a stack: %+v", highOn)
		}
	})
}

func TestLandMergedAndDropped(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": lines(10, nil)})
		e.land(landIn(base))
		top := e.put(base, files{"f": lines(10, map[int]string{2: "top"})})
		low := e.put(base, files{"f": lines(10, map[int]string{9: "low"})})
		e.land(landIn(top))
		out := e.land(landIn(low))
		e.wantTree(out.New, files{"f": lines(10, map[int]string{2: "top", 9: "low"})})
		if len(out.MergedFiles) != 1 || out.MergedFiles[0].Changeset != out.New || string(out.MergedFiles[0].Path) != "f" {
			t.Errorf("merged %+v", out.MergedFiles)
		}
		var data string
		e.must(e.d.Read.QueryRowContext(ctx, `SELECT data FROM events WHERE repo_id=$1 AND event_no=$2`, e.repo.ID[:], out.EventNo).Scan(&data))
		for _, want := range []string{`"via":"land"`, `"how":"rebase"`, `"merged_files":1`, low.String()} {
			if !strings.Contains(data, want) {
				t.Errorf("event %s lacks %s", data, want)
			}
		}

		// The same change as another changeset: it is on the branch already.
		call := in(base, edit("f", "2\n", "top\n"))
		call.Message = "the same again"
		same := e.create(call).ChangesetID
		again := e.land(landIn(same))
		if !again.Already || again.New != out.New || *again.Old != out.New || again.MoveNo != out.MoveNo {
			t.Errorf("an empty land: %+v", again)
		}
		if e.tip("main") != out.New {
			t.Error("the branch moved")
		}
		if again = e.land(landIn(same)); !again.Already || again.New != out.New || !slices.Equal(again.Mapping, pairs(same, out.New)) {
			t.Errorf("and again: %+v", again)
		}
	})
}

// lines is n numbered lines, some of them replaced.
func lines(n int, with map[int]string) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		if s, ok := with[i]; ok {
			fmt.Fprintln(&b, s)
		} else {
			fmt.Fprintln(&b, i)
		}
	}
	return b.String()
}

func TestLandRequestKey(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"a": "1\n"})
		e.land(landIn(base))
		e.branch("side", root, base)
		one := e.put(base, files{"a": "1\n", "one": "1\n"})
		two := e.put(base, files{"a": "1\n", "two": "2\n"})
		call := func(source format.ID, key string) Land {
			return Land{Repo: "ana/shop", Ref: "side", Source: source.String(), RequestKey: key}
		}
		e.land(call(one, "k1"))
		out := e.land(call(two, "k2"))
		e.land(call(e.put(out.New, files{"a": "2\n", "one": "1\n", "two": "2\n"}), "k3"))

		// The key answers with its own result, also when the branch is further.
		again := e.land(call(two, "k2"))
		if !again.Already || again.New != out.New || again.MoveNo != out.MoveNo || *again.Old != one ||
			!slices.Equal(again.Mapping, out.Mapping) {
			t.Errorf("again %+v, first %+v", again, out)
		}
		var launcher []byte
		e.must(e.d.Read.QueryRowContext(ctx, `SELECT launched_by FROM ref_moves WHERE repo_id=$1 AND move_no=$2`,
			e.repo.ID[:], out.MoveNo).Scan(&launcher))
		if launcher != nil {
			t.Errorf("launched_by %x", launcher)
		}

		// Another starter of the same identity must not get the result.
		bob := e.account("person", "bob", nil)
		run := *e.ana
		run.Launcher = bob.Principal
		r := e.refusedLand(&run, call(two, "k2"), format.ErrInvalid)
		if r.Details["reason"] != "request_key" {
			t.Errorf("details %v", r.Details)
		}
		three := e.put(e.tip("side"), files{"a": "3\n", "one": "1\n", "two": "2\n"})
		started, err := e.tryLand(&run, call(three, "k4"))
		e.must(err)
		e.must(e.d.Read.QueryRowContext(ctx, `SELECT launched_by FROM ref_moves WHERE repo_id=$1 AND move_no=$2`,
			e.repo.ID[:], started.MoveNo).Scan(&launcher))
		if format.RowID(launcher) != bob.Principal {
			t.Errorf("launched_by %x, want %s", launcher, bob.Principal)
		}

		// A forced move dropped the result: the key is spent, the work is gone.
		e.branch("side", e.tip("side"), base)
		e.refusedLand(e.ana, call(two, "k2"), format.ErrInvalid)
		back := e.land(call(two, ""))
		if back.Already || e.tip("side") != back.New {
			t.Errorf("after the force: %+v", back)
		}
		// The row of landed was replaced.
		if third := e.land(call(two, "")); !third.Already || third.New != back.New || third.MoveNo != back.MoveNo {
			t.Errorf("a third call: %+v", third)
		}
	})
}

func TestLandConflict(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": lines(5, nil)})
		e.land(landIn(base))
		a := e.put(base, files{"f": lines(5, nil), "g": "a\n"})
		b := e.put(a, files{"f": lines(5, map[int]string{3: "change"}), "g": "a\n"})
		main := e.land(landIn(e.put(base, files{"f": lines(5, map[int]string{3: "branch"})}))).New

		// A dry run stores nothing, and its next call is the whole range.
		call := landIn(b)
		call.DryRun = true
		r := e.refusedLand(e.ana, call, access.ErrConflict)
		next := r.Details["next"].(Next)
		if len(r.Details["done"].([]store.Pair)) != 0 || next.Arguments.Since != base.String() ||
			next.Arguments.Onto != main.String() || next.Arguments.Source != b.String() || r.Details["cursor"] != nil {
			t.Errorf("dry run: %+v", r.Details)
		}

		r = e.notLanded(e.ana, landIn(b), access.ErrConflict)
		done, next := r.Details["done"].([]store.Pair), r.Details["next"].(Next)
		if e.tip("main") != main || len(done) != 1 || done[0].From != a || next.Operation != "changeset_combine" ||
			next.Arguments.Since != a.String() || next.Arguments.Onto != done[0].To.String() {
			t.Fatalf("conflict: %+v", r.Details)
		}
		c := r.Details["conflicts"].([]PathConflict)
		if len(c) != 1 || c[0].Path != "f" || len(c[0].Hunks) != 1 || !strings.Contains(next.Text, "land the new head") {
			t.Fatalf("conflicts %+v", c)
		}
		call2 := next.Arguments
		call2.Resolve = []Resolve{{Path: "f", Hunks: []HunkFix{{N: 1, Text: ptr("both\n")}}}}
		solved, err := e.run(e.ana, call2)
		e.must(err)
		out := e.land(landIn(solved.Head))
		if out.New != solved.Head || e.history("main")[1] != done[0].To {
			t.Errorf("after the resolution: %+v", out)
		}
		e.wantTree(out.New, files{"f": lines(5, map[int]string{3: "both"}), "g": "a\n"})
	})
}

func TestLandDryRun(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		g := e.copies()
		a := e.put(root, files{"a": "1\n"})
		dry := func(source format.ID) LandOutput {
			t.Helper()
			before := e.written()
			call := landIn(source)
			call.DryRun = true
			out := e.land(call)
			if after := e.written(); after != before {
				t.Errorf("a dry run wrote: %s, before %s", after, before)
			}
			if out.MoveNo != 0 || out.EventNo != 0 || out.CopyBehind {
				t.Errorf("dry run: %+v", out)
			}
			return out
		}
		if out := dry(a); out.Old != nil || out.New != a || out.Already {
			t.Errorf("first: %+v", out)
		}
		if len(g.brought) != 0 {
			t.Errorf("a dry run wrote objects: %v", g.brought)
		}
		e.land(landIn(a))
		if out := dry(a); !out.Already || out.New != a {
			t.Errorf("landed: %+v", out)
		}
		b := e.put(a, files{"a": "1\n", "b": "2\n"})
		c := e.put(a, files{"a": "1\n", "c": "3\n"})
		if out := dry(b); out.New != b || !slices.Equal(out.Mapping, pairs(b, b)) {
			t.Errorf("no rewrite: %+v", out)
		}
		e.land(landIn(b))
		// Ids that do not exist yet are left out.
		out := dry(c)
		if *out.Old != b || out.New != root || out.NewGitID != (format.GitID{}) || !slices.Equal(out.Mapping, pairs(c, root)) {
			t.Errorf("rebase: %+v", out)
		}
		data, err := json.Marshal(out)
		e.must(err)
		for _, field := range []string{`"new"`, `"new_git_id"`, `"to"`} {
			if strings.Contains(string(data), field) {
				t.Errorf("%s in %s", field, data)
			}
		}
		if !strings.Contains(out.Text(), "nothing was written") {
			t.Errorf("text %q", out.Text())
		}
	})
}

func TestLandChecks(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"a": "1\n"})
		e.land(landIn(base))
		tip := e.land(landIn(e.put(base, files{"a": "1\n", "b": "2\n"}))).New
		source := e.put(base, files{"a": "1\n", "c": "3\n"})
		rule := store.RuleSetInput{Repo: "ana/shop", BranchRule: store.BranchRule{Ref: "refs/heads/main", Check: "test"}}
		_, err := e.s.RuleSet(ctx, e.ana, rule)
		e.must(err)

		r := e.notLanded(e.ana, landIn(source), store.ErrChecksMissing)
		candidate, ok := r.Details["candidate"].(format.ID)
		if !ok || !slices.Equal(r.Details["missing"].([]string), []string{"test"}) || r.Details["on_source"] == nil ||
			!strings.Contains(r.Message, "check_list") || e.tip("main") != tip {
			t.Fatalf("details %+v, %s", r.Details, r.Message)
		}
		e.wantTree(candidate, files{"a": "1\n", "b": "2\n", "c": "3\n"})

		// Later, the same source gives the same candidate, so that its checks
		// count.
		old := clock
		clock = func() time.Time { return old().Add(time.Hour) }
		defer func() { clock = old }()
		drafts := e.drafts()
		if again := e.refusedLand(e.ana, landIn(source), store.ErrChecksMissing); again.Details["candidate"] != candidate {
			t.Errorf("candidate %v, was %v", again.Details["candidate"], candidate)
		}
		call := landIn(source)
		call.DryRun = true
		if dry := e.refusedLand(e.ana, call, store.ErrChecksMissing); dry.Details["candidate"] != candidate {
			t.Errorf("dry run: %+v", dry.Details)
		}
		// Another starter has a candidate of its own.
		run := *e.ana
		run.Launcher = e.account("person", "bob", nil).Principal
		if other := e.notLanded(&run, landIn(source), store.ErrChecksMissing); other.Details["candidate"] == candidate {
			t.Error("the candidate of another starter was used")
		}
		if e.drafts() != drafts+1 {
			t.Errorf("%d drafts, was %d", e.drafts(), drafts)
		}
		// Without new changesets there is no candidate.
		// The source itself is asked for, which is the one thing that is written.
		own := e.notLanded(e.ana, landIn(e.put(tip, files{"a": "4\n", "b": "2\n"})), store.ErrChecksMissing)
		if own.Details["candidate"] != nil {
			t.Errorf("details %+v", own.Details)
		}

		rule.Remove = true
		_, err = e.s.RuleSet(ctx, e.ana, rule)
		e.must(err)
		if out := e.land(landIn(source)); out.New != candidate {
			t.Errorf("landed %s, tested %s", out.New, candidate)
		}
	})
}

func TestLandExact(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		a := e.put(root, files{"a": "1\n"})
		e.land(landIn(a))
		b := e.put(a, files{"a": "2\n"})
		c := e.put(b, files{"a": "3\n"})
		side := e.put(a, files{"a": "1\n", "s": "s\n"})
		exact := func(source format.ID) Land {
			call := landIn(source)
			call.How = "exact"
			return call
		}
		out := e.land(exact(c))
		if out.New != c || *out.Old != a || !slices.Equal(out.Mapping, pairs(b, b, c, c)) {
			t.Errorf("exact: %+v", out)
		}
		r := e.refusedLand(e.ana, exact(side), ErrBehind)
		if r.Details["current"] != c || !strings.Contains(r.Message, "rebase") {
			t.Errorf("behind: %+v, %s", r.Details, r.Message)
		}
		if again := e.land(exact(b)); !again.Already || again.New != b {
			t.Errorf("a part of it: %+v", again)
		}
	})
}

func TestLandRefused(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"a": "1\n"})
		e.refusedLand(e.ana, Land{Repo: "ana/shop", Ref: "other", Source: base.String()}, access.ErrNotFound)
		e.land(landIn(base))
		next := e.put(base, files{"a": "1\n", "docs/x": "x\n"})
		for name, change := range map[string]func(*Land){
			"ref":         func(l *Land) { l.Ref = "" },
			"tag":         func(l *Land) { l.Ref = "refs/tags/v1" },
			"ref name":    func(l *Land) { l.Ref = "a..b" },
			"source":      func(l *Land) { l.Source = "" },
			"short":       func(l *Land) { l.Source = l.Source[:12] },
			"how":         func(l *Land) { l.How = "pick" },
			"no message":  func(l *Land) { l.How = "squash" },
			"message":     func(l *Land) { l.Message = "m" },
			"request_key": func(l *Land) { l.RequestKey = strings.Repeat("k", 256) },
		} {
			t.Run(name, func(t *testing.T) {
				call := landIn(next)
				change(&call)
				e.refusedLand(e.ana, call, format.ErrInvalid)
			})
		}
		e.refusedLand(e.ana, landIn(format.ID{1}), access.ErrNotFound)
		e.refusedLand(e.ana, Land{Repo: "ana/none", Ref: "main", Source: next.String()}, access.ErrNotFound)
		e.refusedLand(e.ana, Land{Repo: "ana/shop", Ref: "other", Source: next.String()}, access.ErrNotFound)

		bob := e.account("person", "bob", nil)
		e.refusedLand(bob, landIn(next), access.ErrNotFound)
		e.grant("bob", "read")
		r := e.refusedLand(bob, landIn(next), access.ErrDenied)
		if r.Details["right"] != "land" {
			t.Errorf("details %+v", r.Details)
		}
		// A dry run gives the error that the real call would give.
		call := landIn(next)
		call.DryRun = true
		e.refusedLand(bob, call, access.ErrDenied)

		for _, mode := range []string{"archived", "following"} {
			e.tx(func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE repos SET mode=$2 WHERE repo_id=$1`, e.repo.ID[:], mode)
				return err
			})
			if r := e.refusedLand(e.ana, landIn(next), access.ErrDenied); r.Details["reason"] != mode {
				t.Errorf("%s: %+v", mode, r.Details)
			}
		}
		e.tx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE repos SET mode='normal' WHERE repo_id=$1`, e.repo.ID[:])
			return err
		})

		// Not the home.
		e.m.AtHome(format.RowID{9}, nil)
		_, err := e.tryLand(e.ana, landIn(next))
		if !errors.Is(err, db.ErrUnavailable) {
			t.Errorf("not the home: %v", err)
		}
		e.copies()

		// A path rule of the branch holds after the rebase, and in a dry run.
		e.land(landIn(e.put(base, files{"a": "1\n", "b": "2\n"})))
		e.account("group", "ana.docs", nil)
		docs := "docs"
		_, err = e.s.RuleSet(ctx, e.ana, store.RuleSetInput{Repo: "ana/shop",
			BranchRule: store.BranchRule{Ref: "refs/heads/main", Path: &docs, Principal: "ana.docs"}})
		e.must(err)
		for _, dry := range []bool{true, false} {
			call := landIn(next)
			call.DryRun = dry
			tip := e.tip("main")
			r := e.notLanded(e.ana, call, access.ErrDenied)
			if r.Details["path"] != "docs/x" || !slices.Equal(r.Details["groups"].([]string), []string{"ana.docs"}) || e.tip("main") != tip {
				t.Errorf("dry %v: %+v", dry, r.Details)
			}
		}
		// All plans of a call share one time.
		was := combineTime
		combineTime = 0
		if r := e.refusedLand(e.ana, landIn(next), format.ErrTooLarge); r.Details["limit"] != "time" {
			t.Errorf("details %+v", r.Details)
		}
		combineTime = was

		// And the paths of a token.
		narrow := *e.ana
		narrow.Layers = [][]access.ScopeItem{{{In: []string{"server"}, Rights: []string{"read", "write", "land"},
			Refs: []string{"*"}, Paths: []string{"a", "b"}}}}
		e.notLanded(&narrow, landIn(next), access.ErrDenied)
	})
}

func TestLandCopy(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		g := e.copies()
		a := e.put(root, files{"a": "1\n"})
		e.land(landIn(a))
		g.broken = true
		b := e.put(a, files{"a": "2\n"})
		out := e.land(landIn(b))
		if !out.CopyBehind || e.tip("main") != b || !strings.Contains(out.Text(), "behind") {
			t.Errorf("a broken copy: %+v", out)
		}
		g.broken = false
		if again := e.land(landIn(b)); again.CopyBehind {
			t.Errorf("a repaired copy: %+v", again)
		}
		e.shownAll()

		e.m.AtHome(testServer, nil)
		if out := e.land(landIn(e.put(b, files{"a": "3\n"}))); !out.CopyBehind {
			t.Errorf("no copy: %+v", out)
		}
	})
}

func TestLandMovedUnder(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		g := e.copies()
		base := e.put(root, files{"a": "1\n"})
		e.land(landIn(base))
		mine := e.put(base, files{"a": "1\n", "mine": "m\n"})
		var others []format.ID
		for i := range 8 {
			others = append(others, e.put(base, files{"a": "1\n", fmt.Sprint("o", i): "o\n"}))
		}
		// Another land, on another server, between the plan and the move.
		_, _, other := e.server()
		other.AtHome(testServer, &gitCopies{s: e.s})
		moves := 0
		g.brought = nil
		g.during = func() {
			if moves == 0 {
				out, err := other.Land(ctx, e.ana, landIn(others[0]))
				e.must(err)
				out.Cleanup()
				moves++
			}
		}
		out := e.land(landIn(mine))
		e.wantTree(out.New, files{"a": "1\n", "mine": "m\n", "o0": "o\n"})
		// The land planned twice, and brought each plan.
		if len(g.brought) != 2 || g.brought[1] != out.New || g.brought[0] == out.New {
			t.Errorf("brought %v, landed %s", g.brought, out.New)
		}

		// A branch that never stands still.
		late := e.put(base, files{"a": "1\n", "late": "l\n"})
		g.brought = nil
		g.during = func() {
			out, err := other.Land(ctx, e.ana, landIn(others[moves]))
			e.must(err)
			out.Cleanup()
			moves++
		}
		_, err := e.tryLand(e.ana, landIn(late))
		if !errors.Is(err, db.ErrUnavailable) || len(g.brought) != landRepeats+1 {
			t.Errorf("after %d rounds: %v", len(g.brought), err)
		}
		g.during = nil

		// The same key on two servers at once: both get the one result.
		keyed := landIn(e.put(base, files{"a": "1\n", "keyed": "k\n"}))
		keyed.RequestKey = "k"
		var first LandOutput
		old := clock
		defer func() { clock = old }()
		g.during = func() {
			g.during = nil
			// The other one does not see this candidate, and works later: its
			// changeset has another id.
			e.tx(func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE origins SET via='http' WHERE via='land'`)
				return err
			})
			clock = func() time.Time { return old().Add(time.Hour) }
			first, err = other.Land(ctx, e.ana, keyed)
			e.must(err)
			first.Cleanup()
		}
		second := e.land(keyed)
		if !second.Already || second.New != first.New || second.MoveNo != first.MoveNo || e.tip("main") != first.New {
			t.Errorf("second %+v, first %+v", second, first)
		}

		// One server: a second land of the branch waits, and gives up.
		was := lockWait
		lockWait = 100 * time.Millisecond
		defer func() { lockWait = was }()
		slow := e.put(base, files{"a": "1\n", "slow": "s\n"})
		inside, goOn, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		var once sync.Once
		g.during = func() {
			once.Do(func() {
				close(inside)
				<-goOn
			})
		}
		go func() {
			_, err := e.tryLand(e.ana, landIn(slow))
			done <- err
		}()
		<-inside
		if _, err := e.tryLand(e.ana, landIn(late)); !errors.Is(err, db.ErrUnavailable) {
			t.Errorf("a locked branch: %v", err)
		}
		close(goOn)
		e.must(<-done)
	})
}

// Many agents land on one branch at once, on two servers that share the
// database, so that the compare-and-swap decides and not only the lock.
func TestLandMany(t *testing.T) {
	const agents = 10
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"a": "1\n"})
		e.land(landIn(base))
		_, s2, second := e.server()
		second.AtHome(testServer, &gitCopies{s: s2})

		// Each agent has a stack of two, and all of them also land one shared
		// changeset.
		shared := e.put(base, files{"a": "1\n", "shared": "s\n"})
		var sources []format.ID
		want := files{"a": "1\n", "shared": "s\n"}
		for i := range agents {
			one, two := fmt.Sprint("one", i), fmt.Sprint("two", i)
			low := e.put(base, files{"a": "1\n", one: "1\n"})
			sources = append(sources, e.put(low, files{"a": "1\n", one: "1\n", two: "2\n"}))
			want[one], want[two] = "1\n", "2\n"
		}
		var wg sync.WaitGroup
		land := func(m *Merger, call Land) {
			defer wg.Done()
			for range 100 {
				out, err := m.Land(ctx, e.ana, call)
				out.Cleanup()
				if errors.Is(err, db.ErrUnavailable) { // as an agent: call again
					continue
				}
				if err != nil {
					t.Errorf("%s: %v", call.RequestKey, err)
				}
				return
			}
			t.Errorf("%s never landed", call.RequestKey)
		}
		for i, source := range sources {
			m := []*Merger{e.m, second}[i%2]
			call := landIn(source)
			call.RequestKey = fmt.Sprint("agent ", i)
			common := landIn(shared)
			common.RequestKey = fmt.Sprint("shared ", i%3)
			wg.Add(3)
			go land(m, call)
			go land(m, call) // the answer was lost: the same call again
			go land(m, common)
		}
		wg.Wait()

		e.wantTree(e.tip("main"), want)
		// Each change is in the history once: one changeset for each file.
		added := map[string]int{}
		for _, id := range e.history("main") {
			changes, err := e.s.Changes(ctx, e.readable("ana/shop", id))
			e.must(err)
			for _, c := range changes {
				added[string(c.Path)]++
			}
		}
		if len(added) != len(want) || slices.ContainsFunc(slices.Collect(maps.Values(added)), func(n int) bool { return n != 1 }) {
			t.Errorf("changes of each path: %v", added)
		}
		if n := len(e.history("main")); n != len(want) {
			t.Errorf("%d changesets, want %d", n, len(want))
		}
		var moves, landed int
		e.must(e.d.Read.QueryRowContext(ctx, `SELECT count(*) FROM ref_moves WHERE repo_id=$1`, e.repo.ID[:]).Scan(&moves))
		if moves != 1+agents+1 {
			t.Errorf("%d moves, want %d", moves, agents+2)
		}
		for _, source := range append(sources, shared) {
			e.must(e.d.Read.QueryRowContext(ctx, `SELECT count(*) FROM landed WHERE repo_id=$1 AND source_id=$2`,
				e.repo.ID[:], source[:]).Scan(&landed))
			if landed != 1 {
				t.Errorf("%s: %d rows of landed", source, landed)
			}
		}
		e.shownAll()
	})
}

// merging.md, "Tests that prove it", 10: what a resolution threw away has not
// landed.
func TestLandFalse(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": lines(3, nil)})
		e.land(landIn(base))
		theirs := e.put(base, files{"f": lines(3, map[int]string{2: "theirs"}), "g": "g\n"})
		tip := e.land(landIn(e.put(base, files{"f": lines(3, map[int]string{2: "branch"})}))).New
		out, err := e.run(e.ana, rebase(theirs, tip, Resolve{Path: "f", Take: "branch"}))
		e.must(err)
		if on := e.land(landIn(out.Head)); on.New != out.Head {
			t.Fatalf("land of the combined: %+v", on)
		}
		e.refusedLandAfterDrafts(landIn(theirs))
		var rows int
		e.must(e.d.Read.QueryRowContext(ctx, `SELECT count(*) FROM landed WHERE repo_id=$1 AND source_id=$2`,
			e.repo.ID[:], theirs[:]).Scan(&rows))
		if rows != 0 {
			t.Errorf("%d rows of landed for the source", rows)
		}
	})
}

// refusedLandAfterDrafts wants a conflict: the work is not on the branch.
func (e *env) refusedLandAfterDrafts(call Land) {
	e.t.Helper()
	tip := e.tip("main")
	e.notLanded(e.ana, call, access.ErrConflict)
	if e.tip("main") != tip {
		e.t.Error("the branch moved")
	}
}

// merging.md, "Tests that prove it", 15: the top changes nothing, so the
// candidate is the changeset below it.
func TestLandEmptyTop(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"a": "1\n"})
		e.land(landIn(base))
		e.land(landIn(e.put(base, files{"a": "1\n", "there": "t\n"})))
		low := e.put(base, files{"a": "1\n", "low": "l\n"})
		top := e.put(low, files{"a": "1\n", "low": "l\n", "there": "t\n"})
		_, err := e.s.RuleSet(ctx, e.ana, store.RuleSetInput{Repo: "ana/shop",
			BranchRule: store.BranchRule{Ref: "refs/heads/main", Check: "test"}})
		e.must(err)
		first := e.notLanded(e.ana, landIn(top), store.ErrChecksMissing)
		old := clock
		clock = func() time.Time { return old().Add(time.Hour) }
		defer func() { clock = old }()
		second := e.notLanded(e.ana, landIn(top), store.ErrChecksMissing)
		if first.Details["candidate"] == nil || first.Details["candidate"] != second.Details["candidate"] {
			t.Errorf("candidates %v and %v", first.Details["candidate"], second.Details["candidate"])
		}
	})
}

// merging.md, "Tests that prove it", 16, and quality.md, "Races in a fixed
// order": the branch appears, and a rule appears, after the plan.
func TestLandRaces(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		g := e.copies()
		_, s2, other := e.server()
		other.AtHome(testServer, &gitCopies{s: s2})
		a, b := e.put(root, files{"a": "1\n"}), e.put(root, files{"b": "2\n"})
		g.during = func() {
			g.during = nil
			out, err := other.Land(ctx, e.ana, landIn(a))
			e.must(err)
			out.Cleanup()
		}
		out := e.land(landIn(b))
		if out.Old == nil || *out.Old != a || out.New == b || !slices.Equal(e.history("main"), []format.ID{out.New, a}) {
			t.Fatalf("two first lands: %+v", out)
		}
		e.wantTree(out.New, files{"a": "1\n", "b": "2\n"})

		next := e.put(out.New, files{"a": "1\n", "b": "2\n", "c": "3\n"})
		g.during = func() {
			g.during = nil
			_, err := e.s.RuleSet(ctx, e.ana, store.RuleSetInput{Repo: "ana/shop",
				BranchRule: store.BranchRule{Ref: "refs/heads/main", Check: "test"}})
			e.must(err)
		}
		e.notLanded(e.ana, landIn(next), store.ErrChecksMissing)
		if e.tip("main") != out.New {
			t.Error("the branch moved")
		}
	})
}

// merging.md, "Tests that prove it", 6: 50 callers, each in its own line of one
// file.
func TestLandOneFile(t *testing.T) {
	const callers = 50
	// Blank lines apart, so that two changes never touch.
	file := func(changed map[int]string) string { return lines(3*callers, changed) }
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": file(nil)})
		e.land(landIn(base))
		_, s2, second := e.server()
		second.AtHome(testServer, &gitCopies{s: s2})
		all := map[int]string{}
		var sources []format.ID
		for i := range callers {
			line := map[int]string{3*i + 2: fmt.Sprint("caller ", i)}
			maps.Copy(all, line)
			sources = append(sources, e.put(base, files{"f": file(line)}))
		}
		var wg sync.WaitGroup
		for i, source := range sources {
			wg.Add(1)
			go func() {
				defer wg.Done()
				m := []*Merger{e.m, second}[i%2]
				call := landIn(source)
				call.RequestKey = fmt.Sprint("caller ", i)
				for range 200 {
					out, err := m.Land(ctx, e.ana, call)
					out.Cleanup()
					if errors.Is(err, db.ErrUnavailable) {
						continue
					}
					if err != nil {
						t.Errorf("caller %d: %v", i, err)
					}
					return
				}
				t.Errorf("caller %d never landed", i)
			}()
		}
		wg.Wait()

		e.wantTree(e.tip("main"), files{"f": file(all)})
		if n := len(e.history("main")); n != callers+1 {
			t.Errorf("%d changesets", n)
		}
		var moves, first, last int
		e.must(e.d.Read.QueryRowContext(ctx, `SELECT count(*), min(move_no), max(move_no) FROM ref_moves WHERE repo_id=$1`,
			e.repo.ID[:]).Scan(&moves, &first, &last))
		if moves != callers+1 || last-first != callers {
			t.Errorf("%d moves from %d to %d", moves, first, last)
		}
		e.shownAll()
	})
}

// The work of a changeset below source can be dropped by a resolution or by
// since. Its land must not answer "already" then.
func TestLandFalseBelow(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": lines(3, nil)})
		e.land(landIn(base))
		tip := e.land(landIn(e.put(base, files{"f": lines(3, map[int]string{2: "branch"})}))).New

		// take: branch drops all of the lower changeset.
		lower := e.put(base, files{"f": lines(3, map[int]string{2: "theirs"})})
		upper := e.put(lower, files{"f": lines(3, map[int]string{2: "theirs"}), "g": "g\n"})
		out := e.combine(upper, tip, Resolve{Path: "f", Take: "branch"})
		e.land(landIn(out.Head))
		e.refusedLandAfterDrafts(landIn(upper))

		// since leaves the lower changeset out.
		tip = e.tip("main")
		lower = e.put(tip, files{"f": lines(3, map[int]string{2: "branch"}), "g": "g\n", "h": "h\n"})
		upper = e.put(lower, files{"f": lines(3, map[int]string{2: "branch"}), "g": "g\n", "h": "h\n", "i": "i\n"})
		other := e.land(landIn(e.put(tip, files{"f": lines(3, map[int]string{2: "branch"}), "g": "g\n", "o": "o\n"}))).New
		call := rebase(upper, other)
		call.Since = lower.String()
		cut, err := e.run(e.ana, call)
		e.must(err)
		e.land(landIn(cut.Head))
		if on := e.land(landIn(upper)); on.Already {
			t.Errorf("already, but the work of the lower one is missing: %+v", on)
		}
		e.wantTree(e.tip("main"), files{"f": lines(3, map[int]string{2: "branch"}), "g": "g\n", "h": "h\n", "i": "i\n", "o": "o\n"})
	})
}

// merging.md, "Four ways to land": merge gives a commit with the tip first,
// squash one commit with the message of the call.
func TestLandMergeSquash(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": lines(3, nil), "g": "g\n"})
		call := landIn(base)
		call.How = "merge"
		e.refusedLand(e.ana, call, format.ErrInvalid) // the first land
		e.land(landIn(base))
		parents := func(id format.ID) (out []format.ID) {
			h, err := e.s.Header(ctx, e.readable("ana/shop", id))
			e.must(err)
			for _, p := range h.Parents {
				out = append(out, p.ID)
			}
			return out
		}

		// merge, also when the branch could be fast-forwarded.
		one := e.put(base, files{"f": lines(3, map[int]string{2: "one"}), "g": "g\n"})
		call = landIn(one)
		call.How = "merge"
		out := e.land(call)
		if p := parents(out.New); !slices.Equal(p, []format.ID{base, one}) || !slices.Equal(out.Mapping, pairs(one, out.New)) {
			t.Errorf("parents %v, mapping %+v", p, out.Mapping)
		}
		if again := e.land(call); !again.Already || again.New != out.New {
			t.Errorf("%+v", again)
		}

		// squash of a stack, from before the merge.
		low := e.put(base, files{"f": lines(3, nil), "g": "g\n", "h": "h\n"})
		top := e.put(low, files{"f": lines(3, nil), "g": "g\n", "h": "h\n", "i": "i\n"})
		call = landIn(top)
		call.How, call.Message = "squash", "h and i"
		tip := out.New
		dry := call
		dry.DryRun = true
		e.land(dry)
		squashed := e.land(call)
		if p := parents(squashed.New); !slices.Equal(p, []format.ID{tip}) || len(squashed.Mapping) != 2 {
			t.Errorf("parents %v, mapping %+v", p, squashed.Mapping)
		}
		for _, source := range []format.ID{low, top} {
			if again := e.land(landIn(source)); !again.Already || again.New != squashed.New {
				t.Errorf("land of a squashed one: %+v", again)
			}
		}
		h, err := e.s.Header(ctx, e.readable("ana/shop", squashed.New))
		e.must(err)
		if !bytes.HasSuffix(h.Tail, []byte("\n\nh and i\n")) {
			t.Errorf("%q", h.Tail)
		}
		e.wantTree(squashed.New, files{"f": lines(3, map[int]string{2: "one"}), "g": "g\n", "h": "h\n", "i": "i\n"})

		// A clash: the call that goes on has the message and the way.
		clash := e.put(base, files{"f": lines(3, map[int]string{2: "other"}), "g": "g\n"})
		call = landIn(clash)
		call.How, call.Message = "squash", "mine"
		_, err = e.tryLand(e.ana, call)
		var r *Error
		if !errors.As(err, &r) {
			t.Fatal(err)
		}
		next := r.Details["next"].(Next).Arguments
		if next.How != "squash" || next.Message != "mine" || next.Since != "" {
			t.Errorf("%+v", next)
		}
		answer := "both\n"
		next.Resolve = []Resolve{{Path: "f", Text: &answer}}
		resolved, err := e.run(e.ana, next)
		e.must(err)
		e.land(landIn(resolved.Head))
		// A result with a resolution is not the source.
		e.refusedLandAfterDrafts(landIn(clash))
	})
}

// source_repo: a changeset of a fork lands in the source repository.
func TestLandFromFork(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": "f\n"})
		e.land(landIn(base))
		e.tx(func(tx *sql.Tx) error {
			_, err := e.s.ForkRepo(ctx, tx, e.ana, e.repo.ID, store.RepoRow{Owner: "ana", Name: "fork"})
			return err
		})
		for _, how := range []string{"exact", "rebase", "merge", "squash"} {
			c := in(base, text(how, how+"\n")) // exact goes first: it needs the tip below
			c.Repo = "ana/fork"
			theirs := e.create(c).ChangesetID
			e.refusedLand(e.ana, landIn(theirs), access.ErrNotFound)
			call := landIn(theirs)
			call.SourceRepo, call.How = "ana/fork", how
			if how == "squash" {
				call.Message = "theirs"
			}
			out := e.land(call)
			if e.tip("main") != out.New || e.tree(out.New)[how] != how+"\n" {
				t.Errorf("%s: %+v", how, out)
			}
			if again := e.land(call); !again.Already {
				t.Errorf("%s again: %+v", how, again)
			}
		}
		// combine brings it as a draft too.
		c := in(base, text("x", "x\n"))
		c.Repo = "ana/fork"
		theirs := e.create(c).ChangesetID
		for _, how := range []string{"pick", "merge"} {
			out, err := e.run(e.ana, Combine{Repo: "ana/shop", How: how, Source: theirs.String(), SourceRepo: "ana/fork", Onto: "main"})
			e.must(err)
			if e.tree(out.Head)["x"] != "x\n" {
				t.Errorf("%s: %+v", how, out)
			}
		}
		bad := landIn(theirs)
		bad.SourceRepo = "ana/none"
		e.refusedLand(e.ana, bad, access.ErrNotFound)
	})
}

// A fork lands in its source, and a source in its fork: with the ids kept where
// they can be, else rebased. What the caller cannot read is not found.
func TestLandFork(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"a": "1\n"})
		e.land(landIn(base))
		_, err := e.s.RepoFork(ctx, e.ana, format.RowID{}, store.RepoForkInput{Repo: "ana/shop", To: "ana/fork"})
		e.must(err)
		forked := func(parent format.ID, f files) format.ID {
			call := in(parent, text("fork-"+fmt.Sprint(len(f)), "x\n"))
			call.Repo = "ana/fork"
			return e.create(call).ChangesetID
		}

		// A draft of the fork, on the tip: it lands with its own id.
		own := forked(base, files{"a": ""})
		call := landIn(own)
		e.refusedLand(e.ana, call, access.ErrNotFound)
		call.SourceRepo = "ana/fork"
		dry := call
		dry.DryRun = true
		if out, err := e.tryLand(e.ana, dry); err != nil || out.New != own {
			t.Fatalf("dry run: %+v %v", out, err)
		}
		if out := e.land(call); out.New != own || *out.Old != base || !slices.Equal(out.Mapping, pairs(own, own)) {
			t.Fatalf("land from the fork: %+v", out)
		}
		e.shownAll()
		if out := e.land(call); !out.Already || out.New != own {
			t.Errorf("again: %+v", out)
		}

		// Behind the tip: rebased, and the parent is one of the fork only.
		below := forked(base, files{"a": "", "b": ""})
		above := forked(below, files{"a": "", "b": "", "c": ""})
		call.Source = above.String()
		out := e.land(call)
		if out.New == above || len(out.Mapping) != 2 || out.Mapping[0].From != below || out.Mapping[1].From != above {
			t.Fatalf("rebase from the fork: %+v", out)
		}

		// bob reads ana/shop and may land there, but not read the fork.
		bob := e.account("person", "bob", nil)
		e.tx(func(tx *sql.Tx) error {
			_, err := access.GrantSet(ctx, e.d, tx, e.ana, access.GrantSetInput{Principal: "bob", In: "ana/shop", Right: "land", Pattern: "refs/heads/*"})
			return err
		})
		e.grant("bob", "write")
		hidden := forked(base, files{"a": "", "d": "", "e": "", "f": ""})
		call.Source = hidden.String()
		e.refusedLand(bob, call, access.ErrNotFound)
		call.SourceRepo = ""
		e.refusedLand(bob, call, access.ErrNotFound)
		e.newRepo("ana/other")
		call.SourceRepo = "ana/other"
		e.refusedLand(e.ana, call, format.ErrInvalid)
	})
}

// pool_id has no statistics, so PostgreSQL expects rows/200 of a pool. Below 300
// rows that is one, and every index on pool_id looks equally good. A move holds
// the pool while it runs, so a statement that then reads the pool in a loop
// inside a loop makes every other move wait.
func TestLandInAnalyzedPool(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		if !e.d.Postgres() {
			return // only PostgreSQL chooses a plan from such a guess
		}
		e.copies()
		base := e.put(root, files{"f": "1\n"})
		e.land(landIn(base))
		for i := 2; i <= 280; i++ {
			d := e.put(base, files{"f": "1\n", fmt.Sprintf("d%d", i): "x\n"})
			if i != 240 && i != 260 && i != 280 {
				continue
			}
			e.tx(func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, `ANALYZE`); return err })
			start := time.Now()
			e.land(landIn(d))
			if took := time.Since(start); took > time.Second {
				t.Errorf("a land beside %d changesets took %v", i, took)
			}
		}
	})
}
