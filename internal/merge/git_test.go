package merge

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/pem"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// gitDir is a repository of the installed git that does the same steps as the
// server, as the account ana.
type gitDir struct {
	t         *testing.T
	dir, home string
	date      string
}

func newGit(t *testing.T) *gitDir {
	g := &gitDir{t: t, dir: t.TempDir(), home: t.TempDir()}
	taltest.Git(t, g.dir, "init", "-q", "-b", "main") // checks the version of git
	return g
}

// run gives git's output without the last line end, unless it is a commit.
func (g *gitDir) run(stdin []byte, args ...string) string {
	g.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = g.dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + g.home, "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Ana Example", "GIT_AUTHOR_EMAIL=ana@example.com", "GIT_AUTHOR_DATE=" + g.date,
		"GIT_COMMITTER_NAME=Ana Example", "GIT_COMMITTER_EMAIL=ana@example.com", "GIT_COMMITTER_DATE=" + g.date,
	}
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		g.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, &errs)
	}
	if len(args) > 1 && args[0] == "cat-file" {
		return out.String()
	}
	return strings.TrimSuffix(out.String(), "\n")
}

// line ends a message as "git commit -m" does.
func line(message string) []byte { return []byte(strings.TrimSuffix(message, "\n") + "\n") }

// add makes the work tree hold exactly files, in the form of env.tree, and gives
// the tree that "git add" makes of it.
func (g *gitDir) add(files map[string]string) string {
	g.t.Helper()
	entries, err := os.ReadDir(g.dir)
	if err != nil {
		g.t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != ".git" {
			if err := os.RemoveAll(filepath.Join(g.dir, e.Name())); err != nil {
				g.t.Fatal(err)
			}
		}
	}
	var modules []string
	for _, p := range slices.Sorted(maps.Keys(files)) {
		content, full := files[p], filepath.Join(g.dir, p)
		err := os.MkdirAll(filepath.Dir(full), 0o755)
		if id, ok := strings.CutPrefix(content, "submodule "); ok {
			// A submodule that is not checked out is an empty directory.
			err = os.MkdirAll(full, 0o755)
			modules = append(modules, "160000,"+id+","+p)
		} else if target, ok := strings.CutPrefix(content, "link "); ok {
			err = os.Symlink(target, full)
		} else if program, ok := strings.CutPrefix(content, "exec "); ok {
			err = os.WriteFile(full, []byte(program), 0o755)
		} else if err == nil {
			err = os.WriteFile(full, []byte(content), 0o644)
		}
		if err != nil {
			g.t.Fatal(err)
		}
	}
	g.run(nil, "add", "-A")
	for _, m := range modules {
		g.run(nil, "update-index", "--add", "--cacheinfo", m)
	}
	return g.run(nil, "write-tree")
}

// same compares the changeset of out with what git makes of the files that the
// caller sent, and puts the server's commit on main.
func (g *gitDir) same(e *env, out ChangesetCreateOutput, message string, files map[string]string) {
	g.t.Helper()
	at := e.readable("ana/shop", out.ChangesetID)
	header, err := e.s.Header(ctx, at)
	e.must(err)
	root, err := e.s.Lookup(ctx, at, nil)
	e.must(err)
	tree := g.add(files)
	if tree != root.Git.String() {
		g.t.Fatalf("git add makes tree %s, the server %s:\n%s", tree, root.Git, g.run(nil, "ls-files", "-s"))
	}
	g.date = "@" + strconv.FormatInt(out.Time, 10) + " +0000"
	args := []string{"commit-tree", tree, "-F", "-"}
	var parents []format.GitID
	for _, p := range header.Parents {
		parents, args = append(parents, p.Git), append(args, "-p", p.Git.String())
	}
	// Without the signature the commit is the one that git writes.
	unsigned := g.run(line(message), args...)
	want := format.CommitBytes(root.Git, parents, format.Unsigned(header.Tail))
	if got := g.run(nil, "cat-file", "commit", unsigned); got != string(want) {
		g.t.Fatalf("git writes\n%s\nthe server\n%s", got, want)
	}
	signed := format.CommitBytes(root.Git, parents, header.Tail)
	if !bytes.Contains(signed, []byte("\ngpgsig -----BEGIN SSH SIGNATURE-----\n ")) || len(signed)-len(want) != 306 {
		g.t.Fatalf("not signed:\n%s", signed)
	}
	id := g.run(signed, "hash-object", "-t", "commit", "-w", "--stdin")
	if id != out.GitID.String() || header.Git != out.GitID {
		g.t.Fatalf("git id %s, the answer says %s", id, out.GitID)
	}
	g.run(nil, "update-ref", "refs/heads/main", id)
}

