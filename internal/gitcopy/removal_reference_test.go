package gitcopy

// Tests 2 and 16 of removal.md, "Tests that prove it".
//
// TAL_TEST_REPO names a git repository and TAL_TEST_LITERAL a text that stands
// in its first commits: the tests then run on that one instead of their own.

import (
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

const referenceText = "pw-4711-abc"

// history is a repository that a test writes with git.
type history struct {
	t   *testing.T
	dir string
}

func newHistory(t *testing.T) history {
	h := history{t, t.TempDir()}
	h.git("init", "-q", "-b", "main")
	return h
}

func (h history) git(args ...string) string {
	h.t.Helper()
	return strings.TrimSpace(taltest.Git(h.t, h.dir, args...))
}

// commit writes the files and gives the id of the new commit.
func (h history) commit(message string, files map[string]string) string {
	h.t.Helper()
	for name, text := range files {
		path := filepath.Join(h.dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			h.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			h.t.Fatal(err)
		}
	}
	h.git("add", "-A")
	h.git("commit", "-q", "--allow-empty", "-m", message)
	return h.git("rev-parse", "HEAD")
}

func referenceRepo(t *testing.T, own func(*testing.T) string) (source, literal string) {
	if source = os.Getenv("TAL_TEST_REPO"); source != "" {
		return source, os.Getenv("TAL_TEST_LITERAL")
	}
	return own(t), referenceText
}

// filtered is source with the literal masked by git's own export and import,
// which is how git filter-repo does it.
func filtered(t *testing.T, source, literal string) string {
	t.Helper()
	stream := taltest.Git(t, source, "fast-export", "--branches", "--tags", "--signed-tags=strip",
		"--reencode=no", "--mark-tags", "--fake-missing-tagger", "--use-done-feature")
	var out strings.Builder
	for stream != "" {
		line, rest, _ := strings.Cut(stream, "\n")
		stream = rest
		size, ok := strings.CutPrefix(line, "data ")
		if !ok {
			out.WriteString(line + "\n")
			continue
		}
		n, err := strconv.Atoi(size)
		if err != nil {
			t.Fatal(err)
		}
		body := strings.ReplaceAll(stream[:n], literal, "***REMOVED***")
		fmt.Fprintf(&out, "data %d\n%s", len(body), body)
		stream = stream[n:]
	}
	dir := t.TempDir()
	taltest.Git(t, dir, "init", "-q", "--bare")
	cmd := exec.Command("git", "--git-dir="+dir, "fast-import", "--quiet")
	cmd.Stdin = strings.NewReader(out.String())
	if got, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fast-import: %v\n%s", err, got)
	}
	return dir
}

