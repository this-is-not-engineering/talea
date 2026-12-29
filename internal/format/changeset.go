package format

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"slices"
)

// Mode is the kind of an entry. Changes use 0 to 4, tree nodes 1 to 6.
type Mode uint8

const (
	ModeDeleted Mode = iota
	ModeFile
	ModeExecutable
	ModeLink
	ModeSubmodule
	ModeDir
	ModeDirReceived // a directory with a received git tree in it or below it
)

const (
	MaxParents      = 1024
	MaxChanges      = 2_000_000
	MaxChangesBytes = 256 << 20
)

// The first byte of everything that we hash, except file contents.
const (
	kindChangeset  = 1 + iota // changeset record
	kindTag                   // tag record
	kindTree                  // directory tree
	kindTail                  // part tail
	kindChanges               // part changes
	kindGitTree               // part git_tree
	kindSignedTail            // part signed_tail
	kindTagTail               // part tail of a tag
	kindSalt                  // salt input of a changeset
	kindTagSalt               // salt input of a tag
)

// Changeset is what the id of a changeset is made of.
type Changeset struct {
	Parents []ID     // as written, first parent first; repeats are allowed
	Tail    []byte   // the git commit from "author " to the last byte
	GitTree *GitID   // only if the standard git tree is not the received one
	Changes []Change // ascending by Path, plain order
}

// Change is one path that differs from the first parent.
type Change struct {
	Path []byte
	Mode Mode
	Blob ID    // modes 1 to 3
	Link GitID // mode 4
}

// idLen is the number of bytes after the path.
func (m Mode) idLen() int {
	switch m {
	case ModeDeleted:
		return 0
	case ModeSubmodule:
		return len(GitID{})
	}
	return len(ID{})
}

// checkChanges has the rules of the format on a list of changes.
func checkChanges(changes []Change) error {
	if len(changes) > MaxChanges {
		return tooLarge("too many changes")
	}
	size := 4
	var above []Change // earlier paths that are a prefix of the present one
	for i, c := range changes {
		if c.Mode > ModeSubmodule {
			return unknown("mode", byte(c.Mode))
		}
		if err := CheckPath(c.Path, c.Mode); err != nil {
			return err
		}
		if c.Mode == ModeSubmodule && c.Link == (GitID{}) {
			return invalid("a submodule with the null id")
		}
		if i > 0 && bytes.Compare(changes[i-1].Path, c.Path) >= 0 {
			return invalid("paths out of order or twice")
		}
		for len(above) > 0 && !bytes.HasPrefix(c.Path, above[len(above)-1].Path) {
			above = above[:len(above)-1]
		}
		for _, a := range above {
			if c.Path[len(a.Path)] == '/' && (a.Mode == ModeDeleted) == (c.Mode == ModeDeleted) {
				return invalid("%q is a file and a directory", a.Path)
			}
		}
		above = append(above, c)
		if size += 5 + len(c.Path) + c.Mode.idLen(); size > MaxChangesBytes {
			return tooLarge("the list of changes is too large")
		}
	}
	return nil
}

func appendBytes(b, s []byte) []byte {
	return append(binary.BigEndian.AppendUint32(b, uint32(len(s))), s...)
}

func appendIDs(b []byte, ids []ID) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(ids)))
	for _, id := range ids {
		b = append(b, id[:]...)
	}
	return b
}

// reader reads fixed-size integers. After the first fault every read is empty.
type reader struct {
	b     []byte
	short bool
}

func (r *reader) take(n int) []byte {
	if r.short || n < 0 || n > len(r.b) {
		r.short = true
		return nil
	}
	out := r.b[:n:n]
	r.b = r.b[n:]
	return out
}

