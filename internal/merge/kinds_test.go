package merge

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

func (e *env) how(how How, source, onto format.ID, message string) (CombineOutput, error) {
	call := Combine{Repo: "ana/shop", How: string(how), Source: source.String(), Onto: onto.String(), Message: message}
	return e.run(e.ana, call)
}

func (e *env) made1(how How, source, onto format.ID, message string) format.ID {
	e.t.Helper()
	out, err := e.how(how, source, onto, message)
	e.must(err)
	return out.Head
}

// The range of each kind is one three-way step: it gives the tree of
// git merge-tree with the same three trees (merging.md, "Tests that prove it",
// 1 and 2).
func TestKindsAgainstMergeTree(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		g := newGit(t)
		clean := 0
		for seed := range uint64(30) {
			r := rand.New(rand.NewPCG(seed, 7))
			base := files{"a": randomFile(r), "b": randomFile(r)}
			branch, first := side(r, base), side(r, base)
			below := e.put(root, base)
			onto := e.put(below, branch)
			one := e.put(below, first)
			second := side(r, first)
			source := e.put(one, second)
			for _, c := range []struct {
				how                  How
				base, branch, change files
				message              string
			}{
				{Pick, first, branch, second, ""},
				{Squash, base, branch, second, "all of it"},
				{Merge, base, branch, second, ""},
				{Revert, second, branch, first, ""},
			} {
				want, gitClean := g.withoutRenames(c.base, c.branch, c.change)
				if want == "" {
					continue
				}
				out, err := e.how(c.how, source, onto, c.message)
				if err != nil && !errors.Is(err, access.ErrConflict) {
					t.Fatalf("seed %d %s: %v", seed, c.how, err)
				}
				if err != nil {
					continue
				}
				clean++
				got := e.gitTree(out.Head)
				if !gitClean || got != want {
					t.Errorf("seed %d %s: tree %s, git clean %v tree %s\n%q\n%q\n%q", seed, c.how, got, gitClean, want, c.base, c.branch, c.change)
					return
				}
			}
		}
		if clean < 30 {
			t.Errorf("only %d clean", clean)
		}
	})
}

// commit makes in g the commit of a changeset with the same tree and parents.
func (g *gitDir) commit(e *env, made map[format.ID]string, id format.ID) string {
	if c := made[id]; c != "" {
		return c
	}
	h, err := e.s.Header(ctx, e.readable("ana/shop", id))
	e.must(err)
	args := []string{"commit-tree", g.add(e.tree(id)), "-m", id.String()}
	for _, p := range h.Parents {
		args = append(args, "-p", g.commit(e, made, p.ID))
	}
	made[id] = g.run(nil, args...)
	return made[id]
}

// Two branches that merged each other have two merge bases. What we merge
// cleanly, git merges to the same tree.
func TestSeveralBases(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		g := newGit(t)
		g.date = "@0 +0000"
		clean, conflicts := 0, 0
		for seed := range uint64(60) {
			r := rand.New(rand.NewPCG(seed, 11))
			base := files{"b": randomFile(r), "dir/c": randomFile(r), "g": randomFile(r)} // no "a": git sees a rename in it
			below := e.put(root, base)
			left, right := side(r, base), side(r, base)
			a, b := e.put(below, left), e.put(below, right)
			ab, err := e.how(Merge, a, b, "")
			if err != nil {
				continue
			}
			ba, err := e.how(Merge, b, a, "")
			if err != nil {
				continue
			}
			x := e.put(ab.Head, side(r, e.tree(ab.Head)))
			y := e.put(ba.Head, side(r, e.tree(ba.Head)))
			out, err := e.how(Merge, x, y, "")
			if err != nil {
				if !errors.Is(err, access.ErrConflict) {
					t.Fatalf("seed %d: %v", seed, err)
				}
				conflicts++
				continue
			}
			clean++
			made := map[format.ID]string{}
			ours, theirs := g.commit(e, made, y), g.commit(e, made, x)
			tree, gitClean := g.merged(ours, theirs)
			if tree == "" {
				continue
			}
			if !gitClean || tree != e.gitTree(out.Head) {
				t.Errorf("seed %d: ours %s, git clean %v %s\n%q\n%q", seed, e.gitTree(out.Head), gitClean, tree, e.tree(x), e.tree(y))
				return
			}
		}
		t.Logf("%d clean, %d with conflicts", clean, conflicts)
		if clean < 5 {
			t.Errorf("only %d clean cases", clean)
		}
	})
}

