package main

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/merge"
	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// The commands of step 2. Text from others goes through read.Show.

// logCommand lists changesets, newest first, to the end or to -n.
func logCommand(ctx context.Context, args []string) error {
	f := newCommand("log")
	path, base := f.String("path", "", ""), f.String("base", "", "")
	first, most, asJSON := f.Bool("first-parent", false, ""), f.Int("n", 0, ""), f.Bool("json", false, "")
	if err := f.parse(args, 1, 2); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	in := read.History{Repo: f.arg(0), Rev: f.arg(1), Path: *path, Base: *base, FirstParent: *first}
	for shown := 0; ; {
		if *most > 0 {
			in.Limit = min(*most-shown, 1000)
		}
		var out read.HistoryOutput
		body, err := c.call(ctx, "history", in, &out)
		if err != nil {
			return err
		}
		if *asJSON {
			os.Stdout.Write(body) // one line for each page
		}
		for _, i := range out.Items {
			by := i.By
			if by == "" {
				by = "-"
			}
			if !*asJSON {
				fmt.Printf("%.16s  %s  %s  %s\n", i.ChangesetID, time.UnixMicro(i.CommittedAt).UTC().Format(time.DateOnly),
					read.Show(by), read.Show(i.Subject))
			}
		}
		shown += len(out.Items)
		if r := out.RenamedFrom; r != nil && !*asJSON {
			fmt.Printf("renamed from %s\n", read.Show(r.Path))
		}
		if out.Cursor == "" || (*most > 0 && shown >= *most) {
			return nil
		}
		in.Cursor = out.Cursor
	}
}

// diffCommand prints what a revision changed as a patch.
func diffCommand(ctx context.Context, args []string) error {
	f := newCommand("diff")
	base, glob := f.String("base", "", ""), f.String("glob", "", "")
	mergeBase, stat, asJSON := f.Bool("merge-base", false, ""), f.Bool("stat", false, ""), f.Bool("json", false, "")
	if err := f.parse(args, 2, 2); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	in := read.Diff{Repo: f.arg(0), Rev: f.arg(1), Base: *base, Glob: *glob, MergeBase: *mergeBase, Stat: *stat}
	for {
		var out read.DiffOutput
		body, err := c.call(ctx, "diff", in, &out)
		if err != nil {
			return err
		}
		if *asJSON {
			os.Stdout.Write(body)
		} else {
			printDiff(out, *stat)
		}
		if out.Cursor == "" {
			return nil
		}
		in.Cursor = out.Cursor
	}
}

func printDiff(out read.DiffOutput, stat bool) {
	for _, d := range out.Files {
		name, old := read.Show(d.Path), read.Show(d.Path)
		if d.OldPath != "" {
			old = read.Show(d.OldPath)
		}
		if stat {
			fmt.Printf("%-8s +%d -%d  %s\n", d.Status, d.Added, d.Removed, name)
			continue
		}
		fmt.Printf("diff %s %s\n", d.Status, name)
		from, to := "a/"+old, "b/"+name
		switch d.Status {
		case "added":
			from = "/dev/null"
		case "deleted":
			to = "/dev/null"
		}
		if d.Old != nil && d.New != nil && d.Old.Mode != d.New.Mode {
			fmt.Printf("mode %s to %s\n", d.Old.Mode, d.New.Mode)
		}
		if d.Omitted != "" {
			fmt.Printf("not shown: %s\n", d.Omitted)
			continue
		}
		if len(d.Hunks) == 0 {
			continue
		}
		fmt.Printf("--- %s\n+++ %s\n", from, to)
		for _, h := range d.Hunks {
			fmt.Printf("@@ -%d,%d +%d,%d @@\n", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
			for line := range strings.Lines(h.Text) {
				fmt.Println(read.Show(strings.TrimSuffix(line, "\n")))
			}
		}
	}
}

// landCommand puts a changeset on a branch.
func landCommand(ctx context.Context, args []string) error {
	f := newCommand("land")
	to, how, message := f.String("to", "", ""), f.String("how", "", ""), f.String("m", "", "")
	source := f.String("source-repo", "", "")
	dry, asJSON := f.Bool("dry-run", false, ""), f.Bool("json", false, "")
	if err := f.parse(args, 2, 2); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	in := merge.Land{Repo: f.arg(0), Ref: *to, How: *how, Message: *message, DryRun: *dry, SourceRepo: *source}
	if in.Source, err = c.changeset(ctx, "the source", cmp.Or(*source, in.Repo), f.arg(1)); err != nil {
		return err
	}
	if in.Ref == "" {
		var repo store.Repository
		if _, err := c.call(ctx, "repo_get", store.RepoGetInput{Repo: in.Repo}, &repo); err != nil {
			return err
		}
		in.Ref = repo.DefaultBranch
	}
	// land is safe to call again: what has landed does not land twice.
	var out merge.LandOutput
	var body []byte
	err = again(ctx, func() (err error) {
		body, err = c.call(ctx, "land", in, &out)
		return err
	})
	if err != nil {
		return err
	}
	if *asJSON {
		_, err = os.Stdout.Write(body)
		return err
	}
	name, id := read.Show(strings.TrimPrefix(out.Ref, "refs/heads/")), "new changesets"
	if out.New.String() != strings.Repeat("0", 64) {
		id = out.New.String()
	}
	switch {
	case out.Already:
		fmt.Printf("already on %s, nothing moved\n%s\n", name, id)
	case *dry:
		fmt.Printf("dry run: %s would move, nothing was written\n%s\n", name, id)
	default:
		fmt.Printf("landed on %s, git %s\n%s\n", name, out.NewGitID, id)
	}
	if out.CopyBehind {
		fmt.Fprintln(os.Stderr, "the git copy is behind: a fetch may not see this yet")
	}
	return nil
}