// clone checks that git accepts all objects and shows a clean work tree.
func (g *gitDir) clone() *gitDir {
	g.t.Helper()
	g.run(nil, "fsck", "--strict")
	out := &gitDir{t: g.t, dir: g.t.TempDir(), home: g.home}
	g.run(nil, "clone", "-q", g.dir, out.dir)
	if s := out.run(nil, "status", "--porcelain"); s != "" {
		g.t.Errorf("status of the clone:\n%s", s)
	}
	return out
}

// Every form of a change gives the commit that git makes of the same files.
func TestGitAgrees(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		g := newGit(t)
		one, two := strings.Repeat("1", 40), strings.Repeat("2", 40)

		// The example of writing.md.
		files := map[string]string{"client/http.go": httpGo, "client/retry.go": retryOld}
		first := e.create(in(root, text("client/http.go", httpGo), text("client/retry.go", retryOld)))
		g.same(e, first, "a change", files)
		call := exampleCall(first.ChangesetID)
		call.Changes[1] = call.Changes[1].base(retryOld)
		out := e.create(call)
		files["client/http.go"], files["client/retry.go"] = httpNew, retryNew
		g.same(e, out, call.Message, files)

		// commit makes the call on top of out and compares.
		commit := func(changes []Change, sent map[string]string, deleted ...string) {
			t.Helper()
			call := in(out.ChangesetID, changes...)
			out = e.create(call)
			maps.Copy(files, sent)
			for _, p := range deleted {
				delete(files, p)
			}
			g.same(e, out, call.Message, files)
		}

		commit([]Change{
			text("run.sh", "#!/bin/sh\n").as("exec"),
			text("link", "client/http.go").as("link"),
			{Path: "lib", SubmoduleID: one},
			{Path: "up", ContentID: e.upload("caf\xe9\r\nuploaded\x00")},
			text("swap1", "s1\n"), text("swap2", "s2\n"),
			text("dir/x", "x\n"), text("file", "f\n"),
			text("old.auto", "x\r\ny\r\n"), text("win", "a\r\nb\r\n"), text("mixed", "a\r\nb\n"),
			text("p%20q", "space\n"),
		}, map[string]string{
			"run.sh": "exec #!/bin/sh\n", "link": "link client/http.go", "lib": "submodule " + one,
			"up": "caf\xe9\r\nuploaded\x00", "swap1": "s1\n", "swap2": "s2\n", "dir/x": "x\n", "file": "f\n",
			"old.auto": "x\r\ny\r\n", "win": "a\r\nb\r\n", "mixed": "a\r\nb\n", "p%20q": "space\n",
		})

		// Without .gitattributes the line ends of a file stay, for edits and
		// for a whole text.
		commit([]Change{edit("win", "a\nb\n", "a\nc\n"), edit("mixed", "b\n", "c\n")},
			map[string]string{"win": "a\r\nc\r\n", "mixed": "a\r\nc\n"})
		commit([]Change{text("win", "z\nz\n").base("a\r\nc\r\n")}, map[string]string{"win": "z\r\nz\r\n"})

		// Moves, a swap, new modes, a file for a directory and the reverse.
		commit([]Change{
			from("moved/http.go", out.ChangesetID, "client/http.go"), {Path: "client/http.go", Delete: true},
			from("swap1", out.ChangesetID, "swap2").base("s1\n"), from("swap2", out.ChangesetID, "swap1").base("s2\n"),
			from("client/retry.go", out.ChangesetID, "client/retry.go").as("exec"),
			{Path: "dir/x", Delete: true}, text("dir", "now a file\n"),
			{Path: "file", Delete: true}, text("file/y", "y\n"),
			text("link", "a file\n").as("file").base("client/http.go"),
			{Path: "lib", SubmoduleID: two},
			from("lib2", out.ChangesetID, "lib"),
			from("run.sh", out.ChangesetID, "run.sh").as("file"),
			from("link2", out.ChangesetID, "link"),
		}, map[string]string{
			"moved/http.go": httpNew, "swap1": "s2\n", "swap2": "s1\n", "client/retry.go": "exec " + retryNew,
			"dir": "now a file\n", "file/y": "y\n", "link": "a file\n", "lib": "submodule " + two,
			"lib2": "submodule " + one, "run.sh": "#!/bin/sh\n", "link2": "link client/http.go",
		}, "client/http.go", "dir/x", "file")

		// .gitattributes of the same call applies, as in git add.
		attributes := "*.bat text eol=crlf\n*.auto text=auto\n*.dat -text\n"
		call = in(out.ChangesetID,
			text(".gitattributes", attributes), text("x.bat", "a\r\nb\r\n"), text("new.auto", "a\r\n"),
			// The stored file has CRLF, so git keeps it.
			edit("old.auto", "y", "z"), text("keep.dat", "a\r\n"), text("sub/y.bat", "c\r\n"))
		normalized := e.create(call)
		if want := []string{"x.bat", "new.auto", "sub/y.bat"}; !slices.Equal(normalized.NormalizedPaths, want) {
			t.Errorf("normalized %q", normalized.NormalizedPaths)
		}
		if s := normalized.Text(); !strings.Contains(s, "\n== line ends changed to LF by .gitattributes: x.bat, new.auto, sub/y.bat\n") {
			t.Errorf("%q", s)
		}
		maps.Copy(files, map[string]string{
			".gitattributes": attributes, "x.bat": "a\r\nb\r\n", "new.auto": "a\r\n", "old.auto": "x\r\nz\r\n",
			"keep.dat": "a\r\n", "sub/y.bat": "c\r\n",
		})
		g.same(e, normalized, call.Message, files)
		stored := e.tree(normalized.ChangesetID)
		if stored["x.bat"] != "a\nb\n" || stored["new.auto"] != "a\n" || stored["old.auto"] != "x\r\nz\r\n" || stored["keep.dat"] != "a\r\n" {
			t.Errorf("%q", stored)
		}

		// New names that differ only in case from deleted ones, an empty file and
		// a path in the percent form.
		out = normalized
		commit([]Change{
			from("moved/HTTP.go", out.ChangesetID, "moved/http.go"), {Path: "moved/http.go", Delete: true},
			{Path: "file/y", Delete: true}, text("File/y", "Y\n"),
			text("empty", ""), text("/caf%C3%A9", "accent\n"),
		}, map[string]string{"moved/HTTP.go": httpNew, "File/y": "Y\n", "empty": "", "café": "accent\n"},
			"moved/http.go", "file/y")

		// The name of a directory that stays counts too.
		r := e.refused(e.ana, in(out.ChangesetID, text("MOVED/new", "")), format.ErrInvalid)
		if f := r.Details["paths"].([]Fault)[0]; f.Reason != "case_clash" || f.Other != "moved" {
			t.Errorf("%+v", f)
		}

		// A new name must be UTF-8. The percent form is for old ones.
		r = e.refused(e.ana, in(out.ChangesetID, text("/caf%E9", "x")), format.ErrInvalid)
		if got := reasonsOf(r); !slices.Equal(got, []string{"/caf%E9 path"}) {
			t.Errorf("%q", got)
		}

		clone := g.clone()
		if b, err := os.ReadFile(filepath.Join(clone.dir, "x.bat")); err != nil || string(b) != "a\r\nb\r\n" {
			t.Errorf("%q %v", b, err)
		}
	})
}

