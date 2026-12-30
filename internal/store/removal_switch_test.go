package store

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// toSwitch runs the removal up to the switch, with f at its fault points.
func toSwitch(t *testing.T, s *Store, id format.RowID, f func(point string)) {
	t.Helper()
	must(t, s.RemovalScan(ctx, id, nil))
	startNow(t, s, id)
	must(t, s.RemovalRewrite(ctx, id))
	fault.Hook = f
	t.Cleanup(func() { fault.Hook = nil })
}

func phaseOf(t *testing.T, s *Store, id format.RowID) string {
	t.Helper()
	return one[string](t, s, `SELECT phase FROM removals WHERE removal_id=$1`, id[:])
}

// Writers that bring something harmless between the search and the lock do not
// hold the switch away: the little that came is searched under the lock. A text
// that comes there is still taken, and so is a repository that is too much to
// search.
func TestRemovalSwitchUnderWriters(t *testing.T) {
	for name, c := range map[string]struct {
		files  func(try int) map[string]string
		rounds int
	}{
		"harmless each time": {func(try int) map[string]string { return map[string]string{"h": fmt.Sprint(try)} }, 1},
		"a text once": {func(try int) map[string]string {
			if try > 0 {
				return nil
			}
			return map[string]string{"h": "again " + shortSecret}
		}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, s *Store) {
				repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
				tries := 0
				toSwitch(t, s, id, func(point string) {
					if point != "removal.switch_searched" {
						return
					}
					if files := c.files(tries); files != nil {
						commit(t, s, repo, fmt.Sprint("late ", tries), files)
					}
					tries++
				})
				must(t, s.RemovalSwitch(ctx, id, nil))
				if phase := phaseOf(t, s, id); phase != "open" || tries != c.rounds {
					t.Error("phase", phase, "after rounds:", tries)
				}
				pool := poolID(t, s, repo)
				for _, row := range []string{`changesets`, `changeset_files`} {
					if n := one[int](t, s, `SELECT count(*) FROM `+row+` WHERE pool_id=$1`, pool[:]); n == 0 {
						t.Fatal("no", row)
					}
				}
				if n := stillThere(t, s, id); n != 0 {
					t.Error(n, "files still have a text")
				}
			})
		})
	}
}

// A download that stalls under the lock does not keep the writers waiting.
func TestBucketSwitchStalledUnderLock(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		const late = "harmless late text"
		pool := poolID(t, s, repo)
		came := false
		var waited time.Duration
		var writer sync.WaitGroup
		toSwitch(t, s, id, func(point string) {
			if point != "removal.switch_searched" || came {
				return
			}
			came = true
			commit(t, s, repo, "late", map[string]string{"h": late})
			hash, _ := format.HashContent([]byte(late))
			fake.Fail(taltest.S3Fault{Method: "GET", Key: hash.String(), Times: 1, Delay: 4 * heldSearch})
			// Another writer comes while the lock is held for that download.
			writer.Go(func() {
				for fake.Requests("GET", hash.String()) == 0 {
					time.Sleep(10 * time.Millisecond)
				}
				start := time.Now()
				exec(t, s, `UPDATE pools SET pool_id=pool_id WHERE pool_id=$1`, pool[:])
				waited = time.Since(start)
			})
		})
		// The next try waits for the same download, and then ends.
		must(t, s.RemovalSwitch(ctx, id, nil))
		writer.Wait()
		if phase := phaseOf(t, s, id); phase != "open" {
			t.Error("phase", phase)
		}
		if waited < heldSearch/2 || waited > heldSearch*3/2 {
			t.Errorf("a writer waited %v", waited)
		}
	})
}

// A writer that pushes a text to a fork which the scan opened, again and again,
// has that fork closed: the removal ends.
func TestRemovalWriterToOpenFork(t *testing.T) {
	for _, path := range []string{"a literal", "an erased path"} {
		t.Run(path, func(t *testing.T) {
			eachStore(t, func(t *testing.T, s *Store) {
				owner(t, s)
				serverAdminAccount(t, s, ana)
				app, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/app"})
				must(t, err)
				clean := commit(t, s, app.ID, "clean", map[string]string{"f": "1"})
				move(t, s, app.ID, main_, clean)
				fork := forkOf(t, s, app.ID, "copy")
				move(t, s, app.ID, main_, commit(t, s, app.ID, "one", map[string]string{"s.env": "S=" + shortSecret}, clean))
				in := theText
				in.Repo = "ana/app"
				if path == "an erased path" {
					in = RemovalCreateInput{Repo: "ana/app", Files: []RemovalFile{{Path: "s.env"}}}
				}
				made, err := s.RemovalCreate(ctx, ana, in)
				must(t, err)
				id := made.RemovalID
				must(t, s.RemovalScan(ctx, id, func(open []format.RowID, _ []format.GitID) error {
					for _, repo := range open {
						must(t, s.RemovalOpenClean(ctx, id, repo))
					}
					return nil
				}))
				startNow(t, s, id)
				must(t, s.RemovalRewrite(ctx, id))

				open := func() bool {
					return one[string](t, s, `SELECT state FROM removal_repos WHERE removal_id=$1 AND repo_id=$2`, id[:], fork[:]) == "open"
				}
				if !open() {
					t.Fatal("the scan did not open the fork")
				}
				pushed := 0
				fault.Hook = func(point string) {
					if point != "removal.switch_round" || !open() {
						return
					}
					pushed++
					name := "p"
					if path == "an erased path" {
						name = "s.env"
					}
					// On a parent that no removal rewrites, so the phase hold takes it.
					c := commit(t, s, fork, fmt.Sprint("push ", pushed), map[string]string{name: fmt.Sprint(pushed, " ", shortSecret)}, clean)
					move(t, s, fork, fmt.Sprint("refs/heads/push", pushed), c)
				}
				defer func() { fault.Hook = nil }()
				// The job comes back after it built the copy of the fork.
				for try := 0; phaseOf(t, s, id) != "open"; try++ {
					if try == 3 {
						t.Fatal("the removal does not end, pushes:", pushed)
					}
					must(t, s.RemovalHold(ctx, id))
					must(t, s.RemovalSwitch(ctx, id, nil))
				}
				if pushed == 0 || pushed > 3 {
					t.Error("pushes:", pushed)
				}
				if n := stillThere(t, s, id); n != 0 {
					t.Error(n, "files still have a text")
				}
				noFaults(t, s)
				tail, err := s.ReadTail(ctx, app.ID, poolID(t, s, app.ID), clean)
				must(t, err)
				if !strings.Contains(string(tail), "clean") {
					t.Error("the first commit:", string(tail))
				}
			})
		})
	}
}

