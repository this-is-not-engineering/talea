package read

// History, ancestry, diff, blame and search against the installed git, on
// generated histories with merges (reading.md, "Tests that prove it").

import (
	"bytes"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

type made struct {
	id      format.ID
	git     string
	files   map[string]file
	parents []int
}

type history struct {
	x       *fixture
	dir     string // a bare git repository with the same commits
	commits []made
	byGit   map[string]int
	byID    map[format.ID]int
}

// git runs git in the mirror, with more variables and an input.
func (h *history) git(env []string, stdin string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = h.dir
	cmd.Env = append([]string{"HOME=" + h.dir, "PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C"}, env...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, fail bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &fail
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, fail.String())
	}
	return out.String(), err
}

func (h *history) run(args ...string) string {
	h.x.t.Helper()
	out, err := h.git(nil, "", args...)
	must(h.x.t, err)
	return out
}

func randomLine(r *rand.Rand) string {
	switch r.IntN(12) {
	case 0:
		return "}\n"
	case 1:
		return "\n"
	}
	return fmt.Sprintf("w%d w%d\n", r.IntN(3000), r.IntN(3000))
}

func randomText(r *rand.Rand) string {
	var b strings.Builder
	for range 3 + r.IntN(20) {
		b.WriteString(randomLine(r))
	}
	return b.String()
}

func edit(r *rand.Rand, data string) string {
	lines := slices.Collect(strings.Lines(data))
	for range 1 + r.IntN(3) {
		i := r.IntN(len(lines) + 1)
		switch k := r.IntN(3); {
		case k == 0 || len(lines) == 0:
			lines = slices.Insert(lines, i, randomLine(r), randomLine(r))
		case k == 1 && i < len(lines):
			lines = slices.Delete(lines, i, i+1)
		case i < len(lines):
			lines[i] = randomLine(r)
		}
	}
	return strings.Join(lines, "")
}

var dirs = []string{"", "src/", "src/api/", "docs/"}

// generate makes n commits with branches and merges, in the store and in git.
func generate(x *fixture, seed uint64, n int) *history {
	t := x.t
	t.Helper()
	r := rand.New(rand.NewPCG(seed, 7))
	h := &history{x: x, dir: t.TempDir(), byGit: map[string]int{}, byID: map[format.ID]int{}}
	h.run("init", "-q", "--bare")
	name, files := 0, 0
	newName := func() string {
		name++
		return fmt.Sprintf("%sf%d.txt", dirs[r.IntN(len(dirs))], name)
	}
	var stream strings.Builder
	heads := []int{}
	for i := range n {
		c := made{files: map[string]file{}}
		switch {
		case i == 0:
			for range 6 {
				c.files[newName()] = text(randomText(r))
			}
			heads = append(heads, 0)
		case len(heads) > 1 && r.IntN(5) == 0:
			// A merge: the files of the first side and some of the second.
			a := r.IntN(len(heads))
			b := (a + 1 + r.IntN(len(heads)-1)) % len(heads)
			c.parents = []int{heads[a], heads[b]}
			c.files = maps.Clone(h.commits[heads[a]].files)
			other := h.commits[heads[b]].files
			for _, path := range slices.Sorted(maps.Keys(other)) {
				mine, has := c.files[path]
				switch {
				case r.IntN(3) == 0:
				case !has:
					c.files[path] = other[path]
				case mine != other[path] && r.IntN(2) == 0:
					c.files[path] = other[path]
				case mine != other[path] && mine.mode == 0 && other[path].mode == 0:
					first := slices.Collect(strings.Lines(mine.data))
					second := slices.Collect(strings.Lines(other[path].data))
					c.files[path] = text(strings.Join(append(first[:len(first)/2], second[len(second)/2:]...), ""))
				}
			}
			heads[a] = i
			heads = slices.Delete(heads, b, b+1)
		default:
			k := r.IntN(len(heads))
			parent := heads[k]
			if len(heads) < 4 && r.IntN(5) == 0 {
				parent = r.IntN(i) // a new branch
				heads = append(heads, i)
			} else {
				heads[k] = i
			}
			c.parents = []int{parent}
			c.files = maps.Clone(h.commits[parent].files)
			for range 1 + r.IntN(3) {
				paths := slices.Sorted(maps.Keys(c.files))
				op := r.IntN(10)
				if len(paths) < 3 {
					op = 0
				}
				path := ""
				if len(paths) > 0 {
					path = paths[r.IntN(len(paths))]
				}
				switch {
				case op == 0:
					files++
					data := randomText(r)
					if files%7 == 0 {
						data = strings.TrimSuffix(data, "\n")
					}
					c.files[newName()] = text(data)
				case op == 1:
					delete(c.files, path)
				case op == 2: // a rename, with or without a change
					f := c.files[path]
					delete(c.files, path)
					if f.mode == 0 && r.IntN(2) == 0 {
						f.data = edit(r, f.data)
					}
					c.files[newName()] = f
				case op == 3:
					f := c.files[path]
					if f.mode == format.ModeExecutable {
						f.mode = 0
					} else {
						f.mode = format.ModeExecutable
					}
					c.files[path] = f
				default:
					f := c.files[path]
					f.data = edit(r, f.data)
					c.files[path] = f
				}
			}
		}
		h.commits = append(h.commits, c)
		h.store(i, &stream)
	}
	marks := filepath.Join(t.TempDir(), "marks")
	_, err := h.git(nil, stream.String(), "fast-import", "--quiet", "--export-marks="+marks)
	must(t, err)
	data, err := os.ReadFile(marks)
	must(t, err)
	for line := range strings.Lines(string(data)) {
		var mark int
		var id string
		_, err := fmt.Sscanf(line, ":%d %s", &mark, &id)
		must(t, err)
		if h.commits[mark-1].git != id {
			t.Fatalf("commit %d: git id %s in the store, %s in git", mark-1, h.commits[mark-1].git, id)
		}
	}
	return h
}

