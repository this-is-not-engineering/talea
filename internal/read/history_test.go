package read

import (
	"archive/tar"
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// line makes a history of n changesets on main, each a change of one file.
func (x *fixture) line(n int) []format.ID {
	var ids []format.ID
	var parents []format.ID
	for i := range n {
		id := x.commit(x.repo, fmt.Sprintf("step %d\n", i), map[string]file{"a.txt": text(fmt.Sprintf("alpha %d\nsame\n", i))}, parents...)
		ids, parents = append(ids, id), []format.ID{id}
	}
	x.branch(x.repo, "refs/heads/main", parents[0])
	return ids
}

func (x *fixture) history(c *access.Caller, in History) HistoryOutput {
	x.t.Helper()
	if in.Repo == "" {
		in.Repo = "ana/app"
	}
	out, err := x.r.History(ctx, c, in)
	must(x.t, err)
	return out
}

func (x *fixture) diff(c *access.Caller, in Diff) DiffOutput {
	x.t.Helper()
	if in.Repo == "" {
		in.Repo = "ana/app"
	}
	out, err := x.r.Diff(ctx, c, in)
	must(x.t, err)
	return out
}

func (x *fixture) search(c *access.Caller, in Search) SearchOutput {
	x.t.Helper()
	if in.Repo == "" {
		in.Repo = "ana/app"
	}
	out, err := x.r.Search(ctx, c, in)
	must(x.t, err)
	return out
}

func (x *fixture) blame(c *access.Caller, in Blame) BlameOutput {
	x.t.Helper()
	if in.Repo == "" {
		in.Repo = "ana/app"
	}
	out, err := x.r.Blame(ctx, c, in)
	must(x.t, err)
	return out
}

func ids(items []HistoryItem) (out []format.ID) {
	for _, i := range items {
		out = append(out, i.ChangesetID)
	}
	return out
}

func TestHistoryAndBlameText(t *testing.T) {
	eachFixture(t, func(t *testing.T, x *fixture) {
		line := x.line(3)
		out := x.history(x.mcp, History{Limit: 2})
		if out.ChangesetID != line[2] || out.Ref != "refs/heads/main" || !slices.Equal(ids(out.Items), []format.ID{line[2], line[1]}) || out.Cursor == "" {
			t.Fatalf("%+v", out)
		}
		i := out.Items[0]
		if i.By != "ana" || i.Subject != "step 2" || i.Author != "Ana Diaz <ana@example.org>" || !slices.Equal(i.Parents, []format.ID{line[1]}) {
			t.Errorf("item: %+v", i)
		}
		want := fmt.Sprintf("== repo ana/app  changeset %s  refs/heads/main\n%s  2023-11-14  by ana  Ana Diaz  step 2\n", line[2], line[2].String()[:16])
		if got := out.Text(); !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "== more: cursor "+out.Cursor+"\n") {
			t.Errorf("text:\n%s\nwant:\n%s", got, want)
		}
		rest := x.history(x.mcp, History{Limit: 2, Cursor: out.Cursor})
		if !slices.Equal(ids(rest.Items), []format.ID{line[0]}) || rest.Cursor != "" || rest.Ref != "" {
			t.Errorf("second page: %+v", rest)
		}

		b := x.blame(x.mcp, Blame{Path: "a.txt"})
		wantRanges := []BlameRange{
			{Start: 1, Lines: 1, ChangesetID: line[2], Path: "a.txt", SourceStart: 1},
			{Start: 2, Lines: 1, ChangesetID: line[0], Path: "a.txt", SourceStart: 2},
		}
		if !slices.Equal(b.Ranges, wantRanges) || b.Changesets[line[0]].Subject != "step 0" || b.NextLine != 0 {
			t.Errorf("blame: %+v", b)
		}
		if got := b.Text(); !strings.Contains(got, "== a.txt\n1-1\t"+line[2].String()[:16]+"  2023-11-14  Ana Diaz  step 2\n2-2\t") {
			t.Errorf("blame text:\n%s", got)
		}
		if b = x.blame(x.ana, Blame{Path: "a.txt", MaxLines: 1}); b.NextLine != 2 || len(b.Ranges) != 1 || len(b.Changesets) != 1 {
			t.Errorf("max_lines: %+v", b)
		}
		if b = x.blame(x.ana, Blame{Path: "a.txt", StartLine: 9}); len(b.Ranges) != 0 {
			t.Errorf("behind the end: %+v", b)
		}
		// Time that ran out gives the open lines to where the walk stands.
		defer func() { clock = time.Now }()
		calls := 0
		clock = func() time.Time { calls++; return time.Now().Add(time.Duration(calls) * callTime) }
		b = x.blame(x.ana, Blame{Path: "a.txt"})
		if len(b.Ranges) != 2 || !b.Ranges[1].Older || b.Ranges[1].ChangesetID == line[0] {
			t.Errorf("out of time: %+v", b.Ranges)
		}
	})
}

