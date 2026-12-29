package store

import (
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
)

func pointerTo(data string) (format.ID, string) {
	oid := format.ID(sha256.Sum256([]byte(data)))
	return oid, string(format.FormatPointer(format.Pointer{OID: oid, Size: int64(len(data))}))
}

func put(t testing.TB, s *Store, repo format.RowID, data string) format.ID {
	t.Helper()
	oid, _ := pointerTo(data)
	cleanup, err := s.PutObject(ctx, repo, ana.Principal, oid, strings.NewReader(data), int64(len(data)))
	must(t, err)
	cleanup()
	return oid
}

func readableObject(t testing.TB, s *Store, repo format.RowID, oid format.ID) bool {
	t.Helper()
	_, ok, err := s.ObjectReadable(ctx, repo, oid)
	must(t, err)
	return ok
}

// large-files.md, "Who may read an object" and "The pointer rule".
func TestObjectRules(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, pool := newRepo(t, s, "a")
		const data = "the large file"
		oid, pointer := pointerTo(data)

		// Bytes that do not match leave no row and no file.
		if _, err := s.PutObject(ctx, repo, ana.Principal, oid, strings.NewReader("another file!!"), 14); !errors.Is(err, format.ErrInvalid) {
			t.Fatalf("a wrong hash: %v", err)
		}
		if _, err := s.PutObject(ctx, repo, ana.Principal, oid, strings.NewReader("short"), int64(len(data))); !errors.Is(err, format.ErrInvalid) {
			t.Fatalf("a short body: %v", err)
		}
		if n := one[int](t, s, `SELECT count(*) FROM contents`); n != 0 {
			t.Fatalf("%d contents after refused objects", n)
		}

		put(t, s, repo, data)
		put(t, s, repo, data) // twice is once
		if size, held, err := s.ObjectHeld(ctx, repo, oid); err != nil || !held || size != int64(len(data)) {
			t.Fatalf("held: %d %v %v", size, held, err)
		}
		if readableObject(t, s, repo, oid) {
			t.Fatal("readable without a pointer")
		}

		parsed, _ := format.ParsePointer([]byte(pointer))
		content, _ := format.HashContent([]byte(pointer))
		wanted := NewPointer{Path: []byte("big.bin"), Content: content, Pointer: parsed}
		missing := func(repo, also format.RowID, p NewPointer) bool {
			t.Helper()
			list, err := s.MissingPointers(ctx, repo, also, []NewPointer{p})
			must(t, err)
			return len(list) == 1
		}
		other, _ := newRepo(t, s, "other")
		if missing(repo, format.RowID{}, wanted) || !missing(other, format.RowID{}, wanted) || missing(other, repo, wanted) {
			t.Fatal("rule 1")
		}
		wrong := wanted
		wrong.Pointer.Size++
		if !missing(repo, format.RowID{}, wrong) {
			t.Fatal("a pointer with a wrong size was taken")
		}

		first := commit(t, s, repo, "add", map[string]string{"big.bin": pointer})
		if !readableObject(t, s, repo, oid) {
			t.Fatal("not readable from a draft")
		}
		_, _, err := moveRef(s, repo, "refs/heads/main", &first, nil)
		must(t, err)
		exec(t, s, `DELETE FROM drafts`)
		if !readableObject(t, s, repo, oid) {
			t.Fatal("not readable from a branch")
		}
		got, err := s.Pointers(ctx, repo, pool, []format.ID{content, oid})
		must(t, err)
		if len(got) != 1 || got[content] != (LFS{OID: oid, Size: int64(len(data)), Available: true}) {
			t.Fatalf("pointers: %+v", got)
		}

		// Rule 2 of the pointer rule: the same pointer file is reached already,
		// so a revert needs no row.
		exec(t, s, `DELETE FROM lfs_objects`)
		if missing(repo, format.RowID{}, wanted) {
			t.Fatal("a reached pointer was refused")
		}
		list, err := s.MissingObjects(ctx, repo, nil, 10, false)
		must(t, err)
		if len(list) != 1 || list[0].OID != oid || list[0].Path != "big.bin" || list[0].ChangesetID != first {
			t.Fatalf("missing objects: %+v", list)
		}
		if list, err = s.MissingObjects(ctx, repo, oid[:], 10, false); err != nil || len(list) != 0 {
			t.Fatalf("after the last: %+v %v", list, err)
		}

		// The bytes come back, and the branch goes: not readable at once.
		put(t, s, repo, data)
		_, _, err = moveRef(s, repo, "refs/heads/main", nil, nil)
		must(t, err)
		if readableObject(t, s, repo, oid) {
			t.Fatal("readable after its branch was deleted")
		}
	})
}

