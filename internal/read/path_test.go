package read

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzPathInOut(f *testing.F) {
	for _, path := range []string{"docs/été.md", "caf\xe9.txt", "a\nb", "100%.txt", "a\tb", "%2F/x y", "👩‍👩‍👧.md", "می‌شود", "x\u202ey"} {
		f.Add([]byte(path))
	}
	f.Fuzz(func(t *testing.T, path []byte) {
		if bytes.HasPrefix(path, []byte("/")) {
			return // no path begins so
		}
		out := PathOut(path)
		back, err := PathIn(out)
		if err != nil || !bytes.Equal(back, path) || !utf8.ValidString(out) || strings.ContainsFunc(out, hidden) || strings.Contains(out, "\t") {
			t.Fatalf("%q -> %q -> %q, %v", path, out, back, err)
		}
	})
}

func TestPathForms(t *testing.T) {
	for in, want := range map[string]string{
		"docs/été.md": "docs/été.md", "caf\xe9.txt": "/caf%E9.txt", "a\nb": "/a%0Ab", "100%.txt": "100%.txt", "👩‍👩‍👧.md": "👩‍👩‍👧.md",
	} {
		if got := PathOut([]byte(in)); got != want {
			t.Errorf("PathOut(%q) = %q, want %q", in, got, want)
		}
	}
	// A leading slash is a mistake that models make often.
	if got, err := PathIn("/README.md"); err != nil || string(got) != "README.md" {
		t.Errorf("%q %v", got, err)
	}
}

func FuzzGlob(f *testing.F) {
	f.Add("**/*_test.go", "a/b/x_test.go")
	f.Add("a/?/**", "a/é/c")
	f.Fuzz(func(t *testing.T, glob, path string) {
		pattern, fixed, err := globPattern(glob)
		// What matches begins with the directories that the walk is limited to.
		if err == nil && pattern.MatchString(path) && !strings.HasPrefix(path, fixed) {
			t.Fatalf("%q matches %q, fixed %q", glob, path, fixed)
		}
	})
}

// A line longer than the buffer keeps its length and its end, wherever the
// pieces are cut.
func TestNextLine(t *testing.T) {
	for n := range 40 {
		in := bufio.NewReaderSize(strings.NewReader(strings.Repeat("x", n)+"\r\ny"), 16)
		data, got, end, err := nextLine(in, 5)
		if err != nil || got != n || end != "\r\n" || len(data) != min(n, 5) {
			t.Fatalf("%d: %q %d %q %v", n, data, got, end, err)
		}
		if data, got, end, err = nextLine(in, 5); err != nil || string(data) != "y" || got != 1 || end != "" {
			t.Fatalf("%d: last line %q %d %q %v", n, data, got, end, err)
		}
		if _, _, _, err = nextLine(in, 5); err != io.EOF {
			t.Fatal(err)
		}
	}
}
