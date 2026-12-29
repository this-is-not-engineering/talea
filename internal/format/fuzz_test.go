package format

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// The seeds are in testdata/fuzz/.

func FuzzRecord(f *testing.F) {
	f.Fuzz(func(t *testing.T, b []byte) {
		if r, err := DecodeRecord(b); err == nil && !bytes.Equal(r.Encode(), b) {
			t.Errorf("%x encodes to %x", b, r.Encode())
		}
	})
}

func FuzzTag(f *testing.F) {
	f.Fuzz(func(t *testing.T, b []byte) {
		if r, err := DecodeTagRecord(b); err == nil && !bytes.Equal(r.Encode(), b) {
			t.Errorf("%x encodes to %x", b, r.Encode())
		}
		if target, kind, tail, err := SplitTag(b); err == nil && !bytes.Equal(TagBytes(target, kind, tail), b) {
			t.Errorf("tag %q does not come back", b)
		}
		CutTagSignature(b)
	})
}

func FuzzChanges(f *testing.F) {
	f.Fuzz(func(t *testing.T, b []byte) {
		changes, err := DecodeChanges(b)
		if err != nil {
			return
		}
		if got, err := EncodeChanges(changes); err != nil || !bytes.Equal(got, b) {
			t.Errorf("%x encodes to %x, %v", b, got, err)
		}
	})
}

func FuzzTreeNode(f *testing.F) {
	f.Fuzz(func(t *testing.T, b []byte) {
		if n, err := DecodeNode(b); err == nil && !bytes.Equal(EncodeNode(n), b) {
			t.Errorf("%x encodes to %x", b, EncodeNode(n))
		}
	})
}

func FuzzSplitCommit(f *testing.F) {
	f.Fuzz(func(t *testing.T, b []byte) {
		tree, parents, tail, err := SplitCommit(b)
		if err != nil {
			return
		}
		if !bytes.Equal(CommitBytes(tree, parents, tail), b) {
			t.Errorf("%q does not come back", b)
		}
		Unsigned(tail)
		_, _ = Restamp(tail, Ident{"a", "b", 1})
	})
}

func FuzzPath(f *testing.F) {
	full := os.Getenv("TAL_TEST_FULL") != ""
	f.Fuzz(func(t *testing.T, path []byte, mode byte) {
		m := Mode(mode % 5)
		tool, push := CheckToolPath(path, m) == nil, CheckPath(path, m) == nil
		if full && m != ModeDeleted && len(path) > 0 && len(path) <= MaxPath && bytes.IndexByte(path, 0) < 0 && bytes.IndexByte(path, '/') < 0 {
			if refused := gitRefusesName(t, path, m); refused == push {
				t.Errorf("%q mode %d: we say %v, git says %v", path, m, push, !refused)
			}
		}
		if tool && !push {
			t.Errorf("%q: the tool API accepts what a push refuses", path)
		}
		if !push {
			return
		}
		for _, name := range strings.Split(string(path), "/") {
			if name == "" || name == "." || name == ".." || strings.EqualFold(name, ".git") || strings.IndexByte(name, 0) >= 0 {
				t.Errorf("accepted %q", path)
			}
		}
		if len(path) > MaxPath || tool && (!utf8.Valid(path) || bytes.ContainsAny(path, "\n\t\x7f")) {
			t.Errorf("accepted %q", path)
		}
	})
}

// gitRefusesName asks git fsck about a tree with this one entry.
func gitRefusesName(t *testing.T, name []byte, m Mode) bool {
	r := newRepo(t)
	blob := r.write("blob", []byte("# nothing\n"))
	target := blob
	switch m {
	case ModeSubmodule:
		target = GitID{1}
	case ModeDir:
		target = r.write("tree", append([]byte("100644 f\x00"), blob[:]...))
	}
	r.write("tree", append(append([]byte(gitModes[m]+" "), name...), append([]byte{0}, target[:]...)...))
	out, _ := r.command("", "fsck", "--strict", "--no-dangling", "--no-progress").CombinedOutput()
	return fsckFault.Match(out)
}

