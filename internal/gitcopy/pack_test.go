package gitcopy

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func addBytes(add Add, kind string, b []byte) (format.GitID, error) {
	return add(kind, int64(len(b)), bytes.NewReader(b))
}

func bareCopy(t *testing.T) string {
	dir := t.TempDir()
	taltest.Git(t, dir, "init", "-q", "--bare", "--object-format=sha1")
	return dir
}

// files lists the files below objects/.
func files(t *testing.T, dir string) (out []string) {
	all, err := filepath.Glob(filepath.Join(dir, "objects", "*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range all {
		out = append(out, filepath.Base(f))
	}
	return out
}

func TestWritePack(t *testing.T) {
	dir := bareCopy(t)
	big := make([]byte, 17<<20) // over core.bigFileThreshold
	r := rand.NewChaCha8([32]byte{1})
	r.Read(big)
	bodies := map[string][]byte{"empty": nil, "small": []byte("hello\n"), "sixteen": []byte("0123456789abcdef"), "big": big}

	ids := map[string]format.GitID{}
	var commit, tag format.GitID
	err := WritePack(t.Context(), dir, func(add Add) error {
		n := &format.Node{}
		for _, name := range []string{"big", "empty", "sixteen", "small"} {
			id, err := addBytes(add, "blob", bodies[name])
			if err != nil {
				return err
			}
			if id != format.GitHash("blob", bodies[name]) {
				t.Errorf("%s has the id %s", name, id)
			}
			ids[name] = id
			n.Entries = append(n.Entries, format.Entry{Name: []byte(name), Mode: format.ModeFile, Git: id})
		}
		// The same object again, and then one more, which must follow without a gap.
		if id, err := addBytes(add, "blob", bodies["small"]); err != nil || id != ids["small"] {
			t.Error(id, err)
		}
		tree, err := addBytes(add, "tree", n.StandardTree())
		if err != nil {
			return err
		}
		who := "Tal Test <test@tal.invalid> 1700000000 +0000\n"
		commit, err = addBytes(add, "commit", format.CommitBytes(tree, nil, []byte("author "+who+"committer "+who+"\nfirst\n")))
		if err != nil {
			return err
		}
		tag, err = addBytes(add, "tag", format.TagBytes(commit, format.TargetChangeset, []byte("tag v1\ntagger "+who+"\nv1\n")))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	taltest.Git(t, dir, "update-ref", "refs/heads/main", commit.String())
	taltest.Git(t, dir, "update-ref", "refs/tags/v1", tag.String())
	taltest.Git(t, dir, "fsck", "--full", "--strict")
	if got := taltest.Git(t, dir, "count-objects", "-v"); !strings.Contains(got, "count: 0\n") || !strings.Contains(got, "in-pack: 7\n") || !strings.Contains(got, "packs: 1\n") || !strings.Contains(got, "garbage: 0\n") {
		t.Fatal(got)
	}
	for name, body := range bodies {
		if got := taltest.Git(t, dir, "cat-file", "blob", ids[name].String()); got != string(body) {
			t.Error(name, "has other bytes")
		}
	}
}

func TestWritePackRefuses(t *testing.T) {
	dir := bareCopy(t)
	broken := errors.New("broken")
	var last format.GitID
	err := WritePack(t.Context(), dir, func(add Add) error {
		for _, c := range []struct {
			kind string
			size int64
			r    io.Reader
			want error
		}{
			{"blob", 3, strings.NewReader("ab"), format.ErrInvalid},
			{"blob", 1, strings.NewReader("ab"), format.ErrInvalid},
			{"blob", -1, strings.NewReader(""), format.ErrInvalid},
			{"ofs-delta", 0, strings.NewReader(""), format.ErrInvalid},
			{"blob", 1 << 20, io.MultiReader(bytes.NewReader(make([]byte, 1<<19)), &failing{broken}), broken},
		} {
			if _, err := add(c.kind, c.size, c.r); !errors.Is(err, c.want) {
				t.Errorf("%s of %d bytes: %v", c.kind, c.size, err)
			}
		}
		// What failed leaves nothing in the pack.
		var err error
		last, err = addBytes(add, "blob", []byte("after"))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := taltest.Git(t, dir, "cat-file", "blob", last.String()); got != "after" {
		t.Fatal(got)
	}
	taltest.Git(t, dir, "fsck", "--full", "--strict")
	if got := taltest.Git(t, dir, "count-objects", "-v"); !strings.Contains(got, "in-pack: 1\n") {
		t.Fatal(got)
	}
}

type failing struct{ err error }

func (f *failing) Read([]byte) (int, error) { return 0, f.err }

func TestWritePackAllOrNothing(t *testing.T) {
	dir := bareCopy(t)
	stop := errors.New("stop")
	err := WritePack(t.Context(), dir, func(add Add) error {
		addBytes(add, "blob", []byte("x"))
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if err := WritePack(t.Context(), dir, func(Add) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := files(t, dir); got != nil {
		t.Fatal("left:", got)
	}

	// git fails: no pack and no file of ours is left.
	err = writePack(t.Context(), dir, []string{"index-pack", "--no-such-option"}, func(add Add) error {
		_, err := addBytes(add, "blob", []byte("x"))
		return err
	})
	if !errors.Is(err, db.ErrUnavailable) || files(t, dir) != nil {
		t.Fatal(err, files(t, dir))
	}
	if err := os.RemoveAll(filepath.Join(dir, "objects")); err != nil {
		t.Fatal(err)
	}
	if err := WritePack(t.Context(), dir, func(Add) error { return nil }); !errors.Is(err, db.ErrUnavailable) {
		t.Fatal("no copy:", err)
	}
}
