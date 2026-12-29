package format

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type hexBytes []byte

func (h *hexBytes) UnmarshalText(b []byte) error {
	out, err := hex.DecodeString(string(b))
	*h = append(hexBytes{}, out...)
	return err
}

type vChange struct {
	Path      hexBytes
	Mode      Mode
	ID        ID
	GitCommit GitID `json:"git_commit"`
}

type vChangeset struct {
	Note           string
	Parents        []ID
	Tail           hexBytes
	GitTree        *GitID `json:"git_tree"`
	Changes        []vChange
	ChangesBytes   hexBytes `json:"changes_bytes"`
	TailSalt       hexBytes `json:"tail_salt"`
	ChangesSalt    hexBytes `json:"changes_salt"`
	GitTreeSalt    hexBytes `json:"git_tree_salt"`
	SignedTailSalt hexBytes `json:"signed_tail_salt"`
	Record         hexBytes
	ID             ID
	GitCommitID    GitID   `json:"git_commit_id"`
	GitParents     []GitID `json:"git_parents"`
	RootTreeID     ID      `json:"root_tree_id"`
	RootGitTreeID  GitID   `json:"root_git_tree_id"`
	Erased         []string
}

func (v vChangeset) changeset() *Changeset {
	c := &Changeset{Parents: v.Parents, Tail: v.Tail, GitTree: v.GitTree}
	for _, x := range v.Changes {
		c.Changes = append(c.Changes, Change{Path: x.Path, Mode: x.Mode, Blob: x.ID, Link: x.GitCommit})
	}
	return c
}

func saltOf(b hexBytes) *Salt {
	if b == nil {
		return nil
	}
	s := Salt(b)
	return &s
}

func (v vChangeset) salts() Salts {
	return Salts{Tail: saltOf(v.TailSalt), Changes: saltOf(v.ChangesSalt), GitTree: saltOf(v.GitTreeSalt), SignedTail: saltOf(v.SignedTailSalt)}
}

type vTree struct {
	Bytes      hexBytes
	ID         ID
	GitID      GitID    `json:"git_id"`
	RawGitTree hexBytes `json:"raw_git_tree"`
	Entries    []struct {
		Name  hexBytes
		Mode  Mode
		ID    ID
		GitID GitID `json:"git_id"`
		Size  uint64
	}
}

type vectors struct {
	PoolKey  hexBytes `json:"pool_key"`
	Contents []struct {
		Bytes hexBytes
		ID    ID
		GitID GitID `json:"git_id"`
	}
	Trees      []vTree
	Changesets []vChangeset
	Tags       []struct {
		Target       ID
		TargetKind   TargetKind `json:"target_kind"`
		Tail         hexBytes
		TailSalt     hexBytes `json:"tail_salt"`
		Record       hexBytes
		ID           ID
		GitTarget    GitID    `json:"git_target"`
		GitTagID     GitID    `json:"git_tag_id"`
		UnsignedTail hexBytes `json:"unsigned_tail"`
	}
	Erased      []vChangeset
	HeaderRules []struct {
		Tail, Unsigned, Restamped hexBytes
		Committer                 string
	} `json:"header_rules"`
	Refused []struct {
		Kind, Note string
		Bytes      hexBytes
	}
	Paths []struct {
		Path        hexBytes
		Mode        Mode
		Native, Git bool
	}
	Refs []struct {
		Name  hexBytes
		Valid bool
	}
}

func loadVectors(t testing.TB) *vectors {
	t.Helper()
	b, err := os.ReadFile("testdata/format-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	v := &vectors{}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
	for name, n := range map[string]int{"contents": len(v.Contents), "trees": len(v.Trees), "changesets": len(v.Changesets), "tags": len(v.Tags),
		"erased": len(v.Erased), "header_rules": len(v.HeaderRules), "refused": len(v.Refused), "paths": len(v.Paths), "refs": len(v.Refs)} {
		if n == 0 {
			t.Fatalf("no %s in the vector file", name)
		}
	}
	return v
}

// store has the nodes and contents of the vectors.
type store struct {
	nodes map[ID]*Node
	blobs map[ID]Blob
}

func (s *store) load(id ID) (*Node, error) {
	if n := s.nodes[id]; n != nil {
		return n, nil
	}
	return nil, invalid("no node %s", id)
}

func (s *store) blob(id ID) (Blob, error) {
	if b, ok := s.blobs[id]; ok {
		return b, nil
	}
	return Blob{}, invalid("no content %s", id)
}

func vectorStore(t testing.TB, v *vectors) *store {
	s := &store{map[ID]*Node{}, map[ID]Blob{}}
	for _, c := range v.Contents {
		s.blobs[c.ID] = Blob{c.GitID, uint64(len(c.Bytes))}
	}
	for _, x := range v.Trees {
		n, err := DecodeNode(x.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		s.nodes[x.ID] = n
	}
	return s
}

func same(t *testing.T, what string, got, want []byte) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Errorf("%s:\n got %x\nwant %x", what, got, want)
	}
}

