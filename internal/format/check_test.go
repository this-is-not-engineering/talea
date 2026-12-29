package format

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	lfsHead = "version https://git-lfs.github.com/spec/v1\n"
	lfsOID  = "sha256:4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393"
)

var pointerSeeds = []struct {
	text string
	ok   bool
}{
	{lfsHead + "oid " + lfsOID + "\nsize 12345\n", true},
	{lfsHead + "oid " + lfsOID + "\nsize 0", true},
	{"version https://hawser.github.com/spec/v1\noid " + lfsOID + "\nsize 1\n", true},
	{"version http://git-media.io/v/2\noid " + lfsOID + "\nsize 1\n", true},
	{strings.ReplaceAll(lfsHead+"oid "+lfsOID+"\nsize 1\n", "\n", "\r\n"), true},
	{"\n\n" + lfsHead + "\noid " + lfsOID + "\n\nsize 1\n\n", true},
	{lfsHead + "ext-0-foo " + lfsOID + "\next-1-bar " + lfsOID + "\noid " + lfsOID + "\nsize 1\n", true},
	{lfsHead + "ext-0-foo " + lfsOID + "\next-0-bar " + lfsOID + "\noid " + lfsOID + "\nsize 1\n", false},
	{lfsHead + "ext-10-foo " + lfsOID + "\noid " + lfsOID + "\nsize 1\n", false},
	{lfsHead + "oid " + strings.ToUpper(lfsOID) + "\nsize 1\n", false},
	{lfsHead + "oid " + lfsOID[:70] + "\nsize 1\n", false},
	{lfsHead + "oid " + lfsOID + "\nsize -1\n", false},
	{lfsHead + "oid " + lfsOID + "\nsize 1\nmore x\n", false},
	{lfsHead + "oid " + lfsOID + "\nsize  1\n", false},
	{lfsHead + "oid " + lfsOID + "\n", false},
	{"version https://example.com/spec/v1\noid " + lfsOID + "\nsize 1\n", false},
	{"hello\n", false},
}

func TestPointer(t *testing.T) {
	p, ok := ParsePointer([]byte(pointerSeeds[0].text))
	if !ok || p.Size != 12345 || !bytes.Equal(FormatPointer(p), []byte(pointerSeeds[0].text)) {
		t.Errorf("round trip: %v %v", p, ok)
	}
	// Here the design is stricter than git-lfs: an empty file, 1,024 bytes, and
	// an ext line after the oid.
	long := pointerSeeds[0].text + strings.Repeat("\n", 1024)
	late := lfsHead + "oid " + lfsOID + "\next-0-foo " + lfsOID + "\nsize 1\n"
	for _, s := range []string{"", long, late} {
		if _, ok := ParsePointer([]byte(s)); ok {
			t.Errorf("not refused: %q", s)
		}
	}
}

func refused(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("%s: got %v, want %v", what, err, want)
	}
}

func TestIDText(t *testing.T) {
	var id ID
	var git GitID
	var row RowID
	good := strings.Repeat("0a", 32)
	if err := id.UnmarshalText([]byte(good)); err != nil || id.String() != good {
		t.Fatal(err)
	}
	if b, _ := id.MarshalText(); string(b) != good {
		t.Fatal(string(b))
	}
	if err := row.UnmarshalText([]byte(good[:32])); err != nil || row.String() != good[:32] {
		t.Fatal(err)
	}
	refused(t, "capitals", id.UnmarshalText([]byte(strings.ToUpper(good))), ErrInvalid)
	refused(t, "short", id.UnmarshalText([]byte(good[:62])), ErrInvalid)
	refused(t, "a git id as long as an id", git.UnmarshalText([]byte(good)), ErrInvalid)
	refused(t, "not hex", row.UnmarshalText([]byte(strings.Repeat("g", 32))), ErrInvalid)

	h := NewContentHash(3)
	h.Write([]byte("ab"))
	_, _, err := h.Sum()
	refused(t, "too few bytes", err, ErrInvalid)
}

