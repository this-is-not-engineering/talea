package api

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// The operations of a removal (removal.md, "Operations"). None is a tool: an
// agent would put the secret into its context.

// unmasked are the operations that give no stored text of the repository.
func unmasked(name string) bool {
	switch name {
	case "removal_create", "removal_list", "git_id_lookup", "repo_get", "whoami":
		return true
	}
	return false
}

// masked is an answer about a repository with an open removal.
type masked struct {
	out  any
	mask *store.Mask
}

func (m masked) MarshalJSON() ([]byte, error) {
	b, err := json.Marshal(m.out)
	return m.mask.JSON(b), err
}

func (m masked) Text() string {
	return string(m.mask.Text([]byte(m.out.(interface{ Text() string }).Text())))
}

// maskedError is e with the texts of open removals masked: a conflict names
// paths. A repository that is hidden as a whole names none.
func maskedError(e *apiError, mask *store.Mask) *apiError {
	out := *e
	out.Message, out.Details = string(mask.Text([]byte(e.Message))), nil
	details := e.Details
	if mask.Hidden != nil {
		details = maps.Clone(details)
		delete(details, "conflicts")
		delete(details, "paths")
	}
	if b, err := json.Marshal(details); err == nil {
		json.Unmarshal(mask.JSON(b), &out.Details)
	}
	return &out
}

func removalCalls() []*operation {
	ref := func(f func(*store.Store, context.Context, *access.Caller, store.RemovalRef) (store.Removal, error)) func(context.Context, *api, *access.Caller, store.RemovalRef) (store.Removal, error) {
		return func(ctx context.Context, a *api, c *access.Caller, in store.RemovalRef) (store.Removal, error) {
			return f(a.Store, ctx, c, in)
		}
	}
	return []*operation{
		op("removal_create", func(in store.RemovalCreateInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.RemovalCreateInput) (store.RemovalCreated, error) {
				return a.Store.RemovalCreate(ctx, c, in)
			}),
		op("removal_get", nil, func(ctx context.Context, a *api, c *access.Caller, in store.RemovalRef) (store.RemovalGetOutput, error) {
			return a.Store.RemovalGet(ctx, c, in)
		}),
		op("removal_list", func(in store.RemovalListInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.RemovalListInput) (store.RemovalListOutput, error) {
				return a.Store.RemovalList(ctx, c, in)
			}),
		op("removal_start", nil, func(ctx context.Context, a *api, c *access.Caller, in store.RemovalStartInput) (store.Removal, error) {
			return a.Store.RemovalStart(ctx, c, in)
		}),
		op("removal_cancel", nil, ref((*store.Store).RemovalCancel)),
		op("git_id_lookup", func(in store.GitIDLookupInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.GitIDLookupInput) (store.GitIDLookupOutput, error) {
				if c == nil {
					return a.Store.GitIDLookup(ctx, c, in) // which refuses it
				}
				var out store.GitIDLookupOutput
				budgets, err := a.mayAskIDs(ctx, state(ctx))
				if err != nil {
					return out, err
				}
				if out, err = a.Store.GitIDLookup(ctx, c, in); err != nil || out.Unknown == 0 {
					return out, err
				}
				return out, a.countUnknown(budgets, out.Unknown)
			}).read(),
	}
}

// cutting gives the context and the writer of a long download of a repository
// that the caller may read: a removal that begins ends it. blocked says that one
// is open already, so no earlier copy of the answer may be confirmed.
func (a *api) cutting(ctx context.Context, w http.ResponseWriter, name string) (_ context.Context, _ http.ResponseWriter, blocked bool, done func(), err error) {
	repo, err := a.Store.OpenRepo(ctx, state(ctx).caller, name, "read")
	if err != nil {
		return ctx, w, false, func() {}, err
	}
	serving, ended := a.Store.Serving(ctx, repo.Access.ID)
	out, stop := store.Cuttable(serving, w)
	blocked, err = a.Store.HasOpenRemoval(ctx, repo.Access.ID, repo.Pool)
	return serving, out, blocked, func() { stop(); ended() }, err
}
