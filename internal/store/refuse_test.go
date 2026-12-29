package store

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func account(t testing.TB, s *Store, id format.RowID, kind, name string, ownerID format.RowID) {
	t.Helper()
	exec(t, s, `INSERT INTO principals (principal_id, kind, name, display, owner_id, created_at) VALUES ($1,$2,$3,'',$4,0)`,
		id[:], kind, name, orNull(ownerID))
}

func TestOpenDrafts(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "r")
		agent := &access.Caller{Principal: format.RowID{3}, For: ana.Principal}
		account(t, s, agent.Principal, "agent", "ana.bot", ana.Principal)
		service := format.RowID{4}
		account(t, s, service, "service", "ana.ci", ana.Principal)
		run := &access.Caller{Principal: service, For: service, Launcher: ana.Principal}
		limit := func(id format.RowID, n int) {
			exec(t, s, `INSERT INTO limits (principal_id, name, value) VALUES ($1,'open_drafts',$2)
				ON CONFLICT (principal_id, name) DO UPDATE SET value=excluded.value`, id[:], n)
		}
		n := 0
		try := func(c *access.Caller, via, message string) error {
			t.Helper()
			n++
			in := input(t, s, repo, message, map[string]string{"a": message})
			in.Caller, in.Via = c, via
			out, err := s.StoreChangeset(ctx, in)
			if err == nil {
				out.Cleanup()
			}
			return err
		}
		refused := func(err error, max int64) {
			t.Helper()
			var l *LimitError
			if !errors.As(err, &l) || !errors.Is(err, access.ErrRateLimited) || l.Limit != "open_drafts" || l.Max != max {
				t.Errorf("err = %v", err)
			}
		}

		limit(ana.Principal, 2)
		must(t, try(ana, "mcp", "one"))
		must(t, try(agent, "mcp", "two"))
		rows := count(t, s, "changesets")
		refused(try(ana, "mcp", "three"), 2)
		refused(try(agent, "mcp", "three"), 2) // the owner's limit holds for the agent
		if count(t, s, "changesets") != rows {
			t.Error("a refused call stored rows")
		}
		must(t, try(ana, "mcp", "one"))   // a draft that exists does not count again
		must(t, try(ana, "git", "three")) // a push is not refused

		limit(ana.Principal, 100)
		limit(agent.Principal, 1)
		refused(try(agent, "mcp", "four"), 1)

		// A run counts only what runs of its starter made.
		limit(service, 1)
		must(t, try(run, "mcp", "five"))
		refused(try(run, "mcp", "six"), 1)
		other := *run
		other.Launcher = format.RowID{9}
		must(t, try(&other, "mcp", "seven"))
	})
}

func TestCheckInTheTransaction(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "r")
		in := input(t, s, repo, "one", map[string]string{"a": "1"})
		no := errors.New("no")
		in.Check = func(*sql.Tx) error { return no }
		if _, err := s.StoreChangeset(ctx, in); !errors.Is(err, no) {
			t.Fatalf("err = %v", err)
		}
		if n := count(t, s, "changesets") + count(t, s, "contents") + count(t, s, "drafts"); n != 0 {
			t.Errorf("%d rows after a refused check", n)
		}
		in.Check = func(tx *sql.Tx) error {
			_, err := FindRepo(ctx, tx, "ana/r")
			return err
		}
		store(t, s, in)
	})
}

func TestRemovedIsRefused(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, pool := newRepo(t, s, "r")
		other, _ := newRepo(t, s, "o")
		base := commit(t, s, repo, "one", map[string]string{"d/env": "1", "keep": "k"})
		secret, name := content1(t, "the secret"), sha256.Sum256([]byte("env"))
		m := removal(t, s, pool, other, "done", "content", secret[:])
		removal(t, s, pool, format.RowID{}, "blocked", "name", name[:])

		in := input(t, s, repo, "two", map[string]string{"d/env": "2", "ok": "3"}, base)
		var removed *RemovedError
		_, err := s.StoreChangeset(ctx, in)
		if !errors.As(err, &removed) || !errors.Is(err, access.ErrDenied) || len(removed.Paths) != 1 || string(removed.Paths[0]) != "d/env" {
			t.Errorf("a removed name: %v", err)
		}
		if got := len(contentFiles(t, s)); got != 2 {
			t.Errorf("%d files: those of the refused call must go", got)
		}
		// Taking the file out stays possible.
		commit(t, s, repo, "three", map[string]string{"d/env": gone}, base)

		// A block of one repository holds only there.
		commit(t, s, repo, "four", map[string]string{"s": "the secret"}, base)
		exec(t, s, `UPDATE removals SET repo_id=$1 WHERE removal_id=$2`, repo[:], m[:])
		_, err = s.StoreChangeset(ctx, input(t, s, repo, "five", map[string]string{"t": "the secret"}, base))
		if !errors.As(err, &removed) || removed.Removal != m {
			t.Errorf("a removed content: %v", err)
		}
		exec(t, s, `UPDATE removals SET state='cancelled' WHERE removal_id=$1`, m[:])
		commit(t, s, repo, "five", map[string]string{"t": "the secret"}, base)
	})
}
