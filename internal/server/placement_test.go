package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// place asks server i for a home of ana/shop on server to.
func (c *cluster) place(i, to int) (int, map[string]any) {
	c.t.Helper()
	name, err := ServerName(c.nodes[to].dir)
	must(c.t, err)
	return c.ask(i, "repo_place", `{"repo":"ana/shop","home":"`+name+`"}`)
}

// epoch is that of ana/shop, the only repository.
func (c *cluster) epoch() int { return c.count(`SELECT epoch FROM homes`) }

// servers.md, test 8: pushes go on while the home moves 20 times. None that was
// acknowledged is lost, the others say to try again, and a move to a server that
// is not live changes nothing.
func TestMoveUnderPushes(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 2, "", "")
		c.start(0)
		c.must200(0, "repo_create", `{"repo":"ana/shop"}`)
		c.start(1)
		work := t.TempDir()
		taltest.Git(t, work, "init", "--quiet", "-b", "main")

		var mu sync.Mutex
		var acknowledged []string
		var failed []string
		stop := make(chan struct{})
		var pushes sync.WaitGroup
		pushes.Go(func() {
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				if err := os.WriteFile(filepath.Join(work, "f"), []byte(strconv.Itoa(n)), 0o600); err != nil {
					t.Error(err)
					return
				}
				for _, args := range [][]string{{"add", "f"}, {"commit", "--quiet", "-m", strconv.Itoa(n)}} {
					if out, err := gitAs(t, "", work, args...); err != nil {
						t.Error(args, err, out)
						return
					}
				}
				head, err := gitAs(t, "", work, "rev-parse", "HEAD")
				out, pushErr := gitAs(t, "", work, "push", "--quiet", c.gitURL(mrand.IntN(2), w.token, "ana/shop"), "main")
				mu.Lock()
				if err == nil && pushErr == nil {
					acknowledged = append(acknowledged, strings.TrimSpace(head))
				} else {
					failed = append(failed, out)
				}
				mu.Unlock()
			}
		})
		acks := func() int {
			mu.Lock()
			defer mu.Unlock()
			return len(acknowledged)
		}
		c.until(30*time.Second, "a first push", func() bool { return acks() > 0 })

		var longest time.Duration
		for move := range 20 {
			// Only a push since the last move shows that pushes go on.
			before := acks()
			c.until(60*time.Second, "a push", func() bool { return acks() > before })
			to := 1
			if c.homesOf(1) == 1 {
				to = 0
			}
			epoch := c.epoch()
			began := time.Now()
			if code, out := c.place(mrand.IntN(2), to); code != 200 {
				t.Fatal("move", move, code, out)
			}
			c.until(60*time.Second, "the home moves", func() bool { return c.homesOf(to) == 1 })
			longest = max(longest, time.Since(began))
			if got := c.epoch(); got != epoch+1 {
				t.Error("move", move, "epoch", epoch, "then", got)
			}
		}
		last := acks()
		c.until(60*time.Second, "a push after the last move", func() bool { return acks() > last })
		close(stop)
		pushes.Wait()

		into := filepath.Join(t.TempDir(), "clone")
		taltest.Git(t, work, "clone", "--quiet", c.gitURL(0, w.token, "ana/shop"), into)
		have := map[string]bool{}
		for _, id := range strings.Fields(taltest.Git(t, into, "rev-list", "main")) {
			have[id] = true
		}
		for _, id := range acknowledged {
			if !have[id] {
				t.Error("an acknowledged push is lost:", id)
			}
		}
		// Where an answer was under way the connection is cut: nothing can be said.
		for _, out := range failed {
			if !slices.ContainsFunc([]string{"try again", "transfer closed", "unexpected disconnect", "hung up"},
				func(s string) bool { return strings.Contains(out, s) }) {
				t.Errorf("a failed push does not say to try again: %q", out)
			}
		}
		t.Log(len(acknowledged), "pushes acknowledged,", len(failed), "failed, longest move", longest)

		// A home is asked for on a server that has ended.
		home, other := 0, 1
		if c.homesOf(1) == 1 {
			home, other = 1, 0
		}
		c.kill(other)
		time.Sleep(leaseOfTest + time.Second)
		epoch := c.epoch()
		if code, out := c.place(home, other); code != 503 {
			t.Error("a server that is gone as the home:", code, out)
		}
		time.Sleep(3 * time.Second)
		if c.epoch() != epoch || c.homesOf(home) != 1 {
			t.Error("the home changed", epoch, c.epoch())
		}
	})
}

