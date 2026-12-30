package api

import (
	"context"
	"fmt"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/merge"
	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// The operations of step 2. The tool texts are those of reading.md.

// historyTools follow changeset_create in the table.
func historyTools() []*operation {
	return []*operation{
		op("search", func(in read.Search) (string, []string) { return in.Repo, []string{in.Rev} },
			func(ctx context.Context, a *api, c *access.Caller, in read.Search) (read.SearchOutput, error) {
				return a.read.Search(ctx, c, in)
			}).read().tool("Search file contents at a revision (grep). Results are in path order; a cursor means there is more to scan."),
		op("history", func(in read.History) (string, []string) { return in.Repo, []string{in.Rev, in.Base} },
			func(ctx context.Context, a *api, c *access.Caller, in read.History) (read.HistoryOutput, error) {
				return a.read.History(ctx, c, in)
			}).read().tool("List changesets, newest first, that a revision contains, or only those that changed a path (log). " +
			`The account after "by" is verified; the author name after it is a claim.`),
		op("diff", func(in read.Diff) (string, []string) { return in.Repo, []string{in.Rev, in.Base} },
			func(ctx context.Context, a *api, c *access.Caller, in read.Diff) (read.DiffOutput, error) {
				return a.read.Diff(ctx, c, in)
			}).read().tool("Show what a changeset changed, or the difference between two revisions, as a patch."),
		op("blame", func(in read.Blame) (string, []string) { return in.Repo, []string{in.Rev} },
			func(ctx context.Context, a *api, c *access.Caller, in read.Blame) (read.BlameOutput, error) {
				return a.read.Blame(ctx, c, in)
			}).read().tool("Show which changeset last changed each line of a file."),
		op("land", func(in merge.Land) (string, []string) { return in.Repo, []string{in.Source} },
			func(ctx context.Context, a *api, c *access.Caller, in merge.Land) (merge.LandOutput, error) {
				return a.Writes.Land(ctx, c, in)
			}).tool("Put a changeset, and the unlanded ones below it, on a branch. Rebases if the branch has moved. " +
			"Reports conflicts and missing checks.").needs("land"),
		op("changeset_combine", func(in merge.Combine) (string, []string) {
			revs := []string{in.Source, in.Since, in.Onto}
			for _, r := range in.Resolve {
				if r.From != nil {
					revs = append(revs, r.From.Rev)
				}
			}
			return in.Repo, revs
		}, func(ctx context.Context, a *api, c *access.Caller, in merge.Combine) (merge.CombineOutput, error) {
			return a.merge.Combine(ctx, c, in)
		}).tool("Rebase, cherry-pick, squash, merge or revert as a draft, and resolve conflicts.").needs("write"),
		op("ref_list", func(in store.RefListInput) (string, []string) { return in.Repo, []string{in.Contains} },
			func(ctx context.Context, a *api, c *access.Caller, in store.RefListInput) (refList, error) {
				out, err := a.Store.RefList(ctx, c, in)
				return refList(out), err
			}).read().tool("List branches and tags."),
		op("ref_set", func(in merge.RefSet) (string, []string) {
			var revs []string
			if in.To != nil {
				revs = []string{*in.To}
			}
			return in.Repo, revs
		}, func(ctx context.Context, a *api, c *access.Caller, in merge.RefSet) (merge.RefSetOutput, error) {
			return a.Writes.SetRef(ctx, c, in)
		}).tool("Create, move or delete a branch, or create a tag.").needs("land"),
	}
}

// historyCalls are the operations of step 2 that are no tools.
func historyCalls() []*operation {
	return []*operation{
		op("lfs_missing", func(in store.LFSMissingInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.LFSMissingInput) (store.LFSMissingOutput, error) {
				return a.Store.LFSMissing(ctx, c, in)
			}).read(),
		op("ancestry", func(in read.Ancestry) (string, []string) { return in.Repo, []string{in.A, in.B} },
			func(ctx context.Context, a *api, c *access.Caller, in read.Ancestry) (read.AncestryOutput, error) {
				return a.read.Ancestry(ctx, c, in)
			}).read(),
		op("ref_log", func(in store.RefLogInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.RefLogInput) (refLog, error) {
				rows, next, err := a.Store.RefLog(ctx, c, in)
				return refLog{append([]store.RefLogRow{}, rows...), next}, err
			}).read(),
		op("change_get", func(in store.ChangeGetInput) (string, []string) { return in.Repo, []string{in.ChangesetID} },
			func(ctx context.Context, a *api, c *access.Caller, in store.ChangeGetInput) (store.Change, error) {
				return a.Store.ChangeGet(ctx, c, in)
			}).read(),
		op("change_list", func(in store.ChangeListInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.ChangeListInput) (store.ChangeListOutput, error) {
				return a.Store.ChangeList(ctx, c, in)
			}).read(),
		op("rule_set", func(in store.RuleSetInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.RuleSetInput) (store.RuleSetOutput, error) {
				return a.Store.RuleSet(ctx, c, in)
			}),
		op("rule_list", func(in ruleListInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in ruleListInput) (ruleList, error) {
				rules, err := a.Store.RuleList(ctx, c, in.Repo)
				return ruleList{append([]store.BranchRule{}, rules...)}, err
			}).read(),
		// A wait holds no database connection, but counts for calls_at_once.
		op("events", func(in store.EventsInput) (string, []string) { return in.Repo, nil },
			func(ctx context.Context, a *api, c *access.Caller, in store.EventsInput) (store.EventsOutput, error) {
				if in.WaitS > 0 {
					db.WaitingCalls.Add(1, "events")
					defer db.WaitingCalls.Add(-1, "events")
				}
				return a.Store.Events(ctx, c, in)
			}).read(),
	}
}

type refLog struct {
	Moves  []store.RefLogRow `json:"moves"`
	Cursor string            `json:"cursor,omitempty"`
}

type ruleListInput struct {
	Repo string `json:"repo"`
}

type ruleList struct {
	Rules []store.BranchRule `json:"rules"`
}

type refList store.RefListOutput

// Text is the answer for an agent.
func (o refList) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "== default %s  event %d", read.Show(o.DefaultBranch), o.EventNo)
	if o.Mode != "normal" {
		b.WriteString("  " + o.Mode)
	}
	b.WriteByte('\n')
	for _, r := range o.Refs {
		fmt.Fprintf(&b, "%s  %s  git %s  by %s\n", read.Show(r.Ref), r.ChangesetID.String()[:16], r.GitID, read.Show(r.By))
	}
	switch {
	case o.Cursor != "":
		fmt.Fprintf(&b, "== more: cursor %s\n", o.Cursor)
	case len(o.Refs) == 0:
		b.WriteString("== no refs\n")
	}
	return b.String()
}
