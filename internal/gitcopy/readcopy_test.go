package gitcopy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// readers is a home and a second server that may keep read copies of its
// repositories. A follow goes through a pipe, not over the network.
type readers struct {
	t            *testing.T
	home, reader *served
	follows      atomic.Int64                  // follows that the reader asked for
	forwards     atomic.Int64                  // runs that the reader left to the home
	gate         atomic.Pointer[chan struct{}] // if set, a follow waits for it
}

func newReaders(t *testing.T, e *served) *readers {
	t.Helper()
	other, _ := pair(t, e)
	p := &readers{t: t, home: e, reader: other}
	e.serverRow(e.server, "a", time.Hour)
	e.serverRow(other.server, "b", time.Hour)
	p.join()
	return p
}

// join gives the reader what a server with internal ports has, before its first
// request.
func (p *readers) join() {
	p.reader.c.FollowWith(p.follow)
	p.reader.c.RouteTo(p)
	p.reader.web.Close() // a new one: its requests see the two calls above
	mux := http.NewServeMux()
	p.reader.c.Register(mux)
	p.reader.web = httptest.NewServer(mux)
	p.t.Cleanup(p.reader.web.Close)
}

func (p *readers) follow(ctx context.Context, repo format.RowID, have []byte) (io.ReadCloser, error) {
	p.follows.Add(1)
	if gate := p.gate.Load(); gate != nil {
		select {
		case <-*gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	r, w := io.Pipe()
	go func() { w.CloseWithError(p.home.c.AnswerFollow(ctx, repo, have, w)) }()
	return r, nil
}

// Run is what a server does with a run (server.gitForward).
func (p *readers) Run(ctx context.Context, r GitRun) (int, []byte, error) {
	exit, stderr, err := p.reader.c.ReadRun(ctx, &r)
	if !errors.Is(err, ErrToHome) {
		return exit, stderr, err
	}
	p.forwards.Add(1)
	return p.home.c.Local().Run(ctx, r)
}

func (e *served) serverRow(id format.RowID, name string, left time.Duration) {
	e.t.Helper()
	e.exec(`INSERT INTO servers (server_id, name, addr, cert_sha256, release, disk_free, started_at, lease_until)
		VALUES ($1,$2,'',$3,$4,0,0,$5)`, id[:], name, make([]byte, 32), db.Release, time.Now().Add(left).UnixMicro())
}

func (e *served) count(stmt string, args ...any) (n int) {
	e.t.Helper()
	e.must(e.d.Read.QueryRowContext(bg, stmt, args...).Scan(&n))
	return n
}

// app is ana/app with one commit on main and one read copy wanted.
func (p *readers) app() (repo format.RowID, tip format.ID) {
	p.t.Helper()
	repo = p.home.repo("ana/app")
	tip = p.home.commit(repo, "one", map[string]string{"f": "1\n"})
	p.home.set(repo, "refs/heads/main", format.ID{}, tip)
	p.want(repo, 1)
	return repo, tip
}

func (p *readers) want(repo format.RowID, n int) {
	p.home.exec(`UPDATE homes SET read_copies = $1 WHERE repo_id = $2`, n, repo[:])
}

// round is one round of the read copies at both servers.
func (p *readers) round() {
	p.t.Helper()
	p.home.must(p.reader.c.SweepReadCopies(bg))
	p.home.must(p.reader.c.GetReadCopies(bg, true))
}

// dir is the git directory of the read copy.
func (p *readers) dir(repo format.RowID) string {
	return filepath.Join(p.reader.c.readPath(repo), "r.git")
}

func (p *readers) there(repo format.RowID) bool {
	_, err := os.Stat(p.dir(repo))
	return err == nil
}

// refsAt asks the reader for the refs.
func (p *readers) refsAt(name string) string {
	p.t.Helper()
	return trimmed(p.t, p.t.TempDir(), "ls-remote", p.reader.url(name))
}

// until calls step until done says so.
func (p *readers) until(what string, step func(), done func() bool) {
	p.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !done(); step() {
		if time.Now().After(deadline) {
			p.t.Fatal(what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// mark leaves a ref in the read copy that the home does not have: a list of refs
// that shows it came from this copy. The next follow deletes it.
func (p *readers) mark(repo format.RowID) {
	p.t.Helper()
	trimmed(p.t, p.dir(repo), "update-ref", "refs/heads/mark", "refs/heads/main")
}

// local says whether the reader answers from its own copy.
func (p *readers) local(repo format.RowID, name string) bool {
	p.t.Helper()
	p.refsAt(name) // brings the copy up to the home
	p.mark(repo)
	return strings.Contains(p.refsAt(name), "refs/heads/mark")
}

func allObjects(t *testing.T, dir string) string {
	t.Helper()
	return trimmed(t, dir, "cat-file", "--batch-all-objects", "--batch")
}

// The job gets a copy for a repository with too few live ones, never at the
// home, and drops what is too much.
func TestReadCopiesComeAndGo(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		p := newReaders(t, e)
		repo, _ := p.app()

		e.c.FollowWith(p.follow)
		e.must(e.c.GetReadCopies(bg, true))
		if n := e.count(`SELECT count(*) FROM copies`); n != 0 {
			t.Fatal("the home took a read copy")
		}
		p.round()
		if !p.there(repo) || e.count(`SELECT count(*) FROM copies WHERE ready = 1`) != 1 || p.follows.Load() != 1 {
			t.Fatal("no read copy", p.there(repo), p.follows.Load())
		}
		if !p.local(repo, "ana/app") {
			t.Error("the reader does not use its copy")
		}
		place, err := e.s.RepoPlace(bg, e.ana, store.RepoPlaceInput{Repo: "ana/app"})
		e.must(err)
		if !slices.Equal(place.Copies, []string{"b"}) {
			t.Error("repo_place shows", place.Copies)
		}
		list, err := e.s.ServerList(bg, e.ana, store.ServerListInput{})
		e.must(err)
		for _, s := range list.Servers {
			if want := map[string]int64{"a": 0, "b": 1}[s.Name]; s.Copies != want {
				t.Error("server_list:", s.Name, "has", s.Copies)
			}
		}

		// A row of a server that is dead for more than 5 minutes goes; a younger one
		// stays, and neither counts as a copy.
		e.serverRow(format.RowID{6}, "dead", -6*time.Minute)
		e.serverRow(format.RowID{7}, "late", -time.Minute)
		for _, id := range []byte{6, 7} {
			e.exec(`INSERT INTO copies (repo_id, server_id, ready, created_at) VALUES ($1,$2,1,0)`, repo[:], (&format.RowID{id})[:])
		}
		p.round()
		if n := e.count(`SELECT count(*) FROM copies`); n != 2 || !p.there(repo) {
			t.Error("rows:", n, "the live copy is there:", p.there(repo))
		}

		p.want(repo, 0)
		p.round()
		if p.there(repo) || e.count(`SELECT count(*) FROM copies WHERE server_id = $1`, p.reader.server[:]) != 0 {
			t.Error("the surplus copy stays")
		}

		// A deleted repository keeps no copy; nor does a purged one, whose rows
		// went with it.
		for _, gone := range []string{`UPDATE repos SET mode = 'deleted'`, `DELETE FROM copies`} {
			e.exec(`UPDATE repos SET mode = 'normal'`)
			p.want(repo, 1)
			p.round()
			if !p.there(repo) {
				t.Fatal("no copy before:", gone)
			}
			e.exec(gone)
			if gone == `DELETE FROM copies` {
				e.exec(`UPDATE repos SET mode = 'purging'`)
			}
			p.round()
			if p.there(repo) || e.count(`SELECT count(*) FROM copies WHERE server_id = $1`, p.reader.server[:]) != 0 {
				t.Error("the copy stays after", gone)
			}
		}
	})
}

// A fetch at a read copy has every move made before it. What the copy cannot
// answer goes to the home.
func TestReadCopyServes(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		p := newReaders(t, e)
		repo, one := p.app()
		p.round()

		next := e.commit(repo, "two", map[string]string{"f": "2\n"}, one)
		e.set(repo, "refs/heads/main", one, next)
		e.set(repo, "refs/heads/feat", format.ID{}, next)
		before := p.follows.Load()
		dir := t.TempDir()
		trimmed(t, dir, "clone", "--quiet", p.reader.url("ana/app"), "now")
		if got := trimmed(t, dir+"/now", "rev-parse", "HEAD"); got != e.git(next, repo) {
			t.Error("the clone has", got)
		}
		if p.follows.Load() != before+1 || p.forwards.Load() != 0 {
			t.Error("follows", p.follows.Load()-before, "forwards", p.forwards.Load())
		}
		// A ref that goes, and one below its name.
		e.set(repo, "refs/heads/feat", next, format.ID{})
		e.set(repo, "refs/heads/feat/x", format.ID{}, next)
		if refs := p.refsAt("ana/app"); !strings.Contains(refs, "refs/heads/feat/x") || strings.Contains(refs, "refs/heads/feat\n") {
			t.Error(refs)
		}

		// Requests that wait share one follow.
		three := e.commit(repo, "three", map[string]string{"f": "3\n"}, next)
		e.set(repo, "refs/heads/main", next, three)
		gate := make(chan struct{})
		p.gate.Store(&gate)
		before = p.follows.Load()
		var all sync.WaitGroup
		for range 5 {
			all.Go(func() {
				if refs := p.refsAt("ana/app"); !strings.Contains(refs, e.git(three, repo)) {
					t.Error("an old list of refs:", refs)
				}
			})
		}
		time.Sleep(time.Second) // all five wait
		close(gate)
		all.Wait()
		if n := p.follows.Load() - before; n != 1 || p.forwards.Load() != 0 {
			t.Error("follows", n, "forwards", p.forwards.Load())
		}

		// The default branch is no event: it is looked at with each request.
		e.exec(`UPDATE repos SET default_branch = 'refs/heads/feat/x'`)
		if got := trimmed(t, t.TempDir(), "ls-remote", "--symref", p.reader.url("ana/app"), "HEAD"); !strings.Contains(got, "refs/heads/feat/x") {
			t.Error("HEAD:", got)
		}

		// A draft, named or asked for by its id, is made at the home.
		draft := e.commit(repo, "draft", map[string]string{"f": "draft\n"}, three)
		changes, err := e.s.ChangeList(bg, e.ana, store.ChangeListInput{Repo: "ana/app"})
		e.must(err)
		if len(changes.Changes) == 0 {
			t.Fatal("no change of the draft")
		}
		id := e.git(draft, repo)
		work := t.TempDir()
		trimmed(t, work, "clone", "--quiet", p.reader.url("ana/app"), "w")
		forwards := p.forwards.Load()
		var named bool
		for _, c := range changes.Changes {
			trimmed(t, work+"/w", "fetch", "--quiet", "origin", "refs/changes/"+c.ChangeID+"/1")
			named = named || trimmed(t, work+"/w", "rev-parse", "FETCH_HEAD") == id
		}
		if !named || p.forwards.Load() == forwards {
			t.Error("a draft by name:", named, p.forwards.Load()-forwards)
		}
		trimmed(t, work, "clone", "--quiet", p.reader.url("ana/app"), "by-id")
		forwards = p.forwards.Load()
		trimmed(t, work+"/by-id", "fetch", "--quiet", "origin", id)
		if p.forwards.Load() != forwards+1 {
			t.Error("a draft by id: forwards", p.forwards.Load()-forwards)
		}

		// A push is for the home, and so is a session of protocol 0: one process.
		for _, run := range []GitRun{{Repo: repo, Service: "receive-pack", Advertise: true, Stateless: true},
			{Repo: repo, Service: "receive-pack", Stateless: true}, {Repo: repo, Service: "upload-pack"}} {
			if _, _, err := p.reader.c.ReadRun(bg, &run); !errors.Is(err, ErrToHome) {
				t.Errorf("%+v: %v", run, err)
			}
		}

		// A home that does not answer within 2 seconds gets the request.
		wait := copyWait
		copyWait = 200 * time.Millisecond
		defer func() { copyWait = wait }()
		four := e.commit(repo, "four", map[string]string{"f": "4\n"}, three)
		gate = make(chan struct{})
		p.gate.Store(&gate)
		e.set(repo, "refs/heads/main", three, four)
		forwards = p.forwards.Load()
		got := p.refsAt("ana/app")
		close(gate)
		p.gate.Store(nil)
		<-p.reader.c.catchUp(repo).done // the held follow reads copyWait at the home
		if !strings.Contains(got, e.git(four, repo)) || p.forwards.Load() == forwards {
			t.Error("a slow follow:", p.forwards.Load()-forwards, got)
		}
	})
}

// A copy with an old removal number serves nothing and goes; the removal is not
// done before it is gone.
func TestReadCopyRemoval(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "leaked-0123456789-abcdefgh"
		p := newReaders(t, e)
		repo, one := p.app()
		e.set(repo, "refs/heads/main", one, e.commit(repo, "secret", map[string]string{"s.env": "S=" + secret}, one))
		p.round()
		p.refsAt("ana/app")
		// The number alone, without an event: the copy serves nothing, and the round
		// makes it anew.
		p.mark(repo)
		e.exec(`UPDATE repos SET removal_no = removal_no + 1`)
		forwards := p.forwards.Load()
		if refs := p.refsAt("ana/app"); strings.Contains(refs, "refs/heads/mark") || p.forwards.Load() == forwards {
			t.Error("a copy with an old removal number answered:", refs)
		}
		// A round passes a copy over that is being dropped: the next one takes it.
		no, err := e.s.RemovalNo(bg, repo)
		e.must(err)
		p.until("the copy is not made again", p.round, func() bool {
			return usable(p.reader.c.readPath(repo), no) && e.count(`SELECT ready FROM copies`) == 1
		})
		if !p.local(repo, "ana/app") {
			t.Fatal("no new copy after the number rose")
		}
		if !strings.Contains(allObjects(t, p.dir(repo)), secret) {
			t.Fatal("the read copy does not have the text")
		}
		p.mark(repo)
		id := e.block(secret)
		e.startRemoval(id)
		e.removalJobs()
		st, err := e.s.RemovalStateOf(bg, id)
		e.must(err)
		if st.State != "running" || st.Phase != "purge" {
			t.Fatal("the removal does not wait:", st.State, st.Phase)
		}
		// A dead server does not hold it back.
		e.exec(`UPDATE servers SET lease_until = 0 WHERE server_id = $1`, p.reader.server[:])
		if n, err := e.s.StaleReadCopies(bg, id); err != nil || n != 0 {
			t.Error("a dead server counts:", n, err)
		}
		e.exec(`UPDATE servers SET lease_until = $1 WHERE server_id = $2`, time.Now().Add(time.Hour).UnixMicro(), p.reader.server[:])

		// The old copy is not served.
		forwards = p.forwards.Load()
		if refs := p.refsAt("ana/app"); strings.Contains(refs, "refs/heads/mark") || p.forwards.Load() == forwards {
			t.Error("the old copy answered:", refs)
		}
		sweep := func() { e.must(p.reader.c.SweepReadCopies(bg)) }
		p.until("the old copy stays", sweep, func() bool {
			n, err := e.s.StaleReadCopies(bg, id)
			e.must(err)
			return n == 0
		})
		if found := holding(t, filepath.Join(p.reader.data, "git"), secret); p.there(repo) || len(found) > 0 {
			t.Fatal("the old copy is there:", found)
		}
		e.exec(`UPDATE jobs SET run_after=0 WHERE kind='removal_run'`)
		e.removalJobs()
		e.removalDone(id)
		p.round()
		if got := allObjects(t, p.dir(repo)); strings.Contains(got, secret) {
			t.Error("the new copy has the text")
		}
		if !p.local(repo, "ana/app") {
			t.Error("the new copy does not serve")
		}
	})
}

