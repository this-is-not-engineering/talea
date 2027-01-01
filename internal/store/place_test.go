package store

import (
	"errors"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// A wish for a new home is in the job snapshot until the home gives the
// repository away, and only to a live server.
func TestRepoPlace(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "shop")
		a := serverOf(t, s, "a", time.Hour, 5)
		claimHome(t, s, repo, a, "a", 2)
		b := serverOf(t, s, "b", time.Hour, 7)
		wish := func() string {
			t.Helper()
			return one[string](t, s, `SELECT coalesce(max(payload), '') FROM jobs WHERE kind = 'snapshot'`)
		}
		place := func(c *access.Caller, in RepoPlaceInput) (RepoPlaceOutput, error) {
			t.Helper()
			in.Repo = "ana/shop"
			return s.RepoPlace(ctx, c, in)
		}
		// Without the right nothing is told, also not whether a repository is.
		for _, name := range []string{"ana/shop", "ana/none"} {
			if _, err := s.RepoPlace(ctx, ana, RepoPlaceInput{Repo: name}); !errors.Is(err, access.ErrDenied) {
				t.Error(name, "without server_admin:", err)
			}
		}
		if _, err := s.ServerList(ctx, ana, ServerListInput{}); !errors.Is(err, access.ErrDenied) {
			t.Error("server_list without server_admin:", err)
		}
		serverAdminAccount(t, s, ana)
		admin := ana
		if _, err := s.RepoPlace(ctx, admin, RepoPlaceInput{Repo: "ana/none"}); !errors.Is(err, access.ErrNotFound) {
			t.Error("no repository:", err)
		}
		for _, n := range []int64{-1, 6} {
			if _, err := place(admin, RepoPlaceInput{ReadCopies: &n}); !errors.Is(err, format.ErrInvalid) {
				t.Error("read_copies", n, err)
			}
		}
		// A server that ran and ended. SQLite has one server and reads no lease.
		serverOf(t, s, "gone", -time.Second, 0)
		names := []string{"nobody", "not\x00text"}
		if s.db.Postgres() {
			names = append(names, "gone")
		}
		for _, name := range names {
			if _, err := place(admin, RepoPlaceInput{Home: name}); !errors.Is(err, ErrNotLive) || !errors.Is(err, db.ErrUnavailable) {
				t.Error("home", name, err)
			}
		}
		out, err := place(admin, RepoPlaceInput{})
		must(t, err)
		if out.Home != "a" || out.Epoch != 2 || out.Copies == nil || len(out.Copies) != 0 || out.SnapshotAt != 0 || wish() != "" {
			t.Error("the present state", out, wish())
		}
		if n := one[int](t, s, `SELECT count(*) FROM access_changes WHERE operation = 'repo_place'`); n != 0 {
			t.Error("reading was recorded", n)
		}
		two := int64(2)
		_, err = place(admin, RepoPlaceInput{Home: "a", ReadCopies: &two})
		must(t, err)
		if n := one[int](t, s, `SELECT read_copies FROM homes`); n != 2 || wish() != "" {
			t.Error("the present home as the new one:", n, wish())
		}
		out, err = place(admin, RepoPlaceInput{Home: "b"})
		must(t, err)
		if out.Home != "a" || out.Epoch != 2 || wish() != `{"to":"`+b.String()+`"}` {
			t.Error("a wish:", out, wish())
		}
		list, err := s.ServerList(ctx, admin, ServerListInput{})
		must(t, err)
		if len(list.Servers) != 3 || list.Servers[0].Name != "a" || list.Servers[0].Homes != 1 || !list.Servers[0].Live ||
			list.Servers[0].DiskFree != 5 || list.Servers[1].Homes != 0 {
			t.Error("servers", list.Servers)
		}

		// The present home as the wish takes the other one back.
		_, err = place(admin, RepoPlaceInput{Home: "a"})
		must(t, err)
		if ok, err := s.GiveHome(ctx, repo, a, 2, b); ok || err != nil || wish() != "{}" {
			t.Error("given on a wish that was taken back:", ok, err, wish())
		}
		_, err = place(admin, RepoPlaceInput{Home: "b"})
		must(t, err)

		// GiveHome.
		given := 0
		fault.Hook = func(name string) {
			if name == "home.given" {
				given++
			}
		}
		defer func() { fault.Hook = nil }()
		for _, wrong := range []struct {
			from  format.RowID
			epoch int64
		}{{b, 2}, {a, 1}, {a, 3}} {
			if ok, err := s.GiveHome(ctx, repo, wrong.from, wrong.epoch, b); ok || err != ErrNotHome {
				t.Error("given by what is not the home:", ok, err)
			}
		}
		dead := serverOf(t, s, "dead", -time.Second, 0)
		if ok, err := s.GiveHome(ctx, repo, a, 2, dead); ok || err != nil {
			t.Error("given to a server that is gone:", ok, err)
		}
		if wish() == "{}" {
			t.Error("the wish for another server is gone")
		}
		wishFor := func(to format.RowID) {
			t.Helper()
			exec(t, s, `UPDATE jobs SET payload = $1 WHERE kind = 'snapshot'`, `{"to":"`+to.String()+`"}`)
		}
		wishFor(dead)
		if ok, err := s.GiveHome(ctx, repo, a, 2, dead); ok || err != nil {
			t.Error("given to a server that is gone, as wished:", ok, err)
		}
		wishFor(a)
		if ok, err := s.GiveHome(ctx, repo, a, 2, a); ok || err != nil || given != 0 {
			t.Error("given to itself:", ok, err, given)
		}
		wishFor(b)
		exec(t, s, `UPDATE jobs SET attempts = 1, lease_until = $1 WHERE kind = 'snapshot'`, int64(1)<<62)
		ok, err := s.GiveHome(ctx, repo, a, 2, b)
		must(t, err)
		h, err := s.HomeOf(ctx, repo)
		must(t, err)
		if !ok || given != 1 || h.Server != b || h.Epoch != 3 || wish() != "{}" ||
			one[int64](t, s, `SELECT lease_until FROM jobs WHERE kind = 'snapshot'`) != 0 {
			t.Error("given:", ok, given, h, wish())
		}
	})
}

// The row of a process that ended is not a home, although its lease still runs:
// the target restarted after the wish, or the server has a new name.
func TestPlaceAfterARestart(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "shop")
		a := serverOf(t, s, "a", time.Hour, 0)
		claimHome(t, s, repo, a, "a", 2)
		serverAdminAccount(t, s, ana)
		old := serverOf(t, s, "b", time.Hour, 0)
		_, err := s.RepoPlace(ctx, ana, RepoPlaceInput{Repo: "ana/shop", Home: "b"})
		if s.db.Postgres() {
			must(t, err)
		}
		newer := serverOf(t, s, "b", time.Hour, 0)
		exec(t, s, `UPDATE servers SET started_at = 1 WHERE server_id = $1`, newer[:])
		if ok, err := s.GiveHome(ctx, repo, a, 2, old); ok || err != nil {
			t.Error("given to a process that has restarted:", ok, err)
		}
		if s.db.Postgres() {
			return // two names are two servers there, each with its lease
		}
		// b is now the one server of SQLite, under a new name.
		if _, err := s.RepoPlace(ctx, ana, RepoPlaceInput{Repo: "ana/shop", Home: "a"}); !errors.Is(err, ErrNotLive) {
			t.Error("the old name as the home:", err)
		}
	})
}