// store writes commit i and adds it to the stream of git fast-import.
func (h *history) store(i int, stream *strings.Builder) {
	x, c := h.x, &h.commits[i]
	x.t.Helper()
	who := format.Ident{Name: "Ana Diaz", Email: "ana@example.org", Time: int64(1_700_000_000 + 60*i)}
	message := fmt.Sprintf("c%d\n", i)
	tail, err := format.NewTail(who, who, message)
	must(x.t, err)
	in := store.NewChangeset{Repo: x.repo.Access.ID, Caller: x.ana, Via: "mcp", Tail: tail}
	before := map[string]file{}
	for _, p := range c.parents {
		in.Parents = append(in.Parents, h.commits[p].id)
	}
	if len(c.parents) > 0 {
		before = h.commits[c.parents[0]].files
	}
	all := maps.Clone(before)
	maps.Copy(all, c.files)
	for _, path := range slices.Sorted(maps.Keys(all)) {
		f, has := c.files[path]
		if old, had := before[path]; had && has && old == f {
			continue
		}
		change := format.Change{Path: []byte(path), Mode: f.mode}
		switch {
		case !has:
			change.Mode = format.ModeDeleted
		default:
			if f.mode == 0 {
				change.Mode = format.ModeFile
			}
			content, err := x.s.WriteContent(ctx, x.repo.Access.ID, strings.NewReader(f.data), int64(len(f.data)), store.MaxContent)
			must(x.t, err)
			in.Contents = append(in.Contents, content)
			change.Blob = content.ID
		}
		in.Changes = append(in.Changes, change)
	}
	out, err := x.s.StoreChangeset(ctx, in)
	must(x.t, err)
	out.Cleanup()
	c.id, c.git = out.ID, out.Git.String()
	h.byGit[c.git], h.byID[c.id] = i, i

	line := fmt.Sprintf("Ana Diaz <ana@example.org> %d +0000", who.Time)
	if !bytes.Contains(tail, []byte("author "+line+"\n")) {
		x.t.Fatalf("the tail has another form: %q", tail)
	}
	_, body, _ := bytes.Cut(tail, []byte("\n\n"))
	// Each commit gets a ref of its own, so that git log can name it.
	if len(c.parents) == 0 {
		fmt.Fprintf(stream, "reset refs/c/%d\n", i)
	}
	fmt.Fprintf(stream, "commit refs/c/%d\nmark :%d\nauthor %s\ncommitter %s\ndata %d\n%s", i, i+1, line, line, len(body), body)
	for k, p := range c.parents {
		word := "from"
		if k > 0 {
			word = "merge"
		}
		fmt.Fprintf(stream, "%s :%d\n", word, p+1)
	}
	stream.WriteString("deleteall\n")
	for _, path := range slices.Sorted(maps.Keys(c.files)) {
		f := c.files[path]
		mode := "100644"
		switch f.mode {
		case format.ModeExecutable:
			mode = "100755"
		case format.ModeLink:
			mode = "120000"
		}
		fmt.Fprintf(stream, "M %s inline %s\ndata %d\n%s\n", mode, path, len(f.data), f.data)
	}
	stream.WriteByte('\n')
}

