package gitcopy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// age gives the files among the packs a time two days ago, if they are older
// than older: what they hold may then be pruned.
func age(t *testing.T, dir string, older time.Duration) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "objects", "pack", "pack-*"))
	if err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-48 * time.Hour)
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil || time.Since(info.ModTime()) < older {
			continue
		}
		if err := os.Chtimes(f, then, then); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

// repack runs the job of a repository once.
func (e *served) repack(repo format.RowID) error {
	if err := e.s.RepackDue(bg, repo); err != nil {
		return err
	}
	j, err := e.s.TakeJob(bg, "repack")
	if err != nil || j == nil {
		return fmt.Errorf("no repack job: %w", err)
	}
	return e.s.RunJob(bg, j, e.c.Repack)
}

// full makes the next repack the one that prunes.
func full(t *testing.T, dir string) {
	t.Helper()
	if err := os.Remove(filepath.Join(filepath.Dir(dir), lastFull)); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func has(t *testing.T, dir, id string) bool {
	t.Helper()
	_, err := stock(t, dir, "cat-file", "-e", id)
	return err == nil
}

// stays says that the result does not come for a while.
func stays(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatal("the repack did not wait:", err)
	case <-time.After(500 * time.Millisecond):
	}
}

func ended(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the repack did not end")
	}
}

func TestRepackPrunes(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		_, _, tip := e.history(repo)
		draft := e.commit(repo, "draft", map[string]string{"d.txt": "draft\n"}, tip)
		dir := e.copyDir(repo)
		id := e.git(draft, repo)

		// The objects are new: no lock.
		release, err := e.c.Bring(bg, repo, false, draft)
		e.must(err)
		if release != nil || !has(t, dir, id) {
			t.Fatal("first Bring:", release != nil)
		}
		age(t, dir, 0)
		e.must(e.repack(repo))
		if has(t, dir, id) {
			t.Fatal("the repack kept an old object that no ref reaches")
		}
		if maps, _ := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.bitmap")); len(maps) == 0 {
			t.Error("no bitmap")
		}
		fsck(t, dir)
		// The rows give it again.
		e.set(repo, "refs/heads/again", format.ID{}, draft)
		e.same(dir, "ana/app", []string{"refs/heads/again", "refs/heads/main", "refs/heads/side", "refs/tags/light"})
		e.rows()
	})
}

func TestRepackAndWriters(t *testing.T) {
	old := bringWait
	t.Cleanup(func() { bringWait = old })
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		_, _, tip := e.history(repo)
		draft := e.commit(repo, "draft", map[string]string{"d.txt": "draft\n"}, tip)
		dir := e.copyDir(repo)
		e.bring(repo, draft)
		age(t, dir, 0)

		// A writer that finds the objects in the copy holds the repack back until
		// its ref is set.
		bringWait = 10 * time.Second
		release, err := e.c.Bring(bg, repo, false, draft)
		e.must(err)
		if release == nil {
			t.Fatal("no lock for objects that the copy has and no ref reaches")
		}
		// A second one waits, and gives up.
		bringWait = 100 * time.Millisecond
		if _, err := e.c.Bring(bg, repo, false, draft); !errors.Is(err, db.ErrUnavailable) {
			t.Error("Bring beside a holder:", err)
		}
		if again, err := e.c.Bring(bg, repo, true, draft); err != nil || again != nil {
			t.Error("Bring of the holder:", err)
		}
		done := make(chan error, 1)
		go func() { done <- e.repack(repo) }()
		stays(t, done)
		e.must(e.c.Sync(bg, repo, e.refs(repo, nil, move("refs/heads/new", format.ID{}, draft))))
		release()
		ended(t, done)
		if !has(t, dir, e.git(draft, repo)) {
			t.Fatal("the draft is pruned")
		}
		fsck(t, dir)

		// A repair takes the lock by itself: the rows have a ref that the copy
		// lacks, and its objects are there without one.
		other := e.commit(repo, "other", map[string]string{"o.txt": "o\n"}, tip)
		e.bring(repo, other)
		lock, err := e.c.Maintenance(bg, repo)
		e.must(err)
		e.refs(repo, nil, move("refs/heads/other", format.ID{}, other))
		repaired := make(chan error, 1)
		go func() {
			repaired <- e.c.with(bg, repo, func(ctx context.Context, g *gitCopy) error {
				d, epoch := g.opened()
				_, err := e.c.repair(ctx, d, epoch, repo)
				return err
			})
		}()
		stays(t, repaired)
		lock()
		ended(t, repaired)

		// A run that reads the copy holds back the repack that prunes.
		read := e.c.Reading(repo)
		full(t, dir)
		go func() { done <- e.repack(repo) }()
		stays(t, done)
		later := e.c.Reading(repo) // a new run does not wait, and is not waited for
		defer later()
		read()
		ended(t, done)
		e.rows()
	})
}