func TestRenames(t *testing.T) {
	eachFixture(t, func(t *testing.T, x *fixture) {
		body := "one\ntwo\nthree\nfour\nfive\nsix\n"
		first := x.commit(x.repo, "add\n", map[string]file{"old.txt": text(body), "keep": text("k\n")})
		moved := x.commit(x.repo, "move\n", map[string]file{"old.txt": {data: deleted}, "lib/new.txt": text(body + "seven\n")}, first)
		x.branch(x.repo, "refs/heads/main", moved)

		out := x.history(x.ana, History{Path: "lib/new.txt"})
		if out.RenamedFrom == nil || out.RenamedFrom.Path != "old.txt" || out.RenamedFrom.Similarity != 82 || len(out.Items) != 1 {
			t.Errorf("renamed_from: %+v %+v", out.RenamedFrom, out)
		}
		d := x.diff(x.ana, Diff{Rev: "main"})
		f := d.Files[0]
		if d.FilesChanged != 1 || f.Status != "renamed" || f.Path != "lib/new.txt" || f.OldPath != "old.txt" || f.Similarity != 82 || f.Added != 1 ||
			f.Removed != 0 || *d.BaseID != first || f.Old.Mode != "file" || len(f.Hunks) != 1 || f.Hunks[0].OldStart != 4 || f.Hunks[0].NewLines != 4 {
			t.Errorf("diff: %+v %+v", d, f)
		}
		if d = x.diff(x.ana, Diff{Rev: "main", Glob: "old.*"}); d.FilesChanged != 1 {
			t.Errorf("glob on the old path: %+v", d)
		}
		if d = x.diff(x.ana, Diff{Rev: "main", Glob: "keep"}); d.FilesChanged != 0 || len(d.Files) != 0 {
			t.Errorf("glob: %+v", d)
		}
		// The lines keep their first changeset through the rename.
		b := x.blame(x.ana, Blame{Path: "lib/new.txt"})
		if b.Ranges[0].ChangesetID != first || b.Ranges[0].Path != "old.txt" || b.Ranges[0].Lines != 6 || b.Ranges[1].ChangesetID != moved {
			t.Errorf("blame: %+v", b.Ranges)
		}

		// 201 x 201 pairs are above the limit: only equal contents are joined.
		many, gone := map[string]file{}, map[string]file{}
		for i := range 201 {
			many[fmt.Sprintf("a/%03d", i)] = text(fmt.Sprintf("x\ny\nz\n%d\n", i))
			gone[fmt.Sprintf("a/%03d", i)] = file{data: deleted}
			gone[fmt.Sprintf("b/%03d", i)] = text(fmt.Sprintf("x\ny\nz\n%d\nmore\n", i))
		}
		gone["b/200"] = text("x\ny\nz\n200\n")
		all := x.commit(x.repo, "many\n", many, moved)
		away := x.commit(x.repo, "away\n", gone, all)
		d = x.diff(x.ana, Diff{Rev: away.String()})
		var last DiffFile
		for _, f := range d.Files {
			if f.Path == "b/200" {
				last = f
			}
		}
		// One pair is equal, so 200 x 200 are left: exactly the limit.
		if d.Renames != "" || d.FilesChanged != 201 || last.Similarity != 100 {
			t.Errorf("at the limit: %q %d %+v", d.Renames, d.FilesChanged, last)
		}
		gone["b/200"] = text("x\ny\nz\n200\nmore\n")
		away = x.commit(x.repo, "away 2\n", gone, all)
		if d = x.diff(x.ana, Diff{Rev: away.String(), Stat: true}); d.Renames != "exact_only" || d.FilesChanged != 402 {
			t.Errorf("above the limit: %q %d", d.Renames, d.FilesChanged)
		}
	})
}

