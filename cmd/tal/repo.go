package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// send makes one call of a command that changes something.
func send(ctx context.Context, op string, in, out any) error {
	c, err := newClient()
	if err != nil {
		return err
	}
	_, err = c.call(ctx, op, in, out)
	return err
}

func repoFork(ctx context.Context, args []string) error {
	f := newCommand("repo fork")
	if err := f.parse(args, 2, 2); err != nil {
		return err
	}
	return repoShown(ctx, "repo_fork", store.RepoForkInput{Repo: f.arg(0), To: f.arg(1)})
}

func repoRename(ctx context.Context, args []string) error {
	f := newCommand("repo rename")
	if err := f.parse(args, 2, 2); err != nil {
		return err
	}
	var out store.Repository
	if err := send(ctx, "repo_rename", store.RepoRenameInput{Repo: f.arg(0), To: f.arg(1)}, &out); err != nil {
		return err
	}
	_, err := fmt.Printf("%s\nThe old name %s works no more, for git remotes also.\n", out.Repo, out.RenamedFrom)
	return err
}

func repoSet(ctx context.Context, args []string) error {
	f := newCommand("repo set")
	branch := f.String("default-branch", "", "")
	archive := f.Bool("archive", false, "")
	unarchive := f.Bool("unarchive", false, "")
	unfork := f.Bool("unfork", false, "")
	public, private := f.Bool("public", false, ""), f.Bool("private", false, "")
	confirm := f.String("confirm-forks", "", "")
	if err := f.parse(args, 1, 1); err != nil {
		return err
	}
	if *archive && *unarchive {
		return fmt.Errorf("%w: --archive or --unarchive", errUsage)
	}
	if *public && *private {
		return fmt.Errorf("%w: --public or --private", errUsage)
	}
	in := store.RepoSetInput{Repo: f.arg(0)}
	switch {
	case *public:
		in.Visibility = new("public")
	case *private:
		in.Visibility = new("private")
	}
	if *confirm != "" {
		in.ConfirmForks = strings.Split(*confirm, ",")
	}
	if *branch != "" {
		in.DefaultBranch = branch
	}
	if *archive || *unarchive {
		in.Archived = archive
	}
	if *unfork {
		in.ForkedFrom = json.RawMessage("null")
	}
	return repoShown(ctx, "repo_set", in)
}

// repoShown prints the repository that a change answers with.
func repoShown(ctx context.Context, op string, in any) error {
	var out store.Repository
	if err := send(ctx, op, in, &out); err != nil {
		return err
	}
	fmt.Printf("%s %s %s %s\n", out.Repo, out.Visibility, out.Mode, out.DefaultBranch)
	if out.Splitting {
		fmt.Println("its objects are being moved to a pool of its own; a repository that becomes public is public after that")
	}
	return nil
}

func repoDelete(ctx context.Context, args []string) error {
	f := newCommand("repo delete")
	if err := f.parse(args, 1, 1); err != nil {
		return err
	}
	var out store.RepoDeleteOutput
	if err := send(ctx, "repo_delete", store.RepoGetInput{Repo: f.arg(0)}, &out); err != nil {
		return err
	}
	_, err := fmt.Printf("Deleted. tal repo restore brings it back until %s.\n",
		time.UnixMicro(out.PurgeAt).UTC().Format("2006-01-02 15:04 UTC"))
	return err
}

func repoRestore(ctx context.Context, args []string) error {
	f := newCommand("repo restore")
	if err := f.parse(args, 1, 1); err != nil {
		return err
	}
	return repoShown(ctx, "repo_restore", store.RepoGetInput{Repo: f.arg(0)})
}

func memberSet(ctx context.Context, args []string) error {
	f := newCommand("member set")
	remove := f.Bool("remove", false, "")
	if err := f.parse(args, 2, 2); err != nil {
		return err
	}
	var out access.MemberSetOutput
	if err := send(ctx, "member_set", access.MemberSetInput{Group: f.arg(0), Principal: f.arg(1), Remove: *remove}, &out); err != nil {
		return err
	}
	// What the removed person made goes on without them.
	for _, t := range out.Left {
		fmt.Printf("still live: token %s of %s\n", t.ID, t.Account)
	}
	for _, t := range out.Trusts {
		fmt.Printf("still live: trust of %s in %s %s\n", t.Service, t.Issuer, t.Claims)
	}
	return nil
}
