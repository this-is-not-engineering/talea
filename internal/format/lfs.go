package format

import (
	"bytes"
	"encoding/hex"
	"regexp"
	"strconv"
)

// Pointer is what a Git LFS pointer file names.
type Pointer struct {
	OID  [32]byte
	Size int64
}

const lfsVersion = "https://git-lfs.github.com/spec/v1"

var lfsExt = regexp.MustCompile(`^ext-([0-9])-\w`)

// ParsePointer accepts: fewer than 1024 bytes; first line "version" with one of
// the three known URLs; then optional "ext-N-name sha256:…" lines; then "oid
// sha256:<64 lower-case hex>"; then "size <decimal, 0 or more>"; nothing else.
// Blank lines are skipped, as git-lfs does.
func ParsePointer(b []byte) (Pointer, bool) {
	var p Pointer
	if len(b) >= 1024 {
		return p, false
	}
	var lines [][]byte
	// git-lfs trims the file and takes CRLF line ends.
	for _, line := range bytes.Split(bytes.TrimSpace(b), []byte{'\n'}) {
		if line = bytes.TrimSuffix(line, []byte{'\r'}); len(line) > 0 {
			lines = append(lines, line)
		}
	}
	if len(lines) < 3 {
		return p, false
	}
	switch string(lines[0]) {
	case "version " + lfsVersion, "version https://hawser.github.com/spec/v1", "version http://git-media.io/v/2":
	default:
		return p, false
	}
	oid := func(b []byte) bool {
		h, ok := bytes.CutPrefix(b, []byte("sha256:"))
		var id ID
		ok = ok && id.UnmarshalText(h) == nil
		p.OID = id
		return ok
	}
	seen := map[byte]bool{}
	for _, line := range lines[1 : len(lines)-2] {
		key, value, _ := bytes.Cut(line, []byte{' '})
		m := lfsExt.FindSubmatch(key)
		if m == nil || seen[m[1][0]] || !oid(value) {
			return Pointer{}, false
		}
		seen[m[1][0]] = true
	}
	value, ok := bytes.CutPrefix(lines[len(lines)-2], []byte("oid "))
	if !ok || !oid(value) {
		return Pointer{}, false
	}
	value, ok = bytes.CutPrefix(lines[len(lines)-1], []byte("size "))
	size, err := strconv.ParseInt(string(value), 10, 64)
	if !ok || err != nil || size < 0 {
		return Pointer{}, false
	}
	p.Size = size
	return p, true
}

// FormatPointer writes the one canonical form.
func FormatPointer(p Pointer) []byte {
	return []byte("version " + lfsVersion + "\noid sha256:" + hex.EncodeToString(p.OID[:]) + "\nsize " + strconv.FormatInt(p.Size, 10) + "\n")
}
