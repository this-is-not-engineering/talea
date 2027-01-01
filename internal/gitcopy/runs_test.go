package gitcopy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// noise is data that no compression makes small, far more than the buffers of a
// connection hold.
func noise() string {
	b := make([]byte, 24<<20)
	rand.Read(b)
	return string(b)
}

func within(t *testing.T, what string, f func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !f(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not in time: ", what)
		}
	}
}

func (e *served) repoDir(repo format.RowID) string {
	return filepath.Join(e.data, "git", repo.String())
}

func absent(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// A read copy that is made while the old home copy is dropped stays.
func TestDropKeepsNewReadCopy(t *testing.T) {
	c := &Copies{DataDir: t.TempDir()}
	repo := format.RowID{1}
	old, made := c.path(repo, 1), c.readPath(repo)
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	defer func(f func()) { restDropped = f }(restDropped)
	restDropped = func() {
		if err := os.MkdirAll(made, 0o700); err != nil {
			t.Error(err)
		}
	}
	if err := c.dropAllButRead(repo); err != nil || !absent(old) || absent(made) {
		t.Fatal("drop:", err, "old gone:", absent(old), "read copy gone:", absent(made))
	}
}

// elsewhere makes another server the home.
func (e *served) elsewhere(repo format.RowID) {
	e.t.Helper()
	e.exec(`UPDATE homes SET server_id = $1, epoch = epoch + 1 WHERE repo_id = $2`, make([]byte, 16), repo[:])
}

func (e *served) do(method, path, protocol string, body io.Reader) (*http.Response, error) {
	r, err := http.NewRequest(method, e.web.URL+path, body)
	if err != nil {
		return nil, err
	}
	r.SetBasicAuth("git", e.token)
	if protocol != "" {
		r.Header.Set("Git-Protocol", protocol)
	}
	return http.DefaultClient.Do(r)
}

// slow gives an answer whose body the caller has not read.
func (e *served) slow(method, path, protocol string, body []byte) *http.Response {
	e.t.Helper()
	res, err := e.do(method, path, protocol, bytes.NewReader(body))
	e.must(err)
	e.t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != 200 {
		e.t.Fatal(path, res.Status)
	}
	return res
}

func (e *served) cloning(repo format.RowID, tip format.ID) *http.Response {
	e.t.Helper()
	return e.slow("POST", "/ana/r.git/git-upload-pack", "version=2", fetchV2("want "+e.git(tip, repo), "done"))
}

// pushing begins a push and sends no more than the header of the pack. ended
// says when the server has given up.
// The request is written by hand: a client of net/http that waits for more of a
// body does not see the connection close.
func (e *served) pushing() (ended chan string) {
	e.t.Helper()
	conn, err := net.Dial("tcp", e.web.Listener.Addr().String())
	e.must(err)
	e.t.Cleanup(func() { conn.Close() })
	command := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/x\x00report-status\n"
	sent := pkt(command) + "0000PACK\x00\x00\x00\x02\x00\x00\x00\x01"
	_, err = fmt.Fprintf(conn, "POST /ana/r.git/git-receive-pack HTTP/1.1\r\nHost: example.com\r\nAuthorization: Basic %s\r\n"+
		"Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", base64.StdEncoding.EncodeToString([]byte("git:"+e.token)), len(sent), sent)
	e.must(err)
	ended = make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(conn) // until the server closes
		ended <- string(b)
	}()
	within(e.t, "the push runs", func() bool {
		e.c.push.mu.Lock()
		defer e.c.push.mu.Unlock()
		return len(e.c.push.runs) == 1
	})
	return ended
}

