package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"maps"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// serverOf writes the row of a server whose lease ends after left.
func serverOf(t testing.TB, s *Store, name string, left time.Duration, free int64) format.RowID {
	t.Helper()
	var id format.RowID
	rand.Read(id[:])
	at, err := s.clock(ctx, s.db.Read)
	must(t, err)
	exec(t, s, `INSERT INTO servers (server_id, name, addr, cert_sha256, release, disk_free, started_at, lease_until)
		VALUES ($1,$2,$3,$4,1,$5,0,$6)`, id[:], name, name+".example.com:7443", make([]byte, 32), free, at+left.Microseconds())
	return id
}

func claimHome(t testing.TB, s *Store, repo, server format.RowID, name string, want int64) {
	t.Helper()
	epoch, ok, err := s.ClaimHome(ctx, repo, server, name)
	must(t, err)
	if ok != (want != 0) || epoch != want {
		t.Fatalf("claim by %s: epoch %d, %v, want epoch %d", name, epoch, ok, want)
	}
}

func TestClaimHome(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "shop")
		a, b := serverOf(t, s, "a", time.Hour, 0), serverOf(t, s, "b", time.Hour, 0)
		home := func() Home {
			t.Helper()
			h, err := s.HomeOf(ctx, repo)
			must(t, err)
			return h
		}
		if h := home(); h != (Home{Epoch: 1}) {
			t.Error("a new repository without a server:", h)
		}
		if _, err := s.HomeOf(ctx, format.RowID{9}); err == nil {
			t.Error("the home of no repository")
		}
		claimed := 0
		fault.Hook = func(name string) {
			if name == "home.claimed" && home().Server == a {
				claimed++ // committed already
			}
		}
		defer func() { fault.Hook = nil }()
		claimHome(t, s, repo, a, "a", 2)
		claimHome(t, s, repo, a, "a", 0)
		claimHome(t, s, repo, b, "b", 0)
		if claimed != 1 {
			t.Error("home.claimed ran", claimed, "times")
		}
		fault.Hook = nil
		if h := home(); h.Server != a || h.Name != "a" || h.Addr != "a.example.com:7443" || h.Epoch != 2 || !h.Live {
			t.Error("home", h)
		}
		if _, err := s.Epoch(ctx, repo, b); err != ErrNotHome {
			t.Error("epoch of another server:", err)
		}
		// A new process of the same data directory does not wait.
		again := serverOf(t, s, "a", time.Hour, 0)
		claimHome(t, s, repo, again, "a", 3)
		// SQLite has one server and never reads its lease.
		exec(t, s, `UPDATE servers SET lease_until = 0 WHERE server_id = $1`, again[:])
		if h := home(); h.Live != !s.db.Postgres() {
			t.Error("live with an ended lease:", h.Live)
		}
		claimHome(t, s, repo, b, "b", 4)
		exec(t, s, `DELETE FROM servers WHERE server_id = $1`, b[:])
		if h := home(); h.Server != b || h.Live || h.Name != "" {
			t.Error("a home without a row:", h)
		}
		claimHome(t, s, repo, a, "a", 5)
		held, err := s.HeldHomes(ctx, a)
		must(t, err)
		if want := (map[format.RowID]Held{repo: {Epoch: 5, Branch: "refs/heads/main"}}); !maps.Equal(held, want) {
			t.Error("held", held)
		}
	})
}

// servers.md, test 3: the epoch rises by 1.
func TestClaimRace(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "shop")
		var ids []format.RowID
		for i := range 20 {
			ids = append(ids, serverOf(t, s, string(rune('a'+i)), time.Hour, 0))
		}
		var wg sync.WaitGroup
		var won atomic.Int32
		for i, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, ok, err := s.ClaimHome(ctx, repo, id, string(rune('a'+i)))
				if err != nil {
					t.Error(err)
				}
				if ok {
					won.Add(1)
				}
			}()
		}
		wg.Wait()
		if epoch := one[int64](t, s, `SELECT epoch FROM homes`); epoch != 2 || won.Load() != 1 {
			t.Error("epoch", epoch, "winners", won.Load())
		}
	})
}

