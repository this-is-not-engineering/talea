package merge

import (
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestApplyEdits(t *testing.T) {
	for name, c := range map[string]struct {
		file   string
		edits  []Edit
		want   string
		faults []Fault
	}{
		"one":                 {"a b c", []Edit{{"b", "x"}}, "a x c", nil},
		"two, any order":      {"a b c", []Edit{{"c", "3"}, {"a", "1"}}, "1 b 3", nil},
		"they may touch":      {"abcd", []Edit{{"ab", "1"}, {"cd", "2"}}, "12", nil},
		"never the result":    {"ab", []Edit{{"a", "b"}, {"b", "a"}}, "ba", nil},
		"all of it":           {"ab", []Edit{{"ab", ""}}, "", nil},
		"empty old":           {"ab", []Edit{{"", "x"}}, "", []Fault{{Reason: "old_empty", Edit: 1}}},
		"not found":           {"ab", []Edit{{"a", "x"}, {"c", "x"}}, "", []Fault{{Reason: "old_not_found", Edit: 2}}},
		"overlapping places":  {"aaa", []Edit{{"aa", "x"}}, "", []Fault{{Reason: "old_not_unique", Edit: 1, Lines: []int{1, 1}}}},
		"first five places":   {strings.Repeat("x\n", 9), []Edit{{"x", "y"}}, "", []Fault{{Reason: "old_not_unique", Edit: 1, Lines: []int{1, 2, 3, 4, 5}}}},
		"overlap":             {"abc", []Edit{{"bc", "1"}, {"ab", "2"}}, "", []Fault{{Reason: "edits_overlap", Edit: 2}}},
		"inside":              {"abcd", []Edit{{"abcd", "1"}, {"bc", "2"}}, "", []Fault{{Reason: "edits_overlap", Edit: 2}}},
		"the same twice":      {"ab", []Edit{{"a", "1"}, {"a", "2"}}, "", []Fault{{Reason: "edits_overlap", Edit: 2}}},
		"CRLF, plain feeds":   {"a\r\nb\r\n", []Edit{{"a\nb\n", "c\nd\n"}}, "c\r\nd\r\n", nil},
		"CRLF sent as CRLF":   {"a\r\nb\r\n", []Edit{{"a\r\n", "c\r\n"}}, "c\r\nb\r\n", nil},
		"CRLF, no last end":   {"a\r\nb", []Edit{{"a\nb", "a\nc"}}, "a\r\nc", nil},
		"mixed, as sent":      {"a\r\nb\n", []Edit{{"b\n", "c\n"}}, "a\r\nc\n", nil},
		"mixed, no reading":   {"a\r\nb\n", []Edit{{"a\nb", "x"}}, "", []Fault{{Reason: "old_not_found", Edit: 1}}},
		"mixed, with \\r":     {"a\r\nb\n", []Edit{{"a\r\nb", "x"}}, "x\n", nil},
		"Latin-1 stays":       {"caf\xe9\nx\n", []Edit{{"x", "é"}}, "caf\xe9\né\n", nil},
		"U+FFFD in old":       {"a�", []Edit{{"�", "x"}}, "", []Fault{{Reason: "replacement_character", Edit: 1}}},
		"U+FFFD in new":       {"caf\xe9 x", []Edit{{"x", "�"}}, "", []Fault{{Reason: "replacement_character", Edit: 1}}},
		"U+FFFD in new, fine": {"a x", []Edit{{"x", "�"}}, "a �", nil},
		"binary":              {"a\x00b", []Edit{{"a", "x"}}, "", []Fault{{Reason: "binary"}}},
		"NUL after the head":  {strings.Repeat("a", 8000) + "\x00b", []Edit{{"b", "c"}}, strings.Repeat("a", 8000) + "\x00c", nil},
		"all faults at once": {"aa", []Edit{{"", ""}, {"z", ""}, {"a", ""}}, "",
			[]Fault{{Reason: "old_empty", Edit: 1}, {Reason: "old_not_found", Edit: 2}, {Reason: "old_not_unique", Edit: 3, Lines: []int{1, 1}}}},
	} {
		got, faults := ApplyEdits([]byte(c.file), c.edits)
		if string(got) != c.want || !reflect.DeepEqual(faults, c.faults) || (faults == nil) != (got != nil) {
			t.Errorf("%s: got %q %+v", name, got, faults)
		}
	}
}

// Random files with LF, CRLF and mixed ends and wrong bytes: outside of the edit
// no byte changes.
func TestApplyEditsKeepsTheRest(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	parts := []string{"a", "b", "c", " ", "é", "x", "y", "\xe9", "\r"}
	applied, converted := 0, 0
	for range 1_000_000 {
		kind := r.IntN(3) // LF, CRLF, mixed
		var file strings.Builder
		for range r.IntN(24) {
			switch {
			case r.IntN(4) > 0:
				if p := parts[r.IntN(len(parts))]; p != "\r" || kind == 2 {
					file.WriteString(p)
				}
			case kind == 1 || kind == 2 && r.IntN(2) == 0:
				file.WriteString("\r\n")
			default:
				file.WriteString("\n")
			}
		}
		// What file_read shows, and a piece of it.
		shown := file.String()
		crlf := crlfFile([]byte(shown))
		if crlf {
			shown = strings.ReplaceAll(shown, "\r\n", "\n")
		}
		// A CR before a CRLF cannot be told from the CRLF that a caller may send.
		if shown == "" || crlf && strings.Contains(shown, "\r") {
			continue
		}
		i := r.IntN(len(shown))
		j := i + 1 + r.IntN(len(shown)-i)
		old := shown[i:j]
		next := []string{"", "z", "z\nz", "ü\n"}[r.IntN(4)]
		if !utf8.ValidString(old) {
			continue // no caller can send it
		}
		got, faults := ApplyEdits([]byte(file.String()), []Edit{{old, next}})
		if faults != nil {
			if faults[0].Reason != "old_not_unique" || len(places([]byte(shown), []byte(old), 2)) < 2 {
				t.Fatalf("%q, old %q: %+v", file.String(), old, faults)
			}
			continue
		}
		want := shown[:i] + next + shown[j:]
		if crlf {
			want = strings.ReplaceAll(want, "\n", "\r\n")
			converted++
		}
		applied++
		if string(got) != want {
			t.Fatalf("%q, old %q, new %q: got %q, want %q", file.String(), old, next, got, want)
		}
	}
	t.Logf("%d edits, %d of them in CRLF files", applied, converted)
	if applied < 100_000 || converted < 10_000 {
		t.Errorf("too few cases: %d, %d", applied, converted)
	}
}