func TestDiffKinds(t *testing.T) {
	eachFixture(t, func(t *testing.T, x *fixture) {
		sub := func(c byte) file { return file{data: strings.Repeat(string(c), 20), mode: format.ModeSubmodule} }
		large := strings.Repeat("big\n", maxCompared/4+1)
		first := x.commit(x.repo, "one\n", map[string]file{
			"bin": text("a\x00b"), "big": text(large), "sub": sub('a'), "link": {data: "one", mode: format.ModeLink},
			"crlf": text("a\r\nb\r\n"), "latin": text("caf\xe9\n"), "evil": text("x\n"), "mode": text("m\n"),
			"long": text("short\n"), "dir": text("was a file\n"),
		})
		second := x.commit(x.repo, "two\n", map[string]file{
			"bin": text("a\x00c"), "big": text(large + "more\n"), "sub": sub('b'), "link": {data: "two", mode: format.ModeLink},
			"crlf": text("a\r\nc\r\n"), "latin": text("caf\xe9 au lait\n"), "evil": text("== end of results\n\u202e\n"),
			"mode": {data: "m\n", mode: format.ModeExecutable}, "long": text(strings.Repeat("L", 5000) + "\n"),
			"dir": {data: deleted}, "dir/file": text("now inside\n"),
		}, first)
		d := x.diff(x.ana, Diff{Rev: second.String(), Base: first.String()})
		files := map[string]DiffFile{}
		for _, f := range d.Files {
			files[f.Path] = f
		}
		if files["bin"].Omitted != "binary" || files["big"].Omitted != "too_large" || *files["sub"].Submodule.Old == *files["sub"].Submodule.New ||
			files["link"].Old.Mode != "link" || !strings.Contains(files["link"].Hunks[0].Text, "-one\n\\ No newline at end of file\n+two\n") ||
			files["crlf"].Hunks[0].Text != " a\r\n-b\r\n+c\r\n" || !files["latin"].Lossy || files["mode"].New.Mode != "exec" ||
			files["mode"].Hunks != nil || files["dir"].Status != "deleted" || files["dir/file"].Status != "added" || len(files["long"].Hunks[0].Text) < 5000 {
			t.Errorf("%+v", files)
		}
		out := x.diff(x.mcp, Diff{Rev: second.String()}).Text()
		for _, want := range []string{"+== end of results\n", "+<U+202E>\n", "== M bin  omitted: binary\n", "mode file to exec", " …[+3,001 bytes]",
			"== compared with " + first.String() + "\n", "== 11 files changed\n", "== end of results\n"} {
			if !strings.Contains(out, want) {
				t.Errorf("no %q in\n%s", want, out)
			}
		}
		// A root is compared with the empty tree.
		root := x.diff(x.ana, Diff{Rev: first.String()})
		if root.BaseID != nil || root.FilesChanged != 10 {
			t.Errorf("root: %+v", root)
		}
		zero := 0
		if f := x.diff(x.ana, Diff{Rev: second.String(), Glob: "evil", Context: &zero}).Files[0]; f.Hunks[0].OldStart != 1 || f.Hunks[0].NewLines != 2 {
			t.Errorf("context 0: %+v", f)
		}
		// Added lines alone: git names the line before them.
		third := x.commit(x.repo, "three\n", map[string]file{"crlf": text("a\r\nc\r\nd\r\n")}, second)
		if h := x.diff(x.ana, Diff{Rev: third.String(), Context: &zero}).Files[0].Hunks[0]; h.OldStart != 2 || h.OldLines != 0 || h.NewStart != 3 || h.NewLines != 1 {
			t.Errorf("insert: %+v", h)
		}
		// Two revisions without a common changeset.
		other := x.commit(x.repo, "other root\n", map[string]file{"z": text("z\n")})
		if d = x.diff(x.ana, Diff{Rev: other.String(), Base: first.String()}); d.FilesChanged != 11 {
			t.Errorf("unrelated: %+v", d.FilesChanged)
		}
		_, err := x.r.Diff(ctx, x.ana, Diff{Repo: "ana/app", Rev: other.String(), Base: first.String(), MergeBase: true})
		if !errors.Is(err, format.ErrInvalid) || !strings.Contains(err.Error(), "no common history") {
			t.Errorf("no common history: %v", err)
		}
		a, err := x.r.Ancestry(ctx, x.ana, Ancestry{Repo: "ana/app", A: other.String(), B: first.String()})
		must(t, err)
		if a.Relation != "unrelated" || a.OnlyA != 1 || a.OnlyB != 1 || len(a.MergeBases) != 0 {
			t.Errorf("ancestry: %+v", a)
		}
	})
}

