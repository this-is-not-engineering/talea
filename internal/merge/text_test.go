package merge

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// mergeFile is git merge-file with one side taken in every hunk.
func mergeFile(t testing.TB, dir, favor string, base, branch, change []byte) []byte {
	for name, v := range map[string][]byte{"b": base, "o": branch, "t": change} {
		if err := os.WriteFile(filepath.Join(dir, name), v, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("git", "merge-file", "-p", "-q", favor, "o", "b", "t")
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_DIR=/nonexistent", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null"}
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("git merge-file %s: %v", favor, err)
	}
	return out.Bytes()
}

// sides checks that all hunks as one side give what git gives for that side.
func sides(t testing.TB, ours, theirs string, base, branch, change []byte) (hunks int) {
	segs, err := mergeText(ctx, ours, base, branch, change, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range segs {
		if s.Conflict {
			hunks++
		}
	}
	lacks := lacksNewline(base, branch, change)
	for _, side := range []struct {
		favor string
		pick  func(int, Seg) []byte
	}{
		{"--ours", func(_ int, s Seg) []byte { return s.Branch }},
		{"--theirs", func(_ int, s Seg) []byte { return s.Change }},
	} {
		want := mergeFile(t, theirs, side.favor, base, branch, change)
		if got := assemble(segs, side.pick, lacks); !bytes.Equal(got, want) {
			t.Fatalf("%s of base %q branch %q change %q:\ngot  %q\nwant %q", side.favor, base, branch, change, got, want)
		}
	}
	return hunks
}

var parserLines = []string{"a", "b", "c", "d", "", "}", "<<<<<<< branch", "||||||| base", "=======", ">>>>>>> change",
	"<<<<<<<<<<", "== x"}

func randomLines(r *rand.Rand, max int) []string {
	out := make([]string, r.IntN(max+1))
	for i := range out {
		out[i] = parserLines[r.IntN(len(parserLines))]
	}
	return out
}

// mutate inserts, deletes and replaces a few lines.
func mutate(r *rand.Rand, lines, words []string) []string {
	out := append([]string(nil), lines...)
	for range 1 + r.IntN(3) {
		i := r.IntN(len(out) + 1)
		switch word := words[r.IntN(len(words))]; {
		case i == len(out) || r.IntN(3) == 0:
			out = append(out[:i], append([]string{word}, out[i:]...)...)
		case r.IntN(2) == 0:
			out = append(out[:i], out[i+1:]...)
		default:
			out[i] = word
		}
	}
	return out
}

// Test 3 of merging.md: the parser, on lines that look like markers, and CRLF.
func TestParserAgainstGit(t *testing.T) {
	ours, theirs := t.TempDir(), t.TempDir()
	hunks := 0
	for seed := range uint64(3000) {
		r := rand.New(rand.NewPCG(seed, 1))
		base := randomLines(r, 12)
		end := "\n"
		if seed%3 == 0 {
			end = "\r\n"
		}
		file := func(lines []string) []byte {
			if len(lines) == 0 {
				return nil
			}
			return []byte(strings.Join(lines, end) + end)
		}
		hunks += sides(t, ours, theirs, file(base), file(mutate(r, base, parserLines)), file(mutate(r, base, parserLines)))
	}
	if hunks < 500 {
		t.Errorf("only %d hunks: the cases are too easy", hunks)
	}
}

func FuzzHunks(f *testing.F) {
	taltest.Git(f, f.TempDir(), "version")
	f.Add("a\nb\nc\n", "a\nx\nc\n", "a\ny\nc\n")
	f.Add("", "<<<<<<< branch\n", "=======\n")
	f.Add("a\r\n", "b\r\n", "c\r\n")
	f.Fuzz(func(t *testing.T, base, branch, change string) {
		for _, v := range []string{base, branch, change} {
			// Binary files are not merged, and merge-file treats a missing last
			// newline in its own way: the rule of merging.md has its own test.
			if len(v) > 1<<16 || strings.ContainsRune(v, 0) || v != "" && !strings.HasSuffix(v, "\n") {
				t.Skip()
			}
		}
		sides(t, t.TempDir(), t.TempDir(), []byte(base), []byte(branch), []byte(change))
	})
}

func TestFinalNewlineAndMarkers(t *testing.T) {
	dir := t.TempDir()
	merged := func(base, branch, change string, union bool) (string, int) {
		t.Helper()
		segs, err := mergeText(ctx, dir, []byte(base), []byte(branch), []byte(change), union)
		if err != nil {
			t.Fatal(err)
		}
		hunks := 0
		out := assemble(segs, func(int, Seg) []byte { hunks++; return []byte("?\n") },
			lacksNewline([]byte(base), []byte(branch), []byte(change)))
		return string(out), hunks
	}
	for _, c := range []struct {
		base, branch, change, want string
		hunks                      int
		union                      bool
	}{
		// The side that changed the last newline says how the result ends.
		{"a\nb\nc\n", "A\nb\nc\n", "a\nb\nc", "A\nb\nc", 0, false},
		{"a\nb\nc", "a\nb\nc\n", "a\nb\nC", "a\nb\nC\n", 0, false},
		{"a\nb\nc", "A\nb\nc", "a\nb\nc\nd", "A\nb\nc\nd", 0, false},
		// Both made the same change: no hunk.
		{"a\n", "b\n", "b\n", "b\n", 0, false},
		{"a\nb\nc\n", "a\nx\nc\n", "a\ny\nc\n", "a\n?\nc\n", 1, false},
		{"a\nb\nc\n", "a\nx\nc\n", "a\ny\nc\n", "a\nx\ny\nc\n", 0, true},
		// Markers of the file itself are text.
		{"<<<<<<< branch\n1\n=======\n", "<<<<<<< branch\n2\n=======\n", "<<<<<<< branch\n3\n=======\n",
			"<<<<<<< branch\n?\n=======\n", 1, false},
	} {
		if got, hunks := merged(c.base, c.branch, c.change, c.union); got != c.want || hunks != c.hunks {
			t.Errorf("merge %q %q %q: %q with %d hunks, want %q with %d", c.base, c.branch, c.change, got, hunks, c.want, c.hunks)
		}
	}
}

func TestMergeTooSlow(t *testing.T) {
	defer func(d time.Duration) { mergeTime = d }(mergeTime)
	mergeTime = time.Nanosecond
	if _, err := mergeText(ctx, t.TempDir(), []byte("a\n"), []byte("b\n"), []byte("c\n"), false); !errors.Is(err, errSlow) {
		t.Fatal(err)
	}
}
