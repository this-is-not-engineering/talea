package store

import (
	"errors"
	"slices"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func serverAdminAccount(t *testing.T, s *Store, c *access.Caller) {
	t.Helper()
	exec(t, s, `INSERT INTO grants (principal_id, scope, right_name, pattern, created_by, created_at)
		VALUES ($1,'server','server_admin','',$1,0)`, c.Principal[:])
}

// blocked says whether the repository holds back a content that it has.
func blocked(t *testing.T, s *Store, repo format.RowID, data string) bool {
	t.Helper()
	got, err := content(s, repo, data)
	must(t, err)
	r, _, err := s.OpenContent(ctx, repo, poolID(t, s, repo), got.ID)
	if errors.Is(err, ErrBlocked) {
		return true
	}
	must(t, err)
	r.Close()
	return false
}

// A content that is named blocks in the pool that was split off too.
func TestRemovalNamedInSplitPools(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		serverAdminAccount(t, s, ana)
		_, err := visibility(t, s, "ana/app", "private", f.copy.String())
		must(t, err)
		runJobs(t, s, "split_pool")
		if poolID(t, s, f.app) == poolID(t, s, f.copy) {
			t.Fatal("no split")
		}
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Files: []RemovalFile{{Path: "dir/a", Rev: "main"}}, Changesets: []format.ID{f.first}})
		must(t, err)
		if len(made.Blocked) != 2 {
			t.Fatalf("%+v", made)
		}
		for _, b := range made.Blocked {
			if n := one[int](t, s, `SELECT count(*) FROM removal_targets WHERE removal_id=$1`, b.RemovalID[:]); n != 2 {
				t.Errorf("%v has %d targets, want 2", b.Repositories, n)
			}
		}
		for _, repo := range []format.RowID{f.app, f.copy} {
			if !blocked(t, s, repo, "1") {
				t.Errorf("%s still serves the content", repo)
			}
		}
		// A pool gets no target for what it does not have.
		other, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/copy", Changesets: []format.ID{f.own}, From: &made.Blocked[0].RemovalID})
		must(t, err)
		var counts []int
		for _, b := range other.Blocked {
			counts = append(counts, one[int](t, s, `SELECT count(*) FROM removal_targets WHERE removal_id=$1`, b.RemovalID[:]))
		}
		slices.Sort(counts)
		if !slices.Equal(counts, []int{2, 3}) {
			t.Error("targets after from:", counts)
		}
		if n := one[int](t, s, `SELECT count(*) FROM removals WHERE state='blocked'`); n != 2 {
			t.Error("open rows after from on a case:", n)
		}
	})
}

// from on a block: only its creator or a server_admin, also a server_admin's own
// one, and no new mask brings back a text of the block.
func TestRemovalFrom(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		bob := holder(t, s, 7, "bob", f.app, "repo_admin")
		eve := holder(t, s, 8, "eve", f.app, "repo_admin")
		const first, second = "first-secret", "second-secret"
		for _, repo := range []format.RowID{f.app, f.copy} {
			commit(t, s, repo, "texts", map[string]string{"dir/one": "a " + first, "dir/two": "b " + second}, f.tagged)
		}
		one1, err := s.RemovalCreate(ctx, bob, RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: first}}})
		must(t, err)
		if _, err := s.RemovalCreate(ctx, eve, RemovalCreateInput{From: &one1.RemovalID}); !errors.Is(err, access.ErrDenied) {
			t.Error("from on the block of another repo_admin:", err)
		}
		mask := "x" + first
		if _, err := s.RemovalCreate(ctx, bob, RemovalCreateInput{From: &one1.RemovalID,
			Literals: []RemovalLiteral{{Find: second, Mask: &mask}}}); !errors.Is(err, format.ErrInvalid) {
			t.Error("a mask with a literal of the block:", err)
		}
		if _, err := s.RemovalCreate(ctx, bob, RemovalCreateInput{From: &one1.RemovalID, Reason: first,
			Literals: []RemovalLiteral{{Find: second}}}); !errors.Is(err, format.ErrInvalid) {
			t.Error("a reason with a literal of the block:", err)
		}
		serverAdminAccount(t, s, ana)
		whole, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{From: &one1.RemovalID})
		must(t, err)
		// The server_admin adds a second text to the own removal.
		if _, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Literals: []RemovalLiteral{{Find: second}}}); !errors.Is(err, access.ErrConflict) {
			t.Error("a second removal without from:", err)
		}
		both, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{From: &whole.RemovalID, Literals: []RemovalLiteral{{Find: second}}})
		must(t, err)
		got, err := s.RemovalGet(ctx, ana, RemovalRef{both.RemovalID})
		must(t, err)
		if got.State != "blocked" {
			t.Error(got.State)
		}
		for _, text := range []string{first, second} {
			prefix := map[string]string{first: "a ", second: "b "}[text]
			if !blocked(t, s, f.app, prefix+text) || !blocked(t, s, f.copy, prefix+text) {
				t.Errorf("%s is served", text)
			}
		}
	})
}
