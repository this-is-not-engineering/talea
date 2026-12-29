package gitcopy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// IsGitFile says whether git reads a regular file of this name, the last part of
// a path, as .gitmodules or .gitattributes, in any spelling.
func IsGitFile(name []byte) bool {
	// format refuses exactly these spellings for a directory and not for a file.
	return format.CheckPath(name, format.ModeFile) == nil && format.CheckPath(name, format.ModeDir) != nil
}

// GitFault is one line with which git refused a file.
type GitFault struct {
	Path string // empty if the line names no file
	Line string
}

// CheckError is the refusal of CheckGitFiles: "invalid" with the reason git_check.
type CheckError struct{ Faults []GitFault }

func (e *CheckError) Error() string {
	return "invalid: git_check: " + e.Faults[0].Path + ": " + e.Faults[0].Line
}

func (e *CheckError) Unwrap() error { return format.ErrInvalid }

// CheckGitFiles lets git's strict check judge each .gitmodules and
// .gitattributes file, given by its path. Other paths are not looked at.
func CheckGitFiles(ctx context.Context, files map[string][]byte) error {
	paths := slices.Sorted(maps.Keys(files))
	paths = slices.DeleteFunc(paths, func(p string) bool { return !IsGitFile([]byte(path.Base(p))) })
	if len(paths) == 0 {
		return nil
	}
	gitDir, done, err := emptyRepo()
	if err != nil {
		return err
	}
	defer done()

	owner := map[string]string{} // git id of a blob or tree, to the path that it was made for
	err = writePack(ctx, gitDir, []string{"index-pack", "--strict", "--stdin"}, func(add Add) error {
		for _, p := range paths {
			blob, err := add("blob", int64(len(files[p])), bytes.NewReader(files[p]))
			if err != nil {
				return err
			}
			// A tree for each file, so that names of different directories do not meet.
			entry := append([]byte("100644 "+path.Base(p)+"\x00"), blob[:]...)
			tree, err := add("tree", int64(len(entry)), bytes.NewReader(entry))
			if err != nil {
				return err
			}
			for _, id := range []format.GitID{blob, tree} {
				if _, ok := owner[id.String()]; !ok {
					owner[id.String()] = p
				}
			}
		}
		return nil
	})

	var gitErr *Error
	var exit *exec.ExitError
	// An exit status is git's verdict. A signal or a stopped call is not.
	if !errors.As(err, &gitErr) || !errors.As(gitErr.Err, &exit) || exit.ExitCode() < 0 {
		return err
	}
	var faults []GitFault
	for line := range strings.Lines(string(gitErr.Stderr)) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "error: ") && (len(faults) > 0 || !strings.HasPrefix(line, "fatal: ")) {
			continue
		}
		f := GitFault{Line: line}
		for _, word := range strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == ':' }) {
			if p, ok := owner[word]; ok {
				f.Path = p
				break
			}
		}
		faults = append(faults, f)
	}
	if len(faults) == 0 {
		return err
	}
	return &CheckError{Faults: faults}
}

// emptyRepo makes the parts that git needs to accept a directory as a
// repository. done removes it.
func emptyRepo() (dir string, done func(), err error) {
	dir, err = os.MkdirTemp("", "tal-git-*")
	if err != nil {
		return "", nil, unavailable(err)
	}
	done = func() { os.RemoveAll(dir) }
	err = errors.Join(
		os.MkdirAll(filepath.Join(dir, "objects", "pack"), 0o700),
		os.Mkdir(filepath.Join(dir, "refs"), 0o700),
		os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600),
	)
	if err != nil {
		done()
		return "", nil, unavailable(err)
	}
	return dir, done, nil
}

// unavailable marks a fault of the disk.
func unavailable(err error) error { return fmt.Errorf("%w: %w", db.ErrUnavailable, err) }
