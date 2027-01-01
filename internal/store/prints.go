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

// rolling is the hash of every piece of n bytes of a text.
type rolling struct {
	n      int
	x, top uint64 // the base, and x^(n-1)
}

func newRolling(key [32]byte, n int) rolling {
	r := rolling{n: n, x: base(key), top: 1}
	for range n - 1 {
		r.top = mulmod(r.top, r.x)
	}
	return r
}

// over gives each piece of b to f, with its hash, until f says stop.
func (r rolling) over(b []byte, f func(at int, h uint64) (more bool)) {
	if r.n <= 0 || len(b) < r.n {
		return
	}
	var h uint64
	for i, c := range b {
		if i >= r.n {
			h = (h + modulus - mulmod(uint64(b[i-r.n]), r.top)) % modulus
		}
		h = roll(h, r.x, c)
		if i >= r.n-1 && !f(i-r.n+1, h) {
			return
		}
	}
}

// is confirms a candidate with the Mac.
func (p *Print) is(b []byte) bool {
	m := mac(p.Key, b)
	return hmac.Equal(m[:], p.Mac[:])
}

// Find says where the literal begins in b, or -1.
func (p *Print) Find(b []byte) int {
	found := -1
	if p.Len > 0 && len(b) >= p.Len {
		newRolling(p.Key, p.Len).over(b, func(at int, h uint64) bool {
			if h == p.Roll && p.is(b[at:at+p.Len]) {
				found = at
			}
			return found < 0
		})
	}
	return found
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

func (ns needles) in(b []byte) bool { return ns.matcher().find(b) >= 0 }

// matcher looks for many needles. The prints of one length and key share one
// pass over the bytes, so that a hundred of them cost as much as one.
type matcher struct {
	ns     needles
	prints []printPass
}

type printPass struct {
	rolling
	key    [32]byte
	byRoll map[uint64][]int // places in ns
}

func (ns needles) matcher() *matcher {
	m := &matcher{ns: ns}
	for i := range ns {
		p := ns[i].print
		if p == nil {
			continue
		}
		at := slices.IndexFunc(m.prints, func(x printPass) bool { return x.n == p.Len && x.key == p.Key })
		if at < 0 {
			at = len(m.prints)
			m.prints = append(m.prints, printPass{newRolling(p.Key, p.Len), p.Key, map[uint64][]int{}})
		}
		m.prints[at].byRoll[p.Roll] = append(m.prints[at].byRoll[p.Roll], i)
	}
	return m
}

// find gives the place in ns of a needle that b holds, or -1.
func (m *matcher) find(b []byte) int {
	for i := range m.ns {
		if m.ns[i].print == nil && bytes.Contains(b, m.ns[i].lit) {
			return i
		}
	}
	found := -1
	for _, pass := range m.prints {
		pass.over(b, func(at int, h uint64) bool {
			for _, i := range pass.byRoll[h] {
				if m.ns[i].print.is(b[at : at+pass.n]) {
					found = i
					return false
				}
			}
			return true
		})
		if found >= 0 {
			break
		}
	}
	return found
}

// edit replaces bytes of the old text; it is what the file for a restore holds.
type edit struct {
	At  int    `json:"at"`
	Len int    `json:"len"`
	New []byte `json:"new"`
	// Of is the length of the text of a tail that the edits were made from.
	Of int `json:"of,omitempty"`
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
			out = append(out, edit{At: at, Len: n.size(), New: n.mask})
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

// inReader searches a content in pieces that overlap by the longest needle. It
// gives the place in ns of one that is there, or -1.
func (ns needles) inReader(r io.Reader) (int, error) {
	over := 0
	for i := range ns {
		over = max(over, ns[i].size()-1)
	}
	m := ns.matcher()
	buf := make([]byte, over+searchChunk)
	kept := 0
	for {
		n, err := io.ReadFull(r, buf[kept:])
		if found := m.find(buf[:kept+n]); found >= 0 {
			return found, nil
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return -1, nil
		}
		if err != nil {
			return -1, err
		}
		kept = copy(buf, buf[len(buf)-over:])
	}
}

func rollBytes(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

func binary64(id [16]byte) uint64 { return binary.BigEndian.Uint64(id[:8]) }
