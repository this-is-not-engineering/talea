package merge

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

type files = map[string]string // in the form of env.tree

// put makes a changeset on parent whose files are exactly want.
func (e *env) put(parent format.ID, want files) format.ID {
	e.t.Helper()
	have := files{}
	if parent != root {
		have = e.tree(parent)
	}
	raw := func(s string) (mode, data string) {
		for _, m := range []string{"exec", "link"} {
			if data, ok := strings.CutPrefix(s, m+" "); ok {
				return m, data
			}
		}
		return "file", s
	}
	var changes []Change
	for _, p := range slices.Sorted(maps.Keys(have)) {
		if _, ok := want[p]; !ok {
			changes = append(changes, Change{Path: p, Delete: true})
		}
	}
	for _, p := range slices.Sorted(maps.Keys(want)) {
		old, had := have[p]
		if had && old == want[p] {
			continue
		}
		c := Change{Path: p}
		if id, ok := strings.CutPrefix(want[p], "submodule "); ok {
			c.SubmoduleID = id
		} else {
			mode, data := raw(want[p])
			c.Mode = mode
			if utf8.ValidString(data) && !strings.ContainsRune(data, 0) && len(data) < 1<<20 {
				c.Text = &data
			} else {
				c.ContentID = e.upload(data)
			}
		}
		if had && !strings.HasPrefix(old, "submodule ") {
			_, data := raw(old)
			c = c.base(data)
		}
		changes = append(changes, c)
	}
	return e.create(in(parent, changes...)).ChangesetID
}

func (e *env) run(c *access.Caller, call Combine) (CombineOutput, error) {
	out, err := e.m.Combine(ctx, c, call)
	out.Cleanup()
	return out, err
}

func rebase(source, onto format.ID, resolve ...Resolve) Combine {
	return Combine{Repo: "ana/shop", How: "rebase", Source: source.String(), Onto: onto.String(), Resolve: resolve}
}

func (e *env) combine(source, onto format.ID, resolve ...Resolve) CombineOutput {
	e.t.Helper()
	out, err := e.run(e.ana, rebase(source, onto, resolve...))
	if err != nil {
		var r *Error
		if errors.As(err, &r) {
			e.t.Fatalf("%v: %+v", err, r.Details)
		}
		e.t.Fatal(err)
	}
	return out
}

// conflicts wants a conflict and gives its paths and the call that goes on.
func (e *env) conflicts(call Combine) (map[string]PathConflict, Combine, []store.Pair) {
	e.t.Helper()
	_, err := e.run(e.ana, call)
	var r *Error
	if !errors.As(err, &r) || !errors.Is(err, access.ErrConflict) {
		e.t.Fatalf("got %v, want a conflict", err)
	}
	out := map[string]PathConflict{}
	for _, c := range r.Details["conflicts"].([]PathConflict) {
		out[c.Path] = c
	}
	return out, r.Details["next"].(Next).Arguments, r.Details["done"].([]store.Pair)
}

// denied wants the call to fail with this code and to store nothing.
func (e *env) denied(c *access.Caller, call Combine, code error) *Error {
	e.t.Helper()
	drafts, files := e.drafts(), e.files()
	_, err := e.run(c, call)
	var r *Error
	if !errors.As(err, &r) || !errors.Is(err, code) {
		e.t.Fatalf("got %v, want %v", err, code)
	}
	if e.drafts() != drafts || e.files() != files {
		e.t.Errorf("a refused call wrote: %v", err)
	}
	return r
}

func (e *env) wantTree(id format.ID, want files) {
	e.t.Helper()
	if got := e.tree(id); !maps.Equal(got, want) {
		e.t.Errorf("tree %q, want %q", got, want)
	}
}

func (e *env) gitTree(id format.ID) string {
	e.t.Helper()
	root, err := e.s.Lookup(ctx, e.readable("ana/shop", id), nil)
	e.must(err)
	return root.Git.String()
}

// mergeTree is "git merge-tree --write-tree" of the same three trees. git follows
// renames, combine does not: it names the new path in moved_to.
func (g *gitDir) mergeTree(base, branch, change files) (tree string, clean bool) {
	g.t.Helper()
	g.date = "@0 +0000"
	b := g.run(nil, "commit-tree", g.add(base), "-m", "base")
	o := g.run(nil, "commit-tree", g.add(branch), "-p", b, "-m", "branch")
	t := g.run(nil, "commit-tree", g.add(change), "-p", b, "-m", "change")
	cmd := exec.Command("git", "merge-tree", "--write-tree", "--merge-base="+b, o, t)
	cmd.Dir = g.dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + g.home, "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1"}
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
		g.t.Fatalf("git merge-tree: %v\n%s", err, &errs)
	}
	tree, _, _ = strings.Cut(out.String(), "\n")
	return tree, err == nil
}

var randomNames = []string{"a", "b", "c", "dir/d", "dir/e", "dir/sub/f", "g"}
var randomWords = []string{"x", "y", "z", "{", "}", "", "=======", "<<<<<<< branch", "return", "\tfoo"}

func randomFile(r *rand.Rand) string {
	var b strings.Builder
	for range 4 + r.IntN(20) {
		b.WriteString(randomWords[r.IntN(len(randomWords))] + "\n")
	}
	return b.String()
}

