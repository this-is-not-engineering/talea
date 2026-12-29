package format

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"slices"
)

// Entry is one name in a directory.
type Entry struct {
	Name []byte
	Mode Mode   // 1 to 6
	ID   ID     // content or child node; zero for mode 4
	Git  GitID  // git id of the child; for mode 4 the commit of the other repository
	Size uint64 // modes 1 to 3, else 0
}

// Node is one directory. The empty tree is &Node{}, not nil.
type Node struct {
	Entries  []Entry // ascending by Name, plain order
	Received *GitID  // only if the received git tree was not in standard form
}

// Blob is what an entry needs and a Change does not have.
type Blob struct {
	Git  GitID
	Size uint64
}

func byName(a, b Entry) int { return bytes.Compare(a.Name, b.Name) }

// EncodeNode writes a node.
func EncodeNode(n *Node) []byte {
	b := binary.BigEndian.AppendUint32([]byte{kindTree}, uint32(len(n.Entries)))
	for _, e := range n.Entries {
		b = appendBytes(append(b, byte(e.Mode)), e.Name)
		b = append(b, e.Git[:]...)
		if e.Mode != ModeSubmodule {
			b = append(b, e.ID[:]...)
		}
		if e.Mode < ModeSubmodule {
			b = binary.BigEndian.AppendUint64(b, e.Size)
		}
	}
	if n.Received != nil {
		b = append(b, n.Received[:]...)
	}
	return b
}

// DecodeNode reads a node. The names are part of b.
func DecodeNode(b []byte) (*Node, error) {
	r := &reader{b: b}
	if k := r.u8(); k != kindTree {
		return nil, unknown("tree kind", k)
	}
	count := r.count(26) // the smallest entry is a submodule with one letter
	n := &Node{}
	if count > 0 {
		n.Entries = make([]Entry, 0, count)
	}
	for range count {
		e := Entry{Mode: Mode(r.u8())}
		if !r.short && (e.Mode < ModeFile || e.Mode > ModeDirReceived) {
			return nil, unknown("mode", byte(e.Mode))
		}
		e.Name, e.Git = r.bytes(), r.gitID()
		if e.Mode != ModeSubmodule {
			e.ID = r.id()
		}
		if e.Mode < ModeSubmodule {
			e.Size = r.u64()
		}
		if r.short {
			break
		}
		if e.Mode == ModeSubmodule && e.Git == (GitID{}) {
			return nil, invalid("a submodule with the null id")
		}
		if err := checkComponent(e.Name, e.Mode); err != nil {
			return nil, err
		}
		if len(e.Name) > MaxPath {
			return nil, invalid("a path has at most %d bytes", MaxPath)
		}
		if i := len(n.Entries); i > 0 && byName(n.Entries[i-1], e) >= 0 {
			return nil, invalid("names out of order or twice")
		}
		n.Entries = append(n.Entries, e)
	}
	if !r.short && len(r.b) == len(GitID{}) {
		id := r.gitID()
		n.Received = &id
	}
	if err := r.end(); err != nil {
		return nil, err
	}
	// Else two node ids would name one directory.
	if n.Received != nil && *n.Received == GitHash("tree", n.StandardTree()) {
		return nil, invalid("the standard git tree is marked as received")
	}
	return n, nil
}

// ID is the id of the node.
func (n *Node) ID() ID { return sha256.Sum256(EncodeNode(n)) }

// GitID is the git tree id: the received one, else that of the standard tree.
func (n *Node) GitID() GitID {
	if n.Received != nil {
		return *n.Received
	}
	return GitHash("tree", n.StandardTree())
}

// Mode is the mode of the entry that names this node.
func (n *Node) Mode() Mode {
	if n.Received != nil || slices.ContainsFunc(n.Entries, func(e Entry) bool { return e.Mode == ModeDirReceived }) {
		return ModeDirReceived
	}
	return ModeDir
}

// GitTree is Changeset.GitTree of the changeset with this root.
func (n *Node) GitTree() *GitID {
	if n.Mode() == ModeDir {
		return nil
	}
	id := n.GitID()
	return &id
}

// gitOrder sorts as if the name of a directory ended in "/".
func gitOrder(a, b Entry) int {
	n := min(len(a.Name), len(b.Name))
	if c := bytes.Compare(a.Name[:n], b.Name[:n]); c != 0 {
		return c
	}
	next := func(e Entry) byte {
		if len(e.Name) > n {
			return e.Name[n]
		}
		if e.Mode >= ModeDir {
			return '/'
		}
		return 0
	}
	return cmp.Compare(next(a), next(b))
}

var gitModes = [...]string{ModeFile: "100644", ModeExecutable: "100755", ModeLink: "120000", ModeSubmodule: "160000", ModeDir: "40000", ModeDirReceived: "40000"}

// StandardTree is the git tree that we write for the node.
func (n *Node) StandardTree() []byte {
	entries := slices.Clone(n.Entries)
	slices.SortFunc(entries, gitOrder)
	var b []byte
	for _, e := range entries {
		b = append(append(append(b, gitModes[e.Mode]...), ' '), e.Name...)
		b = append(append(b, 0), e.Git[:]...)
	}
	return b
}