func TestVectorFileIsTheDesignFile(t *testing.T) {
	a, err := os.ReadFile("testdata/format-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../../docs/design/format-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("testdata/format-vectors.json differs from docs/design/format-vectors.json")
	}
}

func TestContentVectors(t *testing.T) {
	for _, c := range loadVectors(t).Contents {
		id, git := HashContent(c.Bytes)
		if id != c.ID || git != c.GitID {
			t.Errorf("%x: %s %s", []byte(c.Bytes), id, git)
		}
		h := NewContentHash(uint64(len(c.Bytes)))
		for _, x := range c.Bytes {
			h.Write([]byte{x})
		}
		if id, git, err := h.Sum(); err != nil || id != c.ID || git != c.GitID {
			t.Errorf("streamed %x: %s %s %v", []byte(c.Bytes), id, git, err)
		}
	}
}

func TestTreeVectors(t *testing.T) {
	v := loadVectors(t)
	empty := &Node{}
	byGit := map[GitID]*Node{empty.GitID(): empty}
	for i, x := range v.Trees {
		n := &Node{}
		sizes := map[GitID]Blob{}
		ids := map[GitID]ID{}
		for _, e := range x.Entries {
			n.Entries = append(n.Entries, Entry{Name: e.Name, Mode: e.Mode, ID: e.ID, Git: e.GitID, Size: e.Size})
			sizes[e.GitID], ids[e.GitID] = Blob{e.GitID, e.Size}, e.ID
		}
		if x.RawGitTree != nil {
			n.Received = &x.GitID
		}
		same(t, "node", EncodeNode(n), x.Bytes)
		got, err := DecodeNode(x.Bytes)
		if err != nil {
			t.Fatalf("tree %d: %v", i, err)
		}
		same(t, "node again", EncodeNode(got), x.Bytes)
		if !slices.EqualFunc(got.Entries, n.Entries, func(a, b Entry) bool { return reflect.DeepEqual(a, b) }) {
			t.Errorf("tree %d: entries %+v, want %+v", i, got.Entries, n.Entries)
		}
		if got.ID() != x.ID || got.GitID() != x.GitID {
			t.Errorf("tree %d: %s %s", i, got.ID(), got.GitID())
		}
		raw := []byte(x.RawGitTree)
		if raw == nil {
			raw = got.StandardTree()
		}
		if GitHash("tree", raw) != x.GitID {
			t.Errorf("tree %d: git id of the tree bytes", i)
		}
		read, err := ReadTree(raw,
			func(g GitID) (ID, uint64, error) { return ids[g], sizes[g].Size, nil },
			func(g GitID) (*Node, error) {
				if c := byGit[g]; c != nil {
					return c, nil
				}
				return nil, invalid("child %s not read", g)
			})
		if err != nil {
			t.Fatalf("tree %d: read: %v", i, err)
		}
		same(t, "node of the git tree", EncodeNode(read), x.Bytes)
		byGit[x.GitID] = got
	}
}