// side is base after some random work.
func side(r *rand.Rand, base files) files {
	out := maps.Clone(base)
	for _, p := range slices.Sorted(maps.Keys(base)) {
		data, exec := strings.CutPrefix(base[p], "exec ")
		switch n := r.IntN(20); {
		case n < 12:
		case n < 17:
			lines := strings.Split(strings.TrimSuffix(data, "\n"), "\n")
			data = strings.Join(mutate(r, lines, randomWords), "\n") + "\n"
			if data == "\n" {
				data = "z\n"
			}
		case n < 19:
			delete(out, p)
			continue
		default:
			exec = !exec
		}
		if exec {
			data = "exec " + data
		}
		out[p] = data
	}
	if r.IntN(3) == 0 {
		out[[]string{"new", "dir/new"}[r.IntN(2)]] = randomFile(r)
	}
	if _, ok := out["a"]; ok && r.IntN(25) == 0 { // a file becomes a directory
		delete(out, "a")
		out["a/inner"] = randomFile(r)
	}
	if maps.Equal(out, base) {
		out["only"] = randomFile(r)
	}
	return out
}

// combine compared with "git merge-tree --write-tree" on generated trees
// (quality.md, "Tests against stock git").
func TestCombineAgainstMergeTree(t *testing.T) {
	// Seeds where the two differ, each with the reason.
	expected := map[uint64]string{}
	each(t, func(t *testing.T, e *env) {
		g := newGit(t)
		clean, conflicts := 0, 0
		for seed := range uint64(120) {
			r := rand.New(rand.NewPCG(seed, 2))
			base := files{}
			for _, p := range randomNames {
				if r.IntN(10) < 7 {
					base[p] = randomFile(r)
				}
			}
			if len(base) == 0 {
				base["a"] = randomFile(r)
			}
			branch, change := side(r, base), side(r, base)
			below := e.put(root, base)
			onto, source := e.put(below, branch), e.put(below, change)
			want, gitClean := g.mergeTree(base, branch, change)
			out, err := e.run(e.ana, rebase(source, onto))
			if err != nil && !errors.Is(err, access.ErrConflict) {
				t.Fatalf("seed %d: %v", seed, err)
			}
			var got string
			if err == nil {
				got = e.gitTree(out.Head)
			}
			differs := (err == nil) != gitClean || gitClean && got != want
			if differs != (expected[seed] != "") {
				t.Errorf("seed %d: ours clean %v tree %s, git clean %v tree %s (expected to differ: %q)\nbase %q\nbranch %q\nchange %q",
					seed, err == nil, got, gitClean, want, expected[seed], base, branch, change)
				if t.Failed() {
					return
				}
			}
			if gitClean {
				clean++
			} else {
				conflicts++
			}
		}
		t.Logf("%d clean, %d with conflicts", clean, conflicts)
		if clean < 30 || conflicts < 30 {
			t.Errorf("%d clean and %d with conflicts: the cases are one-sided", clean, conflicts)
		}
	})
}

const ten = "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n"

func line10(n int, with string) string {
	return strings.Replace(ten, fmt.Sprintf("\n%d\n", n), "\n"+with+"\n", 1)
}

var (
	sub1 = "submodule " + strings.Repeat("1", 40)
	sub2 = "submodule " + strings.Repeat("2", 40)
	sub3 = "submodule " + strings.Repeat("3", 40)
)