func TestToolRules(t *testing.T) {
	for _, s := range []string{"", " a", "a ", "a<b", "a>b", "a\nb", "a\x00", "a\u0085", "\xff", strings.Repeat("n", 256)} {
		refused(t, "name "+s, CheckName(s), ErrInvalid)
	}
	for _, s := range []string{"", "a\x00", "\xff", strings.Repeat("m", MaxMessage+1)} {
		refused(t, "message", CheckMessage(s), ErrInvalid)
	}
	now := time.Unix(1_700_000_000, 0)
	for _, d := range []time.Duration{0, 15 * time.Minute, -24 * time.Hour} {
		if err := CheckTime(now.Add(d), now); err != nil {
			t.Error(err)
		}
	}
	for _, d := range []time.Duration{time.Millisecond, 16 * time.Minute, -25 * time.Hour} {
		refused(t, d.String(), CheckTime(now.Add(d), now), ErrInvalid)
	}

	who := Ident{"A", "a@b", 1}
	for _, bad := range []Ident{{"A>\nparent x", "a@b", 1}, {"A", "a>\ncommitter", 1}, {"A", "a@b", -1}} {
		_, err := NewTail(bad, who, "m")
		refused(t, "author", err, ErrInvalid)
		_, err = NewTail(who, bad, "m")
		refused(t, "committer", err, ErrInvalid)
		_, err = Restamp([]byte("author A <a> 1 +0000\n"), bad)
		refused(t, "restamp", err, ErrInvalid)
		_, err = NewTagTail("v1", bad, "m")
		refused(t, "tagger", err, ErrInvalid)
	}
	_, err := NewTail(who, who, "")
	refused(t, "empty message", err, ErrInvalid)
	_, err = NewTagTail("a..b", who, "m")
	refused(t, "tag name", err, ErrInvalid)
	_, err = Restamp([]byte("committer A <a> 1 +0000\n"), who)
	refused(t, "no author", err, ErrInvalid)
}

func TestTails(t *testing.T) {
	for _, s := range []string{"", "committer x\n", "author x", "author x\x00\n\nm"} {
		refused(t, "tail "+s, CheckTail([]byte(s)), ErrInvalid)
	}
	refused(t, "tag tail", CheckTagTail([]byte("author x\n")), ErrInvalid)
	big := append([]byte("author x\n\n"), make([]byte, MaxTail)...)
	refused(t, "17 MiB", CheckTail(big), ErrTooLarge)

	signed := []byte("author a\ncommitter c\n\nm\n")
	with := AppendHeader(signed, "gpgsig", []byte("-----BEGIN SSH SIGNATURE-----\nabc\n-----END SSH SIGNATURE-----\n"))
	want := "author a\ncommitter c\ngpgsig -----BEGIN SSH SIGNATURE-----\n abc\n -----END SSH SIGNATURE-----\n\nm\n"
	if string(with) != want {
		t.Errorf("%q", with)
	}
	if got := Unsigned(with); !bytes.Equal(got, signed) {
		t.Errorf("%q", got)
	}
	if got := AppendHeader([]byte("author a\n"), "x-duplicate", []byte("2")); string(got) != "author a\nx-duplicate 2\n" {
		t.Errorf("%q", got)
	}
}

func TestSplitRefuses(t *testing.T) {
	tree := "tree " + strings.Repeat("a", 40) + "\n"
	parent := "parent " + strings.Repeat("b", 40) + "\n"
	for _, s := range []string{"", "tree abc\nauthor x\n", strings.ToUpper(tree) + "author x\n", tree + "parent 12\nauthor x\n", tree + "committer x\n", tree + parent} {
		_, _, _, err := SplitCommit([]byte(s))
		refused(t, "commit "+s, err, ErrInvalid)
	}
	_, _, _, err := SplitCommit([]byte(tree + strings.Repeat(parent, MaxParents+1) + "author x\n"))
	refused(t, "1,025 parents", err, ErrTooLarge)
	object := "object " + strings.Repeat("a", 40) + "\n"
	for _, s := range []string{"", object + "type tree\ntag x\n", object + "type blob\ntag x\n", object + "type commit\nauthor x\n"} {
		_, _, _, err := SplitTag([]byte(s))
		refused(t, "tag "+s, err, ErrInvalid)
	}
}

func TestReadTree(t *testing.T) {
	id := strings.Repeat("\x01", 20)
	none := strings.Repeat("\x00", 20)
	blob := func(GitID) (ID, uint64, error) { return ID{1}, 2, nil }
	child := &Node{Entries: []Entry{{Name: []byte("f"), Mode: ModeFile, ID: ID{1}, Git: GitID{1}}}}
	dir := func(g GitID) (*Node, error) {
		if g == child.GitID() {
			return child, nil
		}
		return &Node{}, nil
	}
	for _, s := range []string{
		"100644 a", "100644 a\x00short", "10064x a\x00" + id, "104755 a\x00" + id, "140000 a\x00" + id, "644 a\x00" + id,
		"100644 .git\x00" + id, "100644 \x00" + id, "100644 a/b\x00" + id, "100644 a\x00" + id + "100755 a\x00" + id, "160000 m\x00" + none,
		"120000 .gitmodules\x00" + id,
	} {
		_, err := ReadTree([]byte(s), blob, dir)
		refused(t, s, err, ErrInvalid)
	}
	g := child.GitID()
	n, err := ReadTree([]byte("040000 d\x00"+string(g[:])+"100664 f\x00"+id+"40000 z\x00"+id), blob, dir)
	if err != nil {
		t.Fatal(err)
	}
	// z holds no file, so it gives no entry, and the received form is kept.
	if len(n.Entries) != 2 || n.Entries[1].Mode != ModeFile || n.Received == nil || n.Mode() != ModeDirReceived || *n.GitTree() != *n.Received {
		t.Errorf("%+v", n)
	}
}

