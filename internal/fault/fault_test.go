package fault

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestPoint(t *testing.T) {
	Point("nobody.listens")
	var got []string
	Hook = func(name string) { got = append(got, name) }
	defer func() { Hook = nil }()
	Point("a.b")
	if len(got) != 1 || got[0] != "a.b" {
		t.Fatalf("got %q", got)
	}
}

var setsHook = regexp.MustCompile(`\bfault\.Hook\s*=[^=]`)

// The released program must have no way to turn a point on.
func TestOnlyTestsSetHook(t *testing.T) {
	if !setsHook.MatchString("fault.Hook = f") || setsHook.MatchString("if fault.Hook == nil {") {
		t.Fatal("the pattern is wrong")
	}
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// docs holds probe code of its own module.
			if p := filepath.ToSlash(path); p == "../../docs" || p == "../../internal/taltest" || p == "../../.git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if setsHook.Match(b) {
			t.Errorf("%s sets fault.Hook", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