func TestRepackManyPacks(t *testing.T) {
	old := maxPacks
	maxPacks = 3
	t.Cleanup(func() { maxPacks = old })
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		var tip format.ID
		for i := range 6 {
			next := e.commit(repo, "c", map[string]string{"a.txt": fmt.Sprintln(i)}, parentsOf(tip)...)
			e.set(repo, "refs/heads/main", tip, next)
			tip = next
		}
		dir := e.copyDir(repo)
		// A copy that was filled lately has had its full repack.
		e.must(os.WriteFile(filepath.Join(filepath.Dir(dir), lastFull), nil, 0o600))
		before, err := packsOf(dir)
		e.must(err)
		// The last move made the job due.
		j, err := e.s.TakeJob(bg, "repack")
		e.must(err)
		if j == nil || len(before) <= maxPacks {
			t.Fatal("packs:", len(before), "job:", j)
		}
		e.must(e.s.RunJob(bg, j, e.c.Repack))
		after, err := packsOf(dir)
		e.must(err)
		if len(after) >= len(before) {
			t.Error("packs before and after:", len(before), len(after))
		}
		fsck(t, dir)
		// It comes again in a week, not now.
		if j, err := e.s.TakeJob(bg, "repack"); err != nil || j != nil {
			t.Error("the job after its run:", j, err)
		}
		e.same(dir, "ana/app", []string{"refs/heads/main"})
	})
}

func parentsOf(id format.ID) []format.ID {
	if id == (format.ID{}) {
		return nil
	}
	return []format.ID{id}
}

// Clones, moves as land makes them, and branches that come and go, beside repacks that prune all
// that is older than a few seconds.
func TestRepackBesideClonesAndLands(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		_, _, tip := e.history(repo)
		var drafts []format.ID
		for i := range 4 {
			drafts = append(drafts, e.commit(repo, "d", map[string]string{fmt.Sprintf("d%d.txt", i): "d\n"}, tip))
		}
		dir := e.copyDir(repo)
		var stop atomic.Bool
		var all sync.WaitGroup
		var clones, lands, repacks atomic.Int32
		run := func(n *atomic.Int32, f func(i int) error) {
			all.Go(func() {
				for i := 0; !stop.Load() && !t.Failed(); i++ {
					if err := f(i); err != nil {
						t.Error(err)
						return
					}
					n.Add(1)
				}
			})
		}
		run(&clones, func(int) error {
			to := filepath.Join(t.TempDir(), "clone")
			if out, err := stock(t, ".", "clone", "-q", "--mirror", e.url("ana/app"), to); err != nil {
				return fmt.Errorf("clone: %w: %s", err, out)
			}
			if out, err := stock(t, to, "fsck", "--full"); err != nil {
				return fmt.Errorf("fsck of a clone: %w: %s", err, out)
			}
			return os.RemoveAll(to)
		})
		// A branch that goes and comes back to the same commits: its objects are
		// in the copy, and at times no ref reaches them.
		var moves atomic.Int32
		var locks atomic.Int32
		move1 := func(m store.Move, just ...format.ID) error {
			epoch, err := e.s.Epoch(bg, repo, e.server)
			if err != nil {
				return err
			}
			out, err := e.s.MoveRefs(bg, store.MoveCall{Repo: repo, Caller: e.ana, Epoch: epoch, Via: "http", Atomic: true,
				JustStored: just, Moves: []store.Move{m}})
			if err != nil {
				return err
			}
			return e.c.Sync(bg, repo, out[0].EventNo)
		}
		run(&moves, func(i int) error {
			d := drafts[i%len(drafts)]
			release, err := e.c.Bring(bg, repo, false, d)
			if err != nil {
				return err
			}
			if release != nil {
				locks.Add(1)
			}
			err = move1(move("refs/heads/feat", format.ID{}, d), d)
			if release != nil {
				release()
			}
			if err != nil {
				return err
			}
			time.Sleep(100 * time.Millisecond)
			return move1(move("refs/heads/feat", d, format.ID{}))
		})
		// What land does: a new changeset on the tip, Bring, the move, the copy.
		head := tip
		run(&lands, func(i int) error {
			c := e.commit(repo, "land", map[string]string{fmt.Sprintf("l%d.txt", i): "l\n"}, head)
			release, err := e.c.Bring(bg, repo, false, c)
			if err != nil {
				return err
			}
			if release != nil {
				defer release()
			}
			err = move1(move("refs/heads/main", head, c), c)
			head = c
			return err
		})
		run(&repacks, func(int) error {
			time.Sleep(200 * time.Millisecond)
			age(t, dir, 5*time.Second)
			if err := os.Remove(filepath.Join(filepath.Dir(dir), lastFull)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return e.repack(repo)
		})

		// Long enough for objects to grow old and for several of each.
		until := time.Now().Add(40 * time.Second)
		time.Sleep(12 * time.Second)
		for (clones.Load() < 3 || lands.Load() < 3 || repacks.Load() < 3) && time.Now().Before(until) && !t.Failed() {
			time.Sleep(200 * time.Millisecond)
		}
		stop.Store(true)
		all.Wait()
		t.Logf("%d clones, %d lands, %d turns of a branch, %d of them with the lock, %d repacks", clones.Load(), lands.Load(), moves.Load(), locks.Load(), repacks.Load())
		if clones.Load() == 0 || lands.Load() == 0 || repacks.Load() == 0 {
			t.Fatal("not all of them ran")
		}
		e.must(e.c.Sync(bg, repo, 1<<62))
		fsck(t, dir)
		e.same(dir, "ana/app", []string{"refs/heads/main", "refs/heads/side", "refs/tags/light"})
		e.rows()
	})
}