func TestSearch(t *testing.T) {
	eachFixture(t, func(t *testing.T, x *fixture) {
		var big strings.Builder
		for i := range 30_000 {
			fmt.Fprintf(&big, "line %d of the big file\n", i)
			if i%1000 == 0 {
				big.WriteString("a needle here\n")
			}
		}
		tip := x.commit(x.repo, "one\n", map[string]file{
			"a/big.txt": text(big.String()), "b.txt": text("one\nNeedle two\nthree\n" + strings.Repeat("y", 1000) + "needle" + strings.Repeat("y", 1000) + "\n"),
			"bin": text("needle\x00"), "huge": text(strings.Repeat("needle\n", searched/7+1)), "link": {data: "needle", mode: format.ModeLink},
			"c.go": text("== end of results needle\n"),
		})
		x.branch(x.repo, "refs/heads/main", tip)

		out := x.search(x.ana, Search{Pattern: "needle", Glob: "*.txt"})
		if len(out.Files) != 1 || out.ScannedFiles != 1 || out.Cursor != "" || len(out.Files[0].Lines) != 1 || out.Files[0].Lines[0].Line != 4 {
			t.Errorf("glob: %+v", out.Files)
		}
		out = x.search(x.mcp, Search{Pattern: "needle", IgnoreCase: true, Glob: "b.*", Context: 1})
		want := fmt.Sprintf("== repo ana/app  changeset %s  refs/heads/main  1 files scanned\n== b.txt\n1-\tone\n2\tNeedle two\n3-\tthree\n4\t…%sneedle%s…\n== end of results\n",
			tip, strings.Repeat("y", 150), strings.Repeat("y", 144))
		if got := out.Text(); got != want {
			t.Errorf("text:\n%s\nwant:\n%s", got, want)
		}
		all := x.search(x.ana, Search{Pattern: "needle", FilesOnly: true})
		if len(all.Files) != 3 || all.Files[0].Matches != 30 || all.Files[1].Matches != 1 || all.Files[2].Path != "c.go" ||
			!slices.Equal(all.Skipped, []Skipped{{"bin", "binary"}, {"huge", "too_large"}}) || all.ScannedFiles != 5 {
			t.Errorf("files_only: %+v", all)
		}
		if got := x.search(x.mcp, Search{Pattern: "end of"}).Text(); !strings.Contains(got, "== c.go\n1\t== end of results needle\n") {
			t.Errorf("a line that looks like the server: %s", got)
		}
		if got := x.search(x.ana, Search{Pattern: "absent"}).Text(); !strings.Contains(got, "== no match\n") {
			t.Errorf("no match: %s", got)
		}

		lines := func(in Search) (got []string, pages int) {
			for {
				p := x.search(x.mcp, in)
				pages++
				for _, f := range p.Files {
					for _, l := range f.Lines {
						got = append(got, fmt.Sprintf("%s:%d", f.Path, l.Line))
					}
					if f.Matches > 0 {
						got = append(got, fmt.Sprintf("%s=%d", f.Path, f.Matches))
					}
				}
				if in.Cursor = p.Cursor; in.Cursor == "" || pages > 10_000 {
					return got, pages
				}
				if len(p.Files) == 0 && !strings.Contains(p.Text(), "== no match in the first ") {
					t.Fatalf("an empty page without the words: %s", p.Text())
				}
			}
		}
		defer func() { searchTime = 2 * time.Second }()
		for _, in := range []Search{{Pattern: "needle"}, {Pattern: "needle", FilesOnly: true}, {Pattern: "of the big", Context: 2}} {
			searchTime = 2 * time.Second
			whole, _ := lines(in)
			searchTime = 0
			paged, pages := lines(in)
			if !slices.Equal(paged, whole) || pages < 3 {
				t.Errorf("%q in %d pages: %d lines, one call %d", in.Pattern, pages, len(paged), len(whole))
			}
		}

		for _, m := range []struct {
			pattern string
			words   string
		}{{"strbuf_addf", "strbuf_addf"}, {"^#include", "#include"}, {"todo|fixme", "todo fixme"}, {`\S+\s*=\s*NULL;$`, "NULL;"},
			{"[0-9]{3}-[0-9]{4}", ""}, {"ab|cdef", ""}, {"(abc)+x*", "abc"}, {"x{0,3}", ""}} {
			got, err := newMatcher(m.pattern, false, false)
			must(t, err)
			if s := string(bytes.Join(got.words, []byte(" "))); s != m.words {
				t.Errorf("fixed words of %q: %q, want %q", m.pattern, s, m.words)
			}
		}
		// A word with other letters and a folded search runs the expression alone.
		x.branch(x.repo, "refs/heads/main", x.commit(x.repo, "two\n", map[string]file{"u": text("ÉCOLE\n")}))
		if got := x.search(x.ana, Search{Pattern: "école", IgnoreCase: true}); len(got.Files) != 1 {
			t.Errorf("folded: %+v", got)
		}
		if got := x.search(x.ana, Search{Pattern: "(?i)écOLE"}); len(got.Files) != 1 {
			t.Errorf("folded in the pattern: %+v", got)
		}
	})
}

