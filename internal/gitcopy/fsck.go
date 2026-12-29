package gitcopy

// The strict check of the packs of an import or a follow (import.md, "The
// check"). A push has git's own check, with nothing relaxed.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// relaxed are the messages that an import lowers to warnings (format.md, "What
// an import may relax"). What they allow keeps its bytes, so no git id changes.
var relaxed = []string{
	"badDate", "badDateOverflow", "badTimezone", "zeroPaddedDate", "missingSpaceBeforeDate",
	"badName", "badEmail", "missingEmail", "missingNameBeforeEmail", "missingSpaceBeforeEmail",
	"nulInCommit", "badGpgsig", "badHeaderContinuation",
	"zeroPaddedFilemode", "badFilemode",
}

// Strict asks the installed git which of the relaxed messages it knows, and
// gives the value of --strict for CheckPacks. An unknown id is fatal for git, so
// the server asks once, at its start.
func Strict(ctx context.Context) (string, error) {
	gitDir, done, err := emptyRepo()
	if err != nil {
		return "", err
	}
	defer done()
	var known []string
	for _, id := range relaxed {
		// With no input git ends in a fault either way.
		err := Run(ctx, Command{GitDir: gitDir, Args: []string{"index-pack", "--strict=" + id + "=warn", "--stdin"}, Stdin: strings.NewReader("")})
		var gitErr *Error
		if !verdict(err) || !errors.As(err, &gitErr) {
			return "", fmt.Errorf("asking git for %s: %w", id, err)
		}
		if !bytes.Contains(gitErr.Stderr, []byte("Unhandled message id")) {
			known = append(known, id+"=warn")
		}
	}
	return strings.Join(known, ","), nil
}

// verdict tells whether git ended by itself with a fault, and not by a signal or
// a stopped call.
func verdict(err error) bool {
	var gitErr *Error
	var exit *exec.ExitError
	return errors.As(err, &gitErr) && errors.As(gitErr.Err, &exit) && exit.ExitCode() > 0
}

// Warning is one relaxed message that a check gave.
type Warning struct {
	Message string
	Count   int            // of objects
	Objects []format.GitID // at most 20
}

const warningObjects = 20

// ObjectError is git's refusal of an object: "bad_object" in the report of an
// import.
type ObjectError struct{ Line string }

func (e *ObjectError) Error() string { return "invalid: bad_object: " + e.Line }

func (e *ObjectError) Unwrap() error { return format.ErrInvalid }

// CheckPacks runs git's strict check on each pack of the git directory, with
// the messages of strict lowered to warnings, and refuses a loose object, which
// no pack check would see. dataLimit is RLIMIT_DATA for git; 0 sets none.
func CheckPacks(ctx context.Context, gitDir, strict string, dataLimit uint64) ([]Warning, error) {
	loose, err := filepath.Glob(filepath.Join(gitDir, "objects", "[0-9a-f][0-9a-f]", "*"))
	if err != nil {
		return nil, unavailable(err)
	}
	if len(loose) > 0 {
		return nil, unavailable(fmt.Errorf("%s has loose objects", gitDir))
	}
	packs, err := os.ReadDir(filepath.Join(gitDir, "objects", "pack"))
	if err != nil {
		return nil, unavailable(err)
	}
	w := &warnings{seen: map[string]bool{}}
	arg := "--strict"
	if strict != "" {
		arg += "=" + strict
	}
	for _, p := range packs {
		if !strings.HasSuffix(p.Name(), ".pack") {
			continue
		}
		err := Run(ctx, Command{
			GitDir: gitDir, Args: []string{"index-pack", "--verify", arg, filepath.Join(gitDir, "objects", "pack", p.Name())},
			Stderr: w, DataLimit: dataLimit, Timeout: otherTimeout,
		})
		if err != nil {
			var gitErr *Error
			if verdict(err) && errors.As(err, &gitErr) {
				for line := range strings.Lines(string(gitErr.Stderr)) {
					if strings.HasPrefix(line, "error: ") || strings.HasPrefix(line, "fatal: fsck") || strings.HasPrefix(line, "fatal: did not receive") {
						return nil, &ObjectError{Line: strings.TrimSpace(line)}
					}
				}
			}
			return nil, err
		}
	}
	return w.list, nil
}

// warnings reads the lines "warning: object <id>: <message>: <text>" as they
// come.
type warnings struct {
	line []byte
	seen map[string]bool // git can print one twice
	list []Warning
}

func (w *warnings) Write(p []byte) (int, error) {
	for _, b := range p {
		switch {
		case b == '\n':
			w.add(string(w.line))
			w.line = w.line[:0]
		case len(w.line) < 4096:
			w.line = append(w.line, b)
		}
	}
	return len(p), nil
}

func (w *warnings) add(line string) {
	rest, ok := strings.CutPrefix(line, "warning: object ")
	if !ok {
		return
	}
	hex, rest, _ := strings.Cut(rest, ": ")
	message, _, ok := strings.Cut(rest, ": ")
	var id format.GitID
	if !ok || id.UnmarshalText([]byte(hex)) != nil || w.seen[hex+message] {
		return
	}
	w.seen[hex+message] = true
	i := 0
	for i < len(w.list) && w.list[i].Message != message {
		i++
	}
	if i == len(w.list) {
		w.list = append(w.list, Warning{Message: message})
	}
	w.list[i].Count++
	if len(w.list[i].Objects) < warningObjects {
		w.list[i].Objects = append(w.list[i].Objects, id)
	}
}
