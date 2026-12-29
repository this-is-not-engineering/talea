package merge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// The operation changeset_combine (merging.md, "Operations").

// Combine is the input of changeset_combine.
type Combine struct {
	Repo       string    `json:"repo"`
	How        string    `json:"how" jsonschema:"rebase, pick, squash, merge or revert"`
	Source     string    `json:"source"`
	SourceRepo string    `json:"source_repo,omitempty"`
	Since      string    `json:"since,omitempty" jsonschema:"take only what is above this changeset"`
	Onto       string    `json:"onto" jsonschema:"branch or changeset id"`
	Message    string    `json:"message,omitempty"`
	Resolve    []Resolve `json:"resolve,omitempty" jsonschema:"answers to the conflicts of an earlier call"`
	Cursor     string    `json:"cursor,omitempty"`
}

// CombineOutput is the answer of changeset_combine.
type CombineOutput struct {
	Head        format.ID    `json:"head"`
	Mapping     []store.Pair `json:"mapping"`
	MergedFiles []MergedFile `json:"merged_files"`
	Note        string       `json:"note,omitempty"`

	cleanup func()
}

// Cleanup deletes the files that no row needs. Call it after the answer is sent.
func (o CombineOutput) Cleanup() {
	if o.cleanup != nil {
		o.cleanup()
	}
}

// Text is the answer for an agent.
func (o CombineOutput) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "== head %s\n", o.Head)
	for i, p := range o.Mapping {
		if i == maxShown {
			fmt.Fprintf(&b, "== and %d more\n", len(o.Mapping)-i)
			break
		}
		fmt.Fprintf(&b, "== %s is now %s\n", p.From, p.To)
	}
	if len(o.MergedFiles) > 0 {
		var paths []string
		for _, f := range o.MergedFiles {
			paths = append(paths, string(f.Path))
		}
		fmt.Fprintf(&b, "== contents merged by the server: %s\n", shown(paths))
	}
	if o.Note != "" {
		fmt.Fprintf(&b, "== %s\n", o.Note)
	}
	b.WriteString("== what is new is stored as drafts; no branch moved\n")
	return b.String()
}

// combineTime bounds the computing of one call; land puts all its plans under
// one. A variable only for the tests.
var combineTime = 60 * time.Second

// timed puts ctx under combineTime. Call done when the work is over: it cancels,
// and makes the error of a call that ran out of time "too_large".
func timed(ctx context.Context, err *error) (context.Context, func()) {
	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, combineTime)
	return ctx, func() {
		if *err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && outer.Err() == nil {
			*err = refuse(format.ErrTooLarge, map[string]any{"limit": "time", "max": int(combineTime.Seconds())},
				"the call took too long: combine fewer changesets")
		}
		cancel()
	}
}

