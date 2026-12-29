package format

import (
	"bytes"
	"strings"
	"testing"
)

func TestChangeName(t *testing.T) {
	id := []byte{0x00, 0x0f, 0xf0, 0xff, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	name := ChangeName(id)
	if !strings.HasPrefix(name, "zzzkkzkk") {
		t.Error(name)
	}
	if back, ok := ParseChangeName(name); !ok || !bytes.Equal(back, id) {
		t.Error(back, ok)
	}
	for _, bad := range []string{"", name[1:], "a" + name[1:], strings.Repeat("Z", 32)} {
		if _, ok := ParseChangeName(bad); ok {
			t.Error("taken:", bad)
		}
	}
}

func TestChangeLabel(t *testing.T) {
	head := "author a <a@example.com> 1 +0000\ncommitter a <a@example.com> 1 +0000\n"
	for tail, want := range map[string]string{
		head + "\ns\n\nbody\n\nChange-Id: I1\nSigned-off-by: a\n":     "I1",
		head + "\nChange-Id: I1\n":                                    "", // the subject
		head + "\ns\n\nChange-Id: I1\n\nbody\n":                       "", // not the last paragraph
		head + "change-id abc\n\ns\n":                                 "abc",
		head + "change-id abc\n\ns\n\nChange-Id: I1\n":                "I1",
		head + "change-id abc\n\ns\n\nChange-Id: two words\n":         "abc",
		head + "\ns\n\nChange-Id: " + strings.Repeat("x", 101) + "\n": "",
		head + "\ns\n\nChange-Id: é\n":                                "",
	} {
		if got := ChangeLabel([]byte(tail)); got != want {
			t.Errorf("%q: %q, want %q", tail, got, want)
		}
	}
}
