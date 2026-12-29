package format

import (
	"bytes"
	"slices"
	"strconv"
)

// CommitBytes is the git commit of a changeset: tree, parents, then the tail.
func CommitBytes(tree GitID, parents []GitID, tail []byte) []byte {
	b := []byte("tree " + tree.String() + "\n")
	for _, p := range parents {
		b = append(b, "parent "+p.String()+"\n"...)
	}
	return append(b, tail...)
}

// idLine reads "<word> <40 hex digits>\n".
func idLine(b []byte, word string) (GitID, []byte, bool) {
	var id GitID
	b, ok := bytes.CutPrefix(b, []byte(word+" "))
	if !ok || len(b) < 41 || b[40] != '\n' || id.UnmarshalText(b[:40]) != nil {
		return id, nil, false
	}
	return id, b[41:], true
}

// SplitCommit is the reverse of CommitBytes. The tail is part of b.
func SplitCommit(b []byte) (tree GitID, parents []GitID, tail []byte, err error) {
	tree, b, ok := idLine(b, "tree")
	if !ok {
		return GitID{}, nil, nil, invalid("a commit begins with a tree line")
	}
	for bytes.HasPrefix(b, []byte("parent ")) {
		var p GitID
		if p, b, ok = idLine(b, "parent"); !ok {
			return GitID{}, nil, nil, invalid("bad parent line")
		}
		if len(parents) == MaxParents {
			return GitID{}, nil, nil, tooLarge("a commit has at most 1,024 parents")
		}
		parents = append(parents, p)
	}
	if !bytes.HasPrefix(b, []byte("author ")) {
		return GitID{}, nil, nil, invalid("the author line must follow the parents")
	}
	return tree, parents, b, nil
}

// TagBytes is the git tag object: object, type, then the tail.
func TagBytes(target GitID, kind TargetKind, tail []byte) []byte {
	word := "commit"
	if kind == TargetTag {
		word = "tag"
	}
	return append([]byte("object "+target.String()+"\ntype "+word+"\n"), tail...)
}

// SplitTag is the reverse of TagBytes. A tag of a tree or a file is refused.
func SplitTag(b []byte) (target GitID, kind TargetKind, tail []byte, err error) {
	target, b, ok := idLine(b, "object")
	if !ok {
		return GitID{}, 0, nil, invalid("a tag begins with an object line")
	}
	if tail, ok = bytes.CutPrefix(b, []byte("type commit\n")); ok {
		kind = TargetChangeset
	} else if tail, ok = bytes.CutPrefix(b, []byte("type tag\n")); ok {
		kind = TargetTag
	} else {
		return GitID{}, 0, nil, invalid("only a tag of a commit or of a tag is kept")
	}
	if !bytes.HasPrefix(tail, []byte("tag ")) {
		return GitID{}, 0, nil, invalid("the tag line must follow the type")
	}
	return target, kind, tail, nil
}

// TreeEntry is one entry of a received git tree.
type TreeEntry struct {
	Mode Mode // ModeFile to ModeDir
	Name []byte
	Git  GitID
}

// ParseTree reads the bytes of a git tree, in the order received. The names are
// part of raw.
func ParseTree(raw []byte) ([]TreeEntry, error) {
	var out []TreeEntry
	seen := map[string]bool{}
	for len(raw) > 0 {
		octal, rest, ok := bytes.Cut(raw, []byte{' '})
		if !ok {
			return nil, invalid("tree entry without a mode")
		}
		name, rest, ok := bytes.Cut(rest, []byte{0})
		if !ok || len(rest) < 20 {
			return nil, invalid("tree entry cut short")
		}
		n, err := strconv.ParseUint(string(octal), 8, 32)
		if err != nil {
			return nil, invalid("bad mode %q", octal)
		}
		e := TreeEntry{Name: name, Git: GitID(rest[:20])}
		switch n &^ 0o777 {
		case 0o100000:
			e.Mode = ModeFile
			if n&0o100 != 0 {
				e.Mode = ModeExecutable
			}
		case 0o120000:
			e.Mode = ModeLink
		case 0o160000:
			e.Mode = ModeSubmodule
			if e.Git == (GitID{}) {
				return nil, invalid("a submodule with the null id")
			}
		case 0o40000:
			e.Mode = ModeDir
		default:
			return nil, invalid("bad mode %q", octal)
		}
		if err := checkComponent(name, e.Mode); err != nil {
			return nil, err
		}
		if len(name) > MaxPath {
			return nil, invalid("a path has at most %d bytes", MaxPath)
		}
		if seen[string(name)] {
			return nil, invalid("the name %q is in the tree twice", name)
		}
		seen[string(name)] = true
		out = append(out, e)
		raw = rest[20:]
	}
	return out, nil
}

// ReadTree makes the node of a received git tree. blob gives the content of a
// git blob, dir the node of a child tree, which the caller read before. A
// directory without a file at any depth gives no entry.
func ReadTree(raw []byte, blob func(GitID) (ID, uint64, error), dir func(GitID) (*Node, error)) (*Node, error) {
	entries, err := ParseTree(raw)
	if err != nil {
		return nil, err
	}
	n := &Node{}
	for _, t := range entries {
		e := Entry{Name: t.Name, Mode: t.Mode, Git: t.Git}
		switch t.Mode {
		case ModeDir:
			child, err := dir(t.Git)
			if err != nil {
				return nil, err
			}
			if len(child.Entries) == 0 {
				continue
			}
			if child.GitID() != t.Git {
				return nil, invalid("the node of %q has another git id", t.Name)
			}
			e.Mode, e.ID = child.Mode(), child.ID()
		case ModeSubmodule:
		default:
			if e.ID, e.Size, err = blob(t.Git); err != nil {
				return nil, err
			}
		}
		n.Entries = append(n.Entries, e)
	}
	slices.SortFunc(n.Entries, byName)
	if !bytes.Equal(n.StandardTree(), raw) {
		id := GitHash("tree", raw)
		n.Received = &id
	}
	return n, nil
}
