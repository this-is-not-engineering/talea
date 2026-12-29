package format

// Git is the judge: the same values go to the installed git.

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type repo struct {
	t   testing.TB
	dir string
}

func newRepo(t testing.TB) repo {
	t.Helper()
	r := repo{t, t.TempDir()}
	out := r.git("", "version")
	var major, minor int
	if _, err := fmt.Sscanf(out, "git version %d.%d", &major, &minor); err != nil || major < 2 || major == 2 && minor < 43 {
		t.Fatalf("need git 2.43 or newer, have %q", out)
	}
	r.git("", "init", "-q")
	return r
}

func (r repo) command(stdin string, args ...string) *exec.Cmd {
	c := exec.Command("git", args...)
	c.Dir = r.dir
	c.Env = append(os.Environ(), "HOME="+r.dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=A U Thor", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_AUTHOR_DATE=@1700000000 +0000",
		"GIT_COMMITTER_NAME=A U Thor", "GIT_COMMITTER_EMAIL=a@example.com", "GIT_COMMITTER_DATE=@1700000000 +0000")
	c.Stdin = strings.NewReader(stdin)
	return c
}

func (r repo) git(stdin string, args ...string) string {
	r.t.Helper()
	var stderr bytes.Buffer
	c := r.command(stdin, args...)
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, &stderr)
	}
	return strings.TrimSuffix(string(out), "\n")
}

// write stores a loose object without a process for each.
func (r repo) write(kind string, body []byte) GitID {
	r.t.Helper()
	id := GitHash(kind, body)
	name := filepath.Join(r.dir, ".git", "objects", id.String()[:2], id.String()[2:])
	var b bytes.Buffer
	z := zlib.NewWriter(&b)
	fmt.Fprintf(z, "%s %d\x00", kind, len(body))
	z.Write(body)
	z.Close()
	if _, err := os.Stat(name); err == nil {
		return id
	}
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(name, b.Bytes(), 0o444); err != nil {
		r.t.Fatal(err)
	}
	return id
}

var fsckFault = regexp.MustCompile(`(?m)^error in [a-z]+ ([0-9a-f]{40}):.*$`)

// fsck gives the objects in which git fsck --strict finds a fault.
func (r repo) fsck() map[string]string {
	r.t.Helper()
	out, _ := r.command("", "fsck", "--strict", "--no-dangling", "--no-progress").CombinedOutput()
	faults := map[string]string{}
	for _, m := range fsckFault.FindAllStringSubmatch(string(out), -1) {
		faults[m[1]] = m[0]
	}
	if len(faults) == 0 {
		r.t.Fatalf("git fsck reported nothing:\n%s", out)
	}
	return faults
}

func TestVectorsAgreeWithGit(t *testing.T) {
	v := loadVectors(t)
	s := vectorStore(t, v)
	r := newRepo(t)
	hash := func(kind string, body []byte, want GitID) {
		t.Helper()
		if got := r.git(string(body), "hash-object", "-t", kind, "--literally", "--stdin"); got != want.String() {
			t.Errorf("git hash-object %s: %s, vector %s", kind, got, want)
		}
	}
	for _, x := range v.Contents {
		hash("blob", x.Bytes, x.GitID)
	}
	for _, x := range v.Trees {
		n := s.nodes[x.ID]
		if x.RawGitTree != nil {
			hash("tree", x.RawGitTree, x.GitID)
		} else {
			hash("tree", n.StandardTree(), x.GitID)
		}
		// git mktree sorts by itself, so it checks our order.
		var in strings.Builder
		for _, e := range n.Entries {
			kind := map[Mode]string{ModeSubmodule: "commit", ModeDir: "tree", ModeDirReceived: "tree"}[e.Mode]
			if kind == "" {
				kind = "blob"
			}
			fmt.Fprintf(&in, "%s %s %s\t%s\x00", gitModes[e.Mode], kind, e.Git, e.Name)
		}
		if got := r.git(in.String(), "mktree", "-z", "--missing"); got != GitHash("tree", n.StandardTree()).String() {
			t.Errorf("git mktree: %s for %x", got, n.StandardTree())
		}
	}
	for _, x := range append(v.Changesets, v.Erased...) {
		hash("commit", CommitBytes(x.RootGitTreeID, x.GitParents, x.Tail), x.GitCommitID)
	}
	for _, x := range v.Tags {
		hash("tag", TagBytes(x.GitTarget, x.TargetKind, x.Tail), x.GitTagID)
	}
}