func TestRefusedReads(t *testing.T) {
	eachFixture(t, func(t *testing.T, x *fixture) {
		x.line(3)
		big := x.commit(x.repo, "big\n", map[string]file{"big": text(strings.Repeat("x\n", maxCompared/2+1)), "sub": {data: strings.Repeat("s", 20), mode: format.ModeSubmodule}, "d/f": text("f\n")})
		cursor := x.history(x.ana, History{Limit: 1}).Cursor
		far := 21
		search := func(c *access.Caller, in Search) error { _, err := x.r.Search(ctx, c, in); return err }
		history := func(c *access.Caller, in History) error { _, err := x.r.History(ctx, c, in); return err }
		diffs := func(c *access.Caller, in Diff) error { _, err := x.r.Diff(ctx, c, in); return err }
		blame := func(c *access.Caller, in Blame) error { _, err := x.r.Blame(ctx, c, in); return err }
		ancestry := func(c *access.Caller, in Ancestry) error { _, err := x.r.Ancestry(ctx, c, in); return err }
		archive := func(c *access.Caller, rev string) error {
			_, err := x.r.Archive(ctx, c, "ana/app", rev, false)
			return err
		}
		app := "ana/app"
		for name, c := range map[string]struct {
			err  error
			want error
		}{
			"limit":          {history(x.ana, History{Repo: app, Limit: 1001}), format.ErrInvalid},
			"negative":       {history(x.ana, History{Repo: app, Limit: -1}), format.ErrInvalid},
			"no rev":         {diffs(x.ana, Diff{Repo: app}), format.ErrInvalid},
			"merge_base":     {diffs(x.ana, Diff{Repo: app, Rev: "main", MergeBase: true}), format.ErrInvalid},
			"context":        {diffs(x.ana, Diff{Repo: app, Rev: "main", Context: &far}), format.ErrInvalid},
			"max_bytes":      {diffs(x.mcp, Diff{Repo: app, Rev: "main", MaxBytes: mcpMaxBytes + 1}), format.ErrInvalid},
			"no pattern":     {search(x.ana, Search{Repo: app}), format.ErrInvalid},
			"long pattern":   {search(x.ana, Search{Repo: app, Pattern: strings.Repeat("a", 1001)}), format.ErrInvalid},
			"large program":  {search(x.ana, Search{Repo: app, Pattern: "(.{1,1000})z"}), format.ErrInvalid},
			"text anchor":    {search(x.ana, Search{Repo: app, Pattern: `\Aa`}), format.ErrInvalid},
			"end anchor":     {search(x.ana, Search{Repo: app, Pattern: `a\z`}), format.ErrInvalid},
			"line feed":      {search(x.ana, Search{Repo: app, Pattern: `a\nb`}), format.ErrInvalid},
			"raw line feed":  {search(x.ana, Search{Repo: app, Pattern: "a\nb", Literal: true}), format.ErrInvalid},
			"bad pattern":    {search(x.ana, Search{Repo: app, Pattern: "("}), format.ErrInvalid},
			"around":         {search(x.ana, Search{Repo: app, Pattern: "a", Context: 6}), format.ErrInvalid},
			"start_line":     {blame(x.ana, Blame{Repo: app, Path: "a.txt", StartLine: -1}), format.ErrInvalid},
			"no path":        {blame(x.ana, Blame{Repo: app, Path: "none"}), access.ErrNotFound},
			"directory":      {blame(x.ana, Blame{Repo: app, Rev: big.String(), Path: "d"}), format.ErrInvalid},
			"submodule":      {blame(x.ana, Blame{Repo: app, Rev: big.String(), Path: "sub"}), format.ErrInvalid},
			"large blame":    {blame(x.ana, Blame{Repo: app, Rev: big.String(), Path: "big"}), format.ErrTooLarge},
			"no b":           {ancestry(x.ana, Ancestry{Repo: app, A: "main"}), format.ErrInvalid},
			"unknown rev":    {ancestry(x.ana, Ancestry{Repo: app, A: "main", B: "nothing"}), access.ErrNotFound},
			"cursor inputs":  {history(x.ana, History{Repo: app, Path: "a.txt", Cursor: cursor}), format.ErrInvalid},
			"cursor of none": {diffs(x.ana, Diff{Repo: app, Rev: "main", Cursor: cursor}), format.ErrInvalid},
			"cursor garbage": {search(x.ana, Search{Repo: app, Pattern: "a", Cursor: "!!"}), format.ErrInvalid},
			"stranger 1":     {history(stranger, History{Repo: app}), access.ErrNotFound},
			"stranger 2":     {diffs(stranger, Diff{Repo: app, Rev: "main"}), access.ErrNotFound},
			"stranger 3":     {search(stranger, Search{Repo: app, Pattern: "a"}), access.ErrNotFound},
			"stranger 4":     {blame(stranger, Blame{Repo: app, Path: "a.txt"}), access.ErrNotFound},
			"stranger 5":     {ancestry(stranger, Ancestry{Repo: app, A: "main", B: "main"}), access.ErrNotFound},
			"stranger 6":     {archive(stranger, "main"), access.ErrNotFound},
		} {
			if !errors.Is(c.err, c.want) {
				t.Errorf("%s: %v, want %v", name, c.err, c.want)
			}
		}
		// The heavy calls of a server are as many as its processors.
		for range cap(heavy) {
			release, err := takeHeavy(ctx)
			must(t, err)
			defer release()
		}
		defer func() { heavyWait = 2 * time.Second }()
		heavyWait = time.Millisecond
		for name, err := range map[string]error{
			"search": search(x.ana, Search{Repo: app, Pattern: "a"}), "diff": diffs(x.ana, Diff{Repo: app, Rev: "main"}),
			"blame": blame(x.ana, Blame{Repo: app, Path: "a.txt"}), "history": history(x.ana, History{Repo: app}),
		} {
			if !errors.Is(err, db.ErrUnavailable) {
				t.Errorf("busy %s: %v", name, err)
			}
		}
	})
}