// log follows the cursors of history and gives the git ids.
func (h *history) log(in History) []string {
	h.x.t.Helper()
	in.Repo = "ana/app"
	var out []string
	for {
		page, err := h.x.r.History(ctx, h.x.ana, in)
		must(h.x.t, err)
		for _, i := range page.Items {
			out = append(out, i.GitID.String())
		}
		if in.Cursor = page.Cursor; in.Cursor == "" {
			return out
		}
	}
}

func (h *history) checkHistory(r *rand.Rand, rounds int) {
	t := h.x.t
	t.Helper()
	var all []string
	for _, c := range h.commits {
		all = append(all, slices.Collect(maps.Keys(c.files))...)
	}
	slices.Sort(all)
	all = slices.Compact(all)
	paths := []string{"", "src", "src/api", "docs", "none"}
	for range 40 {
		paths = append(paths, all[r.IntN(len(all))])
	}
	wrong := 0
	for round := range rounds {
		rev := h.commits[r.IntN(len(h.commits))]
		if round%2 == 0 {
			rev = h.commits[len(h.commits)-1-r.IntN(5)]
		}
		in := History{Rev: rev.id.String(), Path: paths[r.IntN(len(paths))], Limit: 1 + r.IntN(30)}
		args := []string{"log", "--format=%H"}
		if r.IntN(4) == 0 {
			in.FirstParent = true
			args = append(args, "--first-parent")
		}
		spec := rev.git
		if r.IntN(3) == 0 {
			base := h.commits[r.IntN(len(h.commits))]
			in.Base = base.id.String()
			spec = base.git + ".." + rev.git
		}
		args = append(args, spec, "--")
		if in.Path != "" {
			args = append(args, in.Path)
		}
		want := strings.Fields(h.run(args...))
		got := h.log(in)
		if slices.Equal(got, want) {
			continue
		}
		// With base, git also looks at what base leaves out when it drops a
		// side of a merge; the two differ there.
		if in.Base != "" && in.Path != "" {
			wrong++
			continue
		}
		number := func(ids []string) (out []int) {
			for _, id := range ids {
				out = append(out, h.byGit[id])
			}
			return out
		}
		t.Errorf("git %v: got %v, git says %v", args[2:], number(got), number(want))
	}
	t.Logf("histories of a path with base: %d of %d rounds differ from git", wrong, rounds)
	if wrong > rounds/40 {
		t.Errorf("%d histories of a path with base differ from git", wrong)
	}
}

func (h *history) checkAncestry(r *rand.Rand, rounds int) {
	t := h.x.t
	t.Helper()
	for range rounds {
		a, b := h.commits[r.IntN(len(h.commits))], h.commits[r.IntN(len(h.commits))]
		out, err := h.x.r.Ancestry(ctx, h.x.ana, Ancestry{Repo: "ana/app", A: a.id.String(), B: b.id.String()})
		must(t, err)
		var bases []string
		for _, id := range out.MergeBases {
			bases = append(bases, h.commits[h.byID[id]].git)
		}
		slices.Sort(bases)
		text, err := h.git(nil, "", "merge-base", "--all", a.git, b.git)
		if err != nil && len(bases) != 0 {
			t.Fatal(err)
		}
		want := strings.Fields(text)
		slices.Sort(want)
		counts := h.run("rev-list", "--left-right", "--count", a.git+"..."+b.git)
		got := fmt.Sprintf("%d\t%d\n", out.OnlyA, out.OnlyB)
		relation := "diverged"
		switch {
		case a.id == b.id:
			relation = "same"
		case slices.Equal(want, []string{a.git}):
			relation = "a_in_b"
		case slices.Equal(want, []string{b.git}):
			relation = "b_in_a"
		case len(want) == 0:
			relation = "unrelated"
		}
		if !slices.Equal(bases, want) || got != counts || out.Relation != relation {
			t.Errorf("%d and %d: %s bases %v counts %q; git %s %v %q", h.byID[a.id], h.byID[b.id], out.Relation, bases, got, relation, want, counts)
		}
	}
}