func TestHomeJobs(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		a, b := serverOf(t, s, "a", time.Hour, 0), serverOf(t, s, "b", time.Hour, 0)
		repo, _ := newRepo(t, s, "shop")
		other, _ := newRepo(t, s, "other")
		claimHome(t, s, repo, a, "a", 2)
		claimHome(t, s, other, a, "a", 2)
		job := func(key, kind string, of format.RowID, after time.Duration) {
			t.Helper()
			must(t, s.inTx(func(tx *sql.Tx) error { return s.AddJob(ctx, tx, key, kind, of, struct{}{}, after) }))
		}
		job("import", "import", repo, 0)
		if j, err := s.TakeHomeJob(ctx, b, HomeJobs...); err != nil || j != nil {
			t.Fatal("another server took a job of a home:", j, err)
		}
		if j, err := s.TakeHomeJob(ctx, a, "repack"); err != nil || j != nil {
			t.Fatal("a job of another kind:", j, err)
		}
		if _, ok, err := s.HomelessJob(ctx, HomeJobs...); err != nil || ok {
			t.Error("a job with a live home:", ok, err)
		}
		running, err := s.TakeHomeJob(ctx, a, HomeJobs...)
		must(t, err)
		if running == nil || running.Key != "import" || running.Repo != repo {
			t.Fatal("the home does not take its job:", running)
		}
		// Waits for its time, ran of another kind, ran of another repository.
		job("later", "repack", repo, time.Hour)
		job("purge", "purge_repo", repo, time.Hour)
		job("far", "repack", other, time.Hour)
		exec(t, s, `UPDATE jobs SET attempts = 1 WHERE job_key IN ('purge','far')`)
		// Failed and waits for another try.
		job("failed", "snapshot", repo, time.Hour)
		exec(t, s, `UPDATE jobs SET attempts = 3 WHERE job_key = 'failed'`)
		due := func() (keys []string) {
			t.Helper()
			for _, key := range []string{"import", "later", "purge", "far", "failed"} {
				at, err := s.clock(ctx, s.db.Read)
				must(t, err)
				if one[int](t, s, `SELECT count(*) FROM jobs WHERE job_key = $1 AND lease_until = 0 AND run_after <= $2`, key, at) == 1 {
					keys = append(keys, key)
				}
			}
			return keys
		}

		exec(t, s, `UPDATE servers SET lease_until = 0 WHERE server_id = $1`, a[:])
		// Neither the leased job nor the one that waits is due.
		if _, ok, err := s.HomelessJob(ctx, "import", "snapshot"); err != nil || ok {
			t.Error("no due job:", ok, err)
		}
		job("due", "mirror", repo, 0)
		if got, ok, err := s.HomelessJob(ctx, "mirror"); err != nil || !ok || got != repo {
			t.Error("the due job of a dead home:", ok, err)
		}
		claimHome(t, s, repo, b, "b", 3)
		if got := due(); len(got) != 2 || got[0] != "import" || got[1] != "failed" {
			t.Error("due after the change of home:", got)
		}
		// The old worker writes nothing.
		must(t, s.RunJob(ctx, running, func(context.Context, *Job) (time.Duration, error) { return Once, nil }))
		if got := due(); len(got) != 2 {
			t.Error("the old worker ended the job:", got)
		}
		j, err := s.TakeHomeJob(ctx, b, "import")
		must(t, err)
		if j == nil || j.Attempts != 2 {
			t.Fatal("the new home:", j)
		}
	})
}

