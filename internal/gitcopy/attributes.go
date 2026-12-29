package gitcopy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

const (
	maxAttributeFiles = 1 << 20
	attributesTime    = 5 * time.Second
)

// SlowError is the error when git was killed. Path is the first path that has no answer.
type SlowError struct{ Path []byte }

func (e *SlowError) Error() string {
	return fmt.Sprintf("invalid: attributes_slow: .gitattributes takes too long for %q", e.Path)
}

// Unwrap makes it "invalid": the caller wrote the pattern.
func (e *SlowError) Unwrap() error { return format.ErrInvalid }

// Attributes returns one map for each path: attribute name to "set", "unset", "unspecified" or the value.
// files holds each .gitattributes file of the tree that lies above one of the paths, by its path.
func Attributes(ctx context.Context, files map[string][]byte, paths [][]byte, names ...string) ([]map[string]string, error) {
	out := make([]map[string]string, len(paths))
	for i := range out {
		out[i] = map[string]string{}
		for _, n := range names {
			out[i][n] = "unspecified"
		}
	}
	if len(files) == 0 || len(paths) == 0 || len(names) == 0 {
		return out, nil
	}
	size := 0
	for _, b := range files {
		size += len(b)
	}
	if size > maxAttributeFiles {
		return nil, fmt.Errorf("%w: the .gitattributes files have more than 1 MiB", format.ErrTooLarge)
	}

	gitDir, done, err := emptyRepo()
	if err != nil {
		return nil, err
	}
	defer done()
	tree := filepath.Join(gitDir, "tree")
	if err := os.Mkdir(tree, 0o700); err != nil {
		return nil, unavailable(err)
	}
	for path, b := range files {
		if !filepath.IsLocal(path) {
			return nil, fmt.Errorf("%w: %q leaves the tree", format.ErrInvalid, path)
		}
		file := filepath.Join(tree, path)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			return nil, unavailable(err)
		}
		if err := os.WriteFile(file, b, 0o600); err != nil {
			return nil, unavailable(err)
		}
	}

	var in, answers bytes.Buffer
	for _, p := range paths {
		in.Write(p)
		in.WriteByte(0)
	}
	// The answers go into a pipe, so git sends each at once, and what came before a kill counts.
	err = Run(ctx, Command{
		GitDir: gitDir, Plain: true, Dir: tree, Env: []string{"GIT_ATTR_NOSYSTEM=1"},
		Args:  append([]string{"--work-tree=.", "-c", "core.attributesFile=/dev/null", "check-attr", "-z", "--stdin"}, names...),
		Stdin: &in, Stdout: &answers, Timeout: attributesTime,
	})
	killed := errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
	if err != nil && !killed {
		return nil, err
	}
	// Each answer is path NUL name NUL value NUL.
	f := bytes.Split(answers.Bytes(), []byte{0})
	whole := (len(f) - 1) / 3
	if whole < len(paths)*len(names) {
		first := paths[whole/len(names)]
		if killed {
			return nil, &SlowError{Path: first}
		}
		return nil, unavailable(fmt.Errorf("git check-attr gave no answer for %q", first))
	}
	for i := range len(paths) * len(names) {
		out[i/len(names)][string(f[3*i+1])] = string(f[3*i+2])
	}
	return out, nil
}