func TestWrittenCommitAndTagAgreeWithGit(t *testing.T) {
	r := newRepo(t)
	who := Ident{"A U Thor", "a@example.com", 1700000000}
	tree := (&Node{}).GitID()
	r.write("tree", nil)
	var parents []GitID
	for _, message := range []string{"first", "second\n\nbody\n"} {
		tail, err := NewTail(who, who, message)
		if err != nil {
			t.Fatal(err)
		}
		args := []string{"commit-tree", tree.String()}
		for _, p := range parents {
			args = append(args, "-p", p.String())
		}
		got := r.git(message, args...)
		// commit-tree takes the message of standard input as it is.
		if !strings.HasSuffix(message, "\n") {
			got = r.git(message+"\n", args...)
		}
		want := GitHash("commit", CommitBytes(tree, parents, tail))
		if got != want.String() {
			t.Fatalf("git commit-tree %s, we %s", got, want)
		}
		parents = []GitID{want}
	}
	for i, message := range []string{"version 1", ""} {
		name := "v" + strconv.Itoa(i)
		r.git("", "tag", "-a", "-m", message, name, parents[0].String())
		tail, err := NewTagTail(name, who, message)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.git("", "rev-parse", "refs/tags/"+name), GitHash("tag", TagBytes(parents[0], TargetChangeset, tail)); got != want.String() {
			t.Errorf("git tag %q: %s, we %s", message, got, want)
		}
	}
}

func pick(rng *rand.Rand, pieces []string, most int) string {
	var b strings.Builder
	for range 1 + rng.IntN(most) {
		b.WriteString(pieces[rng.IntN(len(pieces))])
	}
	return b.String()
}

func TestPathNamesLikeGit(t *testing.T) {
	pieces := []string{".", "..", "git", "GIT", ".git", ".GiT", "gitmodules", ".gitmodules", "GitModules", ".gitattributes", "gitattributes",
		"gi7eba", "GI7EBA", "gi7d29", "gitmod", "gitatt", "~", "~1", "1", "4", "5", " ", ":", "\\", "\u200c", "\u202e", "\ufeff",
		"\xff", "\ufffe", "x", "modules", "ignore"}
	r := newRepo(t)
	rng := rand.New(rand.NewPCG(1, 2))
	blob := r.write("blob", []byte("# nothing\n"))
	type one struct {
		name string
		mode Mode
	}
	cases := map[string]one{} // by the id of the object that git blames
	trees := map[string]string{}
	for i := range 6000 {
		c := one{pick(rng, pieces, 4), Mode(1 + rng.IntN(5))}
		target := blob
		switch c.mode {
		case ModeSubmodule:
			target = GitHash("commit", []byte(strconv.Itoa(i)))
		case ModeDir:
			target = r.write("tree", append([]byte("100644 f"+strconv.Itoa(i)+"\x00"), blob[:]...))
		}
		tree := r.write("tree", append([]byte(gitModes[c.mode]+" "+c.name+"\x00"), target[:]...))
		cases[tree.String()] = c
		if c.mode == ModeSubmodule || c.mode == ModeDir {
			trees[target.String()] = tree.String()
		}
	}
	faults := map[string]string{}
	for id, line := range r.fsck() {
		if tree, ok := trees[id]; ok {
			id = tree
		}
		if _, ok := cases[id]; !ok {
			t.Fatalf("unexpected: %s", line)
		}
		faults[id] = line
	}
	for id, c := range cases {
		err := CheckPath([]byte(c.name), c.mode)
		if (err == nil) != (faults[id] == "") {
			t.Errorf("%q mode %d: we say %v, git says %q", c.name, c.mode, err, faults[id])
		}
	}
	t.Logf("%d entries, %d refused", len(cases), len(faults))
}

func TestRefNamesLikeGit(t *testing.T) {
	pieces := []string{"a", "b", ".", "..", "/", "//", "@", "{", "@{", ".lock", "lock", " ", "~", "^", ":", "?", "*", "[", "]", "\\", "\x01", "\x7f", "-", "é"}
	r := newRepo(t)
	rng := rand.New(rand.NewPCG(3, 4))
	for range 3000 {
		short := pick(rng, pieces, 6)
		if strings.HasPrefix(short, "-") {
			continue // our own rule
		}
		name := "refs/heads/" + short
		git := r.command("", "check-ref-format", name).Run() == nil
		if ours := CheckRefName(name) == nil; ours != git {
			t.Errorf("%q: we %v, git %v", name, ours, git)
		}
	}
}

