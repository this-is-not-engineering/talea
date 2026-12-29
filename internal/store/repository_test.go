package store

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func TestRepoCreateAndGet(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		server := format.RowID{7}
		made, err := s.RepoCreate(ctx, ana, server, RepoCreateInput{Repo: "Ana/App"})
		must(t, err)
		if made.Repo != "ana/app" || made.Visibility != "private" || made.DefaultBranch != "refs/heads/main" || made.Mode != "normal" || made.EventNo != 1 || made.CreatedAt == 0 {
			t.Errorf("made = %+v", made)
		}
		if got := one[string](t, s, `SELECT pattern || ':' || check_name FROM ref_rules WHERE repo_id=$1`, made.ID[:]); got != "refs/heads/main:" {
			t.Errorf("rule = %q", got)
		}
		if got := one[[]byte](t, s, `SELECT server_id FROM homes WHERE repo_id=$1 AND epoch=1`, made.ID[:]); format.RowID(got) != server {
			t.Errorf("home = %x", got)
		}
		if got := one[string](t, s, `SELECT kind || ' ' || data FROM events WHERE repo_id=$1 AND event_no=1`, made.ID[:]); got !=
			`repo {"change":"created","default_branch":"refs/heads/main","forked":false,"visibility":"private"}` {
			t.Errorf("event = %q", got)
		}

		refuse := func(want error, c *access.Caller, in RepoCreateInput) {
			t.Helper()
			if _, err := s.RepoCreate(ctx, c, server, in); !errors.Is(err, want) {
				t.Errorf("%+v: %v, want %v", in, err, want)
			}
		}
		refuse(access.ErrConflict, ana, RepoCreateInput{Repo: "ana/app"})
		for _, name := range []string{"ana", "ana/", "ana/a..b", "ana/a.git", "ana/a.lock", "ana/.a", "ana/a/b", "ana/a b",
			"ana.bot/a", "ana/" + strings.Repeat("a", 101), "ana/a\x00"} {
			refuse(format.ErrInvalid, ana, RepoCreateInput{Repo: name})
		}
		refuse(format.ErrInvalid, ana, RepoCreateInput{Repo: "ana/b", Visibility: "secret"})
		for _, branch := range []string{"main", "refs/tags/v1", "refs/heads/a..b", "refs/heads/*"} {
			refuse(format.ErrInvalid, ana, RepoCreateInput{Repo: "ana/b", DefaultBranch: branch})
		}
		bob := &access.Caller{Principal: format.RowID{5}, For: format.RowID{5}}
		account(t, s, bob.Principal, "person", "bob", format.RowID{})
		refuse(access.ErrDenied, bob, RepoCreateInput{Repo: "ana/b"})
		refuse(access.ErrDenied, ana, RepoCreateInput{Repo: "nobody/b"})
		refuse(access.ErrDenied, nil, RepoCreateInput{Repo: "ana/b"})
		refuse(access.ErrDenied, &access.Caller{Anonymous: true}, RepoCreateInput{Repo: "ana/b"})
		narrow := *ana
		narrow.Layers = [][]access.ScopeItem{{{In: []string{"owner:" + ana.Principal.String()}, Rights: []string{"read"}}}}
		refuse(access.ErrDenied, &narrow, RepoCreateInput{Repo: "ana/b"})

		// repo_get by name and by id; the same answer for "not yours" and "unknown".
		for _, name := range []string{"ana/app", "ANA/app", made.ID.String()} {
			got, err := s.RepoGet(ctx, ana, RepoGetInput{Repo: name})
			if err != nil || got.ID != made.ID || got.StoredBytes == nil || *got.StoredBytes != 0 {
				t.Errorf("get %s = %+v, %v", name, got, err)
			}
		}
		_, hidden := s.RepoGet(ctx, bob, RepoGetInput{Repo: "ana/app"})
		_, missing := s.RepoGet(ctx, bob, RepoGetInput{Repo: "ana/nothing"})
		if !errors.Is(hidden, access.ErrNotFound) || hidden.Error() != missing.Error() {
			t.Errorf("hidden %v, missing %v", hidden, missing)
		}
		if _, err := s.OpenRepo(ctx, bob, "ana/app", "read"); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("OpenRepo without a right: %v", err)
		}
		commit(t, s, made.ID, "one", map[string]string{"a": "1"})
		if got, err := s.RepoGet(ctx, ana, RepoGetInput{Repo: "ana/app"}); err != nil || *got.StoredBytes == 0 {
			t.Errorf("stored_bytes: %v", err)
		}
		// Reading alone shows neither the size nor, without the source, forked_from.
		fork := forkOf(t, s, made.ID, "fork")
		if got, err := s.RepoGet(ctx, ana, RepoGetInput{Repo: "ana/fork"}); err != nil || got.ForkedFrom != "ana/app" {
			t.Errorf("fork = %+v, %v", got, err)
		}
		exec(t, s, `UPDATE repos SET visibility='public' WHERE repo_id=$1`, fork[:])
		exec(t, s, `UPDATE repos SET forked_from=$1 WHERE repo_id=$2`, make([]byte, 16), fork[:])
		if got, err := s.RepoGet(ctx, bob, RepoGetInput{Repo: "ana/fork"}); err != nil || got.ForkedFrom != "" || got.StoredBytes != nil {
			t.Errorf("fork for a reader = %+v, %v", got, err)
		}

		// A deleted repository is only for repo_get and repo_list.
		exec(t, s, `UPDATE repos SET mode='deleted' WHERE repo_id=$1`, made.ID[:])
		if got, err := s.RepoGet(ctx, ana, RepoGetInput{Repo: "ana/app"}); err != nil || got.Mode != "deleted" {
			t.Errorf("deleted: %v", err)
		}
		if _, err := s.OpenRepo(ctx, ana, "ana/app", "read"); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("OpenRepo of a deleted one: %v", err)
		}
		refuse(access.ErrConflict, ana, RepoCreateInput{Repo: "ana/app"}) // the name stays taken
		exec(t, s, `UPDATE repos SET mode='purging' WHERE repo_id=$1`, made.ID[:])
		if _, err := s.RepoGet(ctx, ana, RepoGetInput{Repo: "ana/app"}); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("purging: %v", err)
		}

		// owned_repos: ana has the fork now.
		exec(t, s, `INSERT INTO limits (principal_id, name, value) VALUES ($1,'owned_repos',2)`, ana.Principal[:])
		_, err = s.RepoCreate(ctx, ana, server, RepoCreateInput{Repo: "ana/two", Visibility: "public", DefaultBranch: "refs/heads/trunk"})
		must(t, err)
		refuse(access.ErrRateLimited, ana, RepoCreateInput{Repo: "ana/three"})
	})
}