func (r *reader) u8() byte {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *reader) u32() uint32 {
	if b := r.take(4); b != nil {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}

func (r *reader) u64() uint64 {
	if b := r.take(8); b != nil {
		return binary.BigEndian.Uint64(b)
	}
	return 0
}

func (r *reader) bytes() []byte { return r.take(int(r.u32())) }
func (r *reader) id() (id ID)   { copy(id[:], r.take(len(id))); return }
func (r *reader) gitID() (id GitID) {
	copy(id[:], r.take(len(id)))
	return
}

// count reads a count of items of at least size bytes each, and refuses one
// that the remaining bytes cannot hold, before memory is reserved.
func (r *reader) count(size int) int {
	n := int(r.u32())
	if n < 0 || n > len(r.b)/size {
		r.short = true
		return 0
	}
	return n
}

func (r *reader) end() error {
	if r.short {
		return invalid("the bytes are cut short")
	}
	if len(r.b) != 0 {
		return invalid("%d bytes left over", len(r.b))
	}
	return nil
}

// EncodeChanges writes the part "changes".
func EncodeChanges(changes []Change) ([]byte, error) {
	if err := checkChanges(changes); err != nil {
		return nil, err
	}
	b := binary.BigEndian.AppendUint32(nil, uint32(len(changes)))
	for _, c := range changes {
		b = appendBytes(append(b, byte(c.Mode)), c.Path)
		switch c.Mode {
		case ModeDeleted:
		case ModeSubmodule:
			b = append(b, c.Link[:]...)
		default:
			b = append(b, c.Blob[:]...)
		}
	}
	return b, nil
}

// DecodeChanges reads the part "changes". The paths are part of b.
func DecodeChanges(b []byte) ([]Change, error) {
	if len(b) > MaxChangesBytes {
		return nil, tooLarge("the list of changes is too large")
	}
	r := &reader{b: b}
	n := r.count(6)
	if n > MaxChanges {
		return nil, tooLarge("too many changes")
	}
	out := make([]Change, 0, n)
	for range n {
		c := Change{Mode: Mode(r.u8())}
		if c.Mode > ModeSubmodule {
			return nil, unknown("mode", byte(c.Mode))
		}
		c.Path = r.bytes()
		switch c.Mode {
		case ModeDeleted:
		case ModeSubmodule:
			c.Link = r.gitID()
		default:
			c.Blob = r.id()
		}
		out = append(out, c)
	}
	if err := r.end(); err != nil {
		return nil, err
	}
	if err := checkChanges(out); err != nil {
		return nil, err
	}
	return out, nil
}

// Record is the bytes that a changeset id is the hash of: the parents and one
// salted hash for each part.
type Record struct {
	Parents             []ID
	Tail, Changes       ID
	GitTree, SignedTail *ID // nil: the part is absent
}

// Encode writes the record.
func (r *Record) Encode() []byte {
	b := appendIDs([]byte{kindChangeset}, r.Parents)
	b = append(append(b, r.Tail[:]...), r.Changes[:]...)
	if r.GitTree != nil {
		b = append(append(b, kindGitTree), r.GitTree[:]...)
	}
	if r.SignedTail != nil {
		b = append(append(b, kindSignedTail), r.SignedTail[:]...)
	}
	return b
}

// DecodeRecord reads a changeset record.
func DecodeRecord(b []byte) (*Record, error) {
	r := &reader{b: b}
	if k := r.u8(); k != kindChangeset {
		return nil, unknown("record kind", k)
	}
	n := r.count(32)
	if n > MaxParents {
		return nil, tooLarge("too many parents")
	}
	out := &Record{Parents: make([]ID, n)}
	for i := range out.Parents {
		out.Parents[i] = r.id()
	}
	out.Tail, out.Changes = r.id(), r.id()
	for last := byte(0); !r.short && len(r.b) > 0; {
		k := r.u8()
		if k != kindGitTree && k != kindSignedTail {
			return nil, unknown("part", k)
		}
		if k <= last {
			return nil, invalid("parts out of order or twice")
		}
		last = k
		leaf := r.id()
		if k == kindGitTree {
			out.GitTree = &leaf
		} else {
			out.SignedTail = &leaf
		}
	}
	if err := r.end(); err != nil {
		return nil, err
	}
	return out, nil
}

// Salt is the salt of one part.
type Salt [16]byte

// Salts has one salt for each part. A nil salt means that the part is absent or
// erased. A tag uses only Tail.
type Salts struct {
	Tail, Changes, GitTree, SignedTail *Salt
}

// Proof is the record of a changeset or tag and the salts of its parts. It is
// what a row of the table erased keeps.
type Proof struct {
	Record []byte
	Salts  Salts
}

// ID is the id of the changeset or tag of the record.
func (p *Proof) ID() ID { return sha256.Sum256(p.Record) }

func leafOf(kind byte, salt Salt, part []byte) ID {
	h := sha256.New()
	h.Write([]byte{kind})
	h.Write(salt[:])
	h.Write(part)
	return ID(h.Sum(nil))
}

func sealPart(key []byte, whole ID, kind byte, part []byte) (*Salt, ID) {
	m := hmac.New(sha256.New, key)
	m.Write([]byte{kind})
	m.Write(whole[:])
	salt := Salt(m.Sum(nil))
	return &salt, leafOf(kind, salt, part)
}

func checkKey(key []byte) error {
	if len(key) != 32 {
		return invalid("the salt key of a pool has 32 bytes")
	}
	return nil
}

// Seal gives the record and the salts of c under the salt key of the pool. It
// refuses what the format does not allow.
func (c *Changeset) Seal(key []byte) (*Proof, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	if len(c.Parents) > MaxParents {
		return nil, tooLarge("too many parents")
	}
	if err := CheckTail(c.Tail); err != nil {
		return nil, err
	}
	changes, err := EncodeChanges(c.Changes)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write(appendIDs([]byte{kindSalt}, c.Parents))
	h.Write(binary.BigEndian.AppendUint32(nil, uint32(len(c.Tail))))
	h.Write(c.Tail)
	h.Write(changes)
	if c.GitTree != nil {
		h.Write(c.GitTree[:])
	}
	whole := ID(h.Sum(nil))

	p, r := &Proof{}, &Record{Parents: c.Parents}
	unsigned := Unsigned(c.Tail)
	p.Salts.Tail, r.Tail = sealPart(key, whole, kindTail, unsigned)
	p.Salts.Changes, r.Changes = sealPart(key, whole, kindChanges, changes)
	if c.GitTree != nil {
		salt, leaf := sealPart(key, whole, kindGitTree, c.GitTree[:])
		p.Salts.GitTree, r.GitTree = salt, &leaf
	}
	if !bytes.Equal(unsigned, c.Tail) {
		salt, leaf := sealPart(key, whole, kindSignedTail, c.Tail)
		p.Salts.SignedTail, r.SignedTail = salt, &leaf
	}
	p.Record = r.Encode()
	return p, nil
}

func damaged(why string) error { return fmt.Errorf("%w: %s", ErrDamaged, why) }

// Verify checks c against its id. kept is the row of the table erased, or nil.
// It returns the erased parts; a mismatch is ErrDamaged. The caller checks that
// removal_id of the row names a removal.
func (c *Changeset) Verify(id ID, key []byte, kept *Proof) (erased []string, err error) {
	p := kept
	if p == nil {
		if p, err = c.Seal(key); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrDamaged, err)
		}
	}
	if p.ID() != id {
		return nil, damaged("the record does not give the id")
	}
	r, err := DecodeRecord(p.Record)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDamaged, err)
	}
	if !slices.Equal(r.Parents, c.Parents) {
		return nil, damaged("other parents than in the record")
	}
	check := func(name string, kind byte, leaf ID, salt *Salt, part []byte) bool {
		if salt == nil {
			erased = append(erased, name)
			return true
		}
		return part != nil && leafOf(kind, *salt, part) == leaf
	}
	ok := check("tail", kindTail, r.Tail, p.Salts.Tail, Unsigned(c.Tail))
	changes, err := EncodeChanges(c.Changes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDamaged, err)
	}
	ok = ok && check("changes", kindChanges, r.Changes, p.Salts.Changes, changes)
	if r.GitTree != nil {
		var part []byte
		if c.GitTree != nil {
			part = c.GitTree[:]
		}
		ok = ok && check("git_tree", kindGitTree, *r.GitTree, p.Salts.GitTree, part)
	} else {
		ok = ok && c.GitTree == nil
	}
	if r.SignedTail != nil {
		ok = ok && check("signed_tail", kindSignedTail, *r.SignedTail, p.Salts.SignedTail, c.Tail)
	}
	if (r.SignedTail == nil || p.Salts.SignedTail == nil) && !bytes.Equal(c.Tail, Unsigned(c.Tail)) {
		ok = false
	}
	if !ok {
		return nil, damaged("a part does not give its hash")
	}
	return erased, nil
}

