package store

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func count(t testing.TB, s *Store, table string) int {
	t.Helper()
	return one[int](t, s, `SELECT count(*) FROM `+table)
}

// contentFiles is the names below contents/; nothing may stay in tmp/.
func contentFiles(t testing.TB, s *Store) []string {
	t.Helper()
	var out []string
	must(t, filepath.WalkDir(s.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name, err := filepath.Rel(s.dir, path)
		if strings.HasPrefix(filepath.ToSlash(name), "tmp/") {
			t.Errorf("left behind: %s", name)
		}
		out = append(out, filepath.ToSlash(name))
		return err
	}))
	if s.bucket != nil {
		out = nil
		must(t, s.bucket.List(ctx, "", func(name string, _ int64, _ time.Time) error {
			out = append(out, name)
			return nil
		}))
	}
	return out
}

func draftEnd(t testing.TB, s *Store, repo format.RowID, id format.ID) int64 {
	t.Helper()
	return one[int64](t, s, `SELECT expires_at FROM drafts WHERE repo_id=$1 AND changeset_id=$2`, repo[:], id[:])
}

func TestStoreChangeset(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, pool := newRepo(t, s, "r")
		files := map[string]string{"a": "one", "d/e": "two"}
		before := now()
		first := store(t, s, input(t, s, repo, "first", files))
		if first.Existed || first.ExpiresAt < before+draftLife.Microseconds() || first.ExpiresAt > now()+draftLife.Microseconds() {
			t.Errorf("first = %+v", first)
		}
		for table, want := range map[string]int{"changesets": 1, "changeset_files": 2, "contents": 2, "trees": 2, "changeset_trees": 2, "origins": 1, "drafts": 1} {
			if got := count(t, s, table); got != want {
				t.Errorf("%s has %d rows, want %d", table, got, want)
			}
		}
		origin := func() string {
			return one[string](t, s, `SELECT via || ' ' || acting_for FROM origins WHERE repo_id=$1`, repo[:])
		}
		if got := origin(); got != "mcp test run" {
			t.Errorf("origin = %q", got)
		}

		// Again, by another route: the same id, the first origin, a later end,
		// and no new row or file.
		again := input(t, s, repo, "first", files)
		again.Via = "http"
		if got := len(contentFiles(t, s)); got != 4 {
			t.Errorf("%d files before the answer, want 4: the work is done although the pool has the bytes", got)
		}
		second := store(t, s, again)
		if second.ID != first.ID || second.Git != first.Git || !second.Existed || second.ExpiresAt <= first.ExpiresAt {
			t.Errorf("repeat = %+v, first %+v", second, first)
		}
		if got := len(contentFiles(t, s)); got != 2 || count(t, s, "contents") != 2 || origin() != "mcp test run" {
			t.Errorf("%d files and %d content rows after a repeat, origin %q", got, count(t, s, "contents"), origin())
		}

		// A change that changes nothing is dropped, so these are one changeset.
		noop := store(t, s, input(t, s, repo, "next", map[string]string{"a": "one", "d/e": "two", "f": "new", "gone": gone, "d/no/x": gone}, first.ID))
		plain := store(t, s, input(t, s, repo, "next", map[string]string{"f": "new"}, first.ID))
		if noop.ID != plain.ID || !plain.Existed || one[int](t, s, `SELECT count(*) FROM changeset_files WHERE changeset_id=$1`, noop.ID[:]) != 1 {
			t.Errorf("changes that change nothing: %v and %v", noop.ID, plain.ID)
		}

		// Empty, a removal and a file in place of a directory entry.
		empty := commit(t, s, repo, "empty", nil, noop.ID)
		removed := commit(t, s, repo, "removal", map[string]string{"d/e": gone}, empty)
		nodes, err := s.ReadTrees(ctx, pool, []format.ID{format.ID(one[[]byte](t, s, `SELECT tree_id FROM changesets WHERE changeset_id=$1`, removed[:]))})
		must(t, err)
		var names []string
		for _, e := range nodes[0].Entries {
			names = append(names, string(e.Name))
		}
		if !slices.Equal(names, []string{"a", "f"}) {
			t.Errorf("root after the removal = %q", names)
		}

		// A root without files has the row of the empty tree.
		commit(t, s, repo, "nothing at all", nil)

		// A fork has not seen the draft of the source: for it the changeset is
		// new, and it gets its own origin.
		fork := forkOf(t, s, repo, "fork")
		canRead(t, s, fork, []bool{false}, first.ID)
		other := store(t, s, input(t, s, fork, "first", files))
		if other.ID != first.ID || other.Existed {
			t.Errorf("in a fork = %+v", other)
		}
		canRead(t, s, fork, []bool{true, false}, first.ID, noop.ID)
		if got := one[int](t, s, `SELECT count(*) FROM origins WHERE changeset_id=$1`, first.ID[:]); got != 2 {
			t.Errorf("%d origins, want one for each repository", got)
		}
		noFaults(t, s)
	})
}