// Each kind of merging.md, "Conflicts", and the clean cases beside it. For each
// case git is asked too: differs says why it answers in another way.
func TestKinds(t *testing.T) {
	big := strings.Repeat("0123456789abcde\n", 9<<20/16)
	for _, c := range []struct {
		name                 string
		base, branch, change files
		want                 files                   // of a clean result
		conflicts            map[string]PathConflict // hunks are checked apart
		hunks                int
		differs              string
	}{
		{name: "two places in one file", base: files{"f": ten}, branch: files{"f": line10(2, "two")},
			change: files{"f": line10(9, "nine")}, want: files{"f": "1\ntwo\n3\n4\n5\n6\n7\n8\nnine\n10\n"}},
		{name: "one side takes the mode", base: files{"f": ten}, branch: files{"f": "exec " + ten},
			change: files{"f": line10(9, "nine")}, want: files{"f": "exec " + line10(9, "nine")}},
		{name: "same change and a mode", base: files{"f": "a\n"}, branch: files{"f": "exec b\n"}, change: files{"f": "b\n", "g": "g\n"},
			want: files{"f": "exec b\n", "g": "g\n"}},
		{name: "content", base: files{"f": ten}, branch: files{"f": line10(5, "mine")}, change: files{"f": line10(5, "yours")},
			conflicts: map[string]PathConflict{"f": {Kind: "content"}}, hunks: 1},
		{name: "add_add", base: files{"k": "k\n"}, branch: files{"k": "k\n", "f": "mine\n"}, change: files{"k": "k\n", "f": "yours\n"},
			conflicts: map[string]PathConflict{"f": {Kind: "add_add"}}, hunks: 1},
		{name: "add_add of two modes", base: files{"k": "k\n"}, branch: files{"k": "k\n", "f": "a\n"},
			change: files{"k": "k\n", "f": "exec a\n"}, conflicts: map[string]PathConflict{"f": {Kind: "add_add"}}},
		{name: "deleted on the branch", base: files{"f": ten, "k": "k\n"}, branch: files{"k": "k\n", "lib/f": ten},
			change:    files{"f": line10(5, "x"), "k": "k\n"},
			conflicts: map[string]PathConflict{"f": {Kind: "delete_edit", DeletedOn: "branch", MovedTo: "lib/f"}},
			differs:   "git follows the rename"},
		{name: "deleted by the change", base: files{"f": ten, "k": "k\n"}, branch: files{"f": line10(5, "x"), "k": "k\n"},
			change: files{"k": "k\n"}, conflicts: map[string]PathConflict{"f": {Kind: "delete_edit", DeletedOn: "change"}}},
		{name: "binary", base: files{"f": "a\x00"}, branch: files{"f": "b\x00"}, change: files{"f": "c\x00"},
			conflicts: map[string]PathConflict{"f": {Kind: "binary"}}},
		{name: "too large", base: files{"f": big}, branch: files{"f": "a\n" + big}, change: files{"f": big + "z\n"},
			conflicts: map[string]PathConflict{"f": {Kind: "too_large"}}, differs: "git has no limit of 8 MiB"},
		{name: "link", base: files{"f": "link a"}, branch: files{"f": "link b"}, change: files{"f": "link c"},
			conflicts: map[string]PathConflict{"f": {Kind: "link"}}},
		{name: "submodule", base: files{"f": sub1}, branch: files{"f": sub2}, change: files{"f": sub3},
			conflicts: map[string]PathConflict{"f": {Kind: "submodule"}}},
		{name: "a file where the branch has a directory", base: files{"k": "k\n"}, branch: files{"k": "k\n", "d/x": "x\n"},
			change:    files{"k": "k\n", "d": "d\n"},
			conflicts: map[string]PathConflict{"d": {Kind: "file_dir"}}},
		{name: "a directory where the branch has a file", base: files{"k": "k\n"}, branch: files{"k": "k\n", "d": "d\n"},
			change:    files{"k": "k\n", "d/x": "x\n"},
			conflicts: map[string]PathConflict{"d": {Kind: "file_dir"}}},
		{name: "a directory goes and a file comes", base: files{"d/x": "x\n"}, branch: files{"d/x": "x\n", "k": "k\n"},
			change: files{"d": "d\n"}, want: files{"d": "d\n", "k": "k\n"}},
		{name: "case", base: files{"k": "k\n"}, branch: files{"k": "k\n", "Docs/a": "a\n"}, change: files{"k": "k\n", "docs/b": "b\n"},
			conflicts: map[string]PathConflict{"docs/b": {Kind: "case", OtherPath: "Docs"}}, differs: "git compares names byte by byte"},
		{name: "no_merge", base: files{".gitattributes": "f -merge\n", "f": ten},
			branch:    files{".gitattributes": "f -merge\n", "f": line10(2, "two")},
			change:    files{".gitattributes": "f -merge\n", "f": line10(9, "nine")},
			conflicts: map[string]PathConflict{"f": {Kind: "no_merge"}}},
		{name: "union", base: files{"d/.gitattributes": "f merge=union\n", "d/f": ten},
			branch: files{"d/.gitattributes": "f merge=union\n", "d/f": line10(5, "mine")},
			change: files{"d/.gitattributes": "f merge=union\n", "d/f": line10(5, "yours")},
			want:   files{"d/.gitattributes": "f merge=union\n", "d/f": line10(5, "mine\nyours")}},
		{name: "add_add with union", base: files{".gitattributes": "f merge=union\n"},
			branch: files{".gitattributes": "f merge=union\n", "f": "mine\n"},
			change: files{".gitattributes": "f merge=union\n", "f": "yours\n"},
			want:   files{".gitattributes": "f merge=union\n", "f": "mine\nyours\n"}},
		{name: "CRLF", base: files{"f": "1\r\n2\r\n3\r\n"}, branch: files{"f": "1\r\nmine\r\n3\r\n"},
			change: files{"f": "1\r\nyours\r\n3\r\n"}, conflicts: map[string]PathConflict{"f": {Kind: "content"}}, hunks: 1},
		{name: "renamed and edited", base: files{"f": ten}, branch: files{"g": ten}, change: files{"f": line10(5, "x")},
			conflicts: map[string]PathConflict{"f": {Kind: "delete_edit", DeletedOn: "branch", MovedTo: "g"}},
			differs:   "git follows the rename"},
	} {
		t.Run(c.name, func(t *testing.T) {
			each(t, func(t *testing.T, e *env) {
				below := e.put(root, c.base)
				onto, source := e.put(below, c.branch), e.put(below, c.change)
				_, gitClean := newGit(t).mergeTree(c.base, c.branch, c.change)
				if differs := gitClean != (c.conflicts == nil); differs != (c.differs != "") {
					t.Errorf("git is clean: %v (expected to differ: %q)", gitClean, c.differs)
				}
				if c.conflicts == nil {
					out := e.combine(source, onto)
					e.wantTree(out.Head, c.want)
					want, _ := newGit(t).mergeTree(c.base, c.branch, c.change)
					if got := e.gitTree(out.Head); got != want {
						t.Errorf("git makes tree %s, the server %s", want, got)
					}
					return
				}
				got, next, done := e.conflicts(rebase(source, onto))
				hunks := 0
				for p, k := range got {
					hunks += len(k.Hunks)
					k.Path, k.Hunks = "", nil
					got[p] = k
				}
				if !maps.EqualFunc(got, c.conflicts, func(a, b PathConflict) bool { return fmt.Sprint(a) == fmt.Sprint(b) }) || hunks != c.hunks {
					t.Errorf("%+v with %d hunks, want %+v with %d", got, hunks, c.conflicts, c.hunks)
				}
				if len(done) != 0 || next.Onto != onto.String() || next.Source != source.String() || next.Since != below.String() {
					t.Errorf("done %v, next %+v", done, next)
				}
			})
		})
	}
}