func givenUp(t *testing.T, ended chan string) {
	t.Helper()
	select {
	case got := <-ended:
		if strings.Contains(got, "ok refs/") {
			t.Error("the push went through:", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the push goes on")
	}
}

// gits counts the processes whose command line names dir.
func gits(t *testing.T, dir string) (n int) {
	t.Helper()
	lines, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range lines {
		if b, err := os.ReadFile(path); err == nil && bytes.Contains(b, []byte(dir)) {
			n++
		}
	}
	return n
}

// A lost home ends its clones, fetches and pushes, also of a client that reads
// nothing, and then deletes its directory. Downloads that need no git copy go
// on.
func TestLostHome(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		e.must(e.c.Hooks())
		e.c.PublicURL = e.web.URL
		repo := e.repo("ana/r")
		big := e.commit(repo, "big", map[string]string{"big": noise()})
		e.set(repo, "refs/heads/main", format.ID{}, big)
		_, print := e.sshKey()
		e.copyDir(repo)

		data := noise()
		object := "/ana/r.git/info/lfs/objects/" + oidOf(data)
		if got := e.lfs("PUT", object, e.token, strings.NewReader(data)); got.status != 200 {
			t.Fatal("upload", got.status, string(got.body))
		}
		// A download needs a pointer to the object, not the git copy.
		e.set(repo, "refs/heads/lfs", format.ID{}, e.commit(repo, "lfs", map[string]string{"p": pointerFor(data)}))
		download := e.slow("GET", object, "", nil)
		clone := e.cloning(repo, big)
		push := e.pushing()
		upload := e.sshRun("git-upload-pack", print, 0)
		upload.until(t, "0000")
		receive := e.sshRun("git-receive-pack", print, 0)
		receive.until(t, "0000")
		// The list of refs is a run of its own. The session that waits for the
		// commands is registered after it: the home must not be lost in between.
		within(t, "the SSH push waits", func() bool {
			g := e.c.copyOf(repo)
			g.at.Lock()
			defer g.at.Unlock()
			pushes := 0
			for run := range g.live {
				if run.push {
					pushes++
				}
			}
			// The HTTPS push and this session. No list of refs runs any more.
			return len(e.c.lists) == 0 && pushes == 2
		})

		e.elsewhere(repo)
		e.c.Lose(repo)
		givenUp(t, push)
		for name, session := range map[string]*sshPeer{"the fetch over SSH": upload, "the push over SSH": receive} {
			select {
			case <-session.cut:
			// Its run of git may end before the cut is made: the session is over
			// then too, with a failure.
			case status := <-session.status:
				if session.status <- status; status == 0 {
					t.Error("ended well: ", name)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("not cut: ", name)
			}
		}
		upload.end(t)
		receive.end(t)
		// Before the client of the clone reads.
		within(t, "the directory is deleted", func() bool { return absent(e.repoDir(repo)) })
		if n := gits(t, e.repoDir(repo)); n != 0 {
			t.Error(n, "git processes are left")
		}
		if _, err := io.ReadAll(clone.Body); err == nil {
			t.Error("the clone was answered completely")
		}
		if got, err := io.ReadAll(download.Body); err != nil || string(got) != data {
			t.Error("the download:", len(got), err)
		}
		if _, err := e.c.Open(bg, repo); !errors.Is(err, store.ErrNotHome) {
			t.Error("open:", err)
		}
	})
}

// Without a renewal in time the pushes stop. Clones go on: they end only with
// the home.
func TestStopPushes(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		e.must(e.c.Hooks())
		repo := e.repo("ana/r")
		big := e.commit(repo, "big", map[string]string{"big": noise()})
		e.set(repo, "refs/heads/main", format.ID{}, big)
		clone := e.cloning(repo, big)
		push := e.pushing()
		e.c.StopPushes()
		givenUp(t, push)
		if b, err := io.ReadAll(clone.Body); err != nil || len(b) < 20<<20 {
			t.Error("the clone:", len(b), err)
		}
		if _, err := e.c.Open(bg, repo); err != nil {
			t.Error("the copy:", err)
		}
	})
}

func TestNotLeased(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		var leased atomic.Bool
		e.c.Leased = leased.Load
		repo := e.repo("ana/r")
		status := func(service string) int {
			res, err := e.do("GET", "/ana/r.git/info/refs?service="+service, "", nil)
			e.must(err)
			res.Body.Close()
			return res.StatusCode
		}
		e.must(e.c.Hooks())
		for _, service := range []string{"git-upload-pack", "git-receive-pack"} {
			if got := status(service); got != 503 {
				t.Error(service, "without a lease:", got)
			}
		}
		if got := e.post("ana/r", "version=2", fetchV2("done"), false); !bytes.Contains(got, []byte("ERR ")) {
			t.Errorf("fetch without a lease: %q", got)
		}
		leased.Store(true)
		if got := status("git-upload-pack"); got != 200 {
			t.Error("with a lease:", got, repo)
		}
	})
}