// Combine computes what the changesets of source become on onto and stores the
// results as drafts. It moves no branch.
func (m *Merger) Combine(ctx context.Context, c *access.Caller, in Combine) (out CombineOutput, err error) {
	ctx, done := timed(ctx, &err)
	defer done()

	var repo *store.Repo
	o := Options{Caller: c, Key: m.key, Resolve: in.Resolve}
	if err := m.view(ctx, func(tx *sql.Tx) (err error) {
		if repo, err = writable(ctx, tx, c, in.Repo); err != nil {
			return err
		}
		o.Name, o.Email, err = access.Ident(ctx, tx, c.Principal)
		return err
	}); err != nil {
		return out, err
	}
	how := How(in.How)
	switch {
	case how != Rebase && how != Pick && how != Squash && how != Merge && how != Revert:
		return out, badField("how", "how", "how is rebase, pick, squash, merge or revert")
	case in.Message != "" && (how == Rebase || how == Pick):
		return out, badField("message", "message", "rebase and pick keep the message of each changeset")
	case in.Message == "" && how == Squash:
		return out, badField("message", "required", "a squash needs a message")
	case in.Message != "" && format.CheckMessage(in.Message) != nil:
		return out, badField("message", "message", "a message is at most 64 KiB of UTF-8 without NUL")
	case in.Since != "" && (how == Squash || how == Merge):
		return out, badField("since", "since", "squash and merge take all that is above the merge base")
	case in.Source == "":
		return out, badField("source", "required", "source is required")
	case in.Onto == "":
		return out, badField("onto", "required", "onto is required")
	}
	o.Time, o.Message = clock().Unix(), in.Message
	from := repo
	if in.SourceRepo != "" {
		if from, err = m.forkOf(ctx, c, repo, in.SourceRepo); err != nil {
			return out, err
		}
		o.From = from
	}
	source, err := m.store.ResolveParent(ctx, from, in.Source)
	if err != nil {
		return out, revisionError(err, "source", "")
	}
	var since format.ID
	if in.Since != "" {
		at, err := m.store.ResolveParent(ctx, from, in.Since)
		if err != nil {
			return out, revisionError(err, "since", "")
		}
		since = at.ID()
	}
	onto, into, err := m.target(ctx, repo, in.Onto)
	if err != nil {
		return out, revisionError(err, "onto", "")
	}
	o.Into = into

	plan, conflict, err := m.combine(ctx, repo.Access.ID, repo.Pool, how, source.ID(), since, onto, o)
	if err != nil {
		return out, err
	}
	var next Combine
	skip := 0
	if conflict != nil {
		next = nextAfter(in, conflict, plan, onto)
		if in.Cursor != "" && len(in.Resolve) == 0 {
			if skip, err = decodeCursor(in.Cursor, conflict.At, next); err != nil {
				return out, err
			}
		}
	}
	if err := m.spend(ctx, c, plan.charge); err != nil {
		return out, err
	}
	if from != repo {
		if err := m.takenPointers(ctx, repo, from, plan.Head(onto), plan.New); err != nil {
			return out, err
		}
	}
	if from != repo && len(plan.New) > 0 {
		// A merge has source as a parent, so source must be of repo too.
		if err := m.store.BringFork(ctx, c, repo.Pool, repo.Access.ID, from.Access.ID, source.ID(), how == Merge); err != nil {
			return out, err
		}
	}
	cleanup, err := m.storePlan(ctx, c, repo, how, onto, plan, c.Via, func(tx *sql.Tx) error {
		_, err := writable(ctx, tx, c, repo.Access.ID.String())
		return err
	})
	if err != nil {
		return out, err
	}
	if conflict != nil {
		cleanup()
		return out, conflictError(conflict, plan.Mapping, next, c.Via, skip)
	}
	out.Head, out.cleanup, out.Note = plan.Head(onto), cleanup, plan.Note
	out.Mapping = append([]store.Pair{}, plan.Mapping...)
	out.MergedFiles = append([]MergedFile{}, plan.Merged...)
	return out, nil
}

// forkOf opens the repository that source_repo names, for reading. It must
// share the pool of repo: a fork of it, or what it is a fork of.
func (m *Merger) forkOf(ctx context.Context, c *access.Caller, repo *store.Repo, name string) (*store.Repo, error) {
	from, err := m.store.OpenRepo(ctx, c, name, "read")
	if errors.Is(err, access.ErrNotFound) {
		return nil, refuse(access.ErrNotFound, map[string]any{"field": "source_repo"}, "there is no repository %s", name)
	}
	if err != nil {
		return nil, err
	}
	if from.Pool != repo.Pool {
		return nil, badField("source_repo", "source_repo", "source_repo is a fork of the repository, or its source")
	}
	if from.Access.ID == repo.Access.ID {
		return repo, nil
	}
	return from, nil
}

