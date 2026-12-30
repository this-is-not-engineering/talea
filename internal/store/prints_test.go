package store

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

func TestPrintFindsAsIndexDoes(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	var key [32]byte
	random := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = "ab\xff\x00"[r.IntN(4)]
		}
		return b
	}
	for range 20000 {
		key[0] = byte(r.IntN(256))
		lit, text := random(1+r.IntN(8)), random(r.IntN(64))
		p := NewPrint(lit, key)
		if got, want := p.Find(text), bytes.Index(text, lit); got != want {
			t.Fatalf("Find(%q in %q) = %d, want %d", lit, text, got, want)
		}
	}
}

func TestNeedlesAcrossPieces(t *testing.T) {
	ns := needles{{lit: []byte("secret-one"), mask: []byte("X")}}
	text := append(bytes.Repeat([]byte{'.'}, searchChunk-4), "secret-one tail"...)
	for _, b := range [][]byte{text, append(bytes.Repeat([]byte{'.'}, searchChunk+5), "secret-one"...)} {
		if found, err := ns.inReader(bytes.NewReader(b)); err != nil || found != 0 {
			t.Fatalf("not found across pieces: %v %v", found, err)
		}
	}
	if found, _ := ns.inReader(bytes.NewReader(bytes.Repeat([]byte{'.'}, 3*searchChunk))); found >= 0 {
		t.Fatal("found nothing there")
	}
	// The longer one wins where two overlap.
	two := needles{{lit: []byte("key=abc"), mask: []byte("L")}, {lit: []byte("abc"), mask: []byte("S")}}.sort()
	if got := string(two.replace([]byte("key=abc abc"))); got != "L S" {
		t.Fatalf("got %q", got)
	}
}

// A hundred prints of one length cost as much as one: they share the pass.
func TestManyPrintsOnePass(t *testing.T) {
	key := [32]byte{1, 2, 3}
	var ns needles
	for i := range 100 {
		p := NewPrint(fmt.Appendf(nil, "literal-number-%05d", i), key)
		ns = append(ns, needle{print: &p})
	}
	text := bytes.Repeat([]byte("nothing to see here "), 1<<19) // 10 MiB
	start := time.Now()
	if ns.in(text) {
		t.Fatal("found nothing there")
	}
	many := time.Since(start)
	start = time.Now()
	ns[:1].in(text)
	if one := time.Since(start); many > 10*one {
		t.Errorf("100 prints took %v, one takes %v", many, one)
	}
	if at := ns.matcher().find(append(text, "literal-number-00042"...)); at != 42 {
		t.Error("found", at)
	}
}