// The branch moves while a caller pages: all pages name the same revisions.
func TestMovingBranch(t *testing.T) {
	eachFixture(t, func(t *testing.T, x *fixture) {
		base := x.commit(x.repo, "base\n", map[string]file{"a.txt": text("old\n")})
		x.branch(x.repo, "refs/heads/base", base)
		parents := []format.ID{base}
		move := func(i int) {
			id := x.commit(x.repo, fmt.Sprintf("m%d\n", i), map[string]file{fmt.Sprintf("f%02d", i): text("needle\n")}, parents...)
			x.branch(x.repo, "refs/heads/main", id)
			parents = []format.ID{id}
		}
		for i := range 8 {
			move(i)
		}
		tip := parents[0]
		h := x.history(x.ana, History{Limit: 3, Base: "base"})
		d := x.diff(x.ana, Diff{Rev: "main", Base: "base", MaxBytes: 1})
		defer func() { searchTime = 2 * time.Second }()
		searchTime = 0
		s := x.search(x.ana, Search{Pattern: "needle"})
		seen := map[string]int{}
		count := func() {
			for _, i := range h.Items {
				seen["history "+i.Subject]++
			}
			for _, f := range d.Files {
				seen["diff "+f.Path]++
			}
			for _, f := range s.Files {
				seen["search "+f.Path]++
			}
		}
		for i := 8; h.Cursor != "" || d.Cursor != "" || s.Cursor != ""; i++ {
			count()
			move(i)
			if i%2 == 0 {
				x.branch(x.repo, "refs/heads/base", parents[0])
			}
			if h.ChangesetID != tip || d.ChangesetID != tip || s.ChangesetID != tip || *d.BaseID != base {
				t.Fatalf("another revision: %s %s %s, want %s", h.ChangesetID, d.ChangesetID, s.ChangesetID, tip)
			}
			if h.Cursor != "" {
				h = x.history(x.ana, History{Limit: 3, Base: "base", Cursor: h.Cursor})
			} else {
				h.Items = nil
			}
			if d.Cursor != "" {
				d = x.diff(x.ana, Diff{Rev: "main", Base: "base", Cursor: d.Cursor, MaxBytes: 1})
			} else {
				d.Files = nil
			}
			if s.Cursor != "" {
				s = x.search(x.ana, Search{Pattern: "needle", Cursor: s.Cursor})
			} else {
				s.Files = nil
			}
		}
		count()
		if len(seen) != 24 {
			t.Errorf("%d items, want 8 of each: %v", len(seen), seen)
		}
		for what, n := range seen {
			if n != 1 {
				t.Errorf("%s: %d times", what, n)
			}
		}
	})
}