var gitModes = map[string]string{"file": "100644", "exec": "100755", "link": "120000"}

// patch writes an answer of diff in the form that git apply reads.
func patch(files []DiffFile) string {
	var b strings.Builder
	for _, f := range files {
		from := f.Path
		if f.OldPath != "" {
			from = f.OldPath
		}
		fmt.Fprintf(&b, "diff --git a/%s b/%s\n", from, f.Path)
		old, now := "a/"+from, "b/"+f.Path
		switch {
		case f.Old == nil:
			fmt.Fprintf(&b, "new file mode %s\n", gitModes[f.New.Mode])
			old = "/dev/null"
		case f.New == nil:
			fmt.Fprintf(&b, "deleted file mode %s\n", gitModes[f.Old.Mode])
			now = "/dev/null"
		case f.Old.Mode != f.New.Mode:
			fmt.Fprintf(&b, "old mode %s\nnew mode %s\n", gitModes[f.Old.Mode], gitModes[f.New.Mode])
		}
		if f.OldPath != "" {
			fmt.Fprintf(&b, "rename from %s\nrename to %s\n", from, f.Path)
		}
		if len(f.Hunks) > 0 {
			fmt.Fprintf(&b, "--- %s\n+++ %s\n", old, now)
		}
		for _, h := range f.Hunks {
			fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n%s", h.OldStart, h.OldLines, h.NewStart, h.NewLines, h.Text)
		}
	}
	return b.String()
}

// diffAll follows the cursors of diff. Pages of one file are put together.
func (h *history) diffAll(in Diff) (out []DiffFile, last DiffOutput) {
	h.x.t.Helper()
	in.Repo = "ana/app"
	for {
		page, err := h.x.r.Diff(ctx, h.x.ana, in)
		must(h.x.t, err)
		for _, f := range page.Files {
			if n := len(out) - 1; n >= 0 && out[n].Path == f.Path {
				for _, next := range f.Hunks {
					out[n].Hunks = joinHunk(out[n].Hunks, next)
				}
				continue
			}
			out = append(out, f)
		}
		if in.Cursor = page.Cursor; in.Cursor == "" {
			return out, page
		}
	}
}

// joinHunk puts a hunk that was cut between two pages together again.
func joinHunk(hunks []Hunk, next Hunk) []Hunk {
	// The line before which a side begins, from 0.
	begin := func(start, lines int) int {
		if lines > 0 {
			return start - 1
		}
		return start
	}
	start := func(begin, lines int) int {
		if lines > 0 {
			return begin + 1
		}
		return begin
	}
	if n := len(hunks) - 1; n >= 0 {
		h := hunks[n]
		old, now := begin(h.OldStart, h.OldLines), begin(h.NewStart, h.NewLines)
		if old+h.OldLines == begin(next.OldStart, next.OldLines) && now+h.NewLines == begin(next.NewStart, next.NewLines) {
			h.OldLines += next.OldLines
			h.NewLines += next.NewLines
			h.OldStart, h.NewStart, h.Text = start(old, h.OldLines), start(now, h.NewLines), h.Text+next.Text
			hunks[n] = h
			return hunks
		}
	}
	return append(hunks, next)
}

// apply puts a patch on the tree of one commit and gives the tree it makes.
func (h *history) apply(from, patch string) string {
	t := h.x.t
	t.Helper()
	index := []string{"GIT_INDEX_FILE=" + filepath.Join(t.TempDir(), "index")}
	_, err := h.git(index, "", "read-tree", from)
	must(t, err)
	if patch != "" {
		if _, err := h.git(index, patch, "apply", "--cached", "--whitespace=nowarn", "-"); err != nil {
			t.Fatalf("%v\n%s", err, patch)
		}
	}
	tree, err := h.git(index, "", "write-tree")
	must(t, err)
	return strings.TrimSpace(tree)
}

