package gitcopy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func TestAttributesLikeGit(t *testing.T) {
	files := map[string][]byte{
		".gitattributes":       []byte("*.txt text\n*.bin -text merge=binary\n*.psd filter=lfs\n[attr]mine eol=crlf\n*.win mine\n"),
		"sub/.gitattributes":   []byte("*.txt eol=lf\n!x\ndeep/*.bin text=auto\n"),
		"a b/é/.gitattributes": []byte("* text\n"),
	}
	paths := []string{"a.txt", "a.bin", "p/q.psd", "w.win", "sub/a.txt", "sub/deep/a.bin", "a b/é/f", "plain", ":(glob)x", "-x.txt"}
	names := []string{"text", "eol", "filter", "merge"}

	repo := t.TempDir()
	taltest.Git(t, repo, "init", "-q")
	for p, b := range files {
		p = filepath.Join(repo, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var raw [][]byte
	for _, p := range paths {
		raw = append(raw, []byte(p))
	}
	got, err := Attributes(t.Context(), files, raw, names...)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range paths {
		f := strings.Split(taltest.Git(t, repo, append(append([]string{"check-attr", "-z"}, names...), "--", p)...), "\x00")
		want := map[string]string{}
		for ; len(f) >= 3; f = f[3:] {
			want[f[1]] = f[2]
		}
		if !reflect.DeepEqual(got[i], want) {
			t.Errorf("%s: %v, git says %v", p, got[i], want)
		}
	}
	if got[0]["text"] != "set" || got[1]["text"] != "unset" || got[2]["filter"] != "lfs" || got[4]["eol"] != "lf" {
		t.Error(got)
	}
}

func TestAttributesWithoutFilesRunsNothing(t *testing.T) {
	t.Setenv("PATH", "") // no git to find
	got, err := Attributes(t.Context(), nil, [][]byte{[]byte("a")}, "text", "eol")
	if err != nil || got[0]["text"] != "unspecified" || got[0]["eol"] != "unspecified" {
		t.Fatal(got, err)
	}
	// With a file and no git the call fails, and never answers without it.
	_, err = Attributes(t.Context(), map[string][]byte{".gitattributes": []byte("* text\n")}, [][]byte{[]byte("a")}, "text")
	if !errors.As(err, new(*Error)) {
		t.Fatal(err)
	}
}

func TestAttributesRefuses(t *testing.T) {
	one := [][]byte{[]byte("a")}
	big := map[string][]byte{".gitattributes": make([]byte, maxAttributeFiles), "d/.gitattributes": []byte("x")}
	if _, err := Attributes(t.Context(), big, one, "text"); !errors.Is(err, format.ErrTooLarge) {
		t.Error(err)
	}
	for _, p := range []string{"../.gitattributes", "/tmp/.gitattributes", "a/../../.gitattributes"} {
		if _, err := Attributes(t.Context(), map[string][]byte{p: nil}, one, "text"); !errors.Is(err, format.ErrInvalid) {
			t.Error(p, err)
		}
	}
}

// A pattern of 150 bytes can keep git busy without end.
func slowPattern() (map[string][]byte, [][]byte) {
	return map[string][]byte{".gitattributes": []byte(strings.Repeat("**/a/", 30) + "b text\n")},
		[][]byte{[]byte("quick"), []byte(strings.Repeat("a/", 60) + "c"), []byte("after")}
}

func TestSlowAttributes(t *testing.T) {
	files, paths := slowPattern()
	start := time.Now()
	_, err := Attributes(t.Context(), files, paths, "text", "eol")
	var slow *SlowError
	if !errors.As(err, &slow) || !errors.Is(err, format.ErrInvalid) || string(slow.Path) != string(paths[1]) {
		t.Fatal(err)
	}
	if d := time.Since(start); d < attributesTime || d > attributesTime+time.Second {
		t.Fatalf("took %v", d)
	}
	if left := processes(t, "check-attr"); left != nil {
		t.Fatalf("git is left: %v", left)
	}

	// A caller that gives up is not a slow pattern.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = Attributes(ctx, files, paths, "text")
	if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &slow) {
		t.Fatal(err)
	}
}

// processes gives the command lines of the children of this test that hold word.
func processes(t *testing.T, word string) (out []string) {
	stats, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range stats {
		stat, _ := os.ReadFile(s)
		_, after, _ := strings.Cut(string(stat), ") ")
		f := strings.Fields(after)
		line, _ := os.ReadFile(filepath.Join(filepath.Dir(s), "cmdline"))
		if len(f) > 1 && f[1] == strconv.Itoa(os.Getpid()) && strings.Contains(string(line), word) {
			out = append(out, string(line))
		}
	}
	return out
}
