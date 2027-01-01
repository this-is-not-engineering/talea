package gitcopy

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

func (p *readers) reads(repo format.RowID) int {
	g := p.reader.c.copyOf(repo)
	g.at.Lock()
	defer g.at.Unlock()
	return len(g.reads)
}

// A fetch from a read copy ends before a removal hears that the copy is gone,
// and when the lease is not kept: also of a client that reads nothing.
func TestReadCopyFetchEnds(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		p := newReaders(t, e)
		var leased atomic.Bool
		leased.Store(true)
		p.reader.c.Leased = leased.Load
		repo, one := p.app()
		big := e.commit(repo, "big", map[string]string{"big": noise()}, one)
		e.set(repo, "refs/heads/main", one, big)
		p.round()
		p.refsAt("ana/app")
		clone := func() *http.Response {
			t.Helper()
			res := p.reader.slow("POST", "/ana/app.git/git-upload-pack", "version=2", fetchV2("want "+e.git(big, repo), "done"))
			if p.forwards.Load() != 0 || p.reads(repo) != 1 {
				t.Fatal("not from the read copy:", p.forwards.Load(), p.reads(repo))
			}
			return res
		}
		cut := func(why string, res *http.Response) {
			t.Helper()
			if b, err := io.ReadAll(res.Body); err == nil {
				t.Error(why, "the client got all of", len(b))
			}
			within(t, "the run ends", func() bool { return p.reads(repo) == 0 })
		}

		// The lease has ended, and nothing has run yet that hears of it.
		res := clone()
		leased.Store(false)
		cut("no lease:", res)
		if _, _, err := p.reader.c.ReadRun(bg, &GitRun{Caller: e.ana, Repo: repo, Service: "upload-pack", Stateless: true,
			Advertise: true, Out: io.Discard}); !errors.Is(err, ErrToHome) {
			t.Error("a read copy answers without a lease:", err)
		}
		leased.Store(true)

		res = clone()
		p.reader.c.StopPushes()
		within(t, "the run ends without its client", func() bool { return p.reads(repo) == 0 })
		cut("not renewed in time:", res)

		// What the switch of a removal does to the rows.
		res = clone()
		e.exec(`UPDATE repos SET removal_no = removal_no + 1`)
		e.exec(`UPDATE copies SET ready = -1`)
		p.until("the old copy stays", func() { e.must(p.reader.c.SweepReadCopies(bg)) }, func() bool {
			return e.count(`SELECT count(*) FROM copies WHERE ready >= 0`) == 1
		})
		if n := p.reads(repo); n != 0 {
			t.Error("the removal goes on while", n, "runs send")
		}
		cut("after a removal:", res)
	})
}

// A home that loses its role while a follow waits does not answer with the
// numbers of the new home and its own old refs.
func TestFollowHomeLostWhileWaiting(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		p := newReaders(t, e)
		repo, _ := p.app()
		// One before, so that the copy is current and the next one waits only for the
		// refs.
		var out bytes.Buffer
		e.must(e.c.AnswerFollow(bg, repo, nil, &out))
		out.Reset()
		g := e.c.copyOf(repo)
		g.mu.Lock()
		done := make(chan error, 1)
		go func() { done <- e.c.AnswerFollow(bg, repo, nil, &out) }()
		within(t, "the follow waits for the copy", func() bool {
			g.at.Lock()
			defer g.at.Unlock()
			return len(g.live) == 2
		})
		e.elsewhere(repo)
		g.mu.Unlock()
		if err := <-done; !errors.Is(err, store.ErrNotHome) || out.Len() != 0 {
			t.Error("answered:", err, out.Len())
		}
	})
}

// A follow that fails leaves no file behind.
func TestFollowCutLeavesNothing(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		p := newReaders(t, e)
		repo, one := p.app()
		p.round()
		p.reader.c.FollowWith(func(ctx context.Context, repo format.RowID, have []byte) (io.ReadCloser, error) {
			var all bytes.Buffer
			if err := e.c.AnswerFollow(ctx, repo, have, &all); err != nil {
				return nil, err
			}
			return io.NopCloser(bytes.NewReader(all.Bytes()[:all.Len()-1000])), nil
		})
		e.set(repo, "refs/heads/main", one, e.commit(repo, "more", map[string]string{"g": strings.Repeat(noise()[:1<<16], 2)}, one))
		p.refsAt("ana/app")
		left, err := filepath.Glob(filepath.Join(p.dir(repo), "objects", "pack", "tmp_*"))
		e.must(err)
		if len(left) != 0 || !absent(filepath.Join(p.reader.c.readPath(repo), "incoming")) || p.forwards.Load() == 0 {
			t.Error("left:", left, "forwards", p.forwards.Load())
		}
	})
}

