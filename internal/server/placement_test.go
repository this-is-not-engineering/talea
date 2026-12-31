package server

import (
	"encoding/json"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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
			return fmt.Errorf("%w: %w", gitcopy.ErrCut, store.ErrNotHome)
		}, nil)
		if runs != 1 || !errors.Is(err, gitcopy.ErrCut) {
			t.Error("ran", runs, "times:", err)
		}
	})
}
