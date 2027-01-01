package store

// Old git ids in texts, and the new form of a message or an ident line.

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// oldIDs is all commit and tag ids of a pool, and which of them get replaced.
type oldIDs struct {
	all []string
	to  map[string]string
}

func newOldIDs() *oldIDs { return &oldIDs{to: map[string]string{}} }

func (o *oldIDs) add(git format.GitID) { o.all = append(o.all, git.String()) }

func (o *oldIDs) replace(old, new format.GitID) { o.to[old.String()] = new.String() }

func (o *oldIDs) sort() {
	slices.Sort(o.all)
	o.all = slices.Compact(o.all)
}

// A run of hex digits that no other hex digit touches.
var hexRun = regexp.MustCompile(`[0-9A-Fa-f]+`)

// full is the one id of the pool that begins with run, if it gets replaced.
func (o *oldIDs) full(run []byte) (string, bool) {
	if len(run) < 7 || len(run) > 40 {
		return "", false
	}
	prefix := strings.ToLower(string(run))
	i, _ := slices.BinarySearch(o.all, prefix)
	if i == len(o.all) || !strings.HasPrefix(o.all[i], prefix) || i+1 < len(o.all) && strings.HasPrefix(o.all[i+1], prefix) {
		return "", false
	}
	_, ok := o.to[o.all[i]]
	return o.all[i], ok
}

// named gives the replaced ids that text names.
func (o *oldIDs) named(text []byte) (out []string) {
	for _, run := range hexRun.FindAll(text, -1) {
		if id, ok := o.full(run); ok {
			out = append(out, id)
		}
	}
	return out
}

// exchange writes the same number of digits of the new id.
func (o *oldIDs) exchange(text []byte) []byte {
	return hexRun.ReplaceAllFunc(text, func(run []byte) []byte {
		if id, ok := o.full(run); ok && o.to[id] != "" {
			return []byte(o.to[id][:len(run)])
		}
		return run
	})
}

// message splits a tail at the empty line that ends its header.
func message(tail []byte) []byte {
	_, m, _ := bytes.Cut(tail, []byte("\n\n"))
	return m
}

func withMessageExchanged(tail []byte, o *oldIDs) []byte {
	head, m, blank := bytes.Cut(tail, []byte("\n\n"))
	if !blank {
		return tail
	}
	changed := o.exchange(m)
	if bytes.Equal(changed, m) {
		return tail
	}
	return append(append(append([]byte{}, head...), '\n', '\n'), changed...)
}

var (
	identLine = regexp.MustCompile(`^(author|committer|tagger) [^<>]*<[^<>]*> -?[0-9]+ [+-][0-9]+\n?$`)
	identTime = regexp.MustCompile(`> (-?[0-9]+ [+-][0-9]+)\n?$`)
)

func erasedIdent(word string, old []byte) string {
	at := "0 +0000"
	if m := identTime.FindSubmatch(old); m != nil {
		at = string(m[1])
	}
	return word + " erased <erased> " + at + "\n"
}

// headerLine gives the first header line that begins with word and a space.
func headerLine(tail []byte, word string) []byte {
	head, _, _ := bytes.Cut(tail, []byte("\n\n"))
	for line := range bytes.Lines(head) {
		if bytes.HasPrefix(line, []byte(word+" ")) {
			return line
		}
	}
	return nil
}

// erasedTail is what stays of a tail that is removed as a whole. name is the tag
// line of a tag tail, else nil.
func erasedTail(old, name []byte, token string) []byte {
	if name != nil {
		return []byte(string(name) + erasedIdent("tagger", headerLine(old, "tagger")) + "\nerased " + token + "\n")
	}
	return []byte(erasedIdent("author", headerLine(old, "author")) +
		erasedIdent("committer", headerLine(old, "committer")) + "\nerased " + token + "\n")
}

// maskedTail replaces the literals in a tail. An ident line that is no longer
// one becomes "erased <erased>" with the old time.
func maskedTail(old []byte, ns needles, tag bool, token string) []byte {
	out := ns.replace(old)
	head, rest, blank := bytes.Cut(out, []byte("\n\n"))
	var fixed []byte
	for line := range bytes.Lines(head) {
		word, _, _ := strings.Cut(string(line), " ")
		whole := strings.TrimSuffix(string(line), "\n") + "\n"
		if (word == "author" || word == "committer" || word == "tagger") && !identLine.MatchString(whole) &&
			!bytes.Contains(old, []byte(whole)) {
			whole = erasedIdent(word, headerLine(old, word))
		}
		fixed = append(fixed, whole...)
	}
	if blank {
		fixed = append(append(fixed, '\n'), rest...)
	} else if len(head) > 0 && head[len(head)-1] != '\n' {
		fixed = fixed[:len(fixed)-1]
	}
	check, name := format.CheckTail, []byte(nil)
	if tag {
		check, name = format.CheckTagTail, ns.replace(headerLine(old, "tag"))
	}
	// A literal that spans the form of the header leaves nothing to keep.
	if check(fixed) != nil || tag && headerLine(fixed, "tagger") == nil && headerLine(old, "tagger") != nil ||
		!tag && (headerLine(fixed, "author") == nil || headerLine(fixed, "committer") == nil) {
		return erasedTail(old, name, token)
	}
	return fixed
}

// wholeToken is the text of a removed content, column or value.
func wholeToken(token string) string { return fmt.Sprintf("erased %s", token) }

// tokenSize is the length of a wholeToken.
const tokenSize = int64(len("erased ") + 32)

// wholeContent says that nothing of a content was kept.
var wholeContent = regexp.MustCompile(`^erased [0-9a-f]{32}$`)