// A repack deletes the packs that were there when it began. A follow beside it
// that gets the content of one of them again must not depend on that file.
func TestFollowBesideRepack(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		p := newReaders(t, e)
		repo, one := p.app()
		p.round()
		packs := func() []string {
			got, err := filepath.Glob(filepath.Join(p.dir(repo), "objects", "pack", "pack-*"))
			e.must(err)
			return got
		}
		before := map[string]bool{}
		for _, f := range packs() {
			before[f] = true
		}
		feat := e.commit(repo, "feat", map[string]string{"f": "feat\n"}, one)
		e.set(repo, "refs/heads/feat", format.ID{}, feat)
		p.refsAt("ana/app")
		var old []string // what the repack has listed, and no ref reaches then
		for _, f := range packs() {
			if !before[f] {
				old = append(old, f)
			}
		}
		e.set(repo, "refs/heads/feat", feat, format.ID{})
		p.refsAt("ana/app")
		e.set(repo, "refs/heads/feat", format.ID{}, feat)
		p.refsAt("ana/app")
		if len(old) == 0 || p.forwards.Load() != 0 {
			t.Fatal("no pack of the follow", old, p.forwards.Load())
		}
		for _, f := range old {
			e.must(os.Remove(f))
		}
		trimmed(t, p.dir(repo), "rev-list", "--objects", "--all")
	})
}

// A removal leaves no base with the text at a read copy, and a copy that
// borrows from a replaced base is made anew.
func TestReadCopyBase(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "leaked-0123456789-abcdefgh"
		p := newReaders(t, e)
		repo, one := p.app()
		e.set(repo, "refs/heads/main", one, e.commit(repo, "secret", map[string]string{"s.env": "S=" + secret}, one))
		fork, err := e.s.RepoFork(bg, e.ana, e.server, store.RepoForkInput{Repo: "ana/app", To: "ana/fork"})
		e.must(err)
		e.forkJobs("base", "git_copy")
		e.copyDir(repo)
		p.want(fork.ID, 1)
		p.round()
		bases := func() []string {
			got, err := filepath.Glob(filepath.Join(p.reader.data, "git", "base", "*", "r.git"))
			e.must(err)
			return got
		}
		if got := bases(); len(got) != 1 || !strings.Contains(allObjects(t, got[0]), secret) {
			t.Fatal("the read copies borrow nothing with the text:", got)
		}
		id := e.block(secret)
		e.startRemoval(id)
		e.removalJobs()
		p.until("the old copies stay", func() { e.must(p.reader.c.SweepReadCopies(bg)) }, func() bool {
			n, err := e.s.StaleReadCopies(bg, id)
			e.must(err)
			return n == 0
		})
		for _, dir := range bases() {
			if strings.Contains(allObjects(t, dir), secret) {
				t.Fatal("the removal goes on, and the base with the text is there")
			}
		}
		e.exec(`UPDATE jobs SET run_after=0 WHERE kind='removal_run'`)
		e.removalJobs()
		e.removalDone(id)
		p.round()
		old := bases()
		if len(old) != 1 {
			t.Fatal("no new base:", old)
		}

		// As for a repository that left the pool: the base goes, and its number stays.
		e.exec(`UPDATE snapshots SET snapshot_id = $1 WHERE kind = 'base'`, (&format.RowID{5})[:])
		p.round()
		if !absent(old[0]) {
			t.Error("the replaced base stays")
		}
		trimmed(t, t.TempDir(), "clone", "--quiet", p.reader.url("ana/fork"), "now")
	})
}