// Writers that bring what the switch must take, again and again, are refused in
// the phase hold, also when they only upload: the removal ends. Writers to other
// repositories go on.
func TestRemovalWritersInHold(t *testing.T) {
	for name, c := range map[string]struct {
		in    RemovalCreateInput
		path  string // empty: only an upload
		other string // a write that the removal has no part in
	}{
		"a literal in a file":  {theText, "h", "harmless"},
		"a literal in upload":  {theText, "", "harmless"},
		"an erased path again": {RemovalCreateInput{Files: []RemovalFile{{Path: "s.env"}}}, "s.env", shortSecret},
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, s *Store) {
				repo, id, _ := removalOf(t, s, map[string]string{"s.env": "S=" + shortSecret}, c.in)
				parent := commit(t, s, repo, "not affected", map[string]string{"o": "o"})
				outside, _ := newRepo(t, s, "other")
				write := func(to format.RowID, path, data string, parents ...format.ID) error {
					if path == "" {
						u, err := s.Upload(ctx, to, ana.Principal, strings.NewReader(data), int64(len(data)))
						if err == nil {
							u.Cleanup()
						}
						return err
					}
					blob, err := content(s, to, data)
					if err != nil {
						return err
					}
					out, err := s.StoreChangeset(ctx, NewChangeset{Repo: to, Caller: ana, Via: "mcp", Parents: parents,
						Tail: tail(t, "late "+data[:1]), Contents: []*Content{blob},
						Changes: []format.Change{{Path: []byte(path), Mode: format.ModeFile, Blob: blob.ID}}})
					if err == nil {
						out.Cleanup()
					}
					return err
				}
				accepted, refused := 0, 0
				toSwitch(t, s, id, func(point string) {
					if point != "removal.switch_round" {
						return
					}
					data := fmt.Sprint(accepted, " ", shortSecret)
					switch err := write(repo, c.path, data, parent); {
					case err == nil:
						accepted++
					case errors.Is(err, db.ErrUnavailable):
						refused++
						var removed *RemovedError
						if phaseOf(t, s, id) != "hold" || errors.As(err, &removed) || strings.Contains(err.Error(), shortSecret) {
							t.Error("the refusal:", err)
						}
					default:
						t.Fatal(err)
					}
					if phaseOf(t, s, id) == "hold" {
						must(t, write(repo, "fine", "harmless in hold", parent))
						must(t, write(outside, "h", c.other))
					}
				})
				must(t, s.RemovalSwitch(ctx, id, nil))
				if phase := phaseOf(t, s, id); phase != "open" || accepted != maxRounds || refused != 1 {
					t.Error("phase", phase, "accepted", accepted, "refused", refused)
				}
				if n := stillThere(t, s, id); n != 0 {
					t.Error(n, "files still have a text")
				}
			})
		})
	}
}

// A read from a bucket takes long. The scan and the switch read many contents at
// once, and what comes during a pass of the switch is read before the lock.
func TestBucketRemovalReadsAtOnce(t *testing.T) {
	const many, delay = 80, 300 * time.Millisecond // 24 s for one reader
	files := func(kind string) map[string]string {
		out := map[string]string{}
		for i := range many {
			out[fmt.Sprint(kind, i)] = fmt.Sprint(kind, " ", i)
		}
		return out
	}
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo, id, _ := removalOf(t, s, files("a"), theText)
		fake.Fail(taltest.S3Fault{Method: "GET", Times: -1, Delay: delay})
		within := func(what string, limit time.Duration, f func()) {
			t.Helper()
			start := time.Now()
			f()
			if took := time.Since(start); took > limit {
				t.Error(what, "took", took)
			}
		}
		within("the scan", 15*time.Second, func() { must(t, s.RemovalScan(ctx, id, nil)) })
		if n := fake.Requests("GET", "contents/"); n < many {
			t.Fatal("the scan read from the bucket", n, "times")
		}
		startNow(t, s, id)
		must(t, s.RemovalRewrite(ctx, id))

		first, second := input(t, s, repo, "first", files("b")), input(t, s, repo, "second", files("c"))
		rounds := 0
		var writer sync.WaitGroup
		defer func() { fault.Hook = nil }()
		fault.Hook = func(point string) {
			if point != "removal.switch_round" {
				return
			}
			if rounds++; rounds > 1 {
				return
			}
			store(t, s, first)
			seen := fake.Requests("GET", "")
			writer.Go(func() {
				for fake.Requests("GET", "") == seen {
					time.Sleep(10 * time.Millisecond)
				}
				store(t, s, second)
			})
		}
		within("the switch", 20*time.Second, func() { must(t, s.RemovalSwitch(ctx, id, nil)) })
		writer.Wait()
		if phase := phaseOf(t, s, id); phase != "open" || rounds != 1 {
			t.Error("phase", phase, "after rounds:", rounds)
		}
	})
}
