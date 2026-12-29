package gitcopy

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// removalJobs runs the jobs of removals that are due.
func (e *served) removalJobs() {
	e.t.Helper()
	for {
		j, err := e.s.TakeJob(bg, RemovalKinds...)
		e.must(err)
		if j == nil {
			return
		}
		e.must(e.s.RunJob(bg, j, e.c.Removal))
	}
}

// block is removal_create with a literal, and the scan.
func (e *served) block(literal string) format.RowID {
	e.t.Helper()
	made, err := e.s.RemovalCreate(bg, e.ana, store.RemovalCreateInput{Repo: "ana/app",
		Literals: []store.RemovalLiteral{{Find: literal}}})
	e.must(err)
	e.removalJobs()
	return made.RemovalID
}

func (e *served) startRemoval(id format.RowID) {
	e.t.Helper()
	got, err := e.s.RemovalGet(bg, e.ana, store.RemovalRef{RemovalID: id})
	e.must(err)
	if got.PlanID == nil {
		e.t.Fatalf("no plan: %+v", got)
	}
	_, err = e.s.RemovalStart(bg, e.ana, store.RemovalStartInput{RemovalID: id, PlanID: *got.PlanID})
	e.must(err)
}

func (e *served) removalDone(id format.RowID) {
	e.t.Helper()
	got, err := e.s.RemovalGet(bg, e.ana, store.RemovalRef{RemovalID: id})
	e.must(err)
	if got.State != "done" {
		e.t.Fatalf("the removal is %s %s: %s", got.State, got.Phase, got.LastError)
	}
}

// A land between the repair of the new copy and its check does not fail the
// removal.
func TestRemovalLandWhileOpening(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "leaked-0123456789-abcdefgh"
		repo := e.repo("ana/app")
		tip := e.commit(repo, "one", map[string]string{"s.env": "S=" + secret})
		e.set(repo, "refs/heads/main", format.ID{}, tip)
		trimmed(t, t.TempDir(), "clone", "--quiet", e.url("ana/app"), "was")
		id := e.block(secret)
		e.startRemoval(id)
		next := e.commit(repo, "meanwhile", map[string]string{"s.env": "S=", "l": "x"}, tip)
		landed := false
		// The hook runs in a goroutine of the copy: it must not end it with Fatal.
		fault.Hook = func(point string) {
			if point != "removal.open_repaired" || landed {
				return
			}
			landed = true
			epoch, err := e.s.Epoch(bg, repo, e.server)
			if err == nil {
				_, err = e.s.MoveRefs(bg, store.MoveCall{Repo: repo, Caller: e.ana, Epoch: epoch, Via: "ref_set",
					Moves: []store.Move{move("refs/heads/main", tip, next)}})
			}
			if err != nil {
				t.Error(err)
			}
		}
		defer func() { fault.Hook = nil }()
		e.removalJobs()
		if !landed {
			t.Fatal("the point was not reached")
		}
		e.removalDone(id)
		dir := t.TempDir()
		trimmed(t, dir, "clone", "--quiet", e.url("ana/app"), "now")
		if log := trimmed(t, dir+"/now", "log", "--format=%s", "origin/main"); !strings.HasPrefix(log, "meanwhile") {
			t.Errorf("the log after the removal: %q", log)
		}
	})
}

// A push of many refs over the same commits asks about each commit once.
func TestPushOfManyRefsAfterRemoval(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		pool, err := e.c.pool(bg, repo)
		e.must(err)
		id := format.RowID{5}
		e.exec(`INSERT INTO removals (removal_id, case_id, pool_id, state, phase, whole_repo, reason, created_by, created_at)
			VALUES ($1,$1,$2,'done','',0,'',$3,0)`, id[:], pool[:], e.ana.Principal[:])
		e.exec(`INSERT INTO retired_git_ids (pool_id, git_id, kind, native_id, removal_id) VALUES ($1,$2,'commit',$2,$3)`,
			pool[:], make([]byte, 20), id[:])

		dir := t.TempDir()
		var stream strings.Builder
		for i := range 1000 {
			fmt.Fprintf(&stream, "commit refs/x/tip\nmark :%d\ncommitter a <a@b> %d +0000\ndata 1\nm\n", i+1, i)
		}
		e.must(Run(bg, Command{Args: []string{"init", "--quiet", "--bare", dir}}))
		e.must(Run(bg, Command{GitDir: dir, Args: []string{"fast-import", "--quiet"}, Stdin: strings.NewReader(stream.String())}))
		var tip format.GitID
		e.must(tip.UnmarshalText([]byte(trimmed(t, dir, "--git-dir=.", "rev-parse", "refs/x/tip"))))
		trimmed(t, dir, "--git-dir=.", "update-ref", "-d", "refs/x/tip")

		kept := make([]pushedKept, 100)
		for i := range kept {
			kept[i] = pushedKept{pushCommand: pushCommand{Ref: "refs/heads/b" + strconv.Itoa(i)}, new: tip}
		}
		took := func(n int) time.Duration {
			start := time.Now()
			e.must(e.c.oldHistory(bg, dir, repo, pool, kept[:n], map[format.GitID]format.GitID{tip: tip}))
			return time.Since(start)
		}
		one, many := took(1), took(100)
		if many > 10*one+500*time.Millisecond {
			t.Errorf("100 refs took %v, one takes %v", many, one)
		}
	})
}

