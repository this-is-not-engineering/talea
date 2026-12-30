package client_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/this-is-not-engineering/talea/client"
)

// A repository gets its first commit, without a clone and without git.
func Example() {
	ctx := context.Background()
	// The URL and a token of your server.
	c, err := client.New(exampleServer, exampleToken)
	if err != nil {
		log.Fatal(err)
	}
	const repo = "ana/hello"
	if _, err := c.RepoCreate(ctx, client.RepoCreateInput{Repo: repo}); err != nil {
		log.Fatal(err)
	}
	// A changeset is a draft: no branch has it yet. Root: the first one.
	text := "# Hello\n"
	draft, err := c.ChangesetCreate(ctx, client.ChangesetCreateInput{Repo: repo, Message: "Add the README", Root: true,
		Changes: []client.FileChange{{Path: "README.md", Text: &text}}})
	if err != nil {
		log.Fatal(err)
	}
	landed, err := c.Land(ctx, client.LandInput{Repo: repo, Ref: "main", Source: draft.ChangesetID})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("landed on", landed.Ref)
	read, err := c.FileRead(ctx, client.FileReadInput{Repo: repo, Files: []client.FileReq{{Path: "README.md"}}})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(strings.TrimSpace(read.Files[0].Text))

	_, err = c.RepoGet(ctx, client.RepoGetInput{Repo: "ana/nothing"})
	var refused *client.Error
	if errors.As(err, &refused) {
		fmt.Println("refused:", refused.Code)
	}
	// Output:
	// landed on refs/heads/main
	// # Hello
	// refused: not_found
}
