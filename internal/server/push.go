package server

// What a push needs from packages above gitcopy (git-side.md, "refs/for/<branch>").

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/merge"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// landPushed is land for refs/for/<branch>, with its refusals in the words that
// git shows behind the ref.
func landPushed(m *merge.Merger) gitcopy.LandFunc {
	return func(ctx context.Context, c *access.Caller, repo, ref string, source format.ID) (gitcopy.Landed, error) {
		in := merge.Land{Repo: repo, Ref: ref, Source: source.String()}
		out, err := m.Land(ctx, c, in)
		// What a rebase cannot replay, and cannot leave as it is, is merged
		// (git-side.md, "refs/for/<branch>").
		var no *merge.Error
		if errors.As(err, &no) && no.Details["reason"] == "chain_has_merge" {
			in.How = string(merge.Merge)
			out, err = m.Land(ctx, c, in)
		}
		if err != nil {
			return gitcopy.Landed{}, landRefusal(err, strings.TrimPrefix(ref, "refs/heads/"))
		}
		out.Cleanup()
		// A push that landed before answers as it did then. If the head is not
		// the pushed commit but contains it, that was a merge.
		merged := in.How == string(merge.Merge) || out.Keeps()
		return gitcopy.Landed{Head: out.NewGitID, Merged: merged, CopyBehind: out.CopyBehind}, nil
	}
}

func landRefusal(err error, branch string) error {
	var no *merge.Error
	if !errors.As(err, &no) {
		return err
	}
	line := no.Message
	switch {
	case no.Details["conflicts"] != nil:
		if list, ok := no.Details["conflicts"].([]merge.PathConflict); ok && len(list) > 0 {
			line = fmt.Sprintf("conflict: %s changed on %s too; run git pull --rebase", list[0].Path, branch)
		}
	case errors.Is(err, store.ErrChecksMissing):
		return &gitcopy.Refused{Line: "checks_missing", More: no.GitLines}
	case errors.Is(err, access.ErrDenied) && no.Details["path"] != nil:
		if groups, ok := no.Details["groups"].([]string); ok {
			line = fmt.Sprintf("denied: %v on %s needs one of: %s", no.Details["path"], branch, strings.Join(groups, ", "))
		}
	case errors.Is(err, access.ErrDenied) && no.Details["right"] != nil:
		line = "denied: you have no right to land on " + branch
	case errors.Is(err, access.ErrNotFound) && no.Details["field"] == "ref":
		line = "there is no branch " + branch + ": refs/for cannot create one"
	}
	return &gitcopy.Refused{Line: line}
}