func TestIdentLinesLikeGit(t *testing.T) {
	r := newRepo(t)
	rng := rand.New(rand.NewPCG(5, 6))
	r.write("tree", nil)
	empty := (&Node{}).GitID()
	part := func(usual string, odd ...string) string {
		if rng.IntN(5) > 0 {
			return usual
		}
		return pick(rng, odd, 2)
	}
	seen := map[string]string{}
	for i := range 6000 {
		line := part("A U", "", "<", ">", "x", " ", "\t", "é") + part(" ", "", "  ", "\t") + part("<", "", "<<", "( ") +
			part("a@b", "", " ", "<", ">", "x y") + part(">", "", ">>", "<") + part(" ", "", "  ", "\t") +
			part("1700000000", "", "0", "01", "-1", "+1", "1x", " 1", "99999999999999999999", "9223372036854775807", "9223372036854775808") +
			part(" ", "", "  ", "\t") + part("+0000", "", "-", "+", "100", "+123", "+12345", "0000", "-12a4", " ", "x")
		commit := r.write("commit", []byte(fmt.Sprintf("tree %s\nauthor %s\ncommitter A <a> 1 +0000\n\n%d\n", empty, line, i)))
		seen[commit.String()] = line
	}
	faults := r.fsck()
	for id, line := range seen {
		err := CheckIdentLine([]byte(line))
		if (err == nil) != (faults[id] == "") {
			t.Errorf("%q: we say %v, git says %q", line, err, faults[id])
		}
	}
	t.Logf("%d lines, %d refused", len(seen), len(faults))
}

func TestToStoredLikeGit(t *testing.T) {
	settings := []string{"", "text", "-text", "text=auto", "text=input", "text=other", "eol=lf", "eol=crlf", "-text eol=lf", "text=auto eol=crlf",
		"text=auto eol=lf", "crlf", "-crlf", "crlf=input", "crlf=auto", "binary", "text crlf=input", "-crlf eol=lf"}
	pieces := []string{"a", "line", "\n", "\r\n", "\r", "\x00", "\x01", "\x7f", "\t", "\b", "\x1a", "\x1b", "\f", "é", strings.Repeat("x", 130)}
	r := newRepo(t)
	rng := rand.New(rand.NewPCG(7, 8))
	var attributes strings.Builder
	for i, s := range settings {
		if s != "" {
			fmt.Fprintf(&attributes, "s%d/* %s\n", i, s)
		}
	}
	write := func(name, body string) {
		name = filepath.Join(r.dir, name)
		os.MkdirAll(filepath.Dir(name), 0o755)
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitattributes", attributes.String())
	type one struct{ path, b, parent string }
	var cases []one
	var parents, paths strings.Builder
	for s := range settings {
		for i := range 300 {
			text := func() string {
				if rng.IntN(8) == 0 {
					return ""
				}
				return pick(rng, pieces[:4+rng.IntN(len(pieces)-3)], 12)
			}
			c := one{fmt.Sprintf("s%d/f%d", s, i), text(), text()}
			cases = append(cases, c)
			write("parents/"+c.path, c.parent)
			fmt.Fprintf(&parents, "parents/%s\n", c.path)
			fmt.Fprintf(&paths, "%s\x00", c.path)
		}
	}
	// The old contents go into the index as they are.
	ids := strings.Split(r.git(parents.String(), "hash-object", "-w", "--no-filters", "--stdin-paths"), "\n")
	var index strings.Builder
	for i, c := range cases {
		fmt.Fprintf(&index, "100644 %s\t%s\n", ids[i], c.path)
		write(c.path, c.b)
	}
	r.git(index.String(), "update-index", "--index-info")
	r.git("", "add", ".gitattributes", "s*")
	stored := map[string]string{}
	for _, line := range strings.Split(r.git("", "ls-files", "-s", "-z"), "\x00") {
		if meta, path, ok := strings.Cut(line, "\t"); ok {
			stored[path] = strings.Fields(meta)[1]
		}
	}
	attrs := map[string]map[string]string{}
	out := strings.Split(r.git(paths.String(), "check-attr", "-z", "--stdin", "text", "crlf", "eol"), "\x00")
	for i := 0; i+2 < len(out); i += 3 {
		if attrs[out[i]] == nil {
			attrs[out[i]] = map[string]string{}
		}
		attrs[out[i]][out[i+1]] = out[i+2]
	}
	changed := 0
	for _, c := range cases {
		got := ToStored(attrs[c.path], []byte(c.b), []byte(c.parent))
		if len(got) != len(c.b) {
			changed++
		}
		if id := GitHash("blob", got).String(); id != stored[c.path] {
			t.Errorf("%s %v parent %q new %q: we store %q", c.path, attrs[c.path], c.parent, c.b, got)
		}
	}
	if changed < 100 {
		t.Fatalf("only %d files were converted", changed)
	}
}

// git-lfs is the judge for the pointers on which the rule of the design and
// git-lfs do not differ.
func TestPointerLikeGitLFS(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Fatal("install git-lfs")
	}
	r := newRepo(t)
	for _, x := range pointerSeeds {
		c := r.command(x.text, "lfs", "pointer", "--check", "--stdin")
		if got := c.Run() == nil; got != x.ok {
			t.Errorf("git-lfs says %v for %q", got, x.text)
		}
		if _, ok := ParsePointer([]byte(x.text)); ok != x.ok {
			t.Errorf("we say %v for %q", ok, x.text)
		}
	}
}