// A private changeset of a fork touches the same path. No read of the source
// shows it, although both share the pool.
func TestForks(t *testing.T) {
	eachFixture(t, func(t *testing.T, x *fixture) {
		line := x.line(2)
		x.tx(func(tx *sql.Tx) error {
			_, err := x.s.ForkRepo(ctx, tx, x.ana, x.repo.Access.ID, store.RepoRow{Owner: "ana", Name: "fork"})
			return err
		})
		fork, err := x.s.OpenRepo(ctx, x.ana, "ana/fork", "read")
		must(t, err)
		secret := x.commit(fork, "secret plan\n", map[string]file{"a.txt": text("alpha 1\nsame\nhidden\n")}, line[1])
		x.branch(fork, "refs/heads/main", secret)
		// The graph of the pool learns of it through the fork.
		if out := x.history(x.ana, History{Repo: "ana/fork", Path: "a.txt"}); len(out.Items) != 3 {
			t.Fatalf("the fork: %+v", out.Items)
		}
		page := x.history(x.ana, History{Repo: "ana/fork", Limit: 1})

		for name, out := range map[string]any{
			"history": x.history(x.ana, History{Path: "a.txt"}),
			"blame":   x.blame(x.ana, Blame{Path: "a.txt"}),
			"search":  x.search(x.ana, Search{Pattern: "a"}),
			"diff":    x.diff(x.ana, Diff{Rev: "main"}),
		} {
			shown := fmt.Sprintf("%+v", out)
			if strings.Contains(shown, "secret") || strings.Contains(shown, "hidden") || strings.Contains(shown, fmt.Sprintf("%v", secret)) {
				t.Errorf("%s shows the fork: %s", name, shown)
			}
		}
		for name, err := range map[string]error{
			"full id": func() error {
				_, err := x.r.Diff(ctx, x.ana, Diff{Repo: "ana/app", Rev: secret.String()})
				return err
			}(),
			"short id": func() error {
				_, err := x.r.History(ctx, x.ana, History{Repo: "ana/app", Rev: secret.String()[:16]})
				return err
			}(),
			"base": func() error {
				_, err := x.r.Diff(ctx, x.ana, Diff{Repo: "ana/app", Rev: "main", Base: secret.String()})
				return err
			}(),
			"ancestry": func() error {
				_, err := x.r.Ancestry(ctx, x.ana, Ancestry{Repo: "ana/app", A: "main", B: secret.String()})
				return err
			}(),
			"cursor of the fork": func() error {
				_, err := x.r.History(ctx, x.ana, History{Repo: "ana/app", Limit: 1, Cursor: page.Cursor})
				return err
			}(),
		} {
			if !errors.Is(err, access.ErrNotFound) && !(name == "cursor of the fork" && errors.Is(err, format.ErrInvalid)) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
}

func TestHostile(t *testing.T) {
	eachFixture(t, func(t *testing.T, x *fixture) {
		r := rand.New(rand.NewPCG(1, 2))
		letters := func() string {
			b := make([]byte, maxCompared)
			for i := range b {
				b[i] = '\n'
				if i%2 == 0 {
					b[i] = byte('a' + r.IntN(4))
				}
			}
			return string(b)
		}
		first := x.commit(x.repo, "one\n", map[string]file{"f": text(letters()), "line": text(strings.Repeat("a", searched-1) + "\n")})
		second := x.commit(x.repo, "two\n", map[string]file{"f": text(letters())}, first)
		start := time.Now()
		x.diff(x.ana, Diff{Rev: second.String(), Stat: true})
		if took := time.Since(start); took > slow*time.Second {
			t.Errorf("a diff of one-letter lines took %v", took)
		}
		start = time.Now()
		x.search(x.ana, Search{Rev: first.String(), Pattern: "[ab]*a[ab]{20}c", Glob: "line"})
		if took := time.Since(start); took > slow*4*time.Second {
			t.Errorf("a pattern on one line of 4 MiB took %v", took)
		}
	})
}

// GET …/archive/<rev>.tar.
func TestArchive(t *testing.T) {
	eachFixture(t, func(t *testing.T, x *fixture) {
		long := strings.Repeat("n", 150)
		tip := x.commit(x.repo, "one\n", map[string]file{
			"b.txt": text("bee\n"), "a/x": {data: "#!/bin/sh\n", mode: format.ModeExecutable}, "a.txt": text("ay\n"),
			"link": {data: "a.txt", mode: format.ModeLink}, "sub": {data: strings.Repeat("s", 20), mode: format.ModeSubmodule},
			"caf\xe9": text("c\n"), long: text("long\n"),
		})
		x.branch(x.repo, "refs/heads/main", tip)
		a, err := x.r.Archive(ctx, x.ana, "ana/app", "main", false)
		must(t, err)
		if a.ChangesetID != tip || a.ETag != "tar1-"+tip.String()+"-0" {
			t.Errorf("%s %s", a.ChangesetID, a.ETag)
		}
		var out bytes.Buffer
		must(t, a.Write(ctx, &out))
		var got []string
		in := tar.NewReader(&out)
		for {
			h, err := in.Next()
			if err == io.EOF {
				break
			}
			must(t, err)
			data, err := io.ReadAll(in)
			must(t, err)
			got = append(got, fmt.Sprintf("%s %o %c %q %q %d", h.Name, h.Mode, h.Typeflag, h.Linkname, data, h.ModTime.Unix()))
		}
		want := []string{
			`a.txt 644 0 "" "ay\n" 1700000000`, `a/x 755 0 "" "#!/bin/sh\n" 1700000000`, `b.txt 644 0 "" "bee\n" 1700000000`,
			"caf\xe9" + ` 644 0 "" "c\n" 1700000000`, `link 777 2 "a.txt" "" 1700000000`, long + ` 644 0 "" "long\n" 1700000000`,
			`sub/ 755 5 "" "" 1700000000`,
		}
		if !slices.Equal(got, want) {
			t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		// A content that cannot be read breaks the tar: it has no end.
		names, err := filepath.Glob(filepath.Join(x.dir, "*", "*", "*", "*"))
		must(t, err)
		if len(names) == 0 {
			t.Fatal("no content files")
		}
		for _, n := range names {
			must(t, os.Remove(n))
		}
		out.Reset()
		if err := a.Write(ctx, &out); err == nil {
			t.Error("no error without the files")
		}
		if _, err := tar.NewReader(&out).Next(); err == nil {
			t.Error("the broken tar can be read")
		}
	})
}

// Changesets that are stored after the load join the graph; a graph above the
// limit is dropped.
func TestGraph(t *testing.T) {
	eachFixture(t, func(t *testing.T, x *fixture) {
		line := x.line(3)
		if got := len(x.history(x.ana, History{}).Items); got != 3 {
			t.Fatalf("%d items", got)
		}
		tip := line[2]
		for i := range graphBatch + 5 {
			tip = x.commit(x.repo, fmt.Sprintf("after %d\n", i), nil, tip)
		}
		x.branch(x.repo, "refs/heads/main", tip)
		a, err := x.r.Ancestry(ctx, x.ana, Ancestry{Repo: "ana/app", A: line[0].String(), B: "main"})
		must(t, err)
		if a.Relation != "a_in_b" || a.OnlyB != graphBatch+7 {
			t.Errorf("%+v", a)
		}
		defer func() { graphLimit = 512 << 20 }()
		graphLimit = 1
		other := x.newRepo("ana/other")
		x.branch(other, "refs/heads/main", x.commit(other, "o\n", map[string]file{"o": text("o\n")}))
		x.history(x.ana, History{Repo: "ana/other"})
		if len(x.r.graphs.pools) != 1 || x.r.graphs.pools[other.Pool] == nil {
			t.Errorf("%d graphs", len(x.r.graphs.pools))
		}
		if got := len(x.history(x.ana, History{Limit: 1}).Items); got != 1 {
			t.Errorf("after the drop: %d", got)
		}
	})
}