// Erase gives the row of the table erased for c after next replaces it. kept is
// the row so far, or nil. A part that differs loses its salt, and an erased part
// is never filled again.
func (c *Changeset) Erase(key []byte, kept *Proof, next *Changeset) (*Proof, error) {
	if !slices.Equal(c.Parents, next.Parents) {
		return nil, invalid("an erasure cannot change a parent")
	}
	// The salts depend on the whole old changeset, so they are computed now.
	if kept == nil {
		var err error
		if kept, err = c.Seal(key); err != nil {
			return nil, err
		}
	}
	if err := CheckTail(next.Tail); err != nil {
		return nil, err
	}
	before, err := EncodeChanges(c.Changes)
	if err != nil {
		return nil, err
	}
	after, err := EncodeChanges(next.Changes)
	if err != nil {
		return nil, err
	}
	p := *kept
	if !bytes.Equal(Unsigned(c.Tail), Unsigned(next.Tail)) {
		p.Salts.Tail = nil
	}
	if !bytes.Equal(before, after) {
		p.Salts.Changes = nil
	}
	if (c.GitTree == nil) != (next.GitTree == nil) || c.GitTree != nil && *c.GitTree != *next.GitTree {
		p.Salts.GitTree = nil
	}
	if !bytes.Equal(c.Tail, next.Tail) {
		p.Salts.SignedTail = nil
	}
	return &p, nil
}

