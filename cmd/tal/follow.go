package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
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
	showHook(started)
	return c.waitFollow(ctx, repo, asJSON, firstRun)
}

// showHook prints the address of the hook: it is shown only this once.
func showHook(s store.FollowStarted) {
	if s.HookURL != "" {
		fmt.Fprintln(os.Stderr, "enter this address on the forge as a webhook for pushes:", read.Show(s.HookURL))
	}
}

// firstRun says whether the first run of a follow or a mirror has ended.
func firstRun(f store.Follow) bool { return f.LastOKAt != nil || f.State != "running" }

// waitFollow asks for the row until done, and reports it. Ctrl-C ends only the
// wait.
func (c *client) waitFollow(ctx context.Context, repo string, asJSON bool, done func(store.Follow) bool) error {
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
		if !done(f) {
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
		var p struct {
			Reason, Text string
			Switch       *struct{ Reason, Text string }
		}
		if f.Problem != nil {
			if err := json.Unmarshal(f.Problem, &p); err != nil {
				return err
			}
		}
		switch {
		case p.Switch != nil:
			return fmt.Errorf("the switch gave up: %s: %s", read.Show(p.Switch.Reason), read.Show(p.Switch.Text))
		case f.State != "running":
			return fmt.Errorf("the follow is %s: %s: %s", read.Show(f.State), read.Show(p.Reason), read.Show(p.Text))
		}
		if !asJSON {
			word := "follows"
			if f.Direction == "out" {
				word = "is mirrored to"
			}
			fmt.Println(read.Show(repo), word, read.Show(f.URL))
		}
		return nil
	}
}

// followCommand is the tal follow commands: one for each operation of a follow.
func followCommand(ctx context.Context, name string, args []string) error {
	f := newCommand(name)
	asJSON := f.Bool("json", false, "")
	var overwrite []store.Overwrite
	want := 1
	switch name {
	case "follow start":
		want = 3
	case "follow switch":
		want = 2
	case "follow run":
		f.Func("overwrite", "", func(v string) error {
			ref, found, ok := strings.Cut(v, "=")
			if !ok {
				return errors.New("--overwrite <ref>=<found>")
			}
			overwrite = append(overwrite, store.Overwrite{Ref: ref, Found: found})
			return nil
		})
	}
	if err := f.parse(args, want, want); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	repo := f.arg(0)
	switch name {
	case "follow start":
		var started store.FollowStarted
		_, err := c.call(ctx, "follow_start", store.FollowStartInput{Repo: repo, Direction: f.arg(1), URL: f.arg(2),
			Credential: credential(ctx, f.arg(2))}, &started)
		if err != nil {
			return err
		}
		showHook(started)
		return c.waitFollow(ctx, repo, *asJSON, firstRun)
	case "follow switch":
		var row store.Follow
		if _, err := c.call(ctx, "follow_get", store.FollowInput{Repo: repo}, &row); err != nil {
			return err
		}
		var started store.FollowStarted
		_, err := c.call(ctx, "follow_switch", store.FollowSwitchInput{Repo: repo, Direction: f.arg(1),
			Credential: credential(ctx, row.URL)}, &started)
		if err != nil {
			return err
		}
		showHook(started)
		return c.waitFollow(ctx, repo, *asJSON, func(f store.Follow) bool { return f.State != "switching" })
	}
	var row store.Follow
	var body []byte
	switch name {
	case "follow get":
		body, err = c.call(ctx, "follow_get", store.FollowInput{Repo: repo}, &row)
	case "follow run":
		body, err = c.call(ctx, "follow_run", store.FollowRunInput{Repo: repo, Overwrite: overwrite}, &row)
	case "follow stop":
		body, err = c.call(ctx, "follow_stop", store.FollowInput{Repo: repo}, &struct{}{})
	default:
		return fmt.Errorf("%w: follow start|get|run|switch|stop", errUsage)
	}
	if err != nil {
		return err
	}
	switch {
	case *asJSON:
		_, err = os.Stdout.Write(body)
		return err
	case name == "follow get":
		fmt.Println(read.Show(row.Direction), read.Show(row.URL), read.Show(row.State))
		if row.Problem != nil {
			fmt.Println("problem:", read.Show(string(row.Problem)))
		}
	case name == "follow run":
		fmt.Println("asked")
	default:
		fmt.Println("stopped")
	}
	return nil
}