// A new home renames its read copy, and a server that is not the home keeps it
// when it drops the rest of the repository.
func TestReadCopyBecomesHome(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		p := newReaders(t, e)
		repo, _ := p.app()
		p.round()
		dir := filepath.Dir(p.reader.c.readPath(repo))
		old := filepath.Join(dir, "1", "r.git") // of a time as the home
		e.must(os.MkdirAll(old, 0o700))
		e.must(p.reader.c.dropForeign(bg, repo))
		if !p.there(repo) || !absent(old) {
			t.Fatal("dropped: the old home copy", absent(old), "the read copy", !p.there(repo))
		}

		e.must(os.WriteFile(filepath.Join(p.dir(repo), "adopted"), nil, 0o600))
		e.exec(`UPDATE homes SET server_id = $1, epoch = epoch + 1`, p.reader.server[:])
		// Before the copy is used, two rounds delete its row and keep its files.
		p.round()
		p.round()
		if !p.there(repo) || e.count(`SELECT count(*) FROM copies`) != 0 {
			t.Fatal("the round:", p.there(repo), e.count(`SELECT count(*) FROM copies`))
		}
		got, err := p.reader.c.Open(bg, repo)
		e.must(err)
		if _, err := os.Stat(filepath.Join(got, "adopted")); err != nil || p.there(repo) || got != filepath.Join(dir, "2", "r.git") {
			t.Error("the read copy was not renamed:", got, err)
		}
	})
}