// A directory stays while a run uses it. Of the home's own, only the numbers of
// other epochs go.
func TestDropForeign(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		big := e.commit(repo, "big", map[string]string{"big": noise()})
		e.set(repo, "refs/heads/main", format.ID{}, big)
		clone := e.cloning(repo, big)

		e.elsewhere(repo)
		e.must(e.c.DropForeign(bg))
		if absent(e.repoDir(repo)) {
			t.Fatal("deleted under a clone")
		}
		if b, err := io.ReadAll(clone.Body); err != nil || len(b) < 20<<20 {
			t.Fatal("the clone:", len(b), err)
		}
		within(t, "it is deleted", func() bool {
			e.must(e.c.DropForeign(bg))
			return absent(e.repoDir(repo))
		})

		// The home again, three epochs later than the first copy.
		e.exec(`UPDATE homes SET server_id = $1, epoch = 5`, e.server[:])
		e.copyDir(repo)
		removal := format.RowID{3}.String()
		stay := []string{"4", "5", "5.old", "5.tmp", removal + ".removal", removal + ".removal.tmp"}
		drop := []string{"1", "3", "3.old", "4.tmp", "6"}
		for _, name := range append(slices.Clone(stay), drop...) {
			e.must(os.MkdirAll(filepath.Join(e.repoDir(repo), name), 0o700))
		}
		base := filepath.Join(e.data, "git", "base", format.RowID{4}.String())
		purged := e.repoDir(format.RowID{5}) // by another server
		e.must(os.MkdirAll(base, 0o700))
		e.must(os.MkdirAll(filepath.Join(purged, "1"), 0o700))
		e.must(e.c.DropForeign(bg))
		var got []string
		entries, err := os.ReadDir(e.repoDir(repo))
		e.must(err)
		for _, entry := range entries {
			got = append(got, entry.Name())
		}
		if slices.Sort(stay); !slices.Equal(got, stay) {
			t.Error("left:", got)
		}
		if absent(base) || !absent(purged) {
			t.Error("base", absent(base), "purged", absent(purged))
		}
	})
}

// Requests that come after the loss are refused. They do not keep the directory,
// and the last run that the loss stopped deletes it.
func TestLaterRunsKeepNothing(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		e.copyDir(repo)
		_, stopped := e.c.running(bg, repo, false)
		e.elsewhere(repo)
		e.c.Lose(repo)
		_, later := e.c.running(bg, repo, false)
		defer later()
		if absent(e.repoDir(repo)) {
			t.Fatal("deleted under a run")
		}
		stopped()
		within(t, "the directory is deleted", func() bool { return absent(e.repoDir(repo)) })
	})
}

// A home that went away and came back deletes its old directory, which is then
// not open any more.
func TestEpochRoseByTwo(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		a := e.commit(repo, "a", map[string]string{"f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, a)
		old := e.copyDir(repo)

		e.exec(`UPDATE homes SET epoch = epoch + 2`)
		e.must(e.c.DropForeign(bg))
		if !absent(old) {
			t.Fatal("the old directory stays")
		}
		b := e.commit(repo, "b", map[string]string{"f": "2\n"}, a)
		release, err := e.c.Bring(bg, repo, false, b)
		e.must(err)
		if release != nil {
			release()
		}
	})
}

