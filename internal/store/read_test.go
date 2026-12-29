package store

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func content1(t testing.TB, data string) format.ID {
	id, _ := format.HashContent([]byte(data))
	return id
}

// removal writes a removal of one target, for the repository only or, with a
// zero repo, for the pool.
func removal(t testing.TB, s *Store, pool, repo format.RowID, state, kind string, target []byte) format.RowID {
	t.Helper()
	id := newRowID()
	exec(t, s, `INSERT INTO removals (removal_id, case_id, pool_id, repo_id, state, phase, whole_repo, reason, created_by, created_at)
		VALUES ($1,$1,$2,$3,$4,'',0,'test',$5,0)`, id[:], pool[:], orNull(repo), state, ana.Principal[:])
	exec(t, s, `INSERT INTO removal_targets (removal_id, kind, target_id, pool_id) VALUES ($1,$2,$3,$4)`, id[:], kind, target, pool[:])
	return id
}

func readAll(t testing.TB, s *Store, repo, pool format.RowID, id format.ID) (string, error) {
	t.Helper()
	r, size, err := s.OpenContent(ctx, repo, pool, id)
	if err != nil {
		return "", err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	must(t, err)
	if int64(len(data)) != size {
		t.Errorf("size %d, read %d bytes", size, len(data))
	}
	// A reader for a range request seeks.
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		t.Error(err)
	}
	return string(data), nil
}

func TestOpenContent(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, pool := newRepo(t, s, "r")
		other, _ := newRepo(t, s, "o")
		long := strings.Repeat("abc\n", 1000)
		tip := commit(t, s, repo, "one", map[string]string{"raw": "1", "packed": long})
		for _, want := range []string{"1", long} {
			if got, err := readAll(t, s, repo, pool, content1(t, want)); err != nil || got != want {
				t.Errorf("content of %d bytes: %v", len(want), err)
			}
		}
		if _, err := readAll(t, s, repo, pool, format.ID{1}); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("unknown content: %v", err)
		}
		tail1, err := s.ReadTail(ctx, repo, pool, tip)
		if err != nil || !strings.HasSuffix(string(tail1), "one\n") {
			t.Errorf("ReadTail = %q, %v", tail1, err)
		}
		if _, err := s.ReadTail(ctx, repo, pool, format.ID{1}); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("unknown tail: %v", err)
		}

		// Blocked while a removal is open, in its repository or in the pool.
		id := content1(t, long)
		m := removal(t, s, pool, other, "blocked", "content", id[:])
		if _, err := readAll(t, s, repo, pool, id); err != nil {
			t.Errorf("the block of another repository: %v", err)
		}
		exec(t, s, `UPDATE removals SET repo_id=NULL WHERE removal_id=$1`, m[:])
		if _, err := readAll(t, s, repo, pool, id); !errors.Is(err, ErrBlocked) || !errors.Is(err, db.ErrUnavailable) {
			t.Errorf("blocked content: %v", err)
		}
		exec(t, s, `UPDATE removals SET state='done' WHERE removal_id=$1`, m[:])
		if _, err := readAll(t, s, repo, pool, id); err != nil {
			t.Errorf("after the removal: %v", err)
		}
		removal(t, s, pool, repo, "running", "tail", tip[:])
		if _, err := s.ReadTail(ctx, repo, pool, tip); !errors.Is(err, ErrBlocked) {
			t.Errorf("blocked tail: %v", err)
		}

		// A damaged or missing file is never served.
		for _, want := range []string{"1", long} {
			_, name, _ := fileBytes(t, s, content1(t, want))
			path := s.contentPath(&Content{pool: pool, name: name})
			must(t, os.WriteFile(path, []byte("wrong"), 0o600))
			if _, err := readAll(t, s, repo, pool, content1(t, want)); !errors.Is(err, db.ErrUnavailable) || !errors.Is(err, format.ErrDamaged) {
				t.Errorf("damaged %s: %v", name, err)
			}
			must(t, os.Remove(path))
			if _, err := readAll(t, s, repo, pool, content1(t, want)); !errors.Is(err, db.ErrUnavailable) {
				t.Errorf("missing %s: %v", name, err)
			}
		}
	})
}