// A new process knows nothing of what its copy holds, and makes a copy anew
// whose files are gone.
func TestReadCopyAfterRestart(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		p := newReaders(t, e)
		repo, _ := p.app()
		p.round()
		p.refsAt("ana/app")
		before := p.follows.Load()
		p.reader.c.Close()
		p.reader.connect()
		p.reader.s.UseBucket(e.s.Bucket())
		p.join()
		if !p.local(repo, "ana/app") || p.follows.Load() != before+1 || p.forwards.Load() != 0 {
			t.Error("follows", p.follows.Load()-before, "forwards", p.forwards.Load())
		}
		e.must(os.RemoveAll(p.reader.c.readPath(repo)))
		p.round()
		if !p.there(repo) || e.count(`SELECT count(*) FROM copies WHERE ready = 1`) != 1 {
			t.Error("the copy was not made again")
		}
	})
}

// The read copy of a fork borrows from the base of its pool, and that of a
// repository with a snapshot has its packs.
func TestReadCopyOfForkAndSnapshot(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		p := newReaders(t, e)
		repo, one := p.app()
		p.want(repo, 0)
		e.copyDir(repo)
		e.must(e.s.SnapshotDue(bg, repo))
		j, err := e.s.TakeJob(bg, "snapshot")
		e.must(err)
		e.must(e.s.RunJob(bg, j, e.c.Snapshot))
		all, err := e.s.CopySnapshots(bg, repo)
		e.must(err)
		if len(all) != 1 || len(all[0].Files) == 0 {
			t.Fatal("no snapshot", all)
		}
		fork, err := e.s.RepoFork(bg, e.ana, e.server, store.RepoForkInput{Repo: "ana/app", To: "ana/fork"})
		e.must(err)
		e.forkJobs("base", "git_copy")
		own := e.commit(fork.ID, "of the fork", map[string]string{"g": "2\n"}, one)
		e.set(fork.ID, "refs/heads/main", one, own)
		p.want(repo, 1)
		p.want(fork.ID, 1)
		p.round()

		for _, f := range all[0].Files {
			if _, err := os.Stat(filepath.Join(p.dir(repo), "objects", "pack", f.Name)); err != nil {
				t.Error("the read copy was not made from the snapshot:", err)
			}
		}
		if _, err := os.Stat(filepath.Join(p.dir(fork.ID), "objects", "info", "alternates")); err != nil {
			t.Error("the read copy of the fork borrows nothing:", err)
		}
		dir := t.TempDir()
		trimmed(t, dir, "clone", "--quiet", p.reader.url("ana/fork"), "now")
		trimmed(t, dir+"/now", "fsck", "--full")
		if got := trimmed(t, dir+"/now", "rev-parse", "HEAD"); got != e.git(own, fork.ID) || p.forwards.Load() != 0 {
			t.Error("the clone of the fork:", got, p.forwards.Load())
		}
	})
}

