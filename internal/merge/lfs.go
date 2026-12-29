package merge

import (
	"context"
	"errors"
	"io"
	"slices"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// takenPointers is the pointer rule for what a combine or a land takes from the
// repository from (large-files.md, "The pointer rule"): head and every
// changeset below it that no ref of repo has reached. planned are those that
// are not stored yet. It runs before anything of them is stored or lands.
func (m *Merger) takenPointers(ctx context.Context, repo, from *store.Repo, head format.ID, planned []NewChangeset) error {
	next := map[format.ID]*NewChangeset{}
	for i := range planned {
		next[planned[i].ID] = &planned[i]
	}
	// A parent is read from its child: an expired draft below a live one is
	// still part of what is taken.
	type below struct {
		id    format.ID
		child *store.Readable // nil: a planned one, or none
	}
	seen := map[format.ID]bool{}
	for todo := []below{{id: head}}; len(todo) > 0; {
		id, child := todo[len(todo)-1].id, todo[len(todo)-1].child
		todo = todo[:len(todo)-1]
		if seen[id] {
			continue
		}
		seen[id] = true
		if reached, err := m.store.Reached(ctx, repo.Access.ID, id); err != nil {
			return err
		} else if reached {
			continue
		}
		n := next[id]
		var at *store.Readable
		var changes []format.Change
		var parents []format.ID
		if n != nil {
			changes, parents = n.Body.Changes, n.Body.Parents
		} else {
			var err error
			if child != nil {
				at, err = m.store.Ancestor(ctx, child, id)
			} else if at, err = m.store.Resolve(ctx, from, id.String()); errors.Is(err, access.ErrNotFound) {
				at, err = m.store.Resolve(ctx, repo, id.String()) // a draft of repo, below the plan
			}
			if err != nil {
				return err
			}
			h, err := m.store.Header(ctx, at)
			if err != nil {
				return err
			}
			if changes, err = m.store.Changes(ctx, at); err != nil {
				return err
			}
			for _, p := range h.Parents {
				parents = append(parents, p.ID)
			}
		}
		for _, p := range parents {
			todo = append(todo, below{p, at})
		}
		if err := m.changedPointers(ctx, repo, from, at, n, changes); err != nil {
			return err
		}
	}
	return nil
}

// CheckFork is the pointer rule for check_set with source_repo, which makes a
// changeset of a fork a draft of repo: a later land or ref_set of that draft
// takes nothing from another repository and asks for no object. CheckSet makes
// every other refusal.
func (m *Merger) CheckFork(ctx context.Context, c *access.Caller, in store.CheckSetInput) error {
	if err := in.Valid(); err != nil {
		return err
	}
	// Before the objects are asked for: the answer tells what repo holds.
	repo, err := m.store.OpenRepo(ctx, c, in.Repo, "write")
	if err != nil {
		return err
	}
	from, err := m.store.OpenRepo(ctx, c, in.SourceRepo, "read")
	if err != nil || from.Pool != repo.Pool || from.Access.ID == repo.Access.ID {
		return err
	}
	head, err := m.store.Resolve(ctx, from, in.ChangesetID)
	if err != nil {
		return err
	}
	return m.takenPointers(ctx, repo, from, head.ID(), nil)
}

// changedPointers asks for the object of each pointer that one changeset, at or
// n, adds or changes.
func (m *Merger) changedPointers(ctx context.Context, repo, from *store.Repo, at *store.Readable, n *NewChangeset, changes []format.Change) error {
	var files []format.Change
	var ids []format.ID
	for _, c := range changes {
		if c.Mode == format.ModeFile || c.Mode == format.ModeExecutable {
			files, ids = append(files, c), append(ids, c.Blob)
		}
	}
	stored, err := m.store.Pointers(ctx, repo.Access.ID, repo.Pool, ids)
	if err != nil {
		return err
	}
	// Contents that the plan made are not stored, and its own objects come with it.
	made := map[format.ID][]byte{}
	brought := map[format.ID]bool{}
	if n != nil {
		for _, b := range n.Contents {
			id, _ := format.HashContent(b)
			made[id] = b
		}
		for _, o := range n.objects {
			brought[o.id] = true
		}
	}
	var wanted []store.NewPointer
	for _, c := range files {
		var p format.Pointer
		if s, is := stored[c.Blob]; is {
			p = format.Pointer{OID: s.OID, Size: s.Size}
		} else if parsed, is := format.ParsePointer(made[c.Blob]); is && made[c.Blob] != nil {
			p = parsed
		} else {
			continue
		}
		if !brought[p.OID] {
			wanted = append(wanted, store.NewPointer{Path: c.Path, Content: c.Blob, Pointer: p})
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	missing, err := m.store.MissingPointers(ctx, repo.Access.ID, from.Access.ID, wanted)
	if err != nil || len(missing) == 0 {
		return err
	}
	if elsewhere, err := m.treeElsewhere(ctx, repo, at, n, made); err != nil || elsewhere {
		return err
	}
	var paths []string
	for _, p := range missing {
		paths = append(paths, read.PathOut(p.Path))
	}
	slices.Sort(paths)
	d := map[string]any{"reason": "lfs_object_missing"}
	listPaths(d, paths)
	return refuse(format.ErrInvalid, d, "these files are Git LFS pointers, and the repository does not have their objects")
}

// treeElsewhere reads .lfsconfig of the tree of a changeset.
func (m *Merger) treeElsewhere(ctx context.Context, repo *store.Repo, at *store.Readable, n *NewChangeset, made map[format.ID][]byte) (bool, error) {
	var e format.Entry
	if n != nil {
		i := slices.IndexFunc(n.root.Entries, func(e format.Entry) bool { return string(e.Name) == lfsConfigName })
		if i < 0 {
			return false, nil
		}
		e = n.root.Entries[i]
	} else {
		var err error
		if e, err = m.store.Lookup(ctx, at, []byte(lfsConfigName)); errors.Is(err, access.ErrNotFound) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	if e.Mode != format.ModeFile && e.Mode != format.ModeExecutable {
		return false, nil
	}
	b := made[e.ID]
	if b == nil {
		content, size, err := m.store.OpenContent(ctx, repo.Access.ID, repo.Pool, e.ID)
		if err != nil {
			return false, err
		}
		defer content.Close()
		if size > maxAttributes {
			return false, nil
		}
		if b, err = io.ReadAll(content); err != nil {
			return false, err
		}
	}
	return gitcopy.LFSElsewhere(ctx, b, m.PublicURL)
}