func TestHomeless(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		a, dead := serverOf(t, s, "a", time.Hour, 0), serverOf(t, s, "dead", -time.Second, 0)
		quiet, _ := newRepo(t, s, "quiet")
		busy, _ := newRepo(t, s, "busy")
		served, _ := newRepo(t, s, "served")
		claimHome(t, s, served, a, "a", 2)
		exec(t, s, `UPDATE homes SET server_id = $1 WHERE repo_id = $2`, dead[:], busy[:])
		exec(t, s, `UPDATE repos SET event_no = 1 WHERE repo_id IN ($1,$2)`, busy[:], served[:])
		for i, repo := range []format.RowID{busy, served} {
			exec(t, s, `INSERT INTO events (repo_id, event_no, kind, data, created_at) VALUES ($1,1,'repo','{}',$2)`, repo[:], 100+i)
		}
		for _, want := range []format.RowID{busy, quiet} { // the newest event first
			got, ok, err := s.Homeless(ctx)
			must(t, err)
			if !ok || got != want {
				t.Fatal("homeless", got, ok, "want", want)
			}
			claimHome(t, s, got, a, "a", one[int64](t, s, `SELECT epoch + 1 FROM homes WHERE repo_id = $1`, got[:]))
		}
		if got, ok, err := s.Homeless(ctx); err != nil || ok {
			t.Error("every home is live:", got, err)
		}
	})
}

func TestRoomiestServer(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		me := serverOf(t, s, "me", time.Hour, 900)
		serverOf(t, s, "dead", -time.Second, 800)
		serverOf(t, s, "small", time.Hour, 10)
		big := serverOf(t, s, "big", time.Hour, 500)
		id, name, ok, err := s.RoomiestServer(ctx, me, 100)
		if err != nil || !ok || id != big || name != "big" {
			t.Error("roomiest", name, ok, err)
		}
		if _, name, ok, err := s.RoomiestServer(ctx, me, 501); err != nil || ok {
			t.Error("none has that much:", name, err)
		}
	})
}

// A server whose own lease has ended, or whose row is gone, claims nothing: the
// database clock may have jumped, or the machine was suspended.
func TestClaimNeedsOwnLease(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "shop")
		dead := serverOf(t, s, "dead", -time.Second, 0)
		exec(t, s, `UPDATE homes SET server_id = $1`, dead[:])
		claimHome(t, s, repo, serverOf(t, s, "late", -time.Second, 0), "late", 0)
		claimHome(t, s, repo, format.RowID{9}, "gone", 0)
		claimHome(t, s, repo, serverOf(t, s, "a", time.Hour, 0), "a", 2)
	})
}

// A claim that waits for the start of a server sees the row of that server, and
// leaves it its home.
func TestClaimWaitsForAStart(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		if !s.db.Postgres() {
			return
		}
		repo, _ := newRepo(t, s, "shop")
		a, dead := serverOf(t, s, "a", time.Hour, 0), serverOf(t, s, "dead", -time.Second, 0)
		exec(t, s, `UPDATE homes SET server_id = $1`, dead[:])
		// As register does: the row of the server and its home in one transaction.
		tx, err := s.db.Write.BeginTx(ctx, nil)
		must(t, err)
		defer tx.Rollback()
		b := format.RowID{7}
		_, err = tx.ExecContext(ctx, `INSERT INTO servers (server_id, name, addr, cert_sha256, release, disk_free, started_at, lease_until)
			VALUES ($1,'b','b.example.com:7443',$2,1,0,0,$3)`, b[:], make([]byte, 32), int64(1)<<62)
		must(t, err)
		_, err = tx.ExecContext(ctx, `UPDATE homes SET server_id = $1, epoch = epoch + 1`, b[:])
		must(t, err)

		claimed := make(chan bool, 1)
		go func() {
			_, ok, err := s.ClaimHome(ctx, repo, a, "a")
			if err != nil {
				t.Error(err)
			}
			claimed <- ok
		}()
		for deadline := time.Now().Add(4 * time.Second); one[int](t, s, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the claim does not wait")
			}
		}
		must(t, tx.Commit())
		if <-claimed {
			t.Error("took the home of a server that has just started")
		}
	})
}