func TestHeaderChangesAndDrafts(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repoID, _ := newRepo(t, s, "r")
		repo := openRepo(t, s, "ana/r")
		first := store(t, s, input(t, s, repoID, "one", map[string]string{"a": "1", "b": "2"}))
		move(t, s, repoID, "refs/heads/main", first.ID)
		second := store(t, s, input(t, s, repoID, "two", map[string]string{"a": gone, "c": "3"}, first.ID))
		exec(t, s, `INSERT INTO landed (repo_id, ref, source_id, landed_id, move_no) VALUES ($1,'refs/heads/main',$2,$3,1)`,
			repoID[:], second.ID[:], first.ID[:])

		r, err := s.Resolve(ctx, repo, second.ID.String())
		must(t, err)
		h, err := s.Header(ctx, r)
		must(t, err)
		if h.Git != second.Git || len(h.Parents) != 1 || h.Parents[0] != (Parent{first.ID, first.Git}) ||
			h.CommittedAt != 1_700_000_000_000_000 || h.DraftExpiresAt != second.ExpiresAt ||
			h.Origin == nil || h.Origin.By != "ana" || h.Origin.ActingFor != "test run" || h.Origin.Via != "mcp" || h.Origin.LaunchedBy != "" ||
			len(h.Landed) != 1 || h.Landed[0] != (LandedOn{"refs/heads/main", 1, first.ID}) {
			t.Errorf("header = %+v, origin %+v", h, h.Origin)
		}
		changes, err := s.Changes(ctx, r)
		must(t, err)
		if len(changes) != 2 || string(changes[0].Path) != "a" || changes[0].Mode != format.ModeDeleted ||
			string(changes[1].Path) != "c" || changes[1].Mode != format.ModeFile || changes[1].Blob != content1(t, "3") {
			t.Errorf("changes = %+v", changes)
		}
		// On a branch it is no draft, although its row is still there.
		main, err := s.Resolve(ctx, repo, "main")
		must(t, err)
		if h, err := s.Header(ctx, main); err != nil || h.DraftExpiresAt != 0 || len(h.Parents) != 0 {
			t.Errorf("header of main = %+v, %v", h, err)
		}

		// Newest first, in pages.
		var got []format.ID
		for after := (*Draft)(nil); ; {
			page, err := s.Drafts(ctx, repo, "ana", after, 1)
			must(t, err)
			if len(page) == 0 {
				break
			}
			if page[0].By != "ana" || page[0].ExpiresAt == 0 {
				t.Errorf("draft = %+v", page[0])
			}
			got, after = append(got, page[0].ID), &page[0]
		}
		if !slices.Equal(got, []format.ID{second.ID, first.ID}) {
			t.Errorf("drafts = %v", got)
		}
		for _, by := range []string{"bob", "a\x00"} {
			if page, err := s.Drafts(ctx, repo, by, nil, 10); err != nil || len(page) != 0 {
				t.Errorf("drafts by %q = %v, %v", by, page, err)
			}
		}

		up, err := s.Upload(ctx, repoID, ana.Principal, strings.NewReader("u"), 1)
		must(t, err)
		for account, want := range map[format.RowID]bool{ana.Principal: true, {9}: false} {
			if ok, err := s.Uploaded(ctx, repoID, account, up.ID); err != nil || ok != want {
				t.Errorf("Uploaded(%s) = %v, %v", account, ok, err)
			}
		}
	})
}

func TestLookupAndWalk(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repoID, _ := newRepo(t, s, "r")
		tip := commit(t, s, repoID, "one", map[string]string{"d/x": "1", "d/e/y": "2", "d.txt": "3", "d0": "4", "a": "5"})
		move(t, s, repoID, "refs/heads/main", tip)
		r, err := s.Resolve(ctx, openRepo(t, s, "ana/r"), "")
		must(t, err)

		for path, want := range map[string]format.Mode{"": format.ModeDir, "d": format.ModeDir, "d/e/y": format.ModeFile} {
			if e, err := s.Lookup(ctx, r, []byte(path)); err != nil || e.Mode != want {
				t.Errorf("Lookup(%q) = %+v, %v", path, e, err)
			}
		}
		for _, path := range []string{"x", "d/x/y", "a/", "d//x"} {
			if _, err := s.Lookup(ctx, r, []byte(path)); !errors.Is(err, access.ErrNotFound) {
				t.Errorf("Lookup(%q): %v", path, err)
			}
		}

		walk := func(dir, after string, deep bool, stop int) []string {
			t.Helper()
			var enter func([]byte) bool
			if deep {
				enter = func([]byte) bool { return true }
			}
			var out []string
			must(t, s.Walk(ctx, r, []byte(dir), []byte(after), enter, func(path []byte, e format.Entry) error {
				name := string(path)
				if e.Mode >= format.ModeDir {
					name += "/"
				}
				out = append(out, name)
				if len(out) == stop {
					return fs.SkipAll
				}
				return nil
			}))
			return out
		}
		all := walk("", "", true, 0)
		if want := []string{"a", "d.txt", "d/", "d/e/", "d/e/y", "d/x", "d0"}; !slices.Equal(all, want) {
			t.Fatalf("walk = %q, want %q", all, want)
		}
		// Behind each entry the walk goes on with the next one.
		for i, after := range all {
			if got := walk("", after, true, 0); !slices.Equal(got, all[i+1:]) {
				t.Errorf("after %q: %q", after, got)
			}
		}
		if got := walk("", "", true, 3); !slices.Equal(got, all[:3]) {
			t.Errorf("stopped: %q", got)
		}
		if got, want := walk("", "", false, 0), []string{"a", "d.txt", "d/", "d0"}; !slices.Equal(got, want) {
			t.Errorf("one level = %q", got)
		}
		if got := walk("", "d/", false, 0); !slices.Equal(got, []string{"d0"}) {
			t.Errorf("one level after d/ = %q", got)
		}
		if got, want := walk("d", "", false, 0), []string{"d/e/", "d/x"}; !slices.Equal(got, want) {
			t.Errorf("walk d = %q", got)
		}
		nothing := func([]byte, format.Entry) error { return nil }
		if err := s.Walk(ctx, r, []byte("a"), nil, nil, nothing); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("walk of a file: %v", err)
		}
		ended, cancel := context.WithCancel(ctx)
		cancel()
		if err := s.Walk(ended, r, nil, nil, nil, nothing); !errors.Is(err, context.Canceled) {
			t.Errorf("walk after the caller left: %v", err)
		}
	})
}
