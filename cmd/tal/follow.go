package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// startFollow is tal import --follow (events.md, "Living beside another forge"):
// follow_start in place of import_start, and then the end of the first run.
// Ctrl-C ends only the wait.
func (c *client) startFollow(ctx context.Context, repo, address string, asJSON bool) error {
	var started store.FollowStarted
	_, err := c.call(ctx, "follow_start", store.FollowStartInput{Repo: repo, Direction: "in", URL: address,
		Credential: credential(ctx, address)}, &started)
	if err != nil {
		return err
	}
	// The only time that this address is shown.
	fmt.Fprintln(os.Stderr, "enter this address on the forge as a webhook for pushes:", read.Show(started.HookURL))
	for {
		var f store.Follow
		var body []byte
		err := again(ctx, func() (err error) {
			body, err = c.call(ctx, "follow_get", store.FollowInput{Repo: repo}, &f)
			return err
		})
		if ctx.Err() != nil {
			return errors.New("the follow goes on")
		}
		if err != nil {
			return err
		}
		if f.LastOKAt == nil && f.State == "running" {
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		if asJSON {
			if _, err := os.Stdout.Write(body); err != nil {
				return err
			}
		}
		if f.State != "running" {
			var p struct{ Reason, Text string }
			if err := json.Unmarshal(f.Problem, &p); err != nil {
				return err
			}
			return fmt.Errorf("the follow is %s: %s: %s", read.Show(f.State), read.Show(p.Reason), read.Show(p.Text))
		}
		if !asJSON {
			fmt.Println(read.Show(repo), "follows", read.Show(f.URL))
		}
		return nil
	}
}