// The home makes a snapshot of what moved since the last one, before it gives
// the repository away.
func TestSnapshotBeforeAMove(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c, root := shop(t, w)
		move := func(to int) {
			t.Helper()
			if code, out := c.place(1-to, to); code != 200 {
				t.Fatal(code, out)
			}
			c.until(30*time.Second, "the home moves", func() bool { return c.homesOf(to) == 1 })
		}
		move(1) // the first snapshot
		c.must200(0, "ref_set", `{"repo":"ana/shop","ref":"refs/heads/next","expect":null,"to":"`+root+`"}`)
		move(0) // far sooner than the next snapshot would be due
		if c.count(`SELECT count(*) FROM snapshots n JOIN repos r ON r.repo_id = n.repo_id AND r.event_no = n.event_no
			WHERE n.kind = 'copy'`) == 0 {
			t.Error("no snapshot has the last move")
		}
	})
}

// The home stops after it has given the repository away and before it deletes
// its copy: the target writes at once, and the old home drops the copy after the
// pause.
func TestPauseAfterAHomeWasGiven(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c, commit, arm := stoppingAt(t, w, "home.given")
		c.must200(0, "changeset_get", `{"repo":"ana/shop","rev":"main"}`)
		c.until(20*time.Second, "server 0 has a copy", func() bool { return len(c.copiesOn(0)) == 1 })
		flag := arm()
		if code, out := c.place(0, 1); code != 200 {
			t.Fatal(code, out)
		}
		c.until(30*time.Second, "server 0 stops after the move", func() bool { return absent(flag) })
		if c.homesOf(1) != 1 || len(c.copiesOn(0)) != 1 {
			t.Fatal("home", c.homesOf(1), "copies", c.copiesOn(0))
		}
		c.must200(1, "ref_set", `{"repo":"ana/shop","ref":"refs/heads/next","expect":null,"to":"`+commit+`"}`)
		time.Sleep(leaseOfTest + time.Second)
		c.resume(0)
		c.until(30*time.Second, "server 0 drops its copy", func() bool { return len(c.copiesOn(0)) == 0 })
		c.until(30*time.Second, "server 0 is back", func() bool { return c.ready(0) })
		c.must200(0, "ref_set", `{"repo":"ana/shop","ref":"refs/heads/last","expect":null,"to":"`+commit+`"}`)
		var list struct {
			Servers []struct {
				Live  bool
				Homes int
			}
		}
		must(t, json.Unmarshal([]byte(c.must200(0, "server_list", `{}`)), &list))
		homes := 0
		for _, s := range list.Servers {
			homes += s.Homes
		}
		if len(list.Servers) != 2 || homes != 1 {
			t.Error("servers", list)
		}
		refs := taltest.Git(t, c.copiesOn(1)[0], "for-each-ref", "--format=%(refname)")
		if refs != "refs/heads/last\nrefs/heads/main\nrefs/heads/next\n" {
			t.Errorf("the refs of the new home: %q", refs)
		}
	})
}

// A run that was cut because the home was lost is not made a second time: it has
// read the client and may have moved refs.
func TestCutRunIsNotRepeated(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		withRepo(t, w)
		s := member(t, w.cfg, "a")
		execute(t, w.cfg, `UPDATE homes SET server_id = $1`, s.id[:])
		var repo format.RowID
		copy(repo[:], query[[]byte](t, w.cfg, `SELECT repo_id FROM homes`))
		runs := 0
		err := s.toHome(ctx, "git", repo, func() error {
			runs++
			// A newer home is there: only the cut stops a second run.
			execute(t, w.cfg, `UPDATE homes SET epoch = epoch + 1`)
			return fmt.Errorf("%w: %w", gitcopy.ErrCut, store.ErrNotHome)
		}, nil)
		if runs != 1 || !errors.Is(err, gitcopy.ErrCut) {
			t.Error("ran", runs, "times:", err)
		}
	})
}