func TestHunks(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		base := files{"f": ten}
		below := e.put(root, base)
		onto := e.put(below, files{"f": line10(2, "two\nmore")})
		onto = e.put(onto, files{"f": strings.Replace(e.tree(onto)["f"], "\n8\n", "\neight\n", 1)})
		source := e.put(below, files{"f": strings.Replace(line10(2, "deux"), "\n8\n", "\nhuit\n", 1)})
		got, _, _ := e.conflicts(rebase(source, onto))
		want := []Hunk{
			{N: 1, Line: 2, Before: "1\n", Base: "2\n", Branch: "two\nmore\n", Change: "deux\n", After: "3\n4\n5\n"},
			{N: 2, Line: 9, Before: "5\n6\n7\n", Base: "8\n", Branch: "eight\n", Change: "huit\n", After: "9\n10\n"},
		}
		if !slices.Equal(got["f"].Hunks, want) {
			t.Errorf("%+v", got["f"].Hunks)
		}

		// A side that is not UTF-8 is shown with U+FFFD, and take uses the bytes.
		bad := e.put(below, files{"f": line10(2, "\xff")})
		got, next, _ := e.conflicts(rebase(bad, onto))
		if k := got["f"]; !k.Lossy || k.Hunks[0].Change != "\uFFFD\n" {
			t.Errorf("%+v", k)
		}
		next.Resolve = []Resolve{{Path: "f", Hunks: []HunkFix{{N: 1, Text: ptr("\uFFFD\n")}}}}
		if r := e.denied(e.ana, next, format.ErrInvalid); reasonsOf(r)[0] != "f lossy_text" {
			t.Error(reasonsOf(r))
		}
		next.Resolve = []Resolve{{Path: "f", Hunks: []HunkFix{{N: 1, Take: "change"}}}}
		out, err := e.run(e.ana, next)
		e.must(err)
		if f := e.tree(out.Head)["f"]; !strings.HasPrefix(f, "1\n\xff\n3\n") || !strings.Contains(f, "\neight\n") {
			t.Errorf("%q", f)
		}
	})
}

func TestResolve(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		base := files{"f": ten, "gone": "g\n", "moved": ten, "k": "k\n", "c": "1\r\n2\r\n3"}
		below := e.put(root, base)
		branch := files{"f": strings.Replace(line10(2, "two"), "\n8\n", "\neight\n", 1), "new": ten, "gone": "G\n", "k": "k\n",
			"c": "1\r\nmine\r\n3", "d/x": "x\n"}
		onto := e.put(below, branch)
		change := files{"f": strings.Replace(line10(2, "deux"), "\n8\n", "\nhuit\n", 1), "moved": line10(5, "x"), "k": "k\n",
			"c": "1\r\nyours\r\n3", "d": "d\n"}
		source := e.put(below, change)
		got, next, _ := e.conflicts(rebase(source, onto))
		var kinds []string
		for _, p := range slices.Sorted(maps.Keys(got)) {
			kinds = append(kinds, p+" "+got[p].Kind)
		}
		if want := []string{"c content", "d file_dir", "f content", "gone delete_edit", "moved delete_edit"}; !slices.Equal(kinds, want) {
			t.Fatal(kinds)
		}

		hunks := func(fixes ...HunkFix) Resolve { return Resolve{Path: "f", Hunks: fixes} }
		for _, c := range []struct {
			resolve Resolve
			reason  string
		}{
			{hunks(HunkFix{N: 1, Take: "branch"}), "f hunks"},
			{hunks(HunkFix{N: 1, Take: "branch"}, HunkFix{N: 1, Take: "change"}), "f hunks"},
			{hunks(HunkFix{N: 1, Take: "branch"}, HunkFix{N: 3, Take: "change"}), "f hunks"},
			{hunks(HunkFix{N: 1, Take: "branch"}, HunkFix{N: 2, Take: "ours"}), "f hunks"},
			{hunks(HunkFix{N: 1, Take: "branch"}, HunkFix{N: 2}), "f hunks"},
			{hunks(HunkFix{N: 1, Take: "branch"}, HunkFix{N: 2, Take: "branch", Text: ptr("x")}), "f hunks"},
			{Resolve{Path: "f"}, "f one_form"},
			{Resolve{Path: "f", Take: "change", Delete: true}, "f one_form"},
			{Resolve{Path: "f", Take: "theirs"}, "f take"},
			{Resolve{Path: "f", Take: "change", Mode: "exec"}, "f mode"},
			{Resolve{Path: "f", Text: ptr("x\n"), Mode: "dir"}, "f mode"},
			{Resolve{Path: "k", Take: "change"}, "k not_in_conflict"},
			{Resolve{Path: "gone", Hunks: []HunkFix{{N: 1, Take: "change"}}}, "gone no_hunks"},
			{Resolve{Path: "../f", Take: "change"}, "../f path"},
			{Resolve{Path: "k", Edits: []Edit{{"absent", "x"}}}, "k old_not_found"},
			{Resolve{Path: "moved", Delete: true}, "moved no_such_path"},
		} {
			call := next
			call.Resolve = []Resolve{c.resolve}
			if r := e.denied(e.ana, call, format.ErrInvalid); reasonsOf(r)[0] != c.reason {
				t.Errorf("%+v: %v", c.resolve, reasonsOf(r))
			}
		}
		twice := next
		twice.Resolve = []Resolve{{Path: "f", Take: "change"}, {Path: "f", Take: "change"}}
		if r := e.denied(e.ana, twice, format.ErrInvalid); reasonsOf(r)[0] != "f path_twice" {
			t.Error(reasonsOf(r))
		}

		// Paths left out come back.
		next.Resolve = []Resolve{{Path: "gone", Take: "change"}}
		if got, _, _ := e.conflicts(next); len(got) != 4 || got["gone"].Kind != "" {
			t.Error(got)
		}

		// Hunks with take and text, a text in a CRLF file, take of a tree
		// conflict, and the edit of a moved file at its new place.
		next.Resolve = []Resolve{
			hunks(HunkFix{N: 2, Text: ptr("both\n")}, HunkFix{N: 1, Take: "change"}),
			{Path: "c", Hunks: []HunkFix{{N: 1, Text: ptr("ours\n")}}},
			{Path: "gone", Take: "change"},
			{Path: "moved", Take: "branch"},
			{Path: "new", Edits: []Edit{{"\n5\n", "\nx\n"}}, Mode: "exec"},
			{Path: "d", Take: "change"},
		}
		out, err := e.run(e.ana, next)
		e.must(err)
		e.wantTree(out.Head, files{"f": "1\ndeux\n3\n4\n5\n6\n7\nboth\n9\n10\n", "new": "exec " + line10(5, "x"), "k": "k\n",
			"c": "1\r\nours\r\n3", "d": "d\n"})
		if len(out.Mapping) != 1 || out.Mapping[0].From != source || out.Head != out.Mapping[0].To {
			t.Errorf("%+v", out.Mapping)
		}

		// The other forms.
		next.Resolve = []Resolve{
			{Path: "f", Take: "branch"},
			{Path: "c", ContentID: e.upload("uploaded\n")},
			{Path: "gone", From: &From{Rev: source.String(), Path: "f"}},
			{Path: "moved", SubmoduleID: strings.Repeat("4", 40)},
			{Path: "d", Take: "branch"},
		}
		out, err = e.run(e.ana, next)
		e.must(err)
		e.wantTree(out.Head, files{"f": branch["f"], "new": ten, "k": "k\n", "c": "uploaded\n", "d/x": "x\n",
			"gone": change["f"], "moved": "submodule " + strings.Repeat("4", 40)})
	})
}