// The checks of a follow, of a ready copy and of a drop.
func TestReadCopyGuards(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		p := newReaders(t, e)
		repo, tip := p.app()
		p.round()
		bring := func(f FollowFunc) error {
			p.reader.c.FollowWith(f)
			defer p.reader.c.FollowWith(p.follow)
			return p.reader.c.bring(bg, repo, p.reader.c.readPath(repo), nil)
		}

		// A ref that is no branch and no tag.
		head := followHead{Refs: map[string]format.GitID{"refs/changes/x": {1}}}
		b, err := json.Marshal(head)
		e.must(err)
		err = bring(func(context.Context, format.RowID, []byte) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...))), nil
		})
		if !errors.Is(err, db.ErrUnavailable) || !strings.Contains(err.Error(), "the home sends the ref") {
			t.Error("a foreign ref:", err)
		}

		// The number rose between the check of the copy and the answer.
		e.exec(`UPDATE repos SET removal_no = removal_no + 1`)
		if err := bring(p.follow); err == nil || !strings.Contains(err.Error(), "a removal took") {
			t.Error("a follow across a removal:", err)
		}

		// Not ready with an old number, nor over the mark of a removal.
		no, err := e.s.RemovalNo(bg, repo)
		e.must(err)
		ready := func(no int64) bool {
			ok, err := e.s.ReadCopyReady(bg, repo, p.reader.server, no)
			e.must(err)
			return ok
		}
		if ready(no - 1) {
			t.Error("ready with an old number")
		}
		e.exec(`UPDATE copies SET ready = -1`)
		if ready(no) || e.count(`SELECT ready FROM copies`) != -1 {
			t.Error("ready over the mark")
		}
		e.exec(`UPDATE copies SET ready = 1`)
		e.exec(`UPDATE repos SET removal_no = removal_no - 1`)

		// The home sends nothing while a removal runs.
		var out bytes.Buffer
		e.exec(`UPDATE repos SET mode = 'removing'`)
		if err := e.c.AnswerFollow(bg, repo, nil, &out); !errors.Is(err, db.ErrUnavailable) || out.Len() != 0 {
			t.Error("a follow of a repository that is removing:", err, out.Len(), tip)
		}
		e.exec(`UPDATE repos SET mode = 'normal'`)

		// A surplus copy goes after the fetches that run.
		wait := bringWait
		bringWait = 100 * time.Millisecond
		defer func() { bringWait = wait }()
		done := p.reader.c.Reading(repo)
		p.want(repo, 0)
		e.must(p.reader.c.SweepReadCopies(bg))
		if !p.there(repo) {
			t.Error("dropped under a fetch")
		}
		done()
		// A pack of the copy goes with it: it may hold what a removal took.
		packs := &p.reader.c.packs
		packs.entries = map[[32]byte]*packEntry{{}: {repo: repo, stop: func() {}}}
		e.must(p.reader.c.SweepReadCopies(bg))
		if p.there(repo) {
			t.Error("the surplus copy stays")
		}
		if len(packs.entries) != 0 {
			t.Error("a pack of the dropped copy stays")
		}
	})
}

// A round may hold the read copy as a new home wants it: the home waits and
// renames it. One that stays held, as by a repack, is built anew.
func TestNewHomeWaitsForItsReadCopy(t *testing.T) {
	// Read before eachServed raises it: the limit of servers.md, "Serving a read".
	if copyWait != 2*time.Second {
		t.Error("the wait for a copy:", copyWait)
	}
	eachServed(t, func(t *testing.T, e *served) {
		p := newReaders(t, e)
		repo, _ := p.app()
		p.round()
		e.must(os.WriteFile(filepath.Join(p.dir(repo), "adopted"), nil, 0o600))
		move := func() {
			e.exec(`UPDATE homes SET server_id = $1, epoch = epoch + 1`, p.reader.server[:])
		}
		g := p.reader.c.copyOf(repo)

		wait := copyWait
		defer func() { copyWait = wait }()
		copyWait = 100 * time.Millisecond
		p.until("the locks are busy", func() {}, g.read.repack.TryLock)
		move()
		got, err := p.reader.c.Open(bg, repo)
		g.read.repack.Unlock()
		e.must(err)
		if _, err := os.Stat(filepath.Join(got, "adopted")); err == nil || !p.there(repo) {
			t.Error("a held read copy was taken:", err)
		}

		// Released while the home waits.
		copyWait = time.Minute
		var unlock func()
		p.until("the locks are busy", func() {}, func() (ok bool) { unlock, ok = g.read.tryRead(); return ok })
		time.AfterFunc(200*time.Millisecond, unlock)
		move()
		move() // no copy of the epoch before it
		got, err = p.reader.c.Open(bg, repo)
		e.must(err)
		if _, err := os.Stat(filepath.Join(got, "adopted")); err != nil || p.there(repo) {
			t.Error("the read copy was not renamed:", err)
		}
	})
}
