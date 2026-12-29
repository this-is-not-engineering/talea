package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func openRepo(t testing.TB, s *Store, name string) *Repo {
	t.Helper()
	r, err := s.OpenRepo(ctx, ana, name, "read")
	must(t, err)
	return r
}

// owner gives ana the rights that a new person has on their own name.
func owner(t testing.TB, s *Store) {
	t.Helper()
	for _, right := range []string{"repo_admin", "repo_create"} {
		exec(t, s, `INSERT INTO grants (principal_id, scope, right_name, pattern, created_by, created_at) VALUES ($1,$2,$3,'',$1,0)`,
			ana.Principal[:], "owner:"+ana.Principal.String(), right)
	}
}

func TestResolve(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repoID, pool := newRepo(t, s, "r")
		repo := openRepo(t, s, "ana/r")
		if _, err := s.Resolve(ctx, repo, ""); !errors.Is(err, access.ErrNotFound) || !strings.Contains(err.Error(), "main has no changesets yet") {
			t.Errorf("empty repository: %v", err)
		}

		first := store(t, s, input(t, s, repoID, "one", map[string]string{"a": "1"}))
		move(t, s, repoID, "refs/heads/main", first.ID)
		move(t, s, repoID, "refs/tags/v1", first.ID)
		draft := store(t, s, input(t, s, repoID, "two", map[string]string{"a": "2"}, first.ID))
		full, git := draft.ID.String(), draft.Git.String()

		for rev, want := range map[string]struct {
			id  format.ID
			ref string
		}{
			"":                 {first.ID, "refs/heads/main"},
			"refs/heads/main":  {first.ID, "refs/heads/main"},
			"main":             {first.ID, "refs/heads/main"},
			"v1":               {first.ID, "refs/tags/v1"},
			first.Git.String(): {first.ID, ""},
			full:               {draft.ID, ""},
			git:                {draft.ID, ""},
			full[:16]:          {draft.ID, ""},
			full[:17]:          {draft.ID, ""},
		} {
			r, err := s.Resolve(ctx, repo, rev)
			if err != nil || r.ID() != want.id || r.Ref() != want.ref || r.Repo() != repoID || r.Pool() != pool || r.Tag() != (format.ID{}) {
				t.Errorf("%q: %+v, %v", rev, r, err)
			}
		}
		for rev, want := range map[string]error{
			"nothing":                    access.ErrNotFound,
			full[:15]:                    access.ErrNotFound,
			strings.Repeat("0", 64):      access.ErrNotFound,
			"a\x00b":                     access.ErrNotFound,
			"\xff":                       access.ErrNotFound,
			strings.ToUpper(full):        format.ErrInvalid,
			strings.ToUpper(full[:20]):   format.ErrInvalid,
			strings.Repeat("abcd", 1000): access.ErrNotFound,
		} {
			if _, err := s.Resolve(ctx, repo, rev); !errors.Is(err, want) {
				t.Errorf("%q: %v, want %v", rev, err, want)
			}
		}

		// Another repository of the same pool reads only what its refs reach.
		forkOf(t, s, repoID, "f")
		fork := openRepo(t, s, "ana/f")
		for _, rev := range []string{full, git, full[:16]} {
			if _, err := s.Resolve(ctx, fork, rev); !errors.Is(err, access.ErrNotFound) {
				t.Errorf("fork reads %q: %v", rev, err)
			}
		}
		if _, err := s.Resolve(ctx, fork, first.ID.String()[:16]); err != nil {
			t.Error(err)
		}

		// A write takes no short form, and names the full id.
		var refused *NotFullID
		if _, err := s.ResolveWrite(ctx, repo, full[:16]); !errors.As(err, &refused) || refused.Full != draft.ID || !errors.Is(err, format.ErrInvalid) {
			t.Errorf("short form in a write: %v", err)
		}
		if r, err := s.ResolveWrite(ctx, repo, "main"); err != nil || r.ID() != first.ID {
			t.Errorf("a branch in a write: %v", err)
		}
		if r, err := s.ResolveParent(ctx, repo, full); err != nil || r.ID() != draft.ID {
			t.Errorf("parent: %v", err)
		}
		for rev, want := range map[string]format.ID{full[:16]: draft.ID, "main": {}, git: draft.ID /* not a prefix */} {
			if rev == git {
				want = format.ID{}
			}
			if _, err := s.ResolveParent(ctx, repo, rev); !errors.As(err, &refused) || refused.Full != want {
				t.Errorf("parent %q: %v", rev, err)
			}
		}
		if _, err := s.ResolveParent(ctx, fork, full); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("parent of another fork: %v", err)
		}

		// Two changesets with one start.
		twin := draft.ID
		twin[31] ^= 1
		exec(t, s, `INSERT INTO changesets (pool_id, changeset_id, tail, git_id, tree_id, generation, chain_id, depth, committed_at, created_at)
			SELECT pool_id, $1, tail, $2, tree_id, generation, 7, depth, committed_at, created_at FROM changesets WHERE changeset_id=$3`,
			twin[:], make([]byte, 20), draft.ID[:])
		if _, err := s.Resolve(ctx, repo, full[:16]); err != nil {
			t.Errorf("one of the two is readable: %v", err)
		}
		exec(t, s, `INSERT INTO drafts (repo_id, changeset_id, pool_id, created_at, expires_at) VALUES ($1,$2,$3,0,$4)`,
			repoID[:], twin[:], pool[:], now()+1e12)
		if _, err := s.Resolve(ctx, repo, full[:16]); !errors.Is(err, format.ErrInvalid) {
			t.Errorf("two changesets with one start: %v", err)
		}

		// An annotated tag: by its ref, its id and its git id.
		tag, tagGit := format.ID{9}, format.GitID{9}
		exec(t, s, `INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, tail, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
			pool[:], tag[:], tagGit[:], first.ID[:], []byte("tag v2\n"))
		if _, err := s.Resolve(ctx, repo, tag.String()); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("a tag that no ref names: %v", err)
		}
		exec(t, s, `UPDATE refs SET tag_id=$1 WHERE repo_id=$2 AND name='refs/tags/v1'`, tag[:], repoID[:])
		for _, rev := range []string{"v1", tag.String(), tagGit.String()} {
			r, err := s.Resolve(ctx, repo, rev)
			if err != nil || r.ID() != first.ID || r.Tag() != tag {
				t.Errorf("tag by %q: %+v, %v", rev, r, err)
			}
		}
		if _, err := s.ResolveParent(ctx, repo, tag.String()); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("a tag as parent: %v", err)
		}
		if text, err := s.ReadTag(ctx, repoID, pool, tag); err != nil || string(text) != "tag v2\n" {
			t.Errorf("ReadTag = %q, %v", text, err)
		}
	})
}