// Test 4 of merging.md: a chain of 5 where 2 and 4 conflict.
func TestChain(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		base := files{"two": ten, "four": ten}
		below := e.put(root, base)
		onto := e.put(below, files{"two": line10(5, "branch"), "four": line10(5, "branch")})
		var chain []format.ID
		at, state := below, maps.Clone(base)
		for i, c := range []struct{ path, data string }{
			{"one", "1\n"}, {"two", line10(5, "change")}, {"three", "3\n"}, {"four", line10(5, "change")}, {"five", "5\n"},
		} {
			state[c.path] = c.data
			at = e.put(at, state)
			if chain = append(chain, at); i == 0 {
				continue
			}
		}
		head := chain[4]

		// Each round answers one conflict, and next starts exactly there.
		call, done, rounds := rebase(head, onto), []store.Pair{}, 0
		for _, path := range []string{"two", "four"} {
			got, next, finished := e.conflicts(call)
			if len(got) != 1 || got[path].Kind != "content" {
				t.Fatal(got)
			}
			done = append(done, finished...)
			next.Resolve = []Resolve{{Path: path, Text: ptr("resolved\n")}}
			call, rounds = next, rounds+1
		}
		out, err := e.run(e.ana, call)
		e.must(err)
		done = append(done, out.Mapping...)
		var from []format.ID
		for _, p := range done {
			from = append(from, p.From)
		}
		if rounds != 2 || !slices.Equal(from, chain) || done[4].To != out.Head {
			t.Errorf("%d rounds, %v", rounds, done)
		}
		e.wantTree(out.Head, files{"one": "1\n", "two": "resolved\n", "three": "3\n", "four": "resolved\n", "five": "5\n"})
		// Each new changeset stands on the one before, and keeps its author.
		at = out.Head
		for i := 4; i >= 0; i-- {
			if at != done[i].To {
				t.Fatalf("changeset %d is %s, want %s", i, at, done[i].To)
			}
			h, err := e.s.Header(ctx, e.readable("ana/shop", at))
			e.must(err)
			if !bytes.Contains(h.Tail, []byte("\ngpgsig ")) || !bytes.HasSuffix(h.Tail, []byte("\n\na change\n")) &&
				!bytes.HasSuffix(h.Tail, []byte("\n\na change")) {
				t.Errorf("tail %q", h.Tail)
			}
			at = h.Parents[0].ID
		}
		if at != onto {
			t.Errorf("the chain ends at %s, not at onto", at)
		}

		// Nothing to rewrite, and already there: the ids stay.
		drafts := e.drafts()
		same := e.combine(chain[1], below)
		if same.Head != chain[1] || len(same.Mapping) != 2 || same.Mapping[0] != (store.Pair{From: chain[0], To: chain[0]}) {
			t.Errorf("%+v", same)
		}
		if there := e.combine(below, head); there.Head != head || len(there.Mapping) != 0 {
			t.Errorf("%+v", there)
		}
		if e.drafts() != drafts {
			t.Error("drafts for ids that stay")
		}
	})
}