func TestForkObjects(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		source, _ := newRepo(t, s, "a")
		oid, pointer := pointerTo("on the branch")
		draft, draftPointer := pointerTo("only in a draft")
		put(t, s, source, "on the branch")
		put(t, s, source, "only in a draft")
		first := commit(t, s, source, "add", map[string]string{"one": pointer})
		_, _, err := moveRef(s, source, "refs/heads/main", &first, nil)
		must(t, err)
		commit(t, s, source, "more", map[string]string{"two": draftPointer}, first)

		fork := forkOf(t, s, source, "f")
		if !readableObject(t, s, fork, oid) {
			t.Fatal("the fork cannot read the object of its branch")
		}
		if _, held, err := s.ObjectHeld(ctx, fork, draft); err != nil || held {
			t.Fatalf("the fork has the object of a draft: %v %v", held, err)
		}
	})
}

func TestExpireObjects(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "a")
		named, pointer := pointerTo("named")
		put(t, s, repo, "named")
		loose := put(t, s, repo, "loose")
		young := put(t, s, repo, "young")
		commit(t, s, repo, "add", map[string]string{"one": pointer})
		exec(t, s, `UPDATE lfs_objects SET created_at=0 WHERE oid<>$1`, young[:])

		if _, err := s.Expire(ctx); err != nil {
			t.Fatal(err)
		}
		for oid, want := range map[format.ID]bool{named: true, loose: false, young: true} {
			_, held, err := s.ObjectHeld(ctx, repo, oid)
			must(t, err)
			if held != want {
				t.Fatalf("%s held: %v, want %v", oid, held, want)
			}
		}
		if n := one[int](t, s, `SELECT count(*) FROM contents WHERE content_id=$1`, loose[:]); n != 0 {
			t.Fatal("the content of the deleted row stays")
		}
		// Once a day: a second run does not look.
		exec(t, s, `UPDATE lfs_objects SET created_at=0`)
		if _, err := s.Expire(ctx); err != nil {
			t.Fatal(err)
		}
		if _, held, _ := s.ObjectHeld(ctx, repo, young); !held {
			t.Fatal("swept twice within a day")
		}
	})
}

func TestNewChangesetGivesObjects(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "a")
		const data = "bytes of the call"
		oid, pointer := pointerTo(data)

		in := input(t, s, repo, "text", map[string]string{"one": pointer})
		bytes, err := content(s, repo, data)
		must(t, err)
		in.Objects = []Object{{ID: oid, Content: bytes}}
		store(t, s, in)
		if !readableObject(t, s, repo, oid) {
			t.Fatal("the object of the call is not readable")
		}

		other, otherPointer := pointerTo("never uploaded")
		in = input(t, s, repo, "upload", map[string]string{"two": otherPointer})
		in.Objects = []Object{{ID: other}}
		if _, err := s.StoreChangeset(ctx, in); err == nil {
			t.Fatal("an object without an upload was given")
		}

		up, err := s.Upload(ctx, repo, ana.Principal, strings.NewReader("never uploaded"), 14)
		must(t, err)
		up.Cleanup()
		store(t, s, in)
		if !readableObject(t, s, repo, other) {
			t.Fatal("the uploaded object is not readable")
		}
	})
}
