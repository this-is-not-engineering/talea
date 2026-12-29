package format

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	MaxPath    = 2048     // PostgreSQL cannot index a much longer key
	MaxMessage = 64 << 10 // of the tool API
)

// CheckPath holds for every door: the form of a path and the names that a git
// client would refuse or be harmed by. mode is that of the entry at the path.
func CheckPath(path []byte, mode Mode) error {
	if len(path) == 0 || len(path) > MaxPath {
		return invalid("a path has 1 to %d bytes", MaxPath)
	}
	for {
		name, rest, more := bytes.Cut(path, []byte{'/'})
		m := mode
		if more {
			m = ModeDir
		}
		if err := checkComponent(name, m); err != nil {
			return err
		}
		if !more {
			return nil
		}
		path = rest
	}
}

// CheckToolPath holds for a new path of the tool API.
func CheckToolPath(path []byte, mode Mode) error {
	if err := CheckPath(path, mode); err != nil {
		return err
	}
	if !utf8.Valid(path) {
		return invalid("the path is not UTF-8")
	}
	for _, c := range path {
		if c < 0x20 || c == 0x7f {
			return invalid("the path has a control character")
		}
	}
	for _, name := range bytes.Split(path, []byte{'/'}) {
		if len(name) > 255 {
			return invalid("a name in the path has more than 255 bytes")
		}
		if string(name) != ".gitmodules" && isDotGitmodules(name) {
			return invalid("write .gitmodules exactly so")
		}
	}
	return nil
}

// checkComponent is one name of a path or of a tree. The rules on git names are
// ported from git 2.43: path.c, utf8.c and fsck.c.
func checkComponent(name []byte, mode Mode) error {
	switch string(name) {
	case "", ".", "..":
		return invalid("a name in a path cannot be empty, . or ..")
	}
	if bytes.IndexByte(name, 0) >= 0 || bytes.IndexByte(name, '/') >= 0 {
		return invalid("a name cannot hold NUL or /")
	}
	regular := mode == ModeDeleted || mode == ModeFile || mode == ModeExecutable
	bad := hfsDot(name, "git") || ntfsDotGit(name) ||
		!regular && isDotGitmodules(name) ||
		(mode == ModeSubmodule || mode >= ModeDir) && (hfsDot(name, "gitattributes") || ntfsDot(name, "gitattributes", "gi7d29"))
	// Windows reads a backslash as a separator.
	for i, c := range name {
		if c == '\\' {
			bad = bad || ntfsDotGit(name[i+1:]) || !regular && ntfsDot(name[i+1:], "gitmodules", "gi7eba")
		}
	}
	if bad {
		return invalid("git does not allow the name %q", name)
	}
	return nil
}

func isDotGitmodules(name []byte) bool {
	return hfsDot(name, "gitmodules") || ntfsDot(name, "gitmodules", "gi7eba")
}

// hfsDot says whether macOS reads name as "." and needle.
func hfsDot(name []byte, needle string) bool {
	next := func() rune {
		for len(name) > 0 {
			r, n := utf8.DecodeRune(name)
			// git stops at bytes that are not UTF-8, and at U+FFFE and U+FFFF.
			if r == utf8.RuneError && n == 1 || r == 0xfffe || r == 0xffff {
				break
			}
			name = name[n:]
			switch {
			case r >= 0x200c && r <= 0x200f, r >= 0x202a && r <= 0x202e, r >= 0x206a && r <= 0x206f, r == 0xfeff:
				continue // HFS+ ignores these
			}
			return r
		}
		name = nil
		return 0
	}
	if next() != '.' {
		return false
	}
	for _, want := range needle {
		if r := next(); r > 127 || lower(byte(r)) != byte(want) {
			return false
		}
	}
	r := next()
	return r == 0 || r == '/'
}

func lower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		c += 'a' - 'A'
	}
	return c
}

// at is the byte at i, or 0 past the end, as in a C string.
func at(b []byte, i int) byte {
	if i < len(b) {
		return b[i]
	}
	return 0
}

func hasPrefixFold(b []byte, i int, prefix string) bool {
	for j := range len(prefix) {
		if lower(at(b, i+j)) != prefix[j] {
			return false
		}
	}
	return true
}

// ntfsDotGit is ".git" or "git~1", with what Windows drops after it.
func ntfsDotGit(name []byte) bool {
	i := 0
	switch {
	case hasPrefixFold(name, 0, ".git"):
		i = 4
	case hasPrefixFold(name, 0, "git~1"):
		i = 5
	default:
		return false
	}
	for ; ; i++ {
		switch at(name, i) {
		case 0, '\\', '/', ':':
			return true
		case '.', ' ':
		default:
			return false
		}
	}
}