func TestRepoList(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		group := format.RowID{6}
		account(t, s, group, "group", "acme", format.RowID{})
		exec(t, s, `INSERT INTO grants (principal_id, scope, right_name, pattern, created_by, created_at) VALUES ($1,$2,'repo_create','',$1,0)`,
			ana.Principal[:], "owner:"+group.String())
		create := func(name, visibility string) Repository {
			t.Helper()
			r, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: name, Visibility: visibility})
			must(t, err)
			return r
		}
		create("acme/hidden", "private") // ana may create there but not read
		create("acme/open", "public")
		create("ana/a", "private")
		create("ana/b", "private")
		gone := create("ana/c", "private")
		exec(t, s, `UPDATE repos SET mode='deleted' WHERE repo_id=$1`, gone.ID[:])

		list := func(c *access.Caller, in RepoListInput) []string {
			t.Helper()
			var out []string
			for {
				rows, next, err := s.RepoList(ctx, c, in)
				must(t, err)
				if in.Limit > 0 && len(rows) > in.Limit {
					t.Errorf("%d rows above the limit", len(rows))
				}
				for _, r := range rows {
					out = append(out, r.Repo)
				}
				if next == "" {
					return out
				}
				in.Cursor = next
			}
		}
		for _, limit := range []int{0, 1, 3} {
			if got, want := list(ana, RepoListInput{Limit: limit}), []string{"acme/open", "ana/a", "ana/b"}; !slices.Equal(got, want) {
				t.Errorf("limit %d: %q", limit, got)
			}
		}
		if _, next, err := s.RepoList(ctx, ana, RepoListInput{Limit: 3}); err != nil || next != "" {
			t.Errorf("the last page has a cursor: %q, %v", next, err)
		}
		if got := list(ana, RepoListInput{Owner: "Acme"}); !slices.Equal(got, []string{"acme/open"}) {
			t.Errorf("owner: %q", got)
		}
		if got := list(ana, RepoListInput{Deleted: true}); !slices.Equal(got, []string{"ana/c"}) {
			t.Errorf("deleted: %q", got)
		}
		anonymous := &access.Caller{Anonymous: true}
		if got := list(anonymous, RepoListInput{}); got != nil {
			t.Errorf("anonymous without anonymous_read: %q", got)
		}
		access.AnonymousRead = true
		defer func() { access.AnonymousRead = false }()
		if got := list(anonymous, RepoListInput{}); !slices.Equal(got, []string{"acme/open"}) {
			t.Errorf("anonymous: %q", got)
		}
		for _, in := range []RepoListInput{{Limit: -1}, {Limit: 1001}, {Cursor: "!"}, {Owner: "a\x00"}} {
			if _, _, err := s.RepoList(ctx, ana, in); !errors.Is(err, format.ErrInvalid) {
				t.Errorf("%+v: %v", in, err)
			}
		}
		if _, _, err := s.RepoList(ctx, nil, RepoListInput{}); !errors.Is(err, access.ErrDenied) {
			t.Errorf("nil caller: %v", err)
		}
	})
}

// access.md: repo_create reads the row of the owner FOR KEY SHARE, so that a
// rename cannot pass between.
func TestRepoCreateBesideRename(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		if !s.db.Postgres() {
			return // one writer
		}
		group := format.RowID{6}
		account(t, s, group, "group", "acme", format.RowID{})
		exec(t, s, `INSERT INTO grants (principal_id, scope, right_name, pattern, created_by, created_at) VALUES ($1,'server','repo_create','',$1,0)`,
			ana.Principal[:])
		rename, err := s.db.Write.BeginTx(ctx, nil)
		must(t, err)
		defer rename.Rollback()
		_, err = rename.ExecContext(ctx, `UPDATE principals SET name='acme2' WHERE name='acme'`)
		must(t, err)

		done := make(chan struct{})
		var failed error
		go func() {
			defer close(done)
			_, failed = s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "acme/r"})
		}()
		waitForLock(t, s, done)
		must(t, rename.Commit())
		<-done
		// A caller with a right on the server learns that the owner is gone.
		if !errors.Is(failed, format.ErrInvalid) {
			t.Errorf("create beside a rename of the owner: %v", failed)
		}
		var owner string
		if err := s.db.Read.QueryRowContext(ctx, `SELECT owner FROM repos`).Scan(&owner); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("a repository of %q: %v", owner, err)
		}
	})
}
