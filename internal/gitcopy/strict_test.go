package gitcopy

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func modules(lines ...string) []byte {
	return []byte("[submodule \"x\"]\n\t" + strings.Join(lines, "\n\t") + "\n")
}

func TestIsGitFile(t *testing.T) {
	for _, n := range []string{".gitmodules", ".GitModules", ".gitmodules.", ".gitmodules ", "gitmod~1", "gi7eba~1", ".gitmod\u200cules",
		`x\.gitmodules`, ".gitattributes", ".GITATTRIBUTES", "gitatt~1", ".gitattributes."} {
		if !IsGitFile([]byte(n)) {
			t.Errorf("%q", n)
		}
	}
	for _, n := range []string{"gitmodules", ".gitignore", ".git", ".gitmodules2", ".gitattribute", "a", ""} {
		if IsGitFile([]byte(n)) {
			t.Errorf("%q", n)
		}
	}
}

func TestCheckGitFilesRefuses(t *testing.T) {
	long := []byte(strings.Repeat("a", 2100) + " text\n")
	for name, c := range map[string]struct {
		path string
		data []byte
	}{
		"url":        {".gitmodules", modules("path = x", "url = -u./payload")},
		"url below":  {"sub/.gitmodules", modules("path = x", "url = -u./payload")},
		"name":       {".gitmodules", []byte("[submodule \"..\"]\n\tpath = x\n\turl = https://example.invalid/x\n")},
		"path":       {".gitmodules", modules("path = -x", "url = https://example.invalid/x")},
		"update":     {".gitmodules", modules("path = x", "url = https://example.invalid/x", "update = !id")},
		"long line":  {"d/.gitattributes", long},
		"upper case": {".GITATTRIBUTES", long},
	} {
		good := map[string][]byte{
			".gitmodules":    modules("path = lib", "url = ../lib.git"),
			".gitattributes": []byte("*.txt text\n"),
			c.path:           c.data, // one bad file among good ones
		}
		err := CheckGitFiles(t.Context(), good)
		var check *CheckError
		if !errors.As(err, &check) || !errors.Is(err, format.ErrInvalid) || errors.Is(err, db.ErrUnavailable) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if f := check.Faults[0]; f.Path != c.path || !strings.HasPrefix(f.Line, "error: ") {
			t.Errorf("%s: %+v", name, f)
		}
	}
}

func TestCheckGitFilesAllFaults(t *testing.T) {
	bad := modules("path = x", "url = -u./payload")
	err := CheckGitFiles(t.Context(), map[string][]byte{".gitmodules": bad, "b/.gitattributes": []byte(strings.Repeat("a", 2100))})
	var check *CheckError
	if !errors.As(err, &check) {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range check.Faults {
		paths = append(paths, f.Path)
	}
	slices.Sort(paths)
	if !slices.Equal(slices.Compact(paths), []string{".gitmodules", "b/.gitattributes"}) {
		t.Fatalf("%+v", check.Faults)
	}
}

func TestCheckGitFilesAccepts(t *testing.T) {
	for _, files := range []map[string][]byte{
		{".gitmodules": modules("path = x", "url = ext::sh -c id"), "a/.gitmodules": modules("path = x", "url = file:///x")},
		{".gitmodules": nil, "a/.gitmodules": nil, "b/.gitattributes": nil}, // equal files give one object
		{"README": modules("path = x", "url = -u./payload")},                // not a file that git reads
		nil,
	} {
		if err := CheckGitFiles(t.Context(), files); err != nil {
			t.Error(err)
		}
	}
	t.Setenv("PATH", "")
	err := CheckGitFiles(t.Context(), map[string][]byte{".gitmodules": nil})
	if !errors.Is(err, db.ErrUnavailable) || errors.Is(err, format.ErrInvalid) {
		t.Error("without git:", err)
	}
}
