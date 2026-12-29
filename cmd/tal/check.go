package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// checkList prints the checks of a revision. With --wait it returns when none
// is open any more (checks.md).
func checkList(ctx context.Context, args []string) error {
	f := newCommand("check list")
	ref := f.String("ref", "", "")
	wait, asJSON := f.Bool("wait", false, ""), f.Bool("json", false, "")
	if err := f.parse(args, 2, 2); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	in := store.CheckListInput{Repo: f.arg(0), Rev: f.arg(1), Ref: *ref}
	if *wait {
		in.WaitS = 25
	}
	var out store.CheckListOutput
	var body []byte
	for {
		out = store.CheckListOutput{}
		if err := again(ctx, func() (err error) {
			body, err = c.call(ctx, "check_list", in, &out)
			return err
		}); err != nil {
			return err
		}
		if !*wait || !slices.ContainsFunc(out.Checks, func(c store.Check) bool { return c.State == "requested" || c.State == "running" }) {
			break
		}
		in.Rev = out.ChangesetID.String() // a branch may move while we wait
	}
	if *asJSON {
		_, err = os.Stdout.Write(body)
		return err
	}
	fmt.Println(out.ChangesetID)
	if len(out.Missing) > 0 {
		fmt.Printf("missing for %s: %s\n", read.Show(*ref), strings.Join(out.Missing, ", "))
	}
	for _, check := range out.Checks {
		by := ""
		if check.By != nil {
			by = read.Show(check.By.Name)
		}
		fmt.Printf("%s\t%s\t%s\n", check.Name, check.State, by)
		if check.State != "fail" || check.Output == "" {
			continue
		}
		// The log is what a program wrote: nothing in it reaches the terminal raw.
		for line := range strings.SplitSeq(strings.TrimRight(check.Output, "\n"), "\n") {
			fmt.Println("  " + read.Show(strings.TrimSuffix(line, "\r")))
		}
	}
	return nil
}

// checkSet asks for a check or reports one.
func checkSet(ctx context.Context, args []string) error {
	f := newCommand("check set")
	output, source := f.String("output", "", ""), f.String("source-repo", "", "")
	if err := f.parse(args, 4, 4); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	in := store.CheckSetInput{Repo: f.arg(0), ChangesetID: f.arg(1), Name: f.arg(2), State: f.arg(3), SourceRepo: *source}
	if *output != "" {
		var log []byte
		if *output == "-" {
			log, err = io.ReadAll(os.Stdin)
		} else {
			log, err = os.ReadFile(*output)
		}
		if err != nil {
			return err
		}
		// The server keeps the end; a long log need not all travel.
		in.Output = strings.ToValidUTF8(string(log[max(0, len(log)-64<<10):]), "\uFFFD")
	}
	var out store.CheckSetOutput
	if err := again(ctx, func() error {
		_, err := c.call(ctx, "check_set", in, &out)
		return err
	}); err != nil {
		return err
	}
	fmt.Printf("%s: %s\n", out.Name, out.State)
	return nil
}