// Apply gives the new root. written holds each new node, children before
// parents, the root last. With no changes it returns root and writes nothing.
// load returns a stored node, blob the facts of a content. Apply is also the
// check that changes is an exact difference.
func Apply(root *Node, changes []Change, load func(ID) (*Node, error), blob func(ID) (Blob, error)) (newRoot *Node, written []*Node, err error) {
	if len(changes) == 0 {
		return root, nil, nil
	}
	if err := checkChanges(changes); err != nil {
		return nil, nil, err
	}
	a := applier{load: load, blob: blob}
	if newRoot, err = a.dir(root, changes, 0); err != nil {
		return nil, nil, err
	}
	return newRoot, append(a.written, newRoot), nil
}

type applier struct {
	load    func(ID) (*Node, error)
	blob    func(ID) (Blob, error)
	written []*Node
}

// dir applies the changes below one directory; their names begin at off.
func (a *applier) dir(n *Node, changes []Change, off int) (*Node, error) {
	type todo struct {
		here  *Change
		below []Change
		first int // of below
	}
	names := map[string]*todo{}
	for i := range changes {
		name, _, deeper := bytes.Cut(changes[i].Path[off:], []byte{'/'})
		t := names[string(name)]
		if t == nil {
			t = &todo{}
			names[string(name)] = t
		}
		if deeper {
			// In plain order all below one name stand together, so a part of
			// the list does: a copy at each depth would take memory for each.
			if t.below == nil {
				t.first = i
			}
			t.below = changes[t.first : i+1]
		} else {
			t.here = &changes[i]
		}
	}
	entries := map[string]Entry{}
	for _, e := range n.Entries {
		entries[string(e.Name)] = e
	}
	// A fixed order, so that written is the same on each run.
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	slices.Sort(sorted)
	for _, name := range sorted {
		t := names[name]
		e, found := entries[name]
		if t.here != nil && t.here.Mode == ModeDeleted {
			if !found || e.Mode >= ModeDir {
				return nil, invalid("deletion of %q, which is no file", t.here.Path)
			}
			delete(entries, name)
			found = false
		}
		if len(t.below) > 0 {
			child := &Node{}
			if found {
				if e.Mode < ModeDir {
					return nil, invalid("%q is below a file", t.below[0].Path)
				}
				var err error
				if child, err = a.load(e.ID); err != nil {
					return nil, err
				}
			}
			child, err := a.dir(child, t.below, off+len(name)+1)
			if err != nil {
				return nil, err
			}
			if found = len(child.Entries) > 0; found {
				a.written = append(a.written, child)
				e = Entry{Name: []byte(name), Mode: child.Mode(), ID: child.ID(), Git: child.GitID()}
				entries[name] = e
			} else {
				delete(entries, name)
			}
		}
		if c := t.here; c != nil && c.Mode != ModeDeleted {
			next := Entry{Name: []byte(name), Mode: c.Mode}
			if c.Mode == ModeSubmodule {
				next.Git = c.Link
			} else {
				next.ID = c.Blob
			}
			if found && e.Mode >= ModeDir {
				return nil, invalid("%q is still a directory", c.Path)
			}
			if found && e.Mode == next.Mode && e.ID == next.ID && (c.Mode != ModeSubmodule || e.Git == next.Git) {
				return nil, invalid("%q does not change", c.Path)
			}
			if c.Mode != ModeSubmodule {
				b, err := a.blob(c.Blob)
				if err != nil {
					return nil, err
				}
				next.Git, next.Size = b.Git, b.Size
			}
			entries[name] = next
		}
	}
	out := &Node{}
	for _, e := range entries {
		out.Entries = append(out.Entries, e)
	}
	slices.SortFunc(out.Entries, byName)
	return out, nil
}

// Diff is the reverse of Apply: the exact list of changes from old to new,
// ascending by path. It stops with ErrTooLarge as soon as a limit is passed.
func Diff(old, new *Node, load func(ID) (*Node, error)) ([]Change, error) {
	d := differ{load: load, size: 4, same: map[[2]ID]bool{}}
	if err := d.walk(nil, old, new); err != nil {
		return nil, err
	}
	// A walk comes to a/b before a-b, and plain order wants a-b first.
	slices.SortFunc(d.out, func(a, b Change) int { return bytes.Compare(a.Path, b.Path) })
	return d.out, nil
}

type differ struct {
	load func(ID) (*Node, error)
	out  []Change
	size int
	// Pairs of directories without a difference. Without it, a few small trees
	// that differ only in form make a walk without end.
	same map[[2]ID]bool
}

func (d *differ) add(c Change) error {
	d.size += 5 + len(c.Path) + c.Mode.idLen()
	if len(d.out) == MaxChanges || d.size > MaxChangesBytes {
		return tooLarge("too many changes")
	}
	d.out = append(d.out, c)
	return nil
}