// A path that the merge of the bases could not decide is clean only if both
// sides are equal.
func TestBasesConflict(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		below := e.put(root, files{"f": ten, "g": "g\n"})
		a := e.put(below, files{"f": line10(2, "a"), "g": "g\n"})
		b := e.put(below, files{"f": line10(2, "b"), "g": "g\n"})
		// Both merges resolve the clash, each in its own way.
		merged := func(source, onto format.ID, side string) format.ID {
			call := Combine{Repo: "ana/shop", How: "merge", Source: source.String(), Onto: onto.String(),
				Resolve: []Resolve{{Path: "f", Take: side}}}
			out, err := e.run(e.ana, call)
			e.must(err)
			return out.Head
		}
		x, y := merged(a, b, "change"), merged(b, a, "change")
		conflicts, next, _ := e.conflicts(Combine{Repo: "ana/shop", How: "merge", Source: x.String(), Onto: y.String()})
		if len(conflicts) != 1 || conflicts["f"].Kind != "bases" || len(conflicts["f"].Hunks) != 0 {
			t.Fatalf("%+v", conflicts)
		}
		next.Resolve = []Resolve{{Path: "f", Take: "branch"}}
		out, err := e.run(e.ana, next)
		e.must(err)
		e.wantTree(out.Head, e.tree(y))
		// Equal sides are clean, although the bases clashed.
		same := e.put(y, files{"f": e.tree(x)["f"], "g": "g\n", "h": "h\n"})
		got := e.made1(Merge, same, x, "")
		e.wantTree(got, files{"f": e.tree(x)["f"], "g": "g\n", "h": "h\n"})
		if got := maps.Clone(e.tree(got)); got["f"] != e.tree(x)["f"] {
			t.Error(got)
		}
	})
}

func TestKindsCommits(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		below := e.put(root, files{"f": ten, "g": ten})
		onto := e.put(below, files{"f": line10(2, "two"), "g": ten})
		first := e.put(below, files{"f": ten, "g": line10(3, "three")})
		source := e.put(first, files{"f": ten, "g": line10(9, "nine")})
		header := func(id format.ID) (string, []format.GitID, format.GitID) {
			h, err := e.s.Header(ctx, e.readable("ana/shop", id))
			e.must(err)
			var parents []format.GitID
			for _, p := range h.Parents {
				parents = append(parents, p.Git)
			}
			return string(format.Unsigned(h.Tail)), parents, h.Git
		}
		_, _, sourceGit := header(source)
		wants := func(id format.ID, parents int, message string) {
			t.Helper()
			tail, got, _ := header(id)
			_, body, _ := strings.Cut(tail, "\n\n")
			if body != message || len(got) != parents {
				t.Errorf("parents %d, message %q, want %d and %q", len(got), body, parents, message)
			}
		}

		out, err := e.how(Merge, source, onto, "")
		e.must(err)
		wants(out.Head, 2, "Merge "+sourceGit.String()[:12]+" into "+func() string { _, _, g := header(onto); return g.String()[:12] }()+"\n\na change\n")
		if len(out.Mapping) != 1 || out.Mapping[0].From != source {
			t.Errorf("%+v", out.Mapping)
		}

		out, err = e.how(Squash, source, onto, "one commit")
		e.must(err)
		wants(out.Head, 1, "one commit\n")
		if len(out.Mapping) != 2 || out.Mapping[0].To != out.Head || out.Mapping[1].To != out.Head {
			t.Errorf("%+v", out.Mapping)
		}
		if got := e.made(out.Head); len(got) != 2 {
			t.Error(got)
		}

		picked := e.made1(Pick, source, onto, "")
		wants(picked, 1, "a change\n\n(cherry picked from commit "+sourceGit.String()+")\n")
		e.wantTree(picked, files{"f": line10(2, "two"), "g": line10(9, "nine")})

		// A range: since to source, one changeset, and since is left out.
		call := Combine{Repo: "ana/shop", How: "revert", Source: source.String(), Since: below.String(), Onto: source.String()}
		undone, err := e.run(e.ana, call)
		e.must(err)
		e.wantTree(undone.Head, files{"f": ten, "g": ten})
		_, _, belowGit := header(below)
		wants(undone.Head, 1, "Revert \"a change\"\n\nThis reverts commits "+belowGit.String()+".."+sourceGit.String()+".\n")

		one := e.made1(Revert, source, source, "")
		wants(one, 1, "Revert \"a change\"\n\nThis reverts commit "+sourceGit.String()+".\n")
		e.wantTree(one, e.tree(first))

		// The revert of a merge warns, and names the first parent.
		merged := e.made1(Merge, source, onto, "")
		note, err := e.how(Revert, merged, merged, "")
		e.must(err)
		if !strings.Contains(note.Note, "revert this revert first") {
			t.Errorf("note %q", note.Note)
		}
		tail, _, _ := header(note.Head)
		_, _, ontoGit := header(onto)
		if !strings.Contains(tail, ", reversing changes made to "+ontoGit.String()+".") {
			t.Errorf("%q", tail)
		}
		e.wantTree(note.Head, e.tree(onto))

		// Nothing left to revert: onto stays.
		if again := e.made1(Revert, first, below, ""); again != below {
			t.Error("a revert of nothing made a changeset")
		}

		// The change is on the branch already: squash and merge give nothing.
		for _, how := range []How{Merge, Squash} {
			out, err := e.how(how, below, source, "x")
			e.must(err)
			if out.Head != source || len(out.Mapping) != 0 {
				t.Errorf("%s: %+v", how, out)
			}
		}
		alone := e.put(root, files{"z": "z\n"})
		_, err = e.how(Merge, alone, source, "")
		var r *Error
		if !errors.As(err, &r) || r.Details["reason"] != "unrelated" {
			t.Error(err)
		}
	})
}