// A read copy is repacked by the rules of the home, after a follow.
func TestReadCopyRepack(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		most := maxPacks
		maxPacks = 2
		defer func() { maxPacks = most }()
		p := newReaders(t, e)
		repo, tip := p.app()
		p.round()
		follow := func(text string) {
			next := e.commit(repo, text, map[string]string{"f": text}, tip)
			e.set(repo, "refs/heads/main", tip, next)
			tip = next
			p.refsAt("ana/app")
		}
		packs := func() int {
			got, err := filepath.Glob(filepath.Join(p.dir(repo), "objects", "pack", "*.pack"))
			e.must(err)
			return len(got)
		}
		for i := range 6 {
			follow(strings.Repeat("x", i+1))
		}
		p.until("too many packs", func() {}, func() bool { return packs() <= maxPacks })
		marker := filepath.Join(p.reader.c.readPath(repo), lastFull)
		old := time.Now().Add(-8 * 24 * time.Hour)
		e.must(os.Chtimes(marker, old, old))
		follow("a week later")
		p.until("no full repack", func() {}, func() bool {
			info, err := os.Stat(marker)
			return err == nil && time.Since(info.ModTime()) < time.Hour
		})

		// A repack that takes long holds back no follow, and no round drops the copy
		// under it.
		g := p.reader.c.copyOf(repo)
		p.until("the repack does not end", func() {}, g.read.repack.TryLock)
		defer g.read.repack.Unlock()
		forwards := p.forwards.Load()
		follow("beside a repack")
		p.want(repo, 0)
		e.must(p.reader.c.SweepReadCopies(bg))
		if p.forwards.Load() != forwards || !p.there(repo) {
			t.Error("forwards", p.forwards.Load()-forwards, "the copy is there:", p.there(repo))
		}
	})
}

