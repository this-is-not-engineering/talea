package merge

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// allocated is what f makes the heap give out, freed or not.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// One upload named at many paths, converted by .gitattributes, is held once. A
// copy for each path would be 2,000 times 100 MiB for one call.
func TestConvertedBytesAreShared(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		id := e.upload(strings.Repeat("a line\r\n", 1000))
		changes := []Change{text(".gitattributes", "*.txt text\n")}
		for i := range 8 {
			changes = append(changes, Change{Path: fmt.Sprintf("%d.txt", i), ContentID: id})
		}
		repo, err := e.s.OpenRepo(ctx, e.ana, "ana/shop", "write")
		e.must(err)
		k := &call{m: e.m, repo: repo, byPath: map[string]*change{}, pointer: map[format.ID]*format.Pointer{}}
		e.must(k.collect(ctx, e.ana, changes))
		first := k.changes[1].data
		for _, c := range k.changes[1:] {
			if !c.normalized || len(c.data) != len(first) || &c.data[0] != &first[0] {
				t.Fatalf("%s holds its own copy (normalized %v)", c.path, c.normalized)
			}
		}
	})
}

// The strict check of git reads a content once, however many paths name it.
func TestStrictReadsAContentOnce(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		// Bytes that do not compress, so that the file is stored as it is.
		var b strings.Builder
		line := make([]byte, 48)
		for b.Len() < 1<<20 { // more, and the race detector makes the call too slow
			rand.Read(line)
			b.WriteString("# " + base64.StdEncoding.EncodeToString(line) + "\n")
		}
		id := e.upload(b.String())
		var changes []Change
		for i := range 40 {
			changes = append(changes, Change{Path: fmt.Sprintf("d%d/.gitmodules", i), ContentID: id})
		}
		n := allocated(func() { e.create(in(root, changes...)) })
		if n > 20<<20 {
			t.Errorf("a call with 1 MiB at 40 paths allocated %d MiB", n>>20)
		}
	})
}

// Memory for the directories of a call grows with the bytes of its paths, not
// with their square.
func TestDeepPaths(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		base := e.create(in(root, text("a", "x"))).ChangesetID
		deep := strings.Repeat("/a", 1000)
		var changes []Change
		for i := range 100 {
			changes = append(changes, text(fmt.Sprintf("d%d%s", i, deep), "x"))
		}
		// One fault, so that the call ends after all checks and stores nothing.
		changes = append(changes, Change{Path: "nothing", Delete: true})
		for _, parent := range []format.ID{root, base} {
			var r *Error
			n := allocated(func() { r = e.refused(e.ana, in(parent, changes...), format.ErrInvalid) })
			if got := reasonsOf(r); len(got) != 1 {
				t.Fatalf("faults: %d", len(got))
			}
			if n > 100<<20 {
				t.Errorf("100 paths of 2,000 bytes allocated %d MiB", n>>20)
			}
		}
	})
}

// The .gitattributes files of the parent apply at every level above a path, and
// one that the call changes or deletes counts as the call leaves it.
func TestAttributesOfTheParent(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		base := e.create(in(root, text(".gitattributes", "*.r text\n"), text("a/.gitattributes", "*.a text\n"),
			text("a/b/.gitattributes", "*.b text\n"), text("c/.gitattributes", "*.c text\n")))
		out := e.create(in(base.ChangesetID,
			text("a/b/new/x.r", "1\r\n"), text("a/b/new/x.a", "1\r\n"), text("a/b/new/x.b", "1\r\n"),
			Change{Path: "c/.gitattributes", Delete: true}, text("c/x.c", "1\r\n"),
			text("d/.gitattributes", "*.d text\n"), text("d/e/x.d", "1\r\n")))
		want := "a/b/new/x.r a/b/new/x.a a/b/new/x.b d/e/x.d"
		if got := strings.Join(out.NormalizedPaths, " "); got != want {
			t.Errorf("normalized %q, want %q", got, want)
		}
	})
}

// Two new names that differ in case clash also in a directory that the parent
// does not have.
func TestCaseClashBelowNewDirectory(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		base := e.create(in(root, text("a", "x"))).ChangesetID
		r := e.refused(e.ana, in(base, text("new/dir/File", "x"), text("new/dir/file", "x")), format.ErrInvalid)
		want := "new/dir/File case_clash,new/dir/file case_clash"
		if got := strings.Join(reasonsOf(r), ","); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

// An upload that ends while the call runs is "not_uploaded", not a parent that
// is missing.
func TestUploadEndsDuringCall(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		base := e.create(in(root, text("a", "x"))).ChangesetID
		for i, parent := range []format.ID{root, base} {
			id := e.upload(fmt.Sprintf("upload %d", i))
			call := in(parent, Change{Path: "b", ContentID: id}, text("c", "written after the upload was checked"))
			// WriteContent of c runs after the upload of b was looked up.
			fault.Hook = func(name string) {
				if name != "content.temp_written" {
					return
				}
				fault.Hook = nil
				e.tx(func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE uploads SET expires_at=0`)
					return err
				})
				_, err := e.s.Expire(ctx)
				e.must(err)
			}
			defer func() { fault.Hook = nil }()
			_, err := e.call(e.ana, call)
			var r *Error
			if !errors.As(err, &r) || !errors.Is(err, format.ErrInvalid) || reasonsOf(r)[0] != "b not_uploaded" {
				t.Fatalf("parent %d: got %v, want b not_uploaded", i, err)
			}
		}
	})
}