func (h *history) checkDiff(r *rand.Rand, rounds int) {
	t := h.x.t
	t.Helper()
	counts, sameCounts, renames, sameRenames := 0, 0, 0, 0
	for round := range rounds {
		b := h.commits[r.IntN(len(h.commits))]
		a := h.commits[r.IntN(len(h.commits))]
		in := Diff{Rev: b.id.String(), Base: a.id.String()}
		switch round % 4 {
		case 0: // what one changeset changed
			if len(b.parents) == 0 {
				continue
			}
			a = h.commits[b.parents[0]]
			in.Base = ""
		case 1:
			b, a = h.commits[len(h.commits)-1-r.IntN(5)], h.commits[r.IntN(len(h.commits))]
			in.Rev, in.Base, in.MergeBase = b.id.String(), a.id.String(), true
		}
		files, last := h.diffAll(in)
		from := a.git
		if in.MergeBase {
			from = h.commits[h.byID[*last.BaseID]].git
			if !slices.Contains(strings.Fields(h.run("merge-base", "--all", a.git, b.git)), from) {
				t.Fatalf("base_id is no merge base")
			}
		}
		if got, want := h.apply(from, patch(files)), strings.TrimSpace(h.run("rev-parse", b.git+"^{tree}")); got != want {
			t.Fatalf("round %d: the patch from %s does not give the tree of %s\n%s", round, from, b.git, patch(files))
		}
		// Small pages give the same patch.
		if round%5 == 0 {
			in.MaxBytes = 200
			paged, _ := h.diffAll(in)
			if got, want := h.apply(from, patch(paged)), strings.TrimSpace(h.run("rev-parse", b.git+"^{tree}")); got != want {
				t.Fatalf("round %d: the pages do not give the tree\n%s", round, patch(paged))
			}
		}
		added := map[string][2]string{}
		status := map[string]string{}
		fields := strings.Split(h.run("diff", "--numstat", "-M", "-z", "--indent-heuristic", from, b.git), "\x00")
		for i := 0; i < len(fields)-1; i++ {
			p := strings.SplitN(fields[i], "\t", 3)
			path := p[2]
			if path == "" {
				path, i = fields[i+2], i+2
			}
			added[path] = [2]string{p[0], p[1]}
		}
		fields = strings.Split(h.run("diff", "--name-status", "-M", "-z", from, b.git), "\x00")
		for i := 0; i < len(fields)-1; i += 2 {
			if fields[i][0] == 'R' {
				status[fields[i+2]] = fields[i+1]
				i++
			}
		}
		for _, f := range files {
			counts++
			if added[f.Path] == [2]string{strconv.Itoa(f.Added), strconv.Itoa(f.Removed)} {
				sameCounts++
			}
			if f.OldPath != "" || status[f.Path] != "" {
				renames++
				if f.OldPath == status[f.Path] {
					sameRenames++
				}
			}
		}
	}
	t.Logf("counts as git: %d of %d; renames as git: %d of %d", sameCounts, counts, sameRenames, renames)
	if sameCounts*100 < counts*95 || sameRenames*100 < renames*90 {
		t.Errorf("counts as git: %d of %d; renames as git: %d of %d", sameCounts, counts, sameRenames, renames)
	}
}

var porcelain = regexp.MustCompile(`^([0-9a-f]{40}) (\d+) (\d+)`)