func TestChangesetVectors(t *testing.T) {
	v := loadVectors(t)
	s := vectorStore(t, v)
	roots := map[ID]*Node{}
	applied := 0
	for i, x := range v.Changesets {
		c := x.changeset()
		p, err := c.Seal(v.PoolKey)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		same(t, "record", p.Record, x.Record)
		if p.ID() != x.ID {
			t.Errorf("%d: id %s", i, p.ID())
		}
		if !reflect.DeepEqual(p.Salts, x.salts()) {
			t.Errorf("%d: salts differ", i)
		}
		enc, err := EncodeChanges(c.Changes)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		same(t, "changes", enc, x.ChangesBytes)
		dec, err := DecodeChanges(x.ChangesBytes)
		if err != nil || !slices.EqualFunc(dec, c.Changes, func(a, b Change) bool { return reflect.DeepEqual(a, b) }) {
			t.Errorf("%d: decoded changes %+v %v", i, dec, err)
		}
		r, err := DecodeRecord(x.Record)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		same(t, "record again", r.Encode(), x.Record)
		if !slices.Equal(r.Parents, c.Parents) {
			t.Errorf("%d: parents", i)
		}
		for _, kept := range []*Proof{nil, {x.Record, x.salts()}} {
			if erased, err := c.Verify(x.ID, v.PoolKey, kept); err != nil || len(erased) != 0 {
				t.Errorf("%d: verify %v %v", i, erased, err)
			}
		}

		commit := CommitBytes(x.RootGitTreeID, x.GitParents, x.Tail)
		if got := GitHash("commit", commit); got != x.GitCommitID {
			t.Errorf("%d: git commit id %s", i, got)
		}
		tree, parents, tail, err := SplitCommit(commit)
		if err != nil || tree != x.RootGitTreeID || !slices.Equal(parents, x.GitParents) || !bytes.Equal(tail, x.Tail) {
			t.Errorf("%d: split: %v", i, err)
		}

		root, err := s.load(x.RootTreeID)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		roots[x.ID] = root
		base := &Node{}
		if len(c.Parents) > 0 {
			base = roots[c.Parents[0]]
		}
		if root.GitID() != x.RootGitTreeID || !reflect.DeepEqual(root.GitTree(), x.GitTree) {
			t.Errorf("%d: root git tree %s %v", i, root.GitID(), root.GitTree())
		}
		diff, err := Diff(base, root, s.load)
		if err != nil {
			t.Fatalf("%d: diff: %v", i, err)
		}
		if got, err := EncodeChanges(diff); err != nil || !bytes.Equal(got, x.ChangesBytes) {
			t.Errorf("%d: diff %+v %v", i, diff, err)
		}
		// A tree with a received form comes from git, not from Apply.
		if x.GitTree == nil && base.GitTree() == nil {
			got, written, err := Apply(base, c.Changes, s.load, s.blob)
			if err != nil {
				t.Fatalf("%d: apply: %v", i, err)
			}
			if got.ID() != x.RootTreeID {
				t.Errorf("%d: applied root %s", i, got.ID())
			}
			if len(c.Changes) > 0 && written[len(written)-1] != got || len(c.Changes) == 0 && written != nil {
				t.Errorf("%d: written %d nodes", i, len(written))
			}
			applied++
		}
	}
	if applied < 10 {
		t.Fatalf("Apply ran only %d times", applied)
	}
}

func TestTagVectors(t *testing.T) {
	v := loadVectors(t)
	for i, x := range v.Tags {
		tag := &Tag{x.TargetKind, x.Target, x.Tail}
		p, err := tag.Seal(v.PoolKey)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		same(t, "record", p.Record, x.Record)
		if p.ID() != x.ID || !reflect.DeepEqual(p.Salts, Salts{Tail: saltOf(x.TailSalt)}) {
			t.Errorf("%d: id or salt", i)
		}
		r, err := DecodeTagRecord(x.Record)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		same(t, "record again", r.Encode(), x.Record)
		if r.Kind != x.TargetKind || r.Target != x.Target {
			t.Errorf("%d: target", i)
		}
		if erased, err := tag.Verify(x.ID, v.PoolKey, nil); err != nil || erased != nil {
			t.Errorf("%d: verify %v %v", i, erased, err)
		}
		object := TagBytes(x.GitTarget, x.TargetKind, x.Tail)
		if got := GitHash("tag", object); got != x.GitTagID {
			t.Errorf("%d: git tag id %s", i, got)
		}
		target, kind, tail, err := SplitTag(object)
		if err != nil || target != x.GitTarget || kind != x.TargetKind || !bytes.Equal(tail, x.Tail) {
			t.Errorf("%d: split: %v", i, err)
		}
		same(t, "unsigned tag", CutTagSignature(x.Tail), x.UnsignedTail)
	}
}