// TargetKind says what an annotated tag names.
type TargetKind uint8

const (
	TargetChangeset TargetKind = 1
	TargetTag       TargetKind = 2
)

// Tag is what the id of an annotated tag is made of.
type Tag struct {
	Kind   TargetKind
	Target ID
	Tail   []byte // the git tag after the object and type lines
}

// TagRecord is the bytes that a tag id is the hash of.
type TagRecord struct {
	Kind         TargetKind
	Target, Tail ID // Tail is the salted hash
}

// Encode writes the record.
func (r *TagRecord) Encode() []byte {
	return append(append([]byte{kindTag, byte(r.Kind)}, r.Target[:]...), r.Tail[:]...)
}

// DecodeTagRecord reads a tag record.
func DecodeTagRecord(b []byte) (*TagRecord, error) {
	r := &reader{b: b}
	if k := r.u8(); k != kindTag {
		return nil, unknown("record kind", k)
	}
	out := &TagRecord{Kind: TargetKind(r.u8())}
	if out.Kind != TargetChangeset && out.Kind != TargetTag {
		return nil, unknown("target kind", byte(out.Kind))
	}
	out.Target, out.Tail = r.id(), r.id()
	if err := r.end(); err != nil {
		return nil, err
	}
	return out, nil
}

// Seal gives the record and the salt of t under the salt key of the pool.
func (t *Tag) Seal(key []byte) (*Proof, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	if t.Kind != TargetChangeset && t.Kind != TargetTag {
		return nil, unknown("target kind", byte(t.Kind))
	}
	if err := CheckTagTail(t.Tail); err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write([]byte{kindTagSalt, byte(t.Kind)})
	h.Write(t.Target[:])
	h.Write(t.Tail)
	r := &TagRecord{Kind: t.Kind, Target: t.Target}
	p := &Proof{}
	p.Salts.Tail, r.Tail = sealPart(key, ID(h.Sum(nil)), kindTagTail, t.Tail)
	p.Record = r.Encode()
	return p, nil
}

// Verify is Changeset.Verify for a tag.
func (t *Tag) Verify(id ID, key []byte, kept *Proof) (erased []string, err error) {
	p := kept
	if p == nil {
		if p, err = t.Seal(key); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrDamaged, err)
		}
	}
	if p.ID() != id {
		return nil, damaged("the record does not give the id")
	}
	r, err := DecodeTagRecord(p.Record)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDamaged, err)
	}
	if r.Kind != t.Kind || r.Target != t.Target {
		return nil, damaged("another target than in the record")
	}
	if p.Salts.Tail == nil {
		return []string{"tail"}, nil
	}
	if leafOf(kindTagTail, *p.Salts.Tail, t.Tail) != r.Tail {
		return nil, damaged("a part does not give its hash")
	}
	return nil, nil
}

// Erase is Changeset.Erase for a tag.
func (t *Tag) Erase(key []byte, kept *Proof, next *Tag) (*Proof, error) {
	if t.Kind != next.Kind || t.Target != next.Target {
		return nil, invalid("an erasure cannot change a target")
	}
	if kept == nil {
		var err error
		if kept, err = t.Seal(key); err != nil {
			return nil, err
		}
	}
	if err := CheckTagTail(next.Tail); err != nil {
		return nil, err
	}
	p := *kept
	if !bytes.Equal(t.Tail, next.Tail) {
		p.Salts.Tail = nil
	}
	return &p, nil
}
