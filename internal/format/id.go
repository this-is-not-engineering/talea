// Package format is the permanent format of Talea: the bytes that ids are made
// of, the git bytes that follow from them, the checks on names and texts, and
// erasure. docs/design/format.md is the specification. It has no files and no SQL.
package format

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strconv"
)

// The text of each error is the code of the API.
var (
	ErrInvalid  = errors.New("invalid")
	ErrTooLarge = errors.New("too_large")
	ErrDamaged  = errors.New("damaged")
	// ErrUnknown comes together with ErrInvalid. A stored object with it was
	// written by a newer release; the server answers "unavailable".
	ErrUnknown = errors.New("unknown kind, mode or part")
)

func invalid(msg string, args ...any) error {
	return fmt.Errorf("%w: "+msg, append([]any{ErrInvalid}, args...)...)
}

func tooLarge(msg string) error { return fmt.Errorf("%w: %s", ErrTooLarge, msg) }

func unknown(what string, n byte) error {
	return fmt.Errorf("%w: %w: %s %d", ErrInvalid, ErrUnknown, what, n)
}

// ID is the id of a changeset, tree node, content or tag.
type ID [32]byte

// GitID is git's id of the same thing.
type GitID [20]byte

// RowID is the id of a repository, a pool or a principal. All zero means none.
type RowID [16]byte

func (id ID) String() string    { return hex.EncodeToString(id[:]) }
func (id GitID) String() string { return hex.EncodeToString(id[:]) }
func (id RowID) String() string { return hex.EncodeToString(id[:]) }

func (id ID) MarshalText() ([]byte, error)    { return []byte(id.String()), nil }
func (id GitID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id RowID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }

func (id *ID) UnmarshalText(b []byte) error    { return unhex(id[:], b) }
func (id *GitID) UnmarshalText(b []byte) error { return unhex(id[:], b) }
func (id *RowID) UnmarshalText(b []byte) error { return unhex(id[:], b) }

// unhex takes only lower case and the exact length. dst is unchanged on error.
func unhex(dst, src []byte) error {
	if len(src) != 2*len(dst) {
		return invalid("an id has %d hex digits", 2*len(dst))
	}
	for _, c := range src {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return invalid("an id is lower-case hex")
		}
	}
	_, err := hex.Decode(dst, src)
	return err
}

// GitHash is git's id of an object of the type kind.
func GitHash(kind string, body []byte) GitID {
	h := newGitHash(kind, uint64(len(body)))
	h.Write(body)
	return GitID(h.Sum(nil))
}

func newGitHash(kind string, size uint64) hash.Hash {
	h := sha1.New()
	h.Write([]byte(kind + " " + strconv.FormatUint(size, 10) + "\x00"))
	return h
}

// ContentHash computes both ids of a content in one pass. The git id needs the
// size before the first byte.
type ContentHash struct {
	id, git hash.Hash
	size, n uint64
}

// NewContentHash starts the hash of a content of exactly size bytes.
func NewContentHash(size uint64) *ContentHash {
	return &ContentHash{id: sha256.New(), git: newGitHash("blob", size), size: size}
}

func (h *ContentHash) Write(p []byte) (int, error) {
	h.id.Write(p)
	h.git.Write(p)
	h.n += uint64(len(p))
	return len(p), nil
}

// Sum gives the ids. It refuses another number of bytes than was announced.
func (h *ContentHash) Sum() (ID, GitID, error) {
	if h.n != h.size {
		return ID{}, GitID{}, invalid("%d bytes were announced, %d came", h.size, h.n)
	}
	return ID(h.id.Sum(nil)), GitID(h.git.Sum(nil)), nil
}

// HashContent gives both ids of a content that is in memory.
func HashContent(b []byte) (ID, GitID) {
	return sha256.Sum256(b), GitHash("blob", b)
}