// sub walks two directories by their ids. The zero id is the empty one.
func (d *differ) sub(prefix []byte, old, new ID) error {
	key := [2]ID{old, new}
	if old == new || d.same[key] {
		return nil
	}
	nodes := [2]*Node{{}, {}}
	for i, id := range key {
		if id != (ID{}) {
			n, err := d.load(id)
			if err != nil {
				return err
			}
			nodes[i] = n
		}
	}
	before := len(d.out)
	if err := d.walk(prefix, nodes[0], nodes[1]); err != nil {
		return err
	}
	if len(d.out) == before {
		d.same[key] = true
	}
	return nil
}

func (d *differ) walk(prefix []byte, old, new *Node) error {
	a, b := old.Entries, new.Entries
	for len(a) > 0 || len(b) > 0 {
		var x, y *Entry
		c := 0
		switch {
		case len(a) == 0:
			c = 1
		case len(b) == 0:
			c = -1
		default:
			c = byName(a[0], b[0])
		}
		if c <= 0 {
			x, a = &a[0], a[1:]
		}
		if c >= 0 {
			y, b = &b[0], b[1:]
		}
		e := cmp.Or(x, y)
		// The limit on a path bounds the depth of the walk.
		if len(prefix)+len(e.Name) > MaxPath {
			return tooLarge("a path is too long")
		}
		path := append(slices.Clip(prefix), e.Name...)
		var oldDir, newDir ID
		oldFile, newFile := x, y
		if x != nil && x.Mode >= ModeDir {
			oldDir, oldFile = x.ID, nil
		}
		if y != nil && y.Mode >= ModeDir {
			newDir, newFile = y.ID, nil
		}
		if oldFile != nil && newFile == nil {
			if err := d.add(Change{Path: path}); err != nil {
				return err
			}
		}
		if oldDir != newDir {
			if err := d.sub(append(slices.Clip(path), '/'), oldDir, newDir); err != nil {
				return err
			}
		}
		if newFile == nil || oldFile != nil && oldFile.Mode == newFile.Mode && oldFile.ID == newFile.ID &&
			(newFile.Mode != ModeSubmodule || oldFile.Git == newFile.Git) {
			continue
		}
		change := Change{Path: path, Mode: newFile.Mode}
		if newFile.Mode == ModeSubmodule {
			change.Link = newFile.Git
		} else {
			change.Blob = newFile.ID
		}
		if err := d.add(change); err != nil {
			return err
		}
	}
	return nil
}

// Rewriter renames components and exchanges contents in trees, for an erasure.
// It does each node once for each path, however often trees share it.
type Rewriter struct {
	// Name gives the new name of the last component of path, or nil to keep it.
	// path has the old names.
	Name    func(path []byte) []byte
	Content func(old ID) ID // the same id keeps the content
	Load    func(ID) (*Node, error)
	Blob    func(ID) (Blob, error)
	done    map[nodeAt]*Node
}

type nodeAt struct {
	id   ID
	path string
}

// Tree gives the new form of root. A directory that changes gets the standard
// form. written holds the nodes not given before, children before parents.
func (r *Rewriter) Tree(root *Node) (newRoot *Node, written []*Node, err error) {
	if r.done == nil {
		r.done = map[nodeAt]*Node{}
	}
	if out := r.done[nodeAt{id: root.ID()}]; out != nil {
		return out, nil, nil
	}
	newRoot, err = r.node(root.ID(), root, "", &written)
	return newRoot, written, err
}

func (r *Rewriter) node(nid ID, n *Node, prefix string, written *[]*Node) (*Node, error) {
	entries := slices.Clone(n.Entries)
	changed := false
	for i := range entries {
		e := &entries[i]
		path := prefix + string(e.Name)
		if name := r.Name([]byte(path)); name != nil && !bytes.Equal(name, e.Name) {
			e.Name, changed = name, true
		}
		switch {
		case e.Mode >= ModeDir:
			child := r.done[nodeAt{e.ID, path + "/"}]
			if child == nil {
				old, err := r.Load(e.ID)
				if err != nil {
					return nil, err
				}
				if child, err = r.node(e.ID, old, path+"/", written); err != nil {
					return nil, err
				}
			}
			if id := child.ID(); id != e.ID {
				e.Mode, e.ID, e.Git, changed = child.Mode(), id, child.GitID(), true
			}
		case e.Mode != ModeSubmodule:
			if content := r.Content(e.ID); content != e.ID {
				b, err := r.Blob(content)
				if err != nil {
					return nil, err
				}
				e.ID, e.Git, e.Size, changed = content, b.Git, b.Size, true
			}
		}
	}
	out := n
	if changed {
		slices.SortFunc(entries, byName)
		for i := 1; i < len(entries); i++ {
			if byName(entries[i-1], entries[i]) == 0 {
				return nil, invalid("the new name %q is taken", entries[i].Name)
			}
		}
		out = &Node{Entries: entries}
		*written = append(*written, out)
	}
	r.done[nodeAt{nid, prefix}] = out
	return out, nil
}