func TestChangeLists(t *testing.T) {
	file := func(p string) Change { return Change{Path: []byte(p), Mode: ModeFile, Blob: ID{1}} }
	gone := func(p string) Change { return Change{Path: []byte(p)} }
	for _, ok := range [][]Change{
		{gone("a"), file("a-b"), file("a/x")},
		{file("a"), gone("a.c"), gone("a/x"), gone("a/y")},
	} {
		if _, err := EncodeChanges(ok); err != nil {
			t.Error(err)
		}
	}
	for _, bad := range [][]Change{
		{file("a"), file("a-b"), file("a/x")},
		{gone("a"), gone("a/b/c")},
		{file("a"), file("a/b"), file("a/b/c")},
		{file("b"), file("a")},
		{file(".git/x")},
		{{Path: []byte("m"), Mode: ModeSubmodule}},
		{{Path: []byte("d"), Mode: ModeDir}},
		{file(strings.Repeat("a/", 1024) + "a")},
	} {
		_, err := EncodeChanges(bad)
		refused(t, string(bad[0].Path), err, ErrInvalid)
	}
	_, err := DecodeChanges([]byte{0xff, 0xff, 0xff, 0xff})
	refused(t, "a count without bytes", err, ErrInvalid)
	_, err = DecodeRecord([]byte{9})
	refused(t, "unknown record", err, ErrUnknown)
	_, err = DecodeRecord(append((&Record{}).Encode(), 8))
	refused(t, "unknown part", err, ErrUnknown)
	_, err = DecodeRecord((&Record{Parents: make([]ID, MaxParents+1)}).Encode())
	refused(t, "1,025 parents", err, ErrTooLarge)

	key := make([]byte, 32)
	tail := []byte("author a\n")
	_, err = (&Changeset{Tail: tail}).Seal(key[:31])
	refused(t, "short key", err, ErrInvalid)
	_, err = (&Changeset{Tail: tail, Parents: make([]ID, MaxParents+1)}).Seal(key)
	refused(t, "1,025 parents", err, ErrTooLarge)
	_, err = (&Tag{Kind: 3, Tail: []byte("tag a\n")}).Seal(key)
	refused(t, "target kind", err, ErrUnknown)
}

func TestApplyRefuses(t *testing.T) {
	blobs := func(ID) (Blob, error) { return Blob{GitID{1}, 1}, nil }
	nodes := map[ID]*Node{}
	load := func(id ID) (*Node, error) { return nodes[id], nil }
	file := func(p string, b byte) Change { return Change{Path: []byte(p), Mode: ModeFile, Blob: ID{b}} }
	root, written, err := Apply(&Node{}, []Change{file("d/f", 1), file("f", 1)}, load, blobs)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range written {
		nodes[n.ID()] = n
	}
	for what, c := range map[string]Change{
		"delete nothing":      {Path: []byte("x")},
		"delete a directory":  {Path: []byte("d")},
		"below a file":        file("f/x", 1),
		"over a directory":    file("d", 1),
		"the same again":      file("f", 1),
		"delete below a file": {Path: []byte("f/x")},
		"delete in nothing":   {Path: []byte("x/y")},
	} {
		_, _, err := Apply(root, []Change{c}, load, blobs)
		refused(t, what, err, ErrInvalid)
	}
	// The last file of a directory takes the directory with it.
	empty, written, err := Apply(root, []Change{{Path: []byte("d/f")}, {Path: []byte("f")}}, load, blobs)
	if err != nil || len(empty.Entries) != 0 || len(written) != 1 || empty.ID().String()[:8] != "a665e6b1" {
		t.Error(empty, len(written), err)
	}
}

