package format

import "strings"

// The stable name of a change (merging.md): 16 random bytes, written as 32
// letters from 'z' (0) to 'k' (15), which no changeset id or git id uses.

// ChangeName writes the 16 bytes of a change id.
func ChangeName(id []byte) string {
	b := make([]byte, 0, 2*len(id))
	for _, x := range id {
		b = append(b, 'z'-x>>4, 'z'-x&15)
	}
	return string(b)
}

// ParseChangeName is the reverse of ChangeName.
func ParseChangeName(s string) ([]byte, bool) {
	if len(s) != 32 {
		return nil, false
	}
	b := make([]byte, 16)
	for i := range len(s) {
		if s[i] < 'k' || s[i] > 'z' {
			return nil, false
		}
		b[i/2] = b[i/2]<<4 | ('z' - s[i])
	}
	return b, true
}

// ChangeLabel is the name that a commit gives its change: Change-Id: in the
// last paragraph of the message, else the change-id header. "" for none.
func ChangeLabel(tail []byte) string {
	hs, rest := headers(tail)
	message := strings.Trim(string(rest), "\n")
	label := ""
	if i := strings.LastIndex(message, "\n\n"); i >= 0 {
		for line := range strings.SplitSeq(message[i+2:], "\n") {
			if v, ok := strings.CutPrefix(line, "Change-Id:"); ok {
				label = strings.TrimSpace(v)
			}
		}
	}
	for _, h := range hs {
		if v, ok := strings.CutPrefix(string(h), "change-id "); ok && !visible(label) {
			label = strings.TrimSpace(v)
		}
	}
	if !visible(label) {
		return ""
	}
	return label
}

// visible: 1 to 100 visible ASCII characters.
func visible(s string) bool {
	return len(s) > 0 && len(s) <= 100 && !strings.ContainsFunc(s, func(r rune) bool { return r < '!' || r > '~' })
}