// A changeset whose work onto has is dropped.
func TestDropped(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		below := e.put(root, files{"f": ten})
		onto := e.put(below, files{"f": ten, "a": "a\n", "b": "b\n"})
		first := e.put(below, files{"f": ten, "x": "x\n"})
		second := e.put(first, files{"f": ten, "x": "x\n", "a": "a\n"})
		third := e.put(second, files{"f": ten, "x": "x\n", "a": "a\n", "y": "y\n"})
		out := e.combine(third, onto)
		if len(out.Mapping) != 3 || out.Mapping[1].To != out.Mapping[0].To || out.Mapping[2].To == out.Mapping[0].To {
			t.Errorf("%+v", out.Mapping)
		}
		e.wantTree(out.Head, files{"f": ten, "a": "a\n", "b": "b\n", "x": "x\n", "y": "y\n"})

		only := e.put(below, files{"f": ten, "a": "a\n"})
		if out := e.combine(only, onto); out.Head != onto || len(out.Mapping) != 1 || out.Mapping[0] != (store.Pair{From: only, To: onto}) {
			t.Errorf("%+v", out)
		}
	})
}

// moveMain sets refs/heads/main; a zero old creates it.
func (e *env) moveMain(old, to format.ID, land *store.Landing) {
	e.t.Helper()
	move := store.Move{Ref: "refs/heads/main", New: &to, Land: land}
	if old != root {
		move.Old = &old
	}
	moved, err := e.s.MoveRefs(ctx, store.MoveCall{Repo: e.repo.ID, Caller: e.ana, Epoch: 1, Via: "ref_set", Atomic: true,
		Moves: []store.Move{move}})
	e.must(err)
	e.must(moved[0].Refused)
	e.must(e.s.ShowEvents(ctx, e.repo.ID, 1, moved[0].EventNo))
}

// made lists the rows of rewrites of a new changeset.
func (e *env) made(id format.ID) (out []string) {
	e.t.Helper()
	rows, err := e.d.Read.QueryContext(ctx, `SELECT from_id, how, onto_id, merged_files, resolved_files FROM rewrites
		WHERE changeset_id = $1`, id[:])
	e.must(err)
	defer rows.Close()
	for rows.Next() {
		var from, onto []byte
		var how string
		var merged, resolved int
		e.must(rows.Scan(&from, &how, &onto, &merged, &resolved))
		out = append(out, fmt.Sprintf("%s %x %x %d %d", how, from, onto, merged, resolved))
	}
	e.must(rows.Err())
	slices.Sort(out)
	return out
}

func row(from, onto format.ID, merged, resolved int) string {
	return fmt.Sprintf("rebase %x %x %d %d", from[:], onto[:], merged, resolved)
}

// The rows of rewrites and the form of the answer.
func TestRewrites(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		below := e.put(root, files{"f": ten, "g": ten})
		onto := e.put(below, files{"f": line10(2, "two"), "g": ten})
		source := e.put(below, files{"f": line10(9, "nine"), "g": line10(9, "nine")})
		out := e.combine(source, onto)
		if got := e.made(out.Head); !slices.Equal(got, []string{row(source, onto, 1, 0)}) {
			t.Error(got)
		}
		j, err := json.Marshal(out)
		e.must(err)
		want := fmt.Sprintf(`{"head":"%s","mapping":[{"from":"%s","to":"%s"}],"merged_files":[{"changeset_id":"%s","path":"f"}]}`,
			out.Head, source, out.Head, out.Head)
		if string(j) != want {
			t.Errorf("%s", j)
		}
		if s := out.Text(); !strings.Contains(s, out.Head.String()) || !strings.Contains(s, "merged by the server: f\n") {
			t.Error(s)
		}

		clash := e.put(below, files{"f": line10(2, "deux"), "g": ten})
		_, next, _ := e.conflicts(rebase(clash, onto))
		next.Resolve = []Resolve{{Path: "f", Take: "change"}}
		out, err = e.run(e.ana, next)
		e.must(err)
		if got := e.made(out.Head); !slices.Equal(got, []string{row(clash, onto, 0, 1)}) {
			t.Error(got)
		}

		// The author and the message stay, the committer is the caller, now.
		then := time.Now().Unix() - 3600
		earlier := in(below, text("h", "h\n"))
		earlier.Time, earlier.Message = &then, "an old change\n\nwith a body\n"
		was := e.create(earlier)
		h, err := e.s.Header(ctx, e.readable("ana/shop", e.combine(was.ChangesetID, onto).Head))
		e.must(err)
		author := fmt.Sprintf("author Ana Example <ana@example.com> %d +0000\ncommitter Ana Example <ana@example.com> ", then)
		if !bytes.HasPrefix(h.Tail, []byte(author)) || bytes.Count(h.Tail, []byte(fmt.Sprint(then))) != 1 ||
			!bytes.HasSuffix(h.Tail, []byte("\n\nan old change\n\nwith a body\n")) {
			t.Errorf("tail %q", h.Tail)
		}

		// A dropped changeset is named by the one that it went into.
		first := e.put(below, files{"f": ten, "g": ten, "x": "x\n"})
		second := e.put(first, files{"f": line10(2, "two"), "g": ten, "x": "x\n"})
		out = e.combine(second, onto)
		to := out.Mapping[0].To
		both := []string{row(first, onto, 0, 0), row(second, onto, 0, 0)}
		slices.Sort(both)
		if got := e.made(to); out.Head != to || !slices.Equal(got, both) {
			t.Error(got, out.Mapping)
		}
	})
}