// One round of KeepCurrent sets HEAD after a change at another server, and drops
// what is not of this home.
func TestKeepCurrentRound(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		old := keepEvery
		keepEvery = 50 * time.Millisecond
		defer func() { keepEvery = old }()
		repo := e.repo("ana/r")
		a := e.commit(repo, "a", map[string]string{"f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, a)
		e.set(repo, "refs/heads/other", format.ID{}, a)
		dir := e.copyDir(repo)

		run, stop := context.WithCancel(bg)
		done := make(chan struct{})
		go func() { defer close(done); e.c.KeepCurrent(run) }()
		defer func() { stop(); <-done }()

		// As repo_set at another server does.
		e.exec(`UPDATE repos SET default_branch = 'refs/heads/other'`)
		purged := e.repoDir(format.RowID{5})
		e.must(os.MkdirAll(purged, 0o700))
		within(t, "HEAD and the purged copy", func() bool {
			head, err := os.ReadFile(filepath.Join(dir, "HEAD"))
			e.must(err)
			return string(head) == "ref: refs/heads/other\n" && absent(purged)
		})
		var sum store.Summary
		e.must(CheckCopies(bg, e.s, e.c.DataDir, false, &sum, func(f store.Fault) { t.Error(f) }))
		if sum.Copies != 1 {
			t.Error("checked", sum.Copies)
		}
	})
}

// A claimed home shows the events that wait, without a request.
func TestCatchUp(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo, quiet := e.repo("ana/r"), e.repo("ana/quiet")
		a := e.commit(repo, "a", map[string]string{"f": "1\n"})
		e.refs(repo, nil, move("refs/heads/main", format.ID{}, a)) // committed, not shown
		hidden := func() bool {
			last, shown, _, err := e.s.Hidden(bg, repo)
			e.must(err)
			return shown < last
		}
		if !hidden() {
			t.Fatal("nothing waits")
		}
		e.c.CatchUp(repo)
		e.c.CatchUp(quiet)
		within(t, "the event is shown", func() bool { return !hidden() })
		e.c.Close()
		if !absent(e.repoDir(quiet)) {
			t.Error("a copy was built for nothing")
		}
	})
}

// A job of a home, and the git that builds a copy, end with the home.
func TestLostWork(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		a := e.commit(repo, "a", map[string]string{"f": "1\n"})
		e.refs(repo, nil, move("refs/heads/main", format.ID{}, a))

		started, ended := make(chan struct{}), make(chan error, 1)
		job := e.c.HomeJob(func(ctx context.Context, _ *store.Job) (time.Duration, error) {
			close(started)
			<-ctx.Done()
			return 0, context.Cause(ctx)
		})
		go func() { _, err := job(bg, &store.Job{Repo: repo}); ended <- err }()
		<-started

		// A git that hangs while the copy is built.
		real, err := exec.LookPath("git")
		e.must(err)
		bin, hangs := t.TempDir(), filepath.Join(t.TempDir(), "hangs")
		e.must(os.WriteFile(filepath.Join(bin, "git"), fmt.Appendf(nil, `#!/bin/sh
case "$*" in *index-pack*) : >%q; exec sleep 600;; esac
exec %q "$@"
`, hangs, real), 0o700))
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		opened := make(chan error, 1)
		go func() { _, err := e.c.Open(bg, repo); opened <- err }()
		within(t, "git hangs", func() bool { return !absent(hangs) })
		e.must(os.MkdirAll(filepath.Join(e.repoDir(repo), "9"), 0o700))
		e.must(e.c.DropForeign(bg)) // waits for nothing
		if absent(filepath.Join(e.repoDir(repo), "9")) {
			t.Error("dropped under a job")
		}

		e.elsewhere(repo)
		e.c.Lose(repo)
		for name, done := range map[string]chan error{"the job": ended, "the build": opened} {
			select {
			case err := <-done:
				if err == nil || !errors.Is(err, store.ErrNotHome) && !errors.Is(err, db.ErrUnavailable) {
					t.Error(name, err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("goes on: ", name)
			}
		}
		within(t, "the directory is deleted", func() bool { return absent(e.repoDir(repo)) })
	})
}

// A home that is given away within a push tells the client to try again, as one
// that was lost before it.
func TestPushOfAGivenHome(t *testing.T) {
	c := &Copies{}
	c.Log = slog.New(slog.DiscardHandler)
	line, _ := c.moveRefusal(bg, &pushRun{repo: &store.Repo{}}, store.Move{Ref: "refs/heads/main"}, store.ErrNotHome, nil)
	if line != busyText {
		t.Errorf("a ref that did not move: %q", line)
	}
}