// withoutRenames is mergeTree without git's rename detection, which combine
// does not have.
func (g *gitDir) withoutRenames(base, branch, change files) (tree string, clean bool) {
	g.t.Helper()
	g.date = "@0 +0000"
	b := g.run(nil, "commit-tree", g.add(base), "-m", "base")
	o := g.run(nil, "commit-tree", g.add(branch), "-p", b, "-m", "branch")
	ch := g.run(nil, "commit-tree", g.add(change), "-p", b, "-m", "change")
	return g.merged("--merge-base="+b, o, ch)
}

func (g *gitDir) merged(args ...string) (tree string, clean bool) {
	g.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "merge.renames=false", "merge-tree", "--write-tree"}, args...)...)
	cmd.Dir = g.dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + g.home, "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
		g.t.Fatalf("git merge-tree: %v", err)
	}
	tree, _, _ = strings.Cut(string(out), "\n")
	// git 2.43 takes no option of merge-tree that turns its rename detection
	// off, so such a case proves nothing.
	if strings.Contains(string(out), "CONFLICT (rename") {
		return "", false
	}
	return tree, err == nil
}

// access.md, "The attack, tried on real git merges": a merge is judged by what
// it changes on the branch, not by what its parents hold.
func TestLandMergePathRules(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"docs/a": "1\n", "src/x": "old\n"})
		e.land(landIn(base))
		// src was changed on main after the branches began.
		e.land(landIn(e.put(base, files{"docs/a": "1\n", "src/x": "new\n"})))

		bob := e.account("person", "bob", nil)
		e.grant("bob", "write")
		e.tx(func(tx *sql.Tx) error {
			if _, err := access.GrantSet(ctx, e.d, tx, e.ana, access.GrantSetInput{Principal: "bob", In: "ana/shop", Right: "land", Pattern: "refs/heads/*"}); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO path_rules (repo_id, pattern, path, principal_id, created_by, created_at)
				SELECT repo_id, 'refs/heads/*', $1, $2, $2, 0 FROM repos`, []byte("src"), e.ana.Principal[:])
			return err
		})
		merge := func(source format.ID, code error) {
			t.Helper()
			call := landIn(source)
			call.How = "merge"
			if code != nil {
				e.notLanded(bob, call, code) // the merge is stored as a draft
				return
			}
			_, err := e.tryLand(bob, call)
			e.must(err)
		}

		// The branch never touched src, so the old src/x in it changes nothing.
		merge(e.put(base, files{"docs/a": "1\n", "docs/b": "b\n", "src/x": "old\n"}), nil)
		// A branch that brings a change in src is refused.
		merge(e.put(base, files{"docs/a": "1\n", "docs/c": "c\n", "src/x": "old\n", "src/y": "y\n"}), access.ErrDenied)
	})
}

// merging.md, "A merge queue, as a product", and test 14: 16 requests stack
// up, the bad one is skipped, one exact land brings the other 15, and each of
// them answers. A branch forced back takes the same land again.
func TestQueueAndLandAgain(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.copies()
		base := e.put(root, files{"f": "1\n"})
		e.land(landIn(base))
		var requests []format.ID
		for i := range 16 {
			name := fmt.Sprintf("r%d", i)
			if i == 7 {
				name = "r3" // the same file as request 3, with other content
			}
			requests = append(requests, e.put(base, files{"f": "1\n", name: fmt.Sprintf("%d\n", i)}))
		}
		pile, bad := base, 0
		for _, request := range requests {
			out, err := e.how(Rebase, request, pile, "")
			var no *Error
			switch {
			case errors.As(err, &no) && no.Code == access.ErrConflict:
				bad++
			case err != nil:
				t.Fatal(err)
			default:
				pile = out.Head
			}
		}
		exact := landIn(pile)
		exact.How = "exact"
		if out := e.land(exact); bad != 1 || out.New != pile {
			t.Fatalf("%d bad, %+v", bad, out)
		}
		for i, request := range requests {
			if i == 7 {
				continue
			}
			if out := e.land(landIn(request)); !out.Already {
				t.Errorf("request %d: %+v", i, out)
			}
		}

		old, to := pile.String(), base.String()
		_, err := e.s.RuleSet(ctx, e.ana, store.RuleSetInput{Repo: "ana/shop", Remove: true,
			BranchRule: store.BranchRule{Ref: "refs/heads/main", Protect: true}})
		e.must(err)
		_, err = e.m.SetRef(ctx, e.ana, RefSet{Repo: "ana/shop", Ref: "main", Expect: &old, To: &to, Force: true})
		e.must(err)
		again := e.land(landIn(requests[0]))
		if again.Already || e.tip("main") != again.New {
			t.Fatalf("after a force: %+v", again)
		}
		if third := e.land(landIn(requests[0])); !third.Already || third.New != again.New {
			t.Errorf("third: %+v", third)
		}
	})
}
