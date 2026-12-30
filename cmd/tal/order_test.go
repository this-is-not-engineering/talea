package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The two tests of quality.md, "Packages and the order of work".

// packages is the order: a package imports only those above it.
var packages = []string{"internalpb", "format", "fault", "db", "access", "store", "read", "gitcopy", "merge", "api", "server"}

func TestPackageOrder(t *testing.T) {
	list := exec.Command("go", "list", "-deps", "-f", `{{.ImportPath}}{{range .Imports}} {{.}}{{end}}`, "./...")
	list.Dir = "../.."
	out, err := list.Output()
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "github.com/this-is-not-engineering/talea/internal/"
	seen := 0
	for line := range strings.Lines(string(out)) {
		words := strings.Fields(line)
		name, ours := strings.CutPrefix(words[0], prefix)
		// taltest stands beside the order: only tests import it.
		if !ours || name == "taltest" {
			continue
		}
		seen++
		own := slices.Index(packages, name)
		if own < 0 {
			t.Errorf("internal/%s has no place in the order", name)
		}
		for _, imported := range words[1:] {
			if other, ours := strings.CutPrefix(imported, prefix); ours {
				if i := slices.Index(packages, other); i < 0 || i >= own {
					t.Errorf("internal/%s imports internal/%s", name, other)
				}
			}
		}
	}
	if seen < 9 {
		t.Fatal("go list gave only", seen, "packages")
	}
}

// nativeTables are the history of a pool in schema.sql and what a repository
// reaches of it. repos and pools are not among them: access and db name them.
var nativeTables = regexp.MustCompile(`\b(FROM|JOIN|INTO|UPDATE)\s+` +
	`(changesets|changeset_parents|contents|changeset_files|trees|changeset_trees|git_trees|tags|origins|reached)\b`)

func TestNativeTableNames(t *testing.T) {
	if !nativeTables.MatchString("SELECT 1\n\tFROM\n\tchangesets c") || nativeTables.MatchString("FROM contents_of") {
		t.Fatal("the pattern is wrong")
	}
	files := 0
	err := filepath.WalkDir("../..", func(path string, e fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case e.IsDir() && (e.Name() == ".git" || filepath.ToSlash(path) == "../../internal/store" || e.Name() == "docs"):
			return filepath.SkipDir
		// Tests of other packages damage and count rows by name; they do not count.
		case e.IsDir() || filepath.Ext(path) != ".go" || strings.HasSuffix(e.Name(), "_test.go"):
			return nil
		}
		files++
		set := token.NewFileSet()
		f, err := parser.ParseFile(set, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				text, err := strconv.Unquote(lit.Value)
				if err == nil && nativeTables.MatchString(text) {
					t.Errorf("%s names a table of the native store: %q", set.Position(lit.Pos()), nativeTables.FindString(text))
				}
			}
			return true
		})
		return nil
	})
	if err != nil || files < 40 {
		t.Fatal(files, err)
	}
}
