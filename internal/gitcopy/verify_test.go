package gitcopy

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// checkCopies gives the faults as "rule object".
func (e *served) checkCopies(full bool) (faults []string, sum store.Summary) {
	e.t.Helper()
	e.must(CheckCopies(bg, e.s, e.c.DataDir, full, &sum, func(f store.Fault) {
		faults = append(faults, f.Rule+" "+f.Object[1])
	}))
	if sum.Faults != len(faults) {
		e.t.Error("faults counted:", sum.Faults, faults)
	}
	return faults, sum
}

// copy_refs and copy_objects are silent for a sound copy and report each damage.
func TestCheckCopies(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		one := e.commit(repo, "one", map[string]string{"f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, one)
		two := e.commit(repo, "two", map[string]string{"f": "2\n"}, one)
		e.set(repo, "refs/heads/other", format.ID{}, two)
		dir := e.copyDir(repo)
		git := func(args ...string) string { return trimmed(t, dir, append([]string{"--git-dir=."}, args...)...) }

		// A tree in an old form, as an import keeps it.
		blob := git("rev-parse", "main:f")
		var id format.GitID
		e.must(id.UnmarshalText([]byte(blob)))
		old := filepath.Join(t.TempDir(), "tree")
		e.must(os.WriteFile(old, append([]byte("0100644 f\x00"), id[:]...), 0o600))
		git("hash-object", "-w", "-t", "tree", "--literally", old)
		for _, full := range []bool{false, true} {
			if faults, sum := e.checkCopies(full); len(faults) != 0 || sum.Copies != 1 || len(sum.BusyCopies) != 0 {
				t.Fatal("a sound copy:", full, faults, sum)
			}
		}

		main := git("rev-parse", "main")
		git("update-ref", "refs/heads/main", "refs/heads/other")
		git("update-ref", "refs/heads/more", main)
		git("symbolic-ref", "HEAD", "refs/heads/other")
		faults, _ := e.checkCopies(false)
		if want := []string{"copy_refs HEAD", "copy_refs refs/heads/main", "copy_refs refs/heads/more"}; !slices.Equal(faults, want) {
			t.Error("damaged refs:", faults)
		}

		// A repository in mode removing skips copy_refs.
		e.exec(`UPDATE repos SET mode='removing' WHERE repo_id=$1`, repo[:])
		if faults, _ := e.checkCopies(false); len(faults) != 0 {
			t.Error("while removing:", faults)
		}
		e.exec(`UPDATE repos SET mode='normal' WHERE repo_id=$1`, repo[:])

		// Events that are not shown: the copy may lack them.
		e.exec(`UPDATE repos SET event_no=event_no+1 WHERE repo_id=$1`, repo[:])
		if faults, sum := e.checkCopies(false); len(faults) != 0 || len(sum.BusyCopies) != 1 {
			t.Error("a move that is not shown:", faults, sum.BusyCopies)
		}

		// Every object goes.
		e.must(filepath.WalkDir(filepath.Join(dir, "objects"), func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				err = os.Remove(path)
			}
			return err
		}))
		faults, _ = e.checkCopies(false)
		if !slices.ContainsFunc(faults, func(f string) bool { return strings.HasPrefix(f, "copy_objects") }) {
			t.Error("lost objects:", faults)
		}
	})
}

// A repack beside the check makes git fail once: that is no fault.
func TestCheckCopiesBesideRepack(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		e.set(repo, "refs/heads/main", format.ID{}, e.commit(repo, "one", map[string]string{"f": "1\n"}))
		objects := filepath.Join(e.copyDir(repo), "objects")
		aside := filepath.Join(t.TempDir(), "objects")
		e.must(os.Rename(objects, aside))
		e.must(os.MkdirAll(objects, 0o700))
		fault.Hook = func(point string) {
			if point == "verify.fsck_failed" {
				e.must(os.RemoveAll(objects))
				e.must(os.Rename(aside, objects))
				fault.Hook = nil
			}
		}
		defer func() { fault.Hook = nil }()
		if faults, sum := e.checkCopies(false); len(faults) != 0 || sum.Copies != 1 {
			t.Error("faults:", faults, sum.Copies)
		}
	})
}