// ntfsDot is "." and dotgit, or one of its short names on NTFS.
func ntfsDot(name []byte, dotgit, shortPrefix string) bool {
	tail := func(i int) bool {
		for ; ; i++ {
			switch at(name, i) {
			case 0, ':':
				return true
			case '.', ' ':
			default:
				return false
			}
		}
	}
	if at(name, 0) == '.' && hasPrefixFold(name, 1, dotgit) {
		return tail(len(dotgit) + 1)
	}
	if hasPrefixFold(name, 0, dotgit[:6]) && at(name, 6) == '~' && at(name, 7) >= '1' && at(name, 7) <= '4' {
		return tail(8)
	}
	sawTilde := false
	for i := 0; i < 8; i++ {
		c := at(name, i)
		switch {
		case c == 0:
			return false
		case sawTilde:
			if c < '0' || c > '9' {
				return false
			}
		case c == '~':
			i++
			if c = at(name, i); c < '1' || c > '9' {
				return false
			}
			sawTilde = true
		case i >= 6 || c&0x80 != 0 || lower(c) != shortPrefix[i]:
			return false
		}
	}
	return tail(8)
}

// CheckRefName holds for every door: git check-ref-format, and our own limits.
func CheckRefName(name string) error {
	short, ok := strings.CutPrefix(name, "refs/heads/")
	if !ok {
		short, ok = strings.CutPrefix(name, "refs/tags/")
	}
	bad := !ok || len(name) > 512 || !utf8.ValidString(name) ||
		strings.HasPrefix(short, "-") || short == "HEAD" || looksLikeID(short) ||
		strings.HasSuffix(name, ".") || strings.Contains(name, "..") || strings.Contains(name, "@{")
	for part := range strings.SplitSeq(name, "/") {
		// 250 leaves room for "<name>.lock".
		bad = bad || part == "" || part[0] == '.' || len(part) > 250 || strings.HasSuffix(part, ".lock")
	}
	for i := range len(name) {
		c := name[i]
		bad = bad || c <= ' ' || c == 0x7f || strings.IndexByte("~^:?*[\\", c) >= 0
	}
	if bad {
		return invalid("%q is not a valid ref name", name)
	}
	return nil
}

func looksLikeID(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdefABCDEF") == ""
}

// CheckName is the rule of the tool API for a name and for an email.
func CheckName(s string) error {
	if len(s) == 0 || len(s) > 255 || !utf8.ValidString(s) || s[0] == ' ' || s[len(s)-1] == ' ' ||
		strings.ContainsAny(s, "<>") || strings.ContainsFunc(s, unicode.IsControl) {
		return invalid("a name or email is 1 to 255 bytes of UTF-8 without control characters, < and >, and without a space at either end")
	}
	return nil
}

// CheckMessage is the rule of the tool API for a message.
func CheckMessage(s string) error {
	if len(s) == 0 || len(s) > MaxMessage || !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
		return invalid("a message is 1 byte to 64 KiB of UTF-8 without NUL")
	}
	return nil
}

// CheckTime is the rule of the tool API for a time that a caller gives.
func CheckTime(t, now time.Time) error {
	if t.Nanosecond() != 0 || t.After(now.Add(15*time.Minute)) || t.Before(now.Add(-24*time.Hour)) {
		return invalid("a time is in whole seconds, at most 15 minutes ahead and 24 hours behind")
	}
	return nil
}

// CheckIdentLine judges an author, committer or tagger line as git fsck does,
// without the word in front and without the line end.
func CheckIdentLine(line []byte) error {
	bad := func(why string) error { return invalid("ident line: %s", why) }
	if bytes.IndexByte(line, '\n') >= 0 || bytes.IndexByte(line, 0) >= 0 {
		return bad("line feed or NUL")
	}
	i := bytes.IndexAny(line, "<>")
	switch {
	case i == 0 && line[0] == '<':
		return bad("missing name before email")
	case i >= 0 && line[i] == '>':
		return bad("bad name")
	case i < 0:
		return bad("missing email")
	case line[i-1] != ' ':
		return bad("missing space before email")
	}
	rest := line[i+1:]
	i = bytes.IndexAny(rest, "<>")
	if i < 0 || rest[i] != '>' {
		return bad("bad email")
	}
	date, ok := bytes.CutPrefix(rest[i+1:], []byte{' '})
	if !ok {
		return bad("missing space before date")
	}
	// git 2.43 skips more blanks here.
	seconds, zone, ok := bytes.Cut(bytes.TrimLeft(date, " \t"), []byte{' '})
	n, err := strconv.ParseUint(string(seconds), 10, 64)
	switch {
	case !ok || err != nil && !errors.Is(err, strconv.ErrRange):
		return bad("bad date")
	case len(seconds) > 1 && seconds[0] == '0':
		return bad("zero-padded date")
	case n > math.MaxInt64:
		return bad("date overflow")
	}
	if len(zone) != 5 || zone[0] != '+' && zone[0] != '-' || strings.Trim(string(zone[1:]), "0123456789") != "" {
		return bad("bad time zone")
	}
	return nil
}