func TestStoreChangesetRefused(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, pool := newRepo(t, s, "r")
		base := commit(t, s, repo, "base", map[string]string{"a": "one", "d/e": "two"})
		fork := forkOf(t, s, repo, "fork") // same pool, but it reaches nothing

		good := func() NewChangeset { return input(t, s, repo, "x", map[string]string{"f": "f"}, base) }
		refuse := func(what string, want error, in NewChangeset) string {
			t.Helper()
			rows := count(t, s, "changesets") + count(t, s, "contents") + count(t, s, "trees") + count(t, s, "drafts")
			_, err := s.StoreChangeset(ctx, in)
			if !errors.Is(err, want) {
				t.Errorf("%s: %v, want %v", what, err, want)
				return ""
			}
			if got := count(t, s, "changesets") + count(t, s, "contents") + count(t, s, "trees") + count(t, s, "drafts"); got != rows {
				t.Errorf("%s: %d rows stayed", what, got-rows)
			}
			return err.Error()
		}

		in := good()
		in.Parents = []format.ID{{9}}
		unknown := refuse("unknown parent", access.ErrNotFound, in)
		in = input(t, s, fork, "x", nil, base)
		if notYours := refuse("a parent of another repository", access.ErrNotFound, in); notYours != unknown {
			t.Errorf("%q and %q tell unknown from not yours", notYours, unknown)
		}
		in = good()
		in.Repo = format.RowID{9}
		refuse("unknown repository", access.ErrNotFound, in)
		in = good()
		in.Contents = nil
		refuse("unknown content", access.ErrNotFound, in)
		in = good()
		in.Caller = nil
		refuse("no caller", access.ErrDenied, in)
		in = good()
		in.Tail = []byte("author ana\n\nx\n")
		refuse("no committer", format.ErrInvalid, in)
		for _, path := range []string{"", "/a", "a//b", "../a", ".git/config", "a/x", "d"} {
			in = good()
			in.Changes[0].Path = []byte(path)
			refuse(fmt.Sprintf("path %q", path), format.ErrInvalid, in)
		}
		in = good()
		in.Changes = append(in.Changes, in.Changes[0])
		refuse("one path twice", format.ErrInvalid, in)

		// The content of another pool cannot be used.
		strange, _ := newRepo(t, s, "strange")
		c, err := content(s, strange, "elsewhere")
		must(t, err)
		in = good()
		in.Contents, in.Changes[0].Blob = []*Content{c}, c.ID
		refuse("a content of another pool", db.ErrUnavailable, in)

		// A second content under one git id is a collision of SHA-1.
		c, err = content(s, repo, "collides")
		must(t, err)
		exec(t, s, `INSERT INTO contents (pool_id, content_id, git_id, size, file_name, stored_size, created_at) VALUES ($1,$2,$3,0,'x',0,0)`,
			pool[:], make([]byte, 32), c.Git[:])
		in = good()
		in.Contents, in.Changes[0].Blob = []*Content{c}, c.ID
		refuse("a content with the git id of another", format.ErrInvalid, in)

		// The same for a commit: a changeset with another id and other bytes
		// holds the git id that the new one will have.
		git := store(t, s, input(t, s, strange, "twin", nil)).Git
		exec(t, s, `UPDATE changesets SET git_id=$1 WHERE changeset_id=$2`, git[:], base[:])
		refuse("another changeset under the git id", format.ErrInvalid, input(t, s, repo, "twin", nil))
	})
}