// The vectors were erased in this way: one tail, the path a/x and the content
// "two\n".
func TestErasedVectors(t *testing.T) {
	v := loadVectors(t)
	s := vectorStore(t, v)
	original := map[ID]vChangeset{}
	for _, x := range v.Changesets {
		original[x.ID] = x
	}
	secret, _ := HashContent([]byte("two\n"))
	var mask ID
	for _, x := range v.Erased {
		for _, c := range x.Changes {
			if string(c.Path) == "a" || string(c.Path) == "f" {
				mask = c.ID
			}
		}
	}
	// The vector file does not hold the bytes of the new content, so its git id
	// is made up here. The list of changes does not depend on it.
	s.blobs[mask] = Blob{}
	rewriter := &Rewriter{
		Name: func(path []byte) []byte {
			if string(path) == "a/x" {
				return []byte("erased-0001")
			}
			return nil
		},
		Content: func(id ID) ID {
			if id == secret {
				return mask
			}
			return id
		},
		Load: s.load,
		Blob: s.blob,
	}
	rewrite := func(root *Node) *Node {
		out, written, err := rewriter.Tree(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range written {
			s.nodes[n.ID()] = n
		}
		s.nodes[out.ID()] = out
		return out
	}

	exact := 0
	for i, x := range v.Erased {
		old := original[x.ID]
		c, next := old.changeset(), x.changeset()
		if !bytes.Equal(x.Record, old.Record) {
			t.Errorf("%d: the record changed", i)
		}
		kept := &Proof{x.Record, x.salts()}
		erased, err := next.Verify(x.ID, v.PoolKey, kept)
		if err != nil || !slices.Equal(erased, x.Erased) {
			t.Errorf("%d: verify %v %v, want %v", i, erased, err, x.Erased)
		}
		got, err := c.Erase(v.PoolKey, nil, next)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		same(t, "record", got.Record, x.Record)
		if !reflect.DeepEqual(got.Salts, x.salts()) {
			t.Errorf("%d: salts after the erasure", i)
		}
		// A second erasure of the same fills nothing again.
		if again, err := next.Erase(v.PoolKey, got, next); err != nil || !reflect.DeepEqual(again, got) {
			t.Errorf("%d: second erasure: %v", i, err)
		}
		if got := GitHash("commit", CommitBytes(x.RootGitTreeID, x.GitParents, x.Tail)); got != x.GitCommitID {
			t.Errorf("%d: git commit id %s", i, got)
		}

		root, _ := s.load(old.RootTreeID)
		base := &Node{}
		if len(c.Parents) > 0 {
			parent, _ := s.load(original[c.Parents[0]].RootTreeID)
			base = rewrite(parent)
		}
		newRoot := rewrite(root)
		diff, err := Diff(base, newRoot, s.load)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		if got, err := EncodeChanges(diff); err != nil || !bytes.Equal(got, x.ChangesBytes) {
			t.Errorf("%d: changes of the rewritten trees %+v %v", i, diff, err)
		}
		if newRoot.ID() == x.RootTreeID && newRoot.GitID() == x.RootGitTreeID {
			exact++
		}
	}
	// Three of the roots hold no new content, so their ids can be compared.
	if exact != 3 {
		t.Errorf("only %d rewritten roots are exact", exact)
	}
}

func TestHeaderVectors(t *testing.T) {
	for i, x := range loadVectors(t).HeaderRules {
		same(t, "unsigned", Unsigned(x.Tail), x.Unsigned)
		var who Ident
		name, rest, _ := strings.Cut(x.Committer, " <")
		email, date, _ := strings.Cut(rest, "> ")
		who.Name, who.Email = name, email
		if err := json.Unmarshal([]byte(strings.Fields(date)[0]), &who.Time); err != nil {
			t.Fatal(err)
		}
		got, err := Restamp(x.Tail, who)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		same(t, "restamped", got, x.Restamped)
	}
}

func TestRefusedVectors(t *testing.T) {
	for _, x := range loadVectors(t).Refused {
		var err error
		switch x.Kind {
		case "changeset":
			_, err = DecodeRecord(x.Bytes)
		case "changes":
			_, err = DecodeChanges(x.Bytes)
		case "tree":
			_, err = DecodeNode(x.Bytes)
		case "tag":
			_, err = DecodeTagRecord(x.Bytes)
		default:
			t.Fatalf("unknown kind %q", x.Kind)
		}
		if err == nil {
			t.Errorf("%s not refused: %s", x.Kind, x.Note)
		}
	}
}

func TestNameVectors(t *testing.T) {
	v := loadVectors(t)
	for _, x := range v.Paths {
		if got := CheckToolPath(x.Path, x.Mode) == nil; got != x.Native {
			t.Errorf("tool API, %q mode %d: %v", x.Path, x.Mode, got)
		}
		if got := CheckPath(x.Path, x.Mode) == nil; got != x.Git {
			t.Errorf("push, %q mode %d: %v", x.Path, x.Mode, got)
		}
	}
	for _, x := range v.Refs {
		if got := CheckRefName(string(x.Name)) == nil; got != x.Valid {
			t.Errorf("ref %q: %v", x.Name, got)
		}
	}
}