func (h *history) checkBlame(r *rand.Rand, rounds int) {
	t := h.x.t
	t.Helper()
	lines, same := 0, 0
	for round := range rounds {
		c := h.commits[len(h.commits)-1-r.IntN(20)]
		paths := slices.Sorted(maps.Keys(c.files))
		if len(paths) == 0 {
			continue
		}
		path := paths[r.IntN(len(paths))]
		in := Blame{Repo: "ana/app", Rev: c.id.String(), Path: path}
		if round%3 == 0 {
			in.MaxLines = 3
		}
		var want []string
		for line := range strings.Lines(h.run("blame", "--porcelain", c.git, "--", path)) {
			if m := porcelain.FindStringSubmatch(line); m != nil {
				want = append(want, m[1])
			}
		}
		asked := slices.Collect(strings.Lines(c.files[path].data))
		number := 0
		for {
			out, err := h.x.r.Blame(ctx, h.x.ana, in)
			must(t, err)
			for _, g := range out.Ranges {
				source := h.commits[h.byID[g.ChangesetID]]
				old := slices.Collect(strings.Lines(source.files[g.Path].data))
				if g.Start != number+1 || out.Changesets[g.ChangesetID].Subject != fmt.Sprintf("c%d", h.byID[g.ChangesetID]) {
					t.Fatalf("%s of %d: range %+v after line %d", path, h.byID[c.id], g, number)
				}
				for i := range g.Lines {
					at := g.SourceStart - 1 + i
					if at >= len(old) || old[at] != asked[number] {
						t.Fatalf("%s of %d, line %d: not the text of %s line %d of %d", path, h.byID[c.id], number+1, g.Path, at+1, h.byID[g.ChangesetID])
					}
					if number < len(want) && want[number] == source.git {
						same++
					}
					number++
				}
			}
			if out.NextLine == 0 {
				break
			}
			in.StartLine = out.NextLine
		}
		if number != len(want) {
			t.Fatalf("%s of %d: %d lines, git has %d", path, h.byID[c.id], number, len(want))
		}
		lines += number
	}
	t.Logf("blame as git: %d of %d lines", same, lines)
	if lines == 0 || same*100 < lines*98 {
		t.Errorf("blame as git: %d of %d lines", same, lines)
	}
}

func (h *history) checkSearch(r *rand.Rand, rounds int) {
	t := h.x.t
	t.Helper()
	patterns := []struct {
		pattern             string
		literal, ignoreCase bool
	}{
		{pattern: "w1[0-9]"}, {pattern: "^}"}, {pattern: "w12"}, {pattern: "w12|w345|w9 "}, {pattern: "w[0-9]+ w7$"},
		{pattern: "W1234", ignoreCase: true}, {pattern: "^$"}, {pattern: "} ", literal: true}, {pattern: "no such text"},
		{pattern: "(w100)+[0-9]"}, {pattern: "[0-9]{4} w"},
	}
	for i := range rounds {
		p := patterns[i%len(patterns)]
		c := h.commits[len(h.commits)-1-r.IntN(20)]
		args := []string{"grep", "-n", "-I", "-E"}
		if p.literal {
			args[3] = "-F"
		}
		if p.ignoreCase {
			args = append(args, "-i")
		}
		out, err := h.git(nil, "", append(args, "-e", p.pattern, c.git)...)
		if err != nil && out != "" {
			t.Fatal(err)
		}
		var want []string
		for line := range strings.Lines(out) {
			parts := strings.SplitN(strings.TrimSuffix(line, "\n"), ":", 4)
			// git grep answers "^$" also with the line behind the last one.
			if n, _ := strconv.Atoi(parts[2]); n > countLines(c.files[parts[1]].data) {
				continue
			}
			want = append(want, parts[1]+":"+parts[2]+":"+parts[3])
		}
		var got []string
		in := Search{Repo: "ana/app", Rev: c.id.String(), Pattern: p.pattern, Literal: p.literal, IgnoreCase: p.ignoreCase}
		for {
			page, err := h.x.r.Search(ctx, h.x.ana, in)
			must(t, err)
			for _, f := range page.Files {
				for _, l := range f.Lines {
					got = append(got, fmt.Sprintf("%s:%d:%s", f.Path, l.Line, l.Text))
				}
			}
			if in.Cursor = page.Cursor; in.Cursor == "" {
				break
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q at %d: %d lines, git has %d\n%.500q\n%.500q", p.pattern, h.byID[c.id], len(got), len(want), got, want)
		}
	}
}

func TestAgainstGit(t *testing.T) {
	eachFixture(t, func(t *testing.T, x *fixture) {
		// SQLite takes the larger histories; PostgreSQL runs the same queries.
		seeds, commits, rounds := []uint64{1, 2, 3}, 160, 400
		if x.d.Postgres() {
			seeds, commits, rounds = []uint64{4}, 80, 100
		}
		// Under the race detector one smaller history finds the races.
		if slow > 1 {
			seeds, rounds = seeds[:1], rounds/4
		}
		for _, seed := range seeds {
			h := generate(x, seed, commits)
			r := rand.New(rand.NewPCG(seed, 11))
			h.checkHistory(r, rounds)
			h.checkAncestry(r, rounds/2)
			h.checkDiff(r, rounds/4)
			h.checkBlame(r, rounds/4)
			h.checkSearch(r, rounds/8)
		}
	})
}
