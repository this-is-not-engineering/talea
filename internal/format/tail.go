package format

import (
	"bytes"
	"slices"
	"strconv"
	"strings"
)

// MaxTail bounds the tail of a changeset and of a tag.
const MaxTail = 16 << 20

// CheckTail holds for the tail of a changeset at every door.
func CheckTail(tail []byte) error { return checkTail(tail, "author ") }

// CheckTagTail holds for the tail of an annotated tag at every door.
func CheckTagTail(tail []byte) error { return checkTail(tail, "tag ") }

func checkTail(tail []byte, first string) error {
	if len(tail) > MaxTail {
		return tooLarge("a tail has at most 16 MiB")
	}
	if !bytes.HasPrefix(tail, []byte(first)) {
		return invalid("the tail must begin with %q", first)
	}
	head, _, blank := bytes.Cut(tail, []byte("\n\n"))
	if !blank && tail[len(tail)-1] != '\n' {
		return invalid("the header of the tail must end with a line end")
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return invalid("NUL in the header of the tail")
	}
	return nil
}

func lineEnd(b []byte) int {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return i + 1
	}
	return len(b)
}

// headers splits a tail into its headers, each with its continuation lines, and
// the rest from the first empty line on.
func headers(tail []byte) (hs [][]byte, rest []byte) {
	for len(tail) > 0 && tail[0] != '\n' {
		end := lineEnd(tail)
		for end < len(tail) && tail[end] == ' ' {
			end += lineEnd(tail[end:])
		}
		hs = append(hs, tail[:end])
		tail = tail[end:]
	}
	return hs, tail
}

// Unsigned removes the signature headers. It is part of the format.
func Unsigned(tail []byte) []byte {
	hs, rest := headers(tail)
	kept := slices.DeleteFunc(hs, func(h []byte) bool {
		return bytes.HasPrefix(h, []byte("gpgsig ")) || bytes.HasPrefix(h, []byte("gpgsig-sha256 ")) || bytes.HasPrefix(h, []byte("mergetag "))
	})
	out := bytes.Join(append(kept, rest), nil)
	if len(out) == len(tail) {
		return tail
	}
	return out
}

// Ident is who and when in a line that we write. The zone is always +0000.
type Ident struct {
	Name, Email string
	Time        int64 // seconds since 1970
}

// line checks first, so that no caller can add a second header line.
func (i Ident) line(word string) ([]byte, error) {
	if err := CheckName(i.Name); err != nil {
		return nil, err
	}
	if err := CheckName(i.Email); err != nil {
		return nil, err
	}
	if i.Time < 0 {
		return nil, invalid("a time before 1970")
	}
	return []byte(word + " " + i.Name + " <" + i.Email + "> " + strconv.FormatInt(i.Time, 10) + " +0000\n"), nil
}

// NewTail is the unsigned tail of a commit that we write.
func NewTail(author, committer Ident, message string) ([]byte, error) {
	a, err := author.line("author")
	if err != nil {
		return nil, err
	}
	c, err := committer.line("committer")
	if err != nil {
		return nil, err
	}
	if err := CheckMessage(message); err != nil {
		return nil, err
	}
	return withMessage(append(a, c...), message), nil
}

// NewTagTail is the tail of an annotated tag that we write. name is the part
// after refs/tags/.
func NewTagTail(name string, tagger Ident, message string) ([]byte, error) {
	if err := CheckRefName("refs/tags/" + name); err != nil {
		return nil, err
	}
	t, err := tagger.line("tagger")
	if err != nil {
		return nil, err
	}
	if message != "" {
		if err := CheckMessage(message); err != nil {
			return nil, err
		}
	}
	return withMessage(append([]byte("tag "+name+"\n"), t...), message), nil
}

func withMessage(head []byte, message string) []byte {
	b := append(append(head, '\n'), message...)
	if message != "" && !strings.HasSuffix(message, "\n") {
		b = append(b, '\n')
	}
	return b
}

// Restamp is the tail of a commit that land rebases: without signatures, with a
// new committer line after the author.
func Restamp(tail []byte, committer Ident) ([]byte, error) {
	line, err := committer.line("committer")
	if err != nil {
		return nil, err
	}
	hs, rest := headers(Unsigned(tail))
	if len(hs) == 0 || !bytes.HasPrefix(hs[0], []byte("author ")) {
		return nil, invalid("the tail has no author line")
	}
	hs = slices.DeleteFunc(hs, func(h []byte) bool { return bytes.HasPrefix(h, []byte("committer ")) })
	return bytes.Join(append(slices.Insert(hs, 1, line), rest), nil), nil
}

// DropHeader removes the headers of this name.
func DropHeader(tail []byte, name string) []byte {
	hs, rest := headers(tail)
	hs = slices.DeleteFunc(hs, func(h []byte) bool { return bytes.HasPrefix(h, []byte(name+" ")) })
	return bytes.Join(append(hs, rest), nil)
}

// SquashTail is the unsigned tail of a squash: the author line of the source and
// no other header of it.
func SquashTail(source []byte, committer Ident, message string) ([]byte, error) {
	line, err := committer.line("committer")
	if err != nil {
		return nil, err
	}
	if err := CheckMessage(message); err != nil {
		return nil, err
	}
	hs, _ := headers(source)
	if len(hs) == 0 || !bytes.HasPrefix(hs[0], []byte("author ")) {
		return nil, invalid("the tail has no author line")
	}
	return withMessage(append(slices.Clip(hs[0]), line...), message), nil
}

// AppendHeader adds a header as the last one. Lines of value after the first
// become continuation lines, as for gpgsig.
func AppendHeader(tail []byte, name string, value []byte) []byte {
	value = bytes.ReplaceAll(bytes.TrimSuffix(value, []byte("\n")), []byte("\n"), []byte("\n "))
	h := append(append([]byte(name+" "), value...), '\n')
	hs, rest := headers(tail)
	return bytes.Join(append(hs, h, rest), nil)
}

// CutTagSignature cuts a tag tail at the last line that begins a signature.
func CutTagSignature(tail []byte) []byte {
	cut := len(tail)
	for i := 0; i < len(tail); i += lineEnd(tail[i:]) {
		for _, p := range []string{"PGP SIGNATURE", "PGP MESSAGE", "SSH SIGNATURE", "SIGNED MESSAGE"} {
			if bytes.HasPrefix(tail[i:], []byte("-----BEGIN "+p+"-----")) {
				cut = i
			}
		}
	}
	return tail[:cut]
}