// What landed on the branch is not replayed again.
func TestLandedBelow(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		below := e.put(root, files{"f": ten})
		other := e.put(below, files{"f": ten, "o": "o\n"})
		first := e.put(below, files{"f": line10(5, "first")})
		second := e.put(first, files{"f": line10(5, "second")})
		landed := e.combine(first, other).Head
		e.moveMain(root, landed, &store.Landing{Source: first, How: "rebase", Pairs: []store.Pair{{From: first, To: landed}}})
		call := rebase(second, landed)
		call.Onto = "main"
		out, err := e.run(e.ana, call)
		e.must(err)
		if len(out.Mapping) != 1 || out.Mapping[0].From != second {
			t.Errorf("%+v", out.Mapping)
		}
		e.wantTree(out.Head, files{"f": line10(5, "second"), "o": "o\n"})
	})
}

// Test 5: next names onto by id, so the hunk numbers stay while the branch moves.
func TestPagesAndCursor(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		block := func(word string) string {
			var b strings.Builder
			for i := range 30 {
				fmt.Fprintf(&b, "%s %d %s\n%d a\n%d b\n%d c\n%d d\n", word, i, strings.Repeat("w", 900), i, i, i, i)
			}
			return b.String()
		}
		below := e.put(root, files{"f": block("base")})
		onto := e.put(below, files{"f": block("mine")})
		source := e.put(below, files{"f": block("yours")})
		var numbers []int
		e.moveMain(root, onto, nil)
		call, cursors, tip := rebase(source, onto), 0, onto
		call.Onto = "main"
		for {
			_, err := e.run(e.ana, call)
			var r *Error
			if !errors.As(err, &r) || !errors.Is(err, access.ErrConflict) {
				t.Fatal(err)
			}
			if n := jsonSize(r.Details); n > 24<<10 {
				t.Errorf("details of %d bytes", n)
			}
			for _, h := range r.Details["conflicts"].([]PathConflict)[0].Hunks {
				numbers = append(numbers, h.N)
			}
			cursor, more := r.Details["cursor"].(string)
			if !more {
				break
			}
			call = r.Details["next"].(Next).Arguments
			call.Cursor, cursors = cursor, cursors+1
			next := e.put(tip, files{"f": block(fmt.Sprint("moved ", cursors))})
			e.moveMain(tip, next, nil)
			tip = next
		}
		if cursors == 0 || len(numbers) != 30 || numbers[0] != 1 || numbers[29] != 30 || !slices.IsSorted(numbers) {
			t.Errorf("%d cursors, hunks %v", cursors, numbers)
		}
		for _, bad := range []string{"AAAA", "!", call.Cursor + "AA"} {
			wrong := call
			wrong.Cursor = bad
			e.denied(e.ana, wrong, format.ErrInvalid)
		}
		other := call
		other.Source = e.put(below, files{"f": block("theirs")}).String()
		e.denied(e.ana, other, format.ErrInvalid)
	})
}