// Two native ids can stand for one git commit. Then the stored one is used.
func TestSameCommit(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "r")
		first := store(t, s, input(t, s, repo, "x", nil))
		other := format.ID{7}
		unchecked(t, s, true, nil, `UPDATE changesets SET changeset_id=`+literal(s, other[:]))
		got := store(t, s, input(t, s, repo, "x", nil))
		if got.ID != other || got.Git != first.Git || got.Existed || count(t, s, "changesets") != 1 {
			t.Errorf("got %+v, want the id %v and one row", got, other)
		}
		canRead(t, s, repo, []bool{true}, other)
	})
}

func literal(s *Store, b []byte) string {
	if s.db.Postgres() {
		return fmt.Sprintf(`'\x%x'::bytea`, b)
	}
	return fmt.Sprintf(`X'%x'`, b)
}

// A new draft raises the end of the drafts below it, at most once a day each.
func TestStackExpiry(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "r")
		stack := []format.ID{commit(t, s, repo, "0", nil)}
		for i := 1; i < 3; i++ {
			stack = append(stack, commit(t, s, repo, fmt.Sprint(i), nil, stack[i-1]))
		}
		soon := now() + time.Hour.Microseconds()
		exec(t, s, `UPDATE drafts SET expires_at=$1`, soon)
		top := store(t, s, input(t, s, repo, "3", nil, stack[2]))
		low := top.ExpiresAt - (24 * time.Hour).Microseconds()
		for i, id := range stack {
			if end := draftEnd(t, s, repo, id); end < low {
				t.Errorf("draft %d ends at %d, before %d", i, end, low)
			}
		}
		was := draftEnd(t, s, repo, stack[0])
		commit(t, s, repo, "4", nil, top.ID)
		if got := draftEnd(t, s, repo, stack[0]); got != was {
			t.Errorf("a fresh stack was written again: %d, was %d", got, was)
		}
		// An expired draft is no longer readable, nor a parent.
		exec(t, s, `UPDATE drafts SET expires_at=$1`, now()-1)
		canRead(t, s, repo, []bool{false}, top.ID)
		if _, err := s.StoreChangeset(ctx, input(t, s, repo, "5", nil, top.ID)); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("on an expired draft: %v", err)
		}
	})
}

// Test 15 of storage.md: the last of 2,000 drafts costs what the tenth costs.
func TestLongStack(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "r")
		var last format.ID
		var parents []format.ID
		var early, late []time.Duration
		for i := range 2000 {
			in := input(t, s, repo, fmt.Sprint(i), nil, parents...)
			start := time.Now()
			last = store(t, s, in).ID
			d := time.Since(start)
			if i >= 10 && i < 60 {
				early = append(early, d)
			}
			if i >= 1950 {
				late = append(late, d)
			}
			parents = []format.ID{last}
		}
		median := func(d []time.Duration) time.Duration { slices.Sort(d); return d[len(d)/2] }
		if a, b := median(early), median(late); b > 3*a+10*time.Millisecond {
			t.Errorf("a create took %v at the start and %v after 2,000", a, b)
		}
		if p := place(t, s, last); p.depth != 2000 {
			t.Errorf("depth %d", p.depth)
		}
	})
}