// What one side of a follow reads from the other is bounded.
func TestFollowBounds(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		p := newReaders(t, e)
		repo, _ := p.app()
		have, head, pack := MaxFollowHave, maxFollowHead, maxFollowPack
		defer func() { MaxFollowHave, maxFollowHead, maxFollowPack = have, head, pack }()

		var out bytes.Buffer
		for name, ids := range map[string][]byte{"half an id": make([]byte, 21), "too many": make([]byte, 60)} {
			MaxFollowHave = 40
			if err := e.c.AnswerFollow(bg, repo, ids, &out); !errors.Is(err, format.ErrInvalid) || out.Len() != 0 {
				t.Error(name, err, out.Len())
			}
			MaxFollowHave = have
		}
		if err := p.reader.c.AnswerFollow(bg, repo, nil, &out); !errors.Is(err, store.ErrNotHome) || out.Len() != 0 {
			t.Error("a server that is not the home answers:", err, out.Len())
		}

		for name, shrink := range map[string]func(){"refs": func() { maxFollowHead = 10 }, "pack": func() { maxFollowPack = 40 }} {
			shrink()
			p.round()
			if p.there(repo) || e.count(`SELECT count(*) FROM copies`) != 0 {
				t.Error("a follow beyond the limit of the", name)
			}
			maxFollowHead, maxFollowPack = head, pack
		}
		p.round()
		if !p.there(repo) {
			t.Error("no copy within the limits")
		}
	})
}