// 9 small trees that describe 25 billion paths.
func TestDiffStopsAtTheLimit(t *testing.T) {
	nodes := map[ID]*Node{}
	load := func(id ID) (*Node, error) { return nodes[id], nil }
	tree := func(mode Mode, id ID, git GitID) (*Node, ID) {
		n := &Node{}
		for c := byte('a'); c < 'a'+20; c++ {
			n.Entries = append(n.Entries, Entry{Name: []byte{c}, Mode: mode, ID: id, Git: git})
		}
		nodes[n.ID()] = n
		return n, n.ID()
	}
	n, id := tree(ModeFile, ID{1}, GitID{1})
	for range 8 {
		n, id = tree(ModeDir, id, n.GitID())
	}
	_, err := Diff(&Node{}, n, load)
	refused(t, "25 billion paths", err, ErrTooLarge)

	// The same files in another form at each level: no change, and no walk
	// without end.
	other, id := tree(ModeFile, ID{1}, GitID{2})
	for range 8 {
		other, id = tree(ModeDir, id, other.GitID())
	}
	_ = id
	same := func(id ID) (*Node, error) { return nodes[id], nil }
	diff, err := Diff(n, other, same)
	if err != nil || len(diff) != 0 {
		t.Error(len(diff), err)
	}
}

func TestRewriterRefusesATakenName(t *testing.T) {
	root := &Node{Entries: []Entry{
		{Name: []byte("a"), Mode: ModeSubmodule, Git: GitID{1}},
		{Name: []byte("b"), Mode: ModeSubmodule, Git: GitID{2}},
	}}
	r := &Rewriter{Name: func(p []byte) []byte {
		if string(p) == "a" {
			return []byte("b")
		}
		return nil
	}}
	_, _, err := r.Tree(root)
	refused(t, "taken name", err, ErrInvalid)
}

func TestDamage(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	gitTree := GitID{3}
	c := &Changeset{
		Parents: []ID{{1}},
		Tail:    []byte("author a\ngpgsig x\n\nm\n"),
		GitTree: &gitTree,
		Changes: []Change{{Path: []byte("f"), Mode: ModeFile, Blob: ID{2}}},
	}
	p, err := c.Seal(key)
	if err != nil {
		t.Fatal(err)
	}
	id := p.ID()
	damage := map[string]func(*Changeset){
		"parent":      func(c *Changeset) { c.Parents = []ID{{9}} },
		"tail":        func(c *Changeset) { c.Tail = []byte("author b\ngpgsig x\n\nm\n") },
		"signature":   func(c *Changeset) { c.Tail = []byte("author a\ngpgsig y\n\nm\n") },
		"git tree":    func(c *Changeset) { c.GitTree = &GitID{4} },
		"no git tree": func(c *Changeset) { c.GitTree = nil },
		"change":      func(c *Changeset) { c.Changes = nil },
	}
	for what, f := range damage {
		for _, kept := range []*Proof{nil, p} {
			other := *c
			f(&other)
			_, err := other.Verify(id, key, kept)
			refused(t, what, err, ErrDamaged)
		}
	}
	// With a signature that the record does not prove, the tail must be unsigned.
	erased := *p
	erased.Salts.SignedTail = nil
	_, err = c.Verify(id, key, &erased)
	refused(t, "signature after its erasure", err, ErrDamaged)
	un := *c
	un.Tail = Unsigned(c.Tail)
	if got, err := un.Verify(id, key, &erased); err != nil || !slices.Equal(got, []string{"signed_tail"}) {
		t.Error(got, err)
	}
	short := *p
	short.Record = p.Record[:len(p.Record)-1]
	_, err = c.Verify(id, key, &short)
	refused(t, "record", err, ErrDamaged)

	next := *c
	next.Parents = []ID{{9}}
	_, err = c.Erase(key, nil, &next)
	refused(t, "another parent", err, ErrInvalid)

	tag := &Tag{TargetChangeset, ID{1}, []byte("tag v\n")}
	tp, err := tag.Seal(key)
	if err != nil {
		t.Fatal(err)
	}
	changed := &Tag{TargetChangeset, ID{1}, []byte("tag w\n")}
	_, err = changed.Verify(tp.ID(), key, tp)
	refused(t, "tag tail", err, ErrDamaged)
	gone, err := tag.Erase(key, nil, changed)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := changed.Verify(tp.ID(), key, gone); err != nil || !slices.Equal(got, []string{"tail"}) {
		t.Error(got, err)
	}
	_, err = (&Tag{TargetTag, ID{1}, changed.Tail}).Verify(tp.ID(), key, gone)
	refused(t, "tag target", err, ErrDamaged)
	_, err = tag.Erase(key, nil, &Tag{TargetChangeset, ID{2}, changed.Tail})
	refused(t, "another target", err, ErrInvalid)
}