func TestContents(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, pool := newRepo(t, s, "r")
		rng := rand.NewChaCha8([32]byte{1})
		random := func(n int) []byte {
			b := make([]byte, n)
			rng.Read(b)
			return b
		}
		pointer := format.FormatPointer(format.Pointer{OID: [32]byte{1}, Size: 12345})
		upload := func(data []byte) *Upload {
			t.Helper()
			u, err := s.Upload(ctx, repo, ana.Principal, bytes.NewReader(data), int64(len(data)))
			must(t, err)
			u.Cleanup()
			return u
		}
		for _, c := range []struct {
			what       string
			data       []byte
			compressed bool
		}{
			{"empty", nil, false},
			{"text", bytes.Repeat([]byte("line\n"), 1000), true},
			{"random", random(100_000), false},
			{"large", bytes.Repeat([]byte("z"), compressUpTo+1), false}, // never compressed
			{"pointer", pointer, true},
		} {
			u := upload(c.data)
			if want, git := format.HashContent(c.data); u.ID != want || u.Git != git || u.Git != format.GitHash("blob", c.data) || u.Size != int64(len(c.data)) {
				t.Errorf("%s: %+v", c.what, u)
			}
			data, name, in := fileBytes(t, s, u.ID)
			pattern := `^` + u.ID.String()[:2] + `/` + u.ID.String() + `\.[0-9a-f]{16}(\.gz)?$`
			if !bytes.Equal(data, c.data) || in != pool || !regexp.MustCompile(pattern).MatchString(name) || strings.HasSuffix(name, ".gz") != c.compressed {
				t.Errorf("%s: %d bytes back, file %s", c.what, len(data), name)
			}
			if size := one[int64](t, s, `SELECT stored_size FROM contents WHERE content_id=$1`, u.ID[:]); c.compressed != (size < int64(len(c.data))) {
				t.Errorf("%s: stored_size %d", c.what, size)
			}
		}
		if got := one[int64](t, s, `SELECT size FROM lfs_pointers`); got != 12345 || count(t, s, "lfs_pointers") != 1 {
			t.Errorf("lfs_pointers has size %d", got)
		}

		// The same bytes again: the upload lives longer, the new file goes.
		files := len(contentFiles(t, s))
		exec(t, s, `UPDATE uploads SET expires_at=1`)
		u := upload([]byte{})
		if got := one[int64](t, s, `SELECT expires_at FROM uploads WHERE content_id=$1`, u.ID[:]); got != u.ExpiresAt || got < now()+(23*time.Hour).Microseconds() {
			t.Errorf("expires_at = %d", got)
		}
		if got := len(contentFiles(t, s)); got != files || count(t, s, "uploads") != 5 {
			t.Errorf("%d files (were %d), %d uploads", got, files, count(t, s, "uploads"))
		}

		// An uploaded content can be named by a changeset without its bytes.
		in := input(t, s, repo, "from an upload", nil)
		in.Changes = []format.Change{{Path: []byte("a"), Mode: format.ModeFile, Blob: u.ID}}
		store(t, s, in)

		for what, c := range map[string]struct {
			size, limit int64
			want        error
		}{
			"shorter than said": {4, 10, format.ErrInvalid},
			"longer than said":  {2, 10, format.ErrInvalid},
			"over the limit":    {3, 2, format.ErrTooLarge},
			"negative":          {-1, 10, format.ErrInvalid},
		} {
			if _, err := s.WriteContent(ctx, repo, strings.NewReader("abc"), c.size, c.limit); !errors.Is(err, c.want) {
				t.Errorf("%s: %v, want %v", what, err, c.want)
			}
		}
		if _, err := s.Upload(ctx, repo, ana.Principal, strings.NewReader(""), MaxObject+1); !errors.Is(err, format.ErrTooLarge) {
			t.Errorf("upload over the limit: %v", err)
		}
		if _, err := s.Upload(ctx, format.RowID{9}, ana.Principal, strings.NewReader(""), 0); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("upload to no repository: %v", err)
		}
		if got := len(contentFiles(t, s)); got != files {
			t.Errorf("refused inputs left %d files", got-files)
		}
		noFaults(t, s)
	})
}

// One Content in two calls must not cost a file that a row names, and no row may
// name a file that a first call deleted.
func TestContentUsedTwice(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "r")
		in := input(t, s, repo, "x", map[string]string{"a": "kept"})
		first := store(t, s, in)
		store(t, s, in) // the changeset is there: no new row
		in.Tail, in.Parents = tail(t, "on top"), []format.ID{first.ID}
		in.Changes[0].Path = []byte("b")
		store(t, s, in) // the content row is there
		if data, _, _ := fileBytes(t, s, in.Contents[0].ID); string(data) != "kept" {
			t.Errorf("content = %q", data)
		}

		unused := input(t, s, repo, "y", map[string]string{"c": "dropped"})
		change := unused.Changes
		unused.Changes = nil
		store(t, s, unused) // nothing names the content: its file goes
		unused.Tail, unused.Changes = tail(t, "z"), change
		if _, err := s.StoreChangeset(ctx, unused); !errors.Is(err, db.ErrUnavailable) {
			t.Errorf("a deleted file: %v", err)
		}
		if count(t, s, "contents") != 1 {
			t.Errorf("a row names a missing file")
		}
		noFaults(t, s)
	})
}