func gitRefs(t *testing.T, dir string) string {
	t.Helper()
	return trimmed(t, dir, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags")
}

// imported is ana/app with the history of source.
func (e *served) imported(source string) format.RowID {
	e.t.Helper()
	repo := e.repo("ana/app")
	im := e.importer()
	e.bundle(im, "ana/app", repo, source)
	e.wantDone(im, "ana/app")
	return repo
}

func (e *served) remove(literal string) {
	e.t.Helper()
	id := e.block(literal)
	e.startRemoval(id)
	e.removalJobs()
	e.removalDone(id)
}

func (e *served) wholeClone() string {
	e.t.Helper()
	dir := e.t.TempDir()
	trimmed(e.t, dir, "clone", "--quiet", "--mirror", e.url("ana/app"), "now")
	return filepath.Join(dir, "now")
}

// The new commit and tag ids are those of a rewrite with git alone (test 2).
func TestRemovalSameAsGitRewrite(t *testing.T) {
	source, literal := referenceRepo(t, func(t *testing.T) string {
		h := newHistory(t)
		h.commit("one with "+referenceText, map[string]string{
			"env": "K=" + referenceText + "\n", "a/b": "b\n", "a-b": referenceText + " and " + referenceText,
			"a.b": "x\n", "clean": "c\n", "ü/ö": "u " + referenceText + "\n"})
		if err := os.Symlink("clean", filepath.Join(h.dir, "link")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(h.dir, "run"), []byte("#!/bin/sh\n# "+referenceText+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		h.commit("a link and a program", nil)
		h.git("checkout", "-q", "-b", "side")
		h.commit("side", map[string]string{"a/c": "c " + referenceText + "\n"})
		h.git("checkout", "-q", "-b", "third", "main")
		h.commit("third", map[string]string{"t": "t\n"})
		h.git("checkout", "-q", "main")
		h.git("rm", "-q", "a.b")
		h.commit("deleted", map[string]string{"env": "K=none\n"})
		h.git("merge", "-q", "--no-ff", "-m", "three into one", "side", "third")
		h.commit("empty", nil)
		h.git("-c", "i18n.commitEncoding=ISO-8859-1", "commit", "-q", "--allow-empty", "-m", "Gr\xfc\xdfe")
		h.git("tag", "light")
		h.git("tag", "-a", "-m", "release "+referenceText, "v1", "side")
		// No tag of a tag: git fast-export gives the inner one the outer name.
		return h.dir
	})
	eachServed(t, func(t *testing.T, e *served) {
		e.imported(source)
		e.remove(literal)
		got, want := gitRefs(t, e.wholeClone()), gitRefs(t, filtered(t, source, literal))
		if got != want {
			t.Errorf("after the removal:\n%s\nwith git alone:\n%s", got, want)
		}
		if got == gitRefs(t, source) {
			t.Error("nothing changed: is the literal in the first commits?")
		}
	})
}

// No message of a rewritten commit or tag holds an old id, whole or shortened
// (test 2, with the exchange).
func TestRemovalExchangesIDs(t *testing.T) {
	h := newHistory(t)
	root := h.commit("root", map[string]string{"env": "K=" + referenceText})
	h.git("checkout", "-q", "-b", "side")
	h.git("checkout", "-q", "main")
	h.commit("m1", map[string]string{"m": "1"})
	m2 := h.commit("m2 after "+root, map[string]string{"m": "2"})
	m3 := h.commit("m3 reverts "+m2[:7]+", not deadbeef1234", map[string]string{"m": "3"})
	h.git("checkout", "-q", "side")
	// Below the named commit in the order of generations.
	s1 := h.commit("s1\n\n(cherry picked from commit "+m3+")", map[string]string{"s": "1"})
	h.commit("s2 "+strings.ToUpper(s1[:12])+" v2.1-14-g"+m3[:9], map[string]string{"s": "2"})
	h.git("tag", "-a", "-m", "release of "+m3[:10]+" and "+s1, "v1")
	// By the subject: the ids change.
	read := func(dir string) (ids, messages map[string]string) {
		ids, messages = map[string]string{}, map[string]string{}
		for _, id := range strings.Fields(trimmed(t, dir, "rev-list", "--branches", "--tags")) {
			subject := trimmed(t, dir, "log", "-1", "--format=%s", id)
			ids[subject[:2]], messages[subject[:2]] = id, trimmed(t, dir, "log", "-1", "--format=%B", id)
		}
		messages["v1"] = trimmed(t, dir, "for-each-ref", "--format=%(contents)", "refs/tags/v1")
		return ids, messages
	}
	old, before := read(h.dir)
	eachServed(t, func(t *testing.T, e *served) {
		e.imported(h.dir)
		e.remove(referenceText)
		now, after := read(e.wholeClone())
		for name, message := range before {
			want := message
			for subject, id := range old {
				for n := 40; n >= 7; n-- {
					want = strings.ReplaceAll(want, id[:n], now[subject][:n])
					want = strings.ReplaceAll(want, strings.ToUpper(id[:n]), now[subject][:n])
				}
			}
			// The subjects name ids, so the two letters are the key.
			if after[name] != want {
				t.Errorf("%s says %q, want %q", name, after[name], want)
			}
			for _, id := range old {
				if strings.Contains(strings.ToLower(after[name]), id[:7]) {
					t.Errorf("%s still names %s: %q", name, id, after[name])
				}
			}
		}
	})
}

// packBytes is the size of the packs of a git directory.
func packBytes(t *testing.T, dir string) (size int64) {
	t.Helper()
	err := filepath.WalkDir(filepath.Join(dir, "objects", "pack"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || !strings.HasSuffix(path, ".pack") {
			return err
		}
		info, err := d.Info()
		if err == nil {
			size += info.Size()
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return size
}

// The new copy is at most 1.2 times the old one, and the log has the time of
// each phase (test 16).
func TestRemovalSize(t *testing.T) {
	source, literal := referenceRepo(t, func(t *testing.T) string {
		// A file that changes a little in each commit: only deltas keep it small.
		h := newHistory(t)
		random := rand.New(rand.NewPCG(1, 2))
		lines := make([]string, 2000)
		for i := range lines {
			lines[i] = fmt.Sprintf("%016x%016x", random.Uint64(), random.Uint64())
		}
		lines[0] = referenceText
		for i := range 100 {
			lines[1+random.IntN(len(lines)-1)] = fmt.Sprintf("%016x", random.Uint64())
			h.commit(fmt.Sprint("change ", i), map[string]string{"data": strings.Join(lines, "\n")})
		}
		return h.dir
	})
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.imported(source)
		dir := e.copyDir(repo)
		trimmed(t, dir, "repack", "-adfq")
		was := packBytes(t, dir)

		start := time.Now()
		last := start
		phase := func(name string) {
			t.Logf("%-8s %v", name, time.Since(last).Round(time.Millisecond))
			last = time.Now()
		}
		id := e.block(literal)
		phase("scan")
		e.startRemoval(id)
		e.must(e.s.RemovalRewrite(bg, id))
		phase("rewrite")
		ends := map[string]string{"removal.copies": "copies", "removal.in_switch": "switch",
			"removal.open_renamed": "open", "removal.purge_files": "purge"}
		fault.Hook = func(point string) {
			if name := ends[point]; name != "" {
				phase(name)
			}
		}
		defer func() { fault.Hook = nil }()
		e.removalJobs()
		fault.Hook = nil
		e.removalDone(id)
		now := packBytes(t, e.copyDir(repo))
		t.Logf("all      %v; the copy had %d bytes and has %d", time.Since(start).Round(time.Millisecond), was, now)
		if now > was+was/5 {
			t.Errorf("the new copy has %d bytes, the old one %d", now, was)
		}
		if found := holding(t, e.c.DataDir, literal); len(found) > 0 && os.Getenv("TAL_TEST_REPO") == "" {
			t.Error("the text is still in", found)
		}
		_, err := NoRetired(bg, e.s, e.c.DataDir, func(f store.Fault) { t.Error(f) })
		e.must(err)
	})
}