// git, with the same key, name and time, writes the same signed commit.
func TestSignedAsGitSigns(t *testing.T) {
	_, err := exec.LookPath("ssh-keygen")
	taltest.Need(t, err == nil, "ssh-keygen")
	each(t, func(t *testing.T, e *env) {
		keys := t.TempDir()
		key := filepath.Join(keys, "key")
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "tal", "-f", key).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v\n%s", err, out)
		}
		e.m.key = readKey(t, key)
		call := in(root, text("a", "a\n"))
		call.Time = ptr(time.Now().Unix() - 100)
		out := e.create(call)

		g := newGit(t)
		tree := g.add(map[string]string{"a": "a\n"})
		g.date = "@" + strconv.FormatInt(*call.Time, 10) + " +0000"
		id := g.run(line(call.Message), "-c", "gpg.format=ssh", "-c", "user.signingKey="+key, "commit-tree", "-S", tree, "-F", "-")
		if id != out.GitID.String() {
			t.Fatalf("git signs %s, the server %s:\n%s", id, out.GitID, g.run(nil, "cat-file", "commit", id))
		}
		public, err := os.ReadFile(key + ".pub")
		e.must(err)
		allowed := filepath.Join(keys, "allowed")
		e.must(os.WriteFile(allowed, append([]byte("ana@example.com "), public...), 0o600))
		g.run(nil, "-c", "gpg.ssh.allowedSignersFile="+allowed, "verify-commit", id)
	})
}

// readKey reads an OpenSSH private key file without a passphrase.
func readKey(t *testing.T, path string) ed25519.PrivateKey {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(b)
	if block == nil {
		t.Fatal("no key")
	}
	rest := bytes.TrimPrefix(block.Bytes, []byte("openssh-key-v1\x00"))
	next := func() []byte {
		n := binary.BigEndian.Uint32(rest)
		f := rest[4 : 4+n]
		rest = rest[4+n:]
		return f
	}
	next() // cipher
	next() // kdf
	next() // its options
	rest = rest[4:]
	next() // public key
	rest = next()[8:]
	next() // type
	next() // public key
	return ed25519.PrivateKey(next())
}