// nextAfter is the call that starts exactly at the conflict: on the head of what
// is done, and without the changesets below it. It names onto by its id, so
// that it gives the same hunks with the same numbers.
func nextAfter(next Combine, conflict *Conflict, plan *Plan, onto format.ID) Combine {
	next.Onto = plan.Head(onto).String()
	next.Since, next.Resolve, next.Cursor = "", nil, ""
	if conflict.since != (format.ID{}) {
		next.Since = conflict.since.String()
	}
	return next
}

// target resolves onto once: a changeset id, or a branch, whose name without
// "refs/" means refs/heads/. into is that name; "" for an id.
func (m *Merger) target(ctx context.Context, repo *store.Repo, onto string) (id format.ID, into string, err error) {
	if b, err := hex.DecodeString(onto); err == nil && len(b) == len(id) {
		at, err := m.store.ResolveParent(ctx, repo, onto)
		if err != nil {
			return id, "", err
		}
		return at.ID(), "", nil
	}
	into = onto
	if !strings.HasPrefix(into, "refs/") {
		into = "refs/heads/" + into
	}
	at, err := m.store.ResolveWrite(ctx, repo, into)
	if err != nil {
		return id, "", err
	}
	return at.ID(), into, nil
}

// storePlan stores the changesets of a plan as drafts, in order, each with its
// rows of rewrites. via goes to origins, and check runs in each transaction.
// Call cleanup after the answer is sent.
func (m *Merger) storePlan(ctx context.Context, c *access.Caller, repo *store.Repo, how How, onto format.ID,
	p *Plan, via string, check func(*sql.Tx) error) (cleanup func(), err error) {
	var stored []*store.Stored
	cleanup = func() {
		for _, s := range stored {
			s.Cleanup()
		}
	}
	merged := map[format.ID]int{}
	for _, f := range p.Merged {
		merged[f.Changeset]++
	}
	written := map[format.ID]bool{}
	for _, n := range p.New {
		var contents []*store.Content
		for _, b := range n.Contents {
			if id, _ := format.HashContent(b); !written[id] {
				content, err := m.store.WriteContent(ctx, repo.Access.ID, bytes.NewReader(b), int64(len(b)), store.MaxContent)
				if err != nil {
					return nil, err
				}
				contents, written[id] = append(contents, content), true
			}
		}
		var objects []store.Object
		for _, o := range n.objects {
			stored, _, err := m.stored(ctx, repo.Access.ID, o)
			if err != nil {
				return nil, err
			}
			objects = append(objects, stored)
		}
		s, err := m.store.StoreChangeset(ctx, store.NewChangeset{
			Repo: repo.Access.ID, Caller: c, Via: via, Parents: n.Body.Parents, Tail: n.Body.Tail, Changes: n.Body.Changes,
			Contents: contents, Objects: objects, Check: check,
			Rewrite: &store.Rewrite{From: n.From, How: string(how), Onto: onto, Merged: merged[n.ID], Resolved: n.Resolved,
				Lost: p.Lost},
		})
		if err != nil {
			return nil, storeError(err)
		}
		if s.ID != n.ID {
			// Another changeset has the same commit: the plan cannot go on from it.
			return nil, fmt.Errorf("merge: the commit of %s is there already as %s", n.ID, s.ID)
		}
		stored = append(stored, s)
		countCreated(s)
	}
	return cleanup, nil
}

// storeError gives the refusals of StoreChangeset the form of the API.
func storeError(err error) error {
	var removed *store.RemovedError
	var limit *store.LimitError
	switch {
	case errors.As(err, &removed):
		d := map[string]any{"reason": "removed", "removal_id": removed.Removal}
		var paths []string
		for _, p := range removed.Paths {
			paths = append(paths, string(p))
		}
		listPaths(d, paths)
		return refuse(access.ErrDenied, d, "this content or name was removed from the server")
	case errors.As(err, &limit):
		return refuse(access.ErrRateLimited, map[string]any{"limit": limit.Limit, "max": limit.Max},
			"the limit %s is %d: land drafts or let them expire", limit.Limit, limit.Max)
	}
	return err
}