// A removal ends a push that is being received from a repository that it closes
// (removal.md, "Step 3: the block").
func TestRemovalCutsRunningPush(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		e.repo("ana/r")
		_, print := e.sshKey()
		e.must(e.c.Hooks())
		// The commands and the head of the pack, then nothing.
		begin := pkt(strings.Repeat("0", 40)+" "+strings.Repeat("1", 40)+" refs/heads/x\x00report-status\n") + "0000PACK\x00\x00\x00\x02\x00\x00\x00\x01"

		// By hand: a client of net/http waits for its own body before it reports.
		conn, err := net.Dial("tcp", e.web.Listener.Addr().String())
		e.must(err)
		defer conn.Close()
		fmt.Fprintf(conn, "POST /ana/r.git/git-receive-pack HTTP/1.1\r\nHost: example.invalid\r\nAuthorization: Basic %s\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n",
			base64.StdEncoding.EncodeToString([]byte("git:"+e.token)), len(begin), begin)
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			io.Copy(io.Discard, conn) // until the server closes
		}()
		ssh := e.sshRun("git-receive-pack", print, 0)
		ssh.until(t, "0000")
		go io.WriteString(ssh.in, begin)

		time.Sleep(time.Second) // until both git processes wait for the pack
		select {
		case <-answered:
			t.Fatal("the push over HTTP ended before the block")
		default:
		}
		_, err = e.s.RemovalCreate(bg, e.ana, store.RemovalCreateInput{Repo: "ana/r", WholeRepo: true,
			Literals: []store.RemovalLiteral{{Find: "not-a-real-secret-text"}}})
		e.must(err)
		e.must(e.s.StopRemoving(bg))
		select {
		case <-answered:
		case <-time.After(10 * time.Second):
			t.Error("the push over HTTP goes on")
		}
		ssh.end(t)
	})
}

// holding gives the files below dir that hold text, also inside a compressed one.
func holding(t *testing.T, dir, text string) (found []string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(path)
		if z, e := gzip.NewReader(bytes.NewReader(b)); strings.HasSuffix(path, ".gz") && e == nil {
			b, err = io.ReadAll(z)
		}
		if bytes.Contains(b, []byte(text)) {
			found = append(found, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// What the collector dropped, an upload and an LFS object with the same bytes
// are gone after the removal (removal.md, test 11).
func TestRemovalLeftovers(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		tip := e.commit(repo, "clean", map[string]string{"f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, tip)
		const secret = "leaked-0123456789-abcdefgh"
		e.commit(repo, "dropped, its bytes nowhere else", map[string]string{"old": "old=" + secret + "\n"}, tip)
		e.exec(`UPDATE drafts SET expires_at=1 WHERE changeset_id<>$1`, tip[:])
		_, err := e.s.Expire(bg)
		e.must(err)

		data := []byte("key=" + secret + "\n")
		up, err := e.s.Upload(bg, repo, e.ana.Principal, bytes.NewReader(data), int64(len(data)))
		e.must(err)
		_, err = e.s.PutObject(bg, repo, e.ana.Principal, up.ID, bytes.NewReader(data), int64(len(data)))
		e.must(err)
		if n := len(holding(t, e.c.DataDir, secret)); n < 2 {
			t.Fatalf("the test finds the text in %d files", n)
		}

		id := e.block(secret)
		e.startRemoval(id)
		e.removalJobs()
		e.removalDone(id)
		if found := holding(t, e.c.DataDir, secret); len(found) > 0 {
			t.Error("the text is still in", found)
		}
	})
}
