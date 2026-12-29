package api

// The operations of a follow (events.md, "Branch, tag and repository
// operations"). The runs are jobs of the server (gitcopy.Importer).

import (
	"context"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/store"
)

func followCalls() []*operation {
	at := func(in store.FollowInput) (string, []string) { return in.Repo, nil }
	return []*operation{
		op("follow_start", func(in store.FollowStartInput) (string, []string) { return in.Repo, nil }, followStart),
		op("follow_get", at, func(ctx context.Context, a *api, c *access.Caller, in store.FollowInput) (store.Follow, error) {
			return a.Store.FollowGet(ctx, c, in)
		}), // not read(): an anonymous caller has no right repo_admin
		op("follow_run", func(in store.FollowRunInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.FollowRunInput) (store.Follow, error) {
				return a.Store.FollowRun(ctx, c, in)
			}),
		op("follow_switch", func(in store.FollowSwitchInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.FollowSwitchInput) (store.FollowStarted, error) {
				follow, token, err := a.Store.FollowSwitch(ctx, c, in, a.CredentialKey)
				if err != nil {
					return store.FollowStarted{}, err
				}
				return a.started(follow, token), nil
			}),
		op("follow_stop", at, func(ctx context.Context, a *api, c *access.Caller, in store.FollowInput) (struct{}, error) {
			return struct{}{}, a.Store.FollowStop(ctx, c, in)
		}),
	}
}

// followStart asks the source once, here, so that a wrong address or credential
// shows at once (events.md, "The first question").
func followStart(ctx context.Context, a *api, c *access.Caller, in store.FollowStartInput) (store.FollowStarted, error) {
	var none store.FollowStarted
	if err := a.Store.FollowCheckStart(ctx, c, in); err != nil {
		return none, err
	}
	if a.Probe == nil {
		return none, coded("unavailable", "this server runs no follows", nil)
	}
	address, err := a.Probe(ctx, c, in.URL, in.Credential)
	if err != nil {
		return none, err
	}
	in.URL = address
	follow, token, err := a.Store.FollowStart(ctx, c, in, a.CredentialKey)
	if err != nil {
		return none, err
	}
	return a.started(follow, token), nil
}

// started adds the address of the hook, which only the direction in has.
func (a *api) started(f store.Follow, token string) store.FollowStarted {
	out := store.FollowStarted{Follow: f}
	if token != "" {
		out.HookURL = a.PublicURL + "/hooks/follow/" + token
	}
	return out
}