// call is post without the time limit and the Fatal of the other helpers: for
// goroutines of their own on a loaded machine.
func (c *cluster) call(i int, op, body string) (int, map[string]any) {
	res, err := c.send("POST", c.nodes[i].url+"/v1/"+op, strings.NewReader(body))
	if err != nil {
		return 0, map[string]any{"error": err.Error()}
	}
	defer res.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return 0, map[string]any{"error": err.Error()}
	}
	return res.StatusCode, out
}

// servers.md, test 16: 28 callers create drafts without a pause while others land
// and push on branches of their own. No statement waits longer than 1 second for
// a lock (busyLockWait: 4 with the race detector), and no push is refused.
func TestBusyRepository(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c, root := shop(t, w)
		const creators, branches = 28, 4
		for i := range branches {
			if code, out := c.setRef(0, "l"+strconv.Itoa(i), "", root, ""); code != 200 {
				t.Fatal(out)
			}
		}
		// All callers are one account here: its limits of calls must not be what stops them.
		d, err := db.Open(ctx, w.cfg.DSN())
		must(t, err)
		defer d.Close()
		must(t, d.Tx(ctx, func(tx *sql.Tx) error {
			ana, err := access.Resolve(ctx, tx, access.Credential{Token: w.token}, "http")
			if err != nil {
				return err
			}
			for _, name := range []string{"calls_per_minute", "calls_at_once", "git_at_once"} {
				many := int64(1_000_000)
				if err := access.LimitSet(ctx, tx, ana, access.LimitSetInput{Principal: "ana", Name: name, Value: &many}); err != nil {
					return err
				}
			}
			return nil
		}))
		stop := make(chan struct{})
		var all sync.WaitGroup
		var drafts, lands, pushes atomic.Int64
		// loop runs f until stop or until it fails.
		loop := func(f func(n int) bool) {
			all.Go(func() {
				for n := 0; ; n++ {
					select {
					case <-stop:
						return
					default:
					}
					if !f(n) {
						return
					}
				}
			})
		}
		draft := func(parent, path string) (string, bool) {
			code, out := c.call(mrand.IntN(2), "changeset_create", `{"repo":"ana/shop","parent_id":"`+parent+
				`","message":"m","changes":[{"path":"`+path+`","text":"x\n"}]}`)
			if code != 200 {
				t.Error("changeset_create", code, out)
				return "", false
			}
			drafts.Add(1)
			return out["changeset_id"].(string), true
		}
		for i := range creators {
			loop(func(n int) bool {
				_, ok := draft(root, fmt.Sprintf("d%d-%d", i, n))
				return ok
			})
		}
		for i := range branches {
			head := root
			loop(func(n int) bool {
				id, ok := draft(head, fmt.Sprintf("l%d-%d", i, n))
				if !ok {
					return false
				}
				code, out := c.call(mrand.IntN(2), "land", `{"repo":"ana/shop","ref":"l`+strconv.Itoa(i)+`","source":"`+id+`"}`)
				if code != 200 {
					t.Error("land", code, out)
					return false
				}
				head = out["new"].(string)
				lands.Add(1)
				return true
			})
			dir := t.TempDir()
			taltest.Git(t, dir, "init", "--quiet", "-b", "p"+strconv.Itoa(i))
			url := c.gitURL(i%2, w.token, "ana/shop")
			loop(func(n int) bool {
				for _, args := range [][]string{{"commit", "--quiet", "--allow-empty", "-m", strconv.Itoa(n)},
					{"push", "--quiet", url, "HEAD"}} {
					if out, err := gitAs(t, "", dir, args...); err != nil {
						t.Error(args, err, out)
						return false
					}
				}
				pushes.Add(1)
				return true
			})
		}

		waited := 0
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
			var n int
			must(t, d.Read.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
				AND wait_event_type = 'Lock' AND clock_timestamp() - query_start > $1 * interval '1 second'`, busyLockWait.Seconds()).Scan(&n))
			waited = max(waited, n)
		}
		close(stop)
		all.Wait()
		t.Log(drafts.Load(), "drafts,", lands.Load(), "lands,", pushes.Load(), "pushes")
		if waited != 0 {
			t.Error(waited, "statements waited for a lock longer than", busyLockWait)
		}
		if lands.Load() < branches || pushes.Load() < branches {
			t.Error("too few lands or pushes")
		}
		for _, n := range c.nodes {
			if b, err := os.ReadFile(n.log.Name()); err != nil || strings.Contains(string(b), "copy is behind") {
				t.Error("a copy was behind at a push", err)
			}
		}
	})
}

// servers.md, test 15: backup, more pushes, restore, tal db restored, start on
// the old directories. No old copy is served, and no event number comes again.
func TestRestoreSeveralServers(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 2, "", "")
		c.start(0)
		c.must200(0, "repo_create", `{"repo":"ana/shop"}`)
		c.start(1)
		work := t.TempDir()
		taltest.Git(t, work, "init", "--quiet", "-b", "main")
		push := func(message string) string {
			t.Helper()
			taltest.Git(t, work, "commit", "--quiet", "--allow-empty", "-m", message)
			taltest.Git(t, work, "push", "--quiet", c.gitURL(1, w.token, "ana/shop"), "main")
			return strings.TrimSpace(taltest.Git(t, work, "rev-parse", "HEAD"))
		}
		kept := push("in the backup")

		cfg, err := Load(c.nodes[0].config)
		must(t, err)
		d, err := db.Open(ctx, w.cfg.DSN())
		must(t, err)
		defer d.Close()
		st, err := cfg.Store(d)
		must(t, err)
		backup, err := st.Backup(ctx, cfg.DSN(), t.TempDir())
		must(t, err)

		lost := push("after the backup")
		// The other server gets a copy too, of a later epoch.
		if code, out := c.place(0, 1); code != 200 {
			t.Fatal(out)
		}
		c.until(30*time.Second, "the home moves", func() bool { return c.homesOf(1) == 1 })
		push("after the move")
		c.until(30*time.Second, "both had a copy", func() bool { return len(c.copiesOn(1)) == 1 })
		events := c.count(`SELECT event_no FROM repos`)
		c.kill(0)
		c.kill(1)

		u, err := url.Parse(w.cfg.Database)
		must(t, err)
		name := "restored_" + strings.TrimPrefix(u.Path, "/")
		_, err = d.Write.ExecContext(ctx, "CREATE DATABASE "+name+" TEMPLATE template0")
		must(t, err)
		t.Cleanup(func() {
			if drop, err := db.Open(ctx, w.cfg.DSN()); err == nil {
				defer drop.Close()
				drop.Write.ExecContext(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
			}
		})
		u.Path = "/" + name
		bucket, err := cfg.Bucket()
		must(t, err)
		sum, err := store.Restore(ctx, u.String(), cfg.DataDir, bucket, backup, func(f store.Fault) { t.Error("fault", f) })
		must(t, err)
		if sum.Faults != 0 {
			t.Fatal(sum.Faults, "faults")
		}
		r, err := db.Open(ctx, u.String())
		must(t, err)
		must(t, store.New(r, cfg.DataDir).DBRestored(ctx))
		must(t, r.Close())
		for i, n := range c.nodes {
			b, err := os.ReadFile(n.config)
			must(t, err)
			must(t, os.WriteFile(n.config, []byte(strings.Replace(string(b), jsonText(t, w.cfg.Database), jsonText(t, u.String()), 1)), 0o600))
			c.start(i)
		}
		c.w.cfg.Database = u.String()

		c.until(30*time.Second, "a home", func() bool { return c.homesOf(0)+c.homesOf(1) == 1 })
		for i := range c.nodes {
			got, err := gitAs(t, "", work, "ls-remote", c.gitURL(i, w.token, "ana/shop"), "main")
			if err != nil {
				t.Error(got)
			}
			if !strings.HasPrefix(got, kept) {
				t.Error("server", i, "serves", got, "want", kept, "and never", lost)
			}
		}
		taltest.Git(t, work, "push", "--quiet", c.gitURL(0, w.token, "ana/shop"), "main")
		if now := c.count(`SELECT event_no FROM repos`); now <= events {
			t.Error("event number", now, "after", events, "before the restore")
		}
		for i := range c.nodes {
			for _, dir := range c.copiesOn(i) {
				if c.homesOf(i) == 1 {
					taltest.Git(t, dir, "fsck", "--full", "--strict")
				}
			}
		}
	})
}

func jsonText(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	must(t, err)
	return string(b)
}
