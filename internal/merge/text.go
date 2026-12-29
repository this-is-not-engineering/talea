package merge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
)

// The text of one file is merged by git merge-file (merging.md, "Merging the
// text of one file").

// Seg is merged text, or a hunk that needs a decision.
type Seg struct {
	Text                 []byte
	Conflict             bool
	Base, Branch, Change []byte
}

// errSlow is a merge that git did not end in time: the conflict too_large.
var errSlow = errors.New("git merge-file takes too long")

// mergeTime is the limit of one file. A variable only for the tests.
var mergeTime = 10 * time.Second

// processes bounds git merge-file in the whole server.
var processes = make(chan struct{}, runtime.NumCPU())

// mergeText merges three versions of one text. dir is an empty directory. With
// union the lines of both sides stay. A version without a final newline counts
// as one with it: see lacksNewline.
func mergeText(ctx context.Context, dir string, base, branch, change []byte, union bool) ([]Seg, error) {
	versions := [][]byte{branch, base, change}
	size := markerSize(versions...)
	for i, name := range []string{"branch", "base", "change"} {
		v := versions[i]
		if lacksFinal(v) {
			v = append(v[:len(v):len(v)], '\n')
		}
		if err := os.WriteFile(filepath.Join(dir, name), v, 0o600); err != nil {
			return nil, fmt.Errorf("%w: %w", db.ErrUnavailable, err)
		}
	}
	// --union goes without --diff3: with it, git repeats the lines that both
	// sides share.
	style := "--diff3"
	if union {
		style = "--union"
	}
	select {
	case processes <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-processes }()

	var out bytes.Buffer
	err := gitcopy.Run(ctx, gitcopy.Command{
		Plain: true, Dir: dir, Env: []string{"GIT_DIR=/nonexistent"}, Stdout: &out, Timeout: mergeTime,
		Args: []string{"merge-file", "-p", "-q", style, "--marker-size=" + strconv.Itoa(size),
			"-L", "branch", "-L", "base", "-L", "change", "branch", "base", "change"},
	})
	if err != nil {
		var exit *exec.ExitError
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, context.DeadlineExceeded):
			return nil, errSlow
		// The exit code is the number of conflicts, 127 also for more.
		case !errors.As(err, &exit) || exit.ExitCode() < 1 || exit.ExitCode() > 127:
			return nil, err
		}
	}
	if union {
		return []Seg{{Text: out.Bytes()}}, nil
	}
	return parseMerge(out.Bytes(), size)
}

// parseMerge reads the output of git merge-file --diff3 with markers of size.
func parseMerge(out []byte, size int) ([]Seg, error) {
	open := strings.Repeat("<", size) + " branch"
	base := strings.Repeat("|", size) + " base"
	middle := strings.Repeat("=", size)
	end := strings.Repeat(">", size) + " change"

	var segs []Seg
	var text []byte
	var hunk Seg
	part := 0 // 0: text, 1: branch, 2: base, 3: change
	for len(out) > 0 {
		n := bytes.IndexByte(out, '\n') + 1
		if n == 0 {
			n = len(out)
		}
		line := out[:n]
		out = out[n:]
		// In a file with CRLF, git ends the marker in CRLF too.
		bare := string(bytes.TrimSuffix(bytes.TrimSuffix(line, []byte{'\n'}), []byte{'\r'}))
		switch {
		case part == 0 && bare == open:
			hunk, part = Seg{Conflict: true}, 1
		case part == 1 && bare == base:
			part = 2
		case part == 2 && bare == middle:
			part = 3
		case part == 3 && bare == end:
			part = 0
			// --diff3 reports some hunks whose sides are equal; they are clean.
			if bytes.Equal(hunk.Branch, hunk.Change) {
				text = append(text, hunk.Branch...)
				continue
			}
			if len(text) > 0 {
				segs, text = append(segs, Seg{Text: text}), nil
			}
			segs = append(segs, hunk)
		case part == 0:
			text = append(text, line...)
		case part == 1:
			hunk.Branch = append(hunk.Branch, line...)
		case part == 2:
			hunk.Base = append(hunk.Base, line...)
		default:
			hunk.Change = append(hunk.Change, line...)
		}
	}
	if part != 0 {
		return nil, fmt.Errorf("%w: git merge-file left a hunk open", db.ErrUnavailable)
	}
	if len(text) > 0 {
		segs = append(segs, Seg{Text: text})
	}
	return segs, nil
}

// markerSize is one more than the longest run of a marker byte at the start of a
// line, at least 7: a file may hold conflict markers of its own.
func markerSize(versions ...[]byte) int {
	longest := 6
	for _, v := range versions {
		for i := 0; i < len(v); {
			c, n := v[i], 0
			if c == '<' || c == '|' || c == '=' || c == '>' {
				for i+n < len(v) && v[i+n] == c {
					n++
				}
			}
			longest = max(longest, n)
			next := bytes.IndexByte(v[i:], '\n')
			if next < 0 {
				break
			}
			i += next + 1
		}
	}
	return longest + 1
}

func lacksFinal(v []byte) bool { return len(v) > 0 && v[len(v)-1] != '\n' }

// lacksNewline tells whether the merged text ends without a newline: it takes
// that from the side that changed it.
func lacksNewline(base, branch, change []byte) bool {
	if lacksFinal(change) == lacksFinal(base) {
		return lacksFinal(branch)
	}
	return lacksFinal(change)
}

// assemble joins the segments, with pick for the text of the n-th hunk.
func assemble(segs []Seg, pick func(n int, s Seg) []byte, lacks bool) []byte {
	out, n := []byte{}, 0
	for _, s := range segs {
		if !s.Conflict {
			out = append(out, s.Text...)
			continue
		}
		n++
		out = append(out, pick(n, s)...)
	}
	if lacks {
		out = bytes.TrimSuffix(out, []byte{'\n'})
	}
	return out
}
