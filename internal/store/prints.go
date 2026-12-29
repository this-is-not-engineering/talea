package store

// How a removed literal is recognised (removal.md, "What clients see").

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"math/bits"
	"slices"
)

const modulus = 1<<61 - 1

// Print recognises a literal without holding it.
type Print struct {
	Len  int
	Key  [32]byte
	Roll uint64   // finds candidates fast
	Mac  [32]byte // HMAC-SHA256(Key, literal), confirms one
}

func mac(key [32]byte, b []byte) (out [32]byte) {
	h := hmac.New(sha256.New, key[:])
	h.Write(b)
	h.Sum(out[:0])
	return out
}

func mulmod(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	r := (lo & modulus) + (lo>>61 | hi<<3)
	if r >= modulus {
		r -= modulus
	}
	return r
}

func base(key [32]byte) uint64 {
	m := mac(key, []byte("base"))
	return binary.BigEndian.Uint64(m[:])%(modulus-512) + 256
}

func roll(h, b uint64, c byte) uint64 { return (mulmod(h, b) + uint64(c)) % modulus }

// NewPrint is the print of a literal of at least one byte.
func NewPrint(literal []byte, key [32]byte) Print {
	p := Print{Len: len(literal), Key: key, Mac: mac(key, literal)}
	b := base(key)
	for _, c := range literal {
		p.Roll = roll(p.Roll, b, c)
	}
	return p
}

// Find says where the literal begins in b, or -1.
func (p *Print) Find(b []byte) int {
	n := p.Len
	if n <= 0 || len(b) < n {
		return -1
	}
	x := base(p.Key)
	top := uint64(1) // x^(n-1)
	for range n - 1 {
		top = mulmod(top, x)
	}
	var h uint64
	for i, c := range b {
		if i >= n {
			h = (h + modulus - mulmod(uint64(b[i-n]), top)) % modulus
		}
		h = roll(h, x, c)
		if i >= n-1 && h == p.Roll {
			if m := mac(p.Key, b[i-n+1:i+1]); hmac.Equal(m[:], p.Mac[:]) {
				return i - n + 1
			}
		}
	}
	return -1
}

// needle is one text to look for: a literal while it is known, else its print.
type needle struct {
	lit   []byte
	print *Print
	mask  []byte
}

func (n *needle) size() int {
	if n.print != nil {
		return n.print.Len
	}
	return len(n.lit)
}

func (n *needle) find(b []byte) int {
	if n.print != nil {
		return n.print.Find(b)
	}
	return bytes.Index(b, n.lit)
}

// needles are applied in order: the longer ones first.
type needles []needle

func (ns needles) sort() needles {
	slices.SortStableFunc(ns, func(a, b needle) int { return b.size() - a.size() })
	return ns
}

func (ns needles) in(b []byte) bool {
	return slices.ContainsFunc(ns, func(n needle) bool { return n.find(b) >= 0 })
}

// edit replaces bytes of the old text; it is what the file for a restore holds.
type edit struct {
	At  int    `json:"at"`
	Len int    `json:"len"`
	New []byte `json:"new"`
}

// edits gives the places of the needles in b, ascending and without overlap.
func (ns needles) edits(b []byte) []edit {
	var out []edit
	taken := func(at, n int) (bool, int) {
		for _, e := range out {
			if at < e.At+e.Len && e.At < at+n {
				return true, e.At + e.Len
			}
		}
		return false, 0
	}
	for i := range ns {
		n := &ns[i]
		for from := 0; from <= len(b); {
			at := n.find(b[from:])
			if at < 0 {
				break
			}
			at += from
			if over, next := taken(at, n.size()); over {
				from = max(next, at+1)
				continue
			}
			out = append(out, edit{at, n.size(), n.mask})
			from = at + n.size()
		}
	}
	slices.SortFunc(out, func(a, b edit) int { return a.At - b.At })
	return out
}

func apply(b []byte, edits []edit) []byte {
	if len(edits) == 0 {
		return b
	}
	var out []byte
	at := 0
	for _, e := range edits {
		out = append(append(out, b[at:e.At]...), e.New...)
		at = e.At + e.Len
	}
	return append(out, b[at:]...)
}

// replace gives b without any of the needles. A mask and what stands beside it
// can make one again, so it goes on until none is there; after some passes the
// places are cut out, which always ends.
func (ns needles) replace(b []byte) []byte {
	for pass := 0; ; pass++ {
		edits := ns.edits(b)
		if len(edits) == 0 {
			return b
		}
		if pass >= maskPasses {
			for i := range edits {
				edits[i].New = nil
			}
		}
		b = apply(b, edits)
	}
}

const maskPasses = 8

// searchChunk is how much of a long content is in memory at a time.
const searchChunk = 1 << 20

// inReader searches a content in pieces that overlap by the longest needle.
func (ns needles) inReader(r io.Reader) (bool, error) {
	over := 0
	for i := range ns {
		over = max(over, ns[i].size()-1)
	}
	buf := make([]byte, over+searchChunk)
	kept := 0
	for {
		n, err := io.ReadFull(r, buf[kept:])
		if ns.in(buf[:kept+n]) {
			return true, nil
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		kept = copy(buf, buf[len(buf)-over:])
	}
}

func rollBytes(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

func binary64(id [16]byte) uint64 { return binary.BigEndian.Uint64(id[:8]) }