func FuzzRefName(f *testing.F) {
	var r *repo
	if os.Getenv("TAL_TEST_FULL") != "" {
		x := newRepo(f)
		r = &x
	}
	f.Fuzz(func(t *testing.T, name string) {
		if CheckRefName(name) != nil {
			return
		}
		if !strings.HasPrefix(name, "refs/heads/") && !strings.HasPrefix(name, "refs/tags/") ||
			len(name) > 512 || !utf8.ValidString(name) || strings.ContainsAny(name, " ~^:?*[\\\n\x00") || strings.Contains(name, "..") {
			t.Errorf("accepted %q", name)
		}
		if r != nil {
			if err := r.command("", "check-ref-format", name).Run(); err != nil {
				t.Errorf("git refuses %q: %v", name, err)
			}
		}
	})
}

func FuzzIdent(f *testing.F) {
	full := os.Getenv("TAL_TEST_FULL") != ""
	f.Fuzz(func(t *testing.T, name, email string) {
		tail, err := NewTail(Ident{name, email, 1}, Ident{name, email, 1}, "m")
		if (err == nil) != (CheckName(name) == nil && CheckName(email) == nil) {
			t.Fatalf("%q %q: %v", name, email, err)
		}
		if err != nil {
			return
		}
		lines := strings.Split(string(tail), "\n")
		if len(lines) != 5 {
			t.Fatalf("%q %q made %d lines", name, email, len(lines))
		}
		line, ok := strings.CutPrefix(lines[0], "author ")
		if !ok || CheckIdentLine([]byte(line)) != nil {
			t.Errorf("git does not take %q", lines[0])
		}
		if full {
			r := newRepo(t)
			r.write("tree", nil)
			r.git(string(CommitBytes((&Node{}).GitID(), nil, tail)), "hash-object", "-t", "commit", "-w", "--stdin")
		}
	})
}

func FuzzApplyDiff(f *testing.F) {
	names := []string{"a", "a-b", "a.c", "b", "c"}
	f.Fuzz(func(t *testing.T, one, two []byte) {
		nodes := map[ID]*Node{}
		load := func(id ID) (*Node, error) { return nodes[id], nil }
		blob := func(id ID) (Blob, error) { return Blob{GitID{id[0], 1}, uint64(id[0])}, nil }
		// Each three bytes are one file: a path of up to three names, a mode and
		// a content.
		build := func(b []byte) *Node {
			root := &Node{}
			for ; len(b) >= 3; b = b[3:] {
				path := names[int(b[0])%5]
				for k := int(b[0]) / 5 % 3; k > 0; k-- {
					path += "/" + names[(int(b[1])>>(2*k))%5]
				}
				c := Change{Path: []byte(path), Mode: Mode(1 + b[1]%4), Blob: ID{b[2] % 4}}
				if c.Mode == ModeSubmodule {
					c.Blob, c.Link = ID{}, GitID{1 + b[2]%4}
				}
				// A file that does not fit the tree so far is left out.
				next, written, err := Apply(root, []Change{c}, load, blob)
				if err != nil {
					continue
				}
				for _, n := range written {
					nodes[n.ID()] = n
				}
				root = next
			}
			return root
		}
		base, x := build(one), build(two)
		changes, err := Diff(base, x, load)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := EncodeChanges(changes); err != nil {
			t.Fatalf("Diff gave a list that is not valid: %v", err)
		}
		if !slices.IsSortedFunc(changes, func(a, b Change) int { return bytes.Compare(a.Path, b.Path) }) {
			t.Fatal("not sorted")
		}
		got, _, err := Apply(base, changes, load, blob)
		if err != nil {
			t.Fatal(err)
		}
		if got.ID() != x.ID() {
			t.Errorf("apply(base, diff(base, x)) != x for %x %x", one, two)
		}
	})
}

func FuzzPointer(f *testing.F) {
	f.Fuzz(func(t *testing.T, b []byte) {
		p, ok := ParsePointer(b)
		if !ok {
			return
		}
		again, ok := ParsePointer(FormatPointer(p))
		if !ok || again != p || len(b) >= 1024 || p.Size < 0 {
			t.Errorf("%q: %+v", b, p)
		}
	})
}
