package gitcopy

// Drafts for a git user (merging.md, "What a review product needs"): a fetch by
// the name refs/changes/<change_id>/<version>. The refs are made when a list of
// refs asks for them, and shown to that request only.

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// maxNamed bounds the changes that one list of refs shows.
const maxNamed = 100

// namedChanges are the changes that a list of refs (protocol 2) names in full:
// a shorter prefix gets nothing.
func namedChanges(body []byte) (names []string) {
	for at := 0; at+4 <= len(body) && len(names) < maxNamed; {
		n, err := strconv.ParseUint(string(body[at:at+4]), 16, 32)
		if err != nil || n > uint64(len(body)-at) {
			return names // parseUpload refuses it
		}
		if n <= 4 {
			at += 4
			continue
		}
		rest, ok := strings.CutPrefix(string(body[at+4:at+int(n)]), "ref-prefix refs/changes/")
		at += int(n)
		name, _, slash := strings.Cut(rest, "/")
		if _, valid := format.ParseChangeName(name); ok && slash && valid && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// showChanges writes into the copy the versions of the changes that body names,
// and gives the settings with which upload-pack shows them.
func (c *Copies) showChanges(ctx context.Context, repo *store.Repo, dir string, body []byte) (settings []string, err error) {
	for _, name := range namedChanges(body) {
		id, _ := format.ParseChangeName(name)
		versions, err := c.Store.ChangeRefs(ctx, repo.Access.ID, id)
		if err != nil {
			return nil, err
		}
		if len(versions) > 0 {
			if err := c.derive(ctx, repo.Access.ID, repo.Pool, dir, slices.Collect(maps.Values(versions)), haveAll); err != nil {
				return nil, err
			}
		}
		prefix := "refs/changes/" + name
		if err := c.with(ctx, repo.Access.ID, func(ctx context.Context, _ *gitCopy) error {
			var out bytes.Buffer
			if err := Run(ctx, Command{GitDir: dir, Args: []string{"for-each-ref", "--format=%(refname)", prefix + "/"}, Stdout: &out}); err != nil {
				return err
			}
			var set bytes.Buffer
			for ref := range strings.Lines(out.String()) {
				ref = strings.TrimSuffix(ref, "\n")
				v, err := strconv.ParseInt(strings.TrimPrefix(ref, prefix+"/"), 10, 64)
				if _, ok := versions[v]; err != nil || !ok {
					fmt.Fprintf(&set, "delete %s\n", ref) // its draft expired
				}
			}
			for v, git := range versions {
				fmt.Fprintf(&set, "update %s/%d %s\n", prefix, v, git)
			}
			return c.updateRefs(ctx, dir, set.Bytes())
		}); err != nil {
			return nil, err
		}
		settings = append(settings, "-c", "uploadpack.hideRefs=!"+prefix)
	}
	return settings, nil
}

// dropChangeRefs removes every ref under refs/changes before a repack, so that
// what expired can be pruned: a later list of refs makes them again.
func (c *Copies) dropChangeRefs(ctx context.Context, dir string) error {
	var set bytes.Buffer
	if err := Run(ctx, Command{GitDir: dir, Args: []string{"for-each-ref", "--format=delete %(refname)", "refs/changes/"}, Stdout: &set}); err != nil {
		return err
	}
	return c.updateRefs(ctx, dir, set.Bytes())
}
