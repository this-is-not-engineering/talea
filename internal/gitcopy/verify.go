package gitcopy

// The rules copy_refs and copy_objects of tal verify (quality.md, "Bytes and
// the git copy").

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const (
	verifyTries = 20
	verifyWait  = 50 * time.Millisecond
)

// CheckCopies checks each copy that is on this disk in the directory of the
// present epoch. It runs beside a server, and never repairs. full asks git for
// the complete check of the objects.
func CheckCopies(ctx context.Context, s *store.Store, dataDir string, full bool, sum *store.Summary,
	report func(store.Fault)) error {
	repos, err := s.CopyRepos(ctx)
	if err != nil {
		return err
	}
	fsck, err := fsckArgs(ctx, full)
	if err != nil {
		return err
	}
	for _, repo := range repos {
		st, ok, err := s.CopyState(ctx, repo)
		if err != nil {
			return err
		}
		of := filepath.Join(dataDir, "git", repo.String(), strconv.FormatInt(st.Epoch, 10))
		// A copy that no removal_no allows is built anew before its next use.
		if !ok || !usable(of, st.RemovalNo) {
			continue
		}
		sum.Copies++
		dir := filepath.Join(of, "r.git")
		found := func(rule, object string) {
			sum.Faults++
			report(store.Fault{Rule: rule, Object: [2]string{repo.String(), object}})
		}
		// A removal that began meanwhile exchanges the directory.
		broken := func(rule string, err error) error {
			if !verdict(err) {
				return err
			}
			now, ok, err := s.CopyState(ctx, repo)
			if err == nil && ok && !now.Removing && usable(of, now.RemovalNo) {
				found(rule, "")
			}
			return err
		}
		// A repack beside this check takes files away under it: only a fault
		// that stays is one.
		for try := 0; ; try++ {
			err = Run(ctx, Command{GitDir: dir, Args: fsck, Stdout: io.Discard})
			if try == 3 || !verdict(err) {
				break
			}
			fault.Point("verify.fsck_failed")
		}
		if err != nil {
			if err := broken("copy_objects", err); err != nil {
				return err
			}
		}
		differ, busy, err := compareRefs(ctx, s, repo, dir)
		switch {
		case err != nil:
			if err := broken("copy_refs", err); err != nil {
				return err
			}
		case busy:
			sum.BusyCopies = append(sum.BusyCopies, repo)
		}
		for _, name := range differ {
			found("copy_refs", name)
		}
	}
	return nil
}

// compareRefs gives the refs, and HEAD, in which the copy and the rows differ
// at a moment at which both stood still. busy: there was none.
func compareRefs(ctx context.Context, s *store.Store, repo format.RowID, dir string) (differ []string, busy bool, err error) {
	for range verifyTries {
		before, ok, err := s.CopyState(ctx, repo)
		// git is closed for a repository in mode removing, and its copy old.
		if err != nil || !ok || before.Removing {
			return nil, false, err
		}
		if before.EventNo == before.Shown {
			tips, err := s.RefTips(ctx, repo)
			if err != nil {
				return nil, false, err
			}
			var refs, head bytes.Buffer
			if err := Run(ctx, Command{GitDir: dir, Args: []string{"for-each-ref", "--format=%(objectname) %(refname)"},
				Stdout: &refs}); err != nil {
				return nil, false, err
			}
			if err := Run(ctx, Command{GitDir: dir, Args: []string{"symbolic-ref", "HEAD"}, Stdout: &head}); err != nil {
				return nil, false, err
			}
			after, ok, err := s.CopyState(ctx, repo)
			if err != nil || !ok || after.Removing {
				return nil, false, err
			}
			if after.EventNo == before.EventNo {
				for line := range strings.Lines(refs.String()) {
					id, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
					// The refs of changes are made when a client lists them.
					if strings.HasPrefix(name, "refs/changes/") {
						continue
					}
					if want, has := tips[name]; !has || want.String() != id {
						differ = append(differ, name)
					}
					delete(tips, name)
				}
				for name := range tips {
					differ = append(differ, name)
				}
				if strings.TrimSpace(head.String()) != before.DefaultBranch {
					differ = append(differ, "HEAD")
				}
				slices.Sort(differ)
				return differ, false, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(verifyWait):
		}
	}
	return nil, true, nil
}

// fsckArgs is the check of the objects of a copy.
func fsckArgs(ctx context.Context, full bool) ([]string, error) {
	fsck := []string{"fsck", "--connectivity-only"}
	if full {
		// What an import keeps as it came is no damage.
		known, err := Strict(ctx)
		if err != nil {
			return nil, err
		}
		fsck = nil
		for _, id := range strings.Split(known, ",") {
			if id != "" {
				fsck = append(fsck, "-c", "fsck."+id)
			}
		}
		fsck = append(fsck, "fsck", "--full", "--strict")
	}
	return append(fsck, "--no-dangling", "--no-progress"), nil
}

// damaged says whether git finds a fault in the copy.
func damaged(ctx context.Context, dir string) bool {
	args, err := fsckArgs(ctx, true)
	return err == nil && verdict(Run(ctx, Command{GitDir: dir, Args: args, Stdout: io.Discard}))
}