func TestCombineRefused(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		below := e.put(root, files{"f": ten})
		onto := e.put(below, files{"f": line10(2, "two")})
		source := e.put(below, files{"f": line10(9, "nine")})
		field := func(change func(*Combine), code error, name string) {
			t.Helper()
			call := rebase(source, onto)
			change(&call)
			if r := e.denied(e.ana, call, code); r.Details["field"] != name {
				t.Errorf("%v %+v", r, r.Details)
			}
		}
		field(func(c *Combine) { c.Repo = "ana/none" }, access.ErrNotFound, "repo")
		field(func(c *Combine) { c.How = "exact" }, format.ErrInvalid, "how")
		field(func(c *Combine) { c.How = "squash" }, format.ErrInvalid, "message")
		field(func(c *Combine) { c.How, c.Message = "pick", "new" }, format.ErrInvalid, "message")
		field(func(c *Combine) { c.How, c.Since = "merge", below.String() }, format.ErrInvalid, "since")
		field(func(c *Combine) { c.SourceRepo = "ana/none" }, access.ErrNotFound, "source_repo")
		field(func(c *Combine) { c.Message = "new" }, format.ErrInvalid, "message")
		field(func(c *Combine) { c.Source = "" }, format.ErrInvalid, "source")
		field(func(c *Combine) { c.Source = c.Source[:12] }, format.ErrInvalid, "source")
		field(func(c *Combine) { c.Source = strings.Repeat("0", 64) }, access.ErrNotFound, "source")
		field(func(c *Combine) { c.Onto = "" }, format.ErrInvalid, "onto")
		field(func(c *Combine) { c.Onto = "none" }, access.ErrNotFound, "onto")
		field(func(c *Combine) { c.Since = strings.Repeat("0", 64) }, access.ErrNotFound, "since")
		field(func(c *Combine) { c.Since = onto.String() }, format.ErrInvalid, "since")

		// A merge in the chain cannot be replayed.
		who := format.Ident{Name: "Ana Example", Email: "ana@example.com", Time: time.Now().Unix()}
		tail, err := format.NewTail(who, who, "a merge")
		e.must(err)
		merge, err := e.s.StoreChangeset(ctx, store.NewChangeset{Repo: e.repo.ID, Caller: e.ana, Via: "http",
			Parents: []format.ID{source, onto}, Tail: tail})
		e.must(err)
		top := e.put(merge.ID, files{"f": line10(9, "nine"), "t": "t\n"})
		other := e.put(below, files{"f": ten, "o": "o\n"})
		if r := e.denied(e.ana, rebase(top, other), format.ErrInvalid); r.Details["reason"] != "chain_has_merge" {
			t.Errorf("%+v", r.Details)
		}
		// With nothing to rewrite, a merge in the range stays as it is.
		if out := e.combine(top, source); out.Head != top {
			t.Errorf("%+v", out)
		}

		// Test 10: a token limited to docs.
		b := e.put(root, files{"docs/a": ten, "src/b": ten})
		src := e.put(b, files{"docs/a": ten, "src/b": line10(2, "two")})
		docs := e.put(b, files{"docs/a": line10(2, "two"), "src/b": ten})
		both := e.put(b, files{"docs/a": ten, "src/b": line10(9, "nine")})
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
		// A path that stays as onto or as its source had it is no write of it.
		for _, c := range [][2]format.ID{{docs, src}, {both, docs}} {
			_, err := e.run(narrow, rebase(c[0], c[1]))
			e.must(err)
		}
		if r := e.denied(narrow, rebase(both, src), access.ErrDenied); !slices.Equal(r.Details["paths"].([]string), []string{"src/b"}) {
			t.Errorf("%+v", r.Details)
		}
		clash := e.put(b, files{"docs/a": ten, "src/b": line10(2, "deux")})
		if r := e.denied(narrow, rebase(clash, src, Resolve{Path: "src/b", Take: "branch"}), access.ErrDenied); r.Details["lacks"] != "token" {
			t.Errorf("%+v", r.Details)
		}

		// A file does not become the target of a link unchecked.
		lb := e.put(root, files{"l": "link a", "t": "two\nlines\n"})
		theirs := e.put(lb, files{"l": "link c", "t": "two\nlines\n"})
		call := rebase(theirs, e.put(lb, files{"l": "link b", "t": "two\nlines\n"}),
			Resolve{Path: "l", From: &From{Rev: lb.String(), Path: "t"}})
		if r := e.denied(e.ana, call, format.ErrInvalid); reasonsOf(r)[0] != "l link_target" {
			t.Error(reasonsOf(r))
		}

		// The limits.
		func() {
			defer func(d time.Duration) { combineTime = d }(combineTime)
			combineTime = time.Nanosecond
			_, err := e.run(e.ana, rebase(source, onto))
			if !errors.Is(err, format.ErrTooLarge) {
				t.Error(err)
			}
		}()
		func() {
			defer func(n int) { maxMergedFiles = n }(maxMergedFiles)
			maxMergedFiles = 0
			if r := e.denied(e.ana, rebase(source, onto), format.ErrTooLarge); r.Details["limit"] != "merged_files" {
				t.Errorf("%+v", r.Details)
			}
		}()

		// A merged file that git's strict check refuses is not made, although
		// each side passes it.
		modules := func(section, more string) files {
			return files{".gitmodules": section + "\n\ta = 1\n\tb = 2\n\tc = 3\n\td = 4\n\te = 5\n" + more}
		}
		mb := e.put(root, modules(`[x "y"]`, ""))
		r := e.denied(e.ana, rebase(e.put(mb, modules(`[x "y"]`, "\tupdate = !rm\n")), e.put(mb, modules(`[submodule "y"]`, ""))),
			format.ErrInvalid)
		if got := reasonsOf(r); !slices.Equal(got, []string{".gitmodules git_check"}) {
			t.Error(got)
		}

		full := int64(e.drafts())
		limit := func(n *int64) {
			e.tx(func(tx *sql.Tx) error {
				return access.LimitSet(ctx, tx, e.ana, access.LimitSetInput{Principal: "ana", Name: "open_drafts", Value: n})
			})
		}
		limit(&full)
		// The merged content has its file already: the sweep takes it.
		_, err = e.run(e.ana, rebase(source, onto))
		var over *Error
		if !errors.As(err, &over) || !errors.Is(err, access.ErrRateLimited) || over.Details["limit"] != "open_drafts" || int64(e.drafts()) != full {
			t.Error(err)
		}
		limit(nil)

		e.tx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE repos SET mode = 'archived' WHERE repo_id = $1`, e.repo.ID[:])
			return err
		})
		if r := e.denied(e.ana, rebase(source, onto), access.ErrDenied); r.Details["reason"] != "archived" {
			t.Errorf("%+v", r.Details)
		}
	})
}

// Test 18: 40 clean merges of files with 2 MiB each are too much for one call.
func TestMergedBytesLimit(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		lines := strings.Repeat("0123456789abcde\n", 2<<20/16)
		all := func(parent format.ID, data, old string) format.ID {
			t.Helper()
			id := e.upload(data)
			var changes []Change
			for i := range 40 {
				c := Change{Path: fmt.Sprintf("f%02d", i), ContentID: id}
				if old != "" {
					c = c.base(old)
				}
				changes = append(changes, c)
			}
			return e.create(in(parent, changes...)).ChangesetID
		}
		below := all(root, lines, "")
		onto, source := all(below, "top\n"+lines, lines), all(below, lines+"end\n", lines)
		if r := e.denied(e.ana, rebase(source, onto), format.ErrTooLarge); r.Details["limit"] != "merged_bytes" {
			t.Errorf("%+v", r.Details)
		}
	})
}
