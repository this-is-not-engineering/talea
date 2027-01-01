package gitcopy

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func TestMain(m *testing.M) {
	// Hooks() links this binary as the hooks of git: run one, not the tests.
	if IsHook(os.Args[0]) {
		os.Exit(RunHook(os.Args[0], os.Stdin, os.Stdout, os.Stderr))
	}
	// These tests run on any disk, also one with little free space. The limit of
	// an import stays as it is.
	diskShare = func(string) (float64, error) { return 1, nil }
	code := m.Run()
	taltest.StopPostgres()
	os.Exit(code)
}

var bg = context.Background()

// served is one server: a database, its copies and the git routes over HTTP.
type served struct {
	t         *testing.T
	d         *db.DB
	s         *store.Store
	c         *Copies
	data, dsn string
	server    format.RowID
	ana       *access.Caller
	token     string
	web       *httptest.Server
}

func eachServed(t *testing.T, f func(t *testing.T, e *served)) {
	// A loaded machine must not turn a copy that is being built into a failure.
	wait := copyWait
	copyWait = time.Minute
	t.Cleanup(func() { copyWait = wait })
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		e := &served{t: t, dsn: dsn, data: t.TempDir(), server: format.RowID{9}}
		e.connect()
		e.tx(func(tx *sql.Tx) (err error) {
			e.token, err = access.Init(bg, tx, "ana", "Ana Example")
			return err
		})
		e.tx(func(tx *sql.Tx) (err error) {
			e.ana, err = access.Resolve(bg, tx, access.Credential{Token: e.token}, "mcp")
			return err
		})
		e.ana.Label = "test run"
		f(t, e)
	})
}

// connect opens the database and the copies, as a server does at its start.
func (e *served) connect() {
	d, err := db.Open(bg, e.dsn)
	e.must(err)
	e.t.Cleanup(func() { d.Close() })
	e.d, e.s = d, store.New(d, e.data)
	e.c = New(bg, Config{DB: d, Store: e.s, Limiter: access.NewLimiter(), DataDir: e.data, Server: e.server})
	e.t.Cleanup(e.c.Close)
	mux := http.NewServeMux()
	e.c.Register(mux)
	e.web = httptest.NewServer(mux)
	e.t.Cleanup(e.web.Close)
}

func (e *served) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *served) tx(f func(tx *sql.Tx) error) {
	e.t.Helper()
	e.must(e.d.Retry(bg, func() error { return e.d.Tx(bg, f) }))
}

func (e *served) exec(stmt string, args ...any) {
	e.t.Helper()
	e.tx(func(tx *sql.Tx) error {
		_, err := tx.ExecContext(bg, stmt, args...)
		return err
	})
}

func (e *served) repo(name string) format.RowID {
	e.t.Helper()
	r, err := e.s.RepoCreate(bg, e.ana, e.server, store.RepoCreateInput{Repo: name})
	e.must(err)
	return r.ID
}

func (e *served) url(name string) string {
	u, err := url.Parse(e.web.URL)
	e.must(err)
	u.User = url.UserPassword("git", e.token)
	u.Path = "/" + name + ".git"
	return u.String()
}

const deleted = "\x00"

// commit stores a changeset. A name that ends in "*" is executable, in "@" a
// symbolic link, in "^" a submodule.
func (e *served) commit(repo format.RowID, message string, files map[string]string, parents ...format.ID) format.ID {
	e.t.Helper()
	who := format.Ident{Name: "ana", Email: "ana@tal.invalid", Time: 1_700_000_000}
	tail, err := format.NewTail(who, who, message)
	e.must(err)
	in := store.NewChangeset{Repo: repo, Caller: e.ana, Via: "mcp", Parents: parents, Tail: tail}
	for name, data := range files {
		change := format.Change{Path: []byte(strings.TrimRight(name, "*@^"))}
		switch {
		case data == deleted:
		case strings.HasSuffix(name, "^"):
			change.Mode = format.ModeSubmodule
			change.Link = format.GitHash("commit", []byte(data))
		default:
			c, err := e.s.WriteContent(bg, repo, strings.NewReader(data), int64(len(data)), store.MaxContent)
			e.must(err)
			in.Contents = append(in.Contents, c)
			change.Blob, change.Mode = c.ID, format.ModeFile
			if strings.HasSuffix(name, "*") {
				change.Mode = format.ModeExecutable
			}
			if strings.HasSuffix(name, "@") {
				change.Mode = format.ModeLink
			}
		}
		in.Changes = append(in.Changes, change)
	}
	out, err := e.s.StoreChangeset(bg, in)
	e.must(err)
	return out.ID
}

func (e *served) git(id format.ID, repo format.RowID) string {
	e.t.Helper()
	pool, err := e.c.pool(bg, repo)
	e.must(err)
	git, err := e.c.gitIDOf(bg, pool, id)
	e.must(err)
	return git.String()
}

// refs moves several refs in one call, without the copy. A zero id is an
// absent ref.
func (e *served) refs(repo format.RowID, justStored []format.ID, moves ...store.Move) int64 {
	e.t.Helper()
	epoch, err := e.s.Epoch(bg, repo, e.server)
	e.must(err)
	out, err := e.s.MoveRefs(bg, store.MoveCall{Repo: repo, Caller: e.ana, Epoch: epoch, Via: "http", Atomic: true, JustStored: justStored, Moves: moves})
	e.must(err)
	var last int64
	for _, m := range out {
		e.must(m.Refused)
		last = max(last, m.EventNo)
	}
	return last
}

func move(ref string, old, next format.ID) store.Move {
	m := store.Move{Ref: ref, Force: true}
	if old != (format.ID{}) {
		m.Old = &old
	}
	if next != (format.ID{}) {
		m.New = &next
	}
	return m
}

// bring writes the objects of id into the copy and gives back the lock at once:
// no repack runs beside it.
func (e *served) bring(repo format.RowID, id format.ID) {
	e.t.Helper()
	release, err := e.c.Bring(bg, repo, false, id)
	e.must(err)
	if release != nil {
		release()
	}
}

// set moves one ref and brings the copy up to date, as land does.
func (e *served) set(repo format.RowID, ref string, old, next format.ID) {
	e.t.Helper()
	if next != (format.ID{}) {
		e.bring(repo, next)
	}
	e.must(e.c.Sync(bg, repo, e.refs(repo, nil, move(ref, old, next))))
}

// stock runs git and gives what it printed, also when it fails.
func stock(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(bg, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func fsck(t *testing.T, dir string) {
	t.Helper()
	taltest.Git(t, dir, "fsck", "--full", "--strict")
}

func trimmed(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(taltest.Git(t, dir, args...))
}

func (e *served) copyDir(repo format.RowID) string {
	e.t.Helper()
	dir, err := e.c.Open(bg, repo)
	e.must(err)
	return dir
}

// history makes main: one, two, and a merge with a side line; and a tag.
func (e *served) history(repo format.RowID) (one, two, merge format.ID) {
	e.t.Helper()
	one = e.commit(repo, "one", map[string]string{"a.txt": "one\n", "dir/sub/b.txt": "b\n", "run.sh*": "#!/bin/sh\n", "link@": "a.txt", "mod^": "elsewhere"})
	two = e.commit(repo, "two", map[string]string{"a.txt": "two\n", "dir/c.txt": "c\n"}, one)
	side := e.commit(repo, "side", map[string]string{"side/s.txt": "s\n", "dir/sub/b.txt": deleted}, one)
	merge = e.commit(repo, "merge", map[string]string{"side/s.txt": "s\n", "dir/sub/b.txt": deleted}, two, side)
	var none format.ID
	e.set(repo, "refs/heads/main", none, one)
	e.set(repo, "refs/heads/side", none, side)
	e.set(repo, "refs/heads/main", one, two)
	e.set(repo, "refs/heads/main", two, merge)
	e.set(repo, "refs/tags/light", none, two)
	return one, two, merge
}

// annotated adds a tag object to the pool, as an import does, and a ref to it.
func (e *served) annotated(repo format.RowID, name string, target format.ID) (id format.ID, git format.GitID) {
	e.t.Helper()
	pool, err := e.c.pool(bg, repo)
	e.must(err)
	commit, err := e.s.GitCommit(bg, pool, target)
	e.must(err)
	tail, err := format.NewTagTail(name, format.Ident{Name: "ana", Email: "ana@tal.invalid", Time: 1_700_000_000}, "a tag\n")
	e.must(err)
	git = format.GitHash("tag", format.TagBytes(commit.Git, format.TargetChangeset, tail))
	id = format.ID{7, 7, 7}
	e.exec(`INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, tail, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
		pool[:], id[:], git[:], target[:], tail)
	e.bring(repo, id)
	e.must(e.c.Sync(bg, repo, e.refs(repo, []format.ID{id}, move("refs/tags/"+name, format.ID{}, id))))
	return id, git
}

func TestCloneAndFetch(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		empty := t.TempDir()
		for _, protocol := range []string{"0", "2"} {
			taltest.Git(t, empty, "-c", "protocol.version="+protocol, "clone", "--quiet", e.url("ana/r"), "empty"+protocol)
		}
		one, two, merge := e.history(repo)
		_, tag := e.annotated(repo, "v1", two)
		tip := e.git(merge, repo)

		for _, protocol := range []string{"0", "1", "2"} {
			work := t.TempDir()
			taltest.Git(t, work, "-c", "protocol.version="+protocol, "clone", "--quiet", e.url("ana/r"), "c")
			dir := filepath.Join(work, "c")
			if got := trimmed(t, dir, "rev-parse", "HEAD", "origin/side", "light", "v1"); got != strings.Join([]string{tip,
				trimmed(t, dir, "rev-parse", "origin/side"), e.git(two, repo), tag.String()}, "\n") {
				t.Fatalf("protocol %s: %s", protocol, got)
			}
			if n := trimmed(t, dir, "rev-list", "--count", "--all"); n != "4" {
				t.Fatalf("protocol %s: %s commits", protocol, n)
			}
			if got, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(got) != "two\n" {
				t.Fatalf("a.txt: %q", got)
			}
			if to, _ := os.Readlink(filepath.Join(dir, "link")); to != "a.txt" {
				t.Fatalf("link: %q", to)
			}
			if info, err := os.Stat(filepath.Join(dir, "run.sh")); err != nil || info.Mode()&0o100 == 0 {
				t.Fatal("run.sh is not executable", err)
			}
			fsck(t, dir)

			// Shallow, then everything.
			taltest.Git(t, work, "-c", "protocol.version="+protocol, "clone", "--quiet", "--depth", "1", e.url("ana/r"), "s")
			shallow := filepath.Join(work, "s")
			if n := trimmed(t, shallow, "rev-list", "--count", "HEAD"); n != "1" {
				t.Fatalf("depth 1: %s commits", n)
			}
			taltest.Git(t, shallow, "-c", "protocol.version="+protocol, "fetch", "--quiet", "--unshallow")
			if n := trimmed(t, shallow, "rev-list", "--count", "HEAD"); n != "4" {
				t.Fatalf("unshallow: %s commits", n)
			}
			fsck(t, shallow)

			for i, filter := range []string{"blob:none", "tree:0", "blob:limit=1"} {
				name := fmt.Sprint("p", i)
				taltest.Git(t, work, "-c", "protocol.version="+protocol, "clone", "--quiet", "--filter="+filter, e.url("ana/r"), name)
				partial := filepath.Join(work, name)
				taltest.Git(t, partial, "-c", "protocol.version="+protocol, "checkout", "--quiet", e.git(one, repo))
				if got, _ := os.ReadFile(filepath.Join(partial, "a.txt")); string(got) != "one\n" {
					t.Fatalf("%s: a.txt of one: %q", filter, got)
				}
			}
			if out, err := stock(t, work, "-c", "protocol.version="+protocol, "clone", "--filter=sparse:oid="+tip, e.url("ana/r"), "no"); err == nil {
				t.Fatalf("protocol %s: a sparse filter passed: %s", protocol, out)
			}
		}
		dir := e.copyDir(repo)
		fsck(t, dir)

		// Refs of the server's own are in no list.
		taltest.Git(t, dir, "update-ref", "refs/changes/1", tip)
		taltest.Git(t, dir, "update-ref", "refs/tal/x", tip)
		for _, protocol := range []string{"0", "2"} {
			got := taltest.Git(t, empty, "-c", "protocol.version="+protocol, "ls-remote", e.url("ana/r"))
			if strings.Contains(got, "refs/changes") || strings.Contains(got, "refs/tal") || !strings.Contains(got, "refs/heads/main") {
				t.Fatalf("protocol %s lists:\n%s", protocol, got)
			}
		}

		// Over TLS, where git speaks HTTP/2.
		mux := http.NewServeMux()
		e.c.Register(mux)
		web := httptest.NewUnstartedServer(mux)
		web.EnableHTTP2 = true
		web.StartTLS()
		defer web.Close()
		cert := filepath.Join(empty, "cert.pem")
		e.must(os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: web.Certificate().Raw}), 0o600))
		address := strings.Replace(web.URL, "://", "://git:"+e.token+"@", 1)
		taltest.Git(t, empty, "-c", "http.sslCAInfo="+cert, "clone", "--quiet", address+"/ana/r.git", "tls")
		fsck(t, filepath.Join(empty, "tls"))
	})
}

func TestFetchAfterMoves(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		_, two, merge := e.history(repo)
		work := t.TempDir()
		taltest.Git(t, work, "clone", "--quiet", e.url("ana/r"), "c")
		taltest.Git(t, work, "clone", "--quiet", "--filter=blob:none", "--no-checkout", e.url("ana/r"), "p")
		dir, partial := filepath.Join(work, "c"), filepath.Join(work, "p")

		next := e.commit(repo, "three", map[string]string{"a.txt": "three\n"}, merge)
		e.set(repo, "refs/heads/main", merge, next)
		taltest.Git(t, dir, "fetch", "--quiet")
		if got := trimmed(t, dir, "rev-parse", "origin/main"); got != e.git(next, repo) {
			t.Fatal("after a move:", got)
		}
		// A partial clone learns the commit but not the file.
		taltest.Git(t, partial, "fetch", "--quiet")

		// A forced move of a branch that is not protected: back below what the
		// clones have, and to the side.
		top := e.commit(repo, "top", map[string]string{"a.txt": "top\n"}, next)
		e.set(repo, "refs/heads/topic", format.ID{}, top)
		taltest.Git(t, dir, "fetch", "--quiet")
		taltest.Git(t, partial, "fetch", "--quiet")
		e.set(repo, "refs/heads/topic", top, two)
		taltest.Git(t, dir, "fetch", "--quiet", "--prune")
		if got := trimmed(t, dir, "rev-parse", "origin/topic"); got != e.git(two, repo) {
			t.Fatal("after a forced move:", got)
		}
		// The dropped commit is a draft here: its files can still be loaded.
		if got := taltest.Git(t, partial, "cat-file", "-p", e.git(top, repo)+":a.txt"); got != "top\n" {
			t.Fatalf("a file of the dropped commit: %q", got)
		}
		e.set(repo, "refs/heads/side", e.commitOf(repo, "refs/heads/side"), format.ID{})
		taltest.Git(t, dir, "fetch", "--quiet", "--prune")
		if out, err := stock(t, dir, "rev-parse", "--verify", "origin/side"); err == nil {
			t.Fatal("a deleted branch is still here:", out)
		}

		// Thousands of commits of its own: git sends a large request, and the
		// server does not know any of them.
		var stream strings.Builder
		for i := range 3000 {
			fmt.Fprintf(&stream, "commit refs/heads/own\ncommitter a <a@tal.invalid> %d +0000\ndata 2\nx\n\n", 1_700_000_100+i)
			if i == 0 {
				fmt.Fprintf(&stream, "from %s\n\n", e.git(two, repo))
			}
		}
		load := exec.Command("git", "fast-import", "--quiet")
		load.Dir, load.Stdin = dir, strings.NewReader(stream.String())
		if out, err := load.CombinedOutput(); err != nil {
			t.Fatalf("fast-import: %v: %s", err, out)
		}
		for _, protocol := range []string{"0", "2"} {
			last := e.commit(repo, "after "+protocol, map[string]string{"p" + protocol: "x\n"}, two)
			e.set(repo, "refs/heads/more"+protocol, format.ID{}, last)
			taltest.Git(t, dir, "-c", "protocol.version="+protocol, "fetch", "--quiet")
			if got := trimmed(t, dir, "rev-parse", "origin/more"+protocol); got != e.git(last, repo) {
				t.Fatal("protocol", protocol, got)
			}
		}
		fsck(t, dir)
		fsck(t, e.copyDir(repo))
	})
}

func (e *served) commitOf(repo format.RowID, ref string) format.ID {
	e.t.Helper()
	var id []byte
	e.must(e.d.Read.QueryRowContext(bg, `SELECT changeset_id FROM refs WHERE repo_id=$1 AND name=$2`, repo[:], ref).Scan(&id))
	return format.ID(id)
}

// The copy is derived: after its loss, or a restart, it gives the same ids.
func TestCopyRebuildAndRestart(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		defer func(n int) { packCommits = n }(packCommits)
		packCommits = 2 // several packs
		repo := e.repo("ana/r")
		_, two, _ := e.history(repo)
		e.annotated(repo, "v1", two)
		dir := e.copyDir(repo)
		before := taltest.Git(t, dir, "show-ref", "--head")

		e.must(os.RemoveAll(filepath.Join(e.data, "git")))
		if dir = e.copyDir(repo); taltest.Git(t, dir, "show-ref", "--head") != before {
			t.Fatal("another copy after the loss")
		}
		fsck(t, dir)

		// The next start of the home has the next epoch and takes the copy over.
		e.exec(`UPDATE homes SET epoch = epoch + 1`)
		next := e.copyDir(repo)
		if next == dir || taltest.Git(t, next, "show-ref", "--head") != before {
			t.Fatal("the copy was not taken over", next)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("the old epoch stayed", err)
		}
		// Two starts with no request between them lose nothing.
		marker := filepath.Join(next, "kept")
		e.must(os.WriteFile(marker, nil, 0o600))
		e.c.Close()
		for range 2 {
			e.exec(`UPDATE homes SET epoch = epoch + 1`)
			e.connect()
			e.c.adopt(bg)
			e.c.Close()
		}
		e.connect()
		next = e.copyDir(repo)
		if _, err := os.Stat(filepath.Join(next, "kept")); err != nil {
			t.Fatal("the copy was built again", err)
		}

		// Another server is the home: this one has no copy to give.
		e.exec(`UPDATE homes SET server_id = $1, epoch = epoch + 1`, make([]byte, 16))
		if _, err := e.c.Open(bg, repo); !errors.Is(err, db.ErrUnavailable) {
			t.Fatal("open without the home:", err)
		}
	})
}

// post sends one request of upload-pack and gives the answer.
func (e *served) post(name, protocol string, body []byte, zipped bool) []byte {
	e.t.Helper()
	if zipped {
		var out bytes.Buffer
		z := gzip.NewWriter(&out)
		z.Write(body)
		e.must(z.Close())
		body = out.Bytes()
	}
	r, err := http.NewRequest("POST", e.web.URL+"/"+name+".git/git-upload-pack", bytes.NewReader(body))
	e.must(err)
	r.SetBasicAuth("git", e.token)
	r.Header.Set("Git-Protocol", protocol)
	if zipped {
		r.Header.Set("Content-Encoding", "gzip")
	}
	res, err := http.DefaultClient.Do(r)
	e.must(err)
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	e.must(err)
	if res.StatusCode != http.StatusOK {
		e.t.Fatalf("status %d: %s", res.StatusCode, out)
	}
	return out
}

func fetchV2(lines ...string) []byte {
	b := pkt("command=fetch\n") + pkt("object-format=sha1\n") + "0001"
	for _, l := range lines {
		b += pkt(l + "\n")
	}
	return []byte(b + "0000")
}

func fetchV0(want string, rest []string, haves []string) []byte {
	b := pkt("want " + want + " multi_ack_detailed side-band-64k thin-pack ofs-delta shallow deepen-since filter object-format=sha1\n")
	for _, l := range rest {
		b += pkt(l + "\n")
	}
	b += "0000"
	for _, h := range haves {
		b += pkt("have " + h + "\n")
	}
	return []byte(b + pkt("done\n"))
}

// answer is what a fetch gave without the progress, whose text and pieces
// differ from run to run.
func answer(t *testing.T, b []byte) string {
	t.Helper()
	var lines, pack strings.Builder
	for len(b) > 0 {
		n, err := strconv.ParseUint(string(b[:min(4, len(b))]), 16, 32)
		if err != nil || len(b) < int(max(n, 4)) {
			t.Fatalf("not packets: %q", b)
		}
		switch line := b[min(4, n):n]; {
		case len(line) == 0:
		case line[0] == 1:
			pack.Write(line[1:])
		case line[0] != 2:
			lines.Write(line)
		}
		b = b[max(n, 4):]
	}
	return lines.String() + pack.String()
}

func TestForkSeesNoPrivateCommits(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := e.repo("ana/src")
		base := e.commit(source, "base", map[string]string{"a": "public\n", "d/b": "public too\n"})
		e.set(source, "refs/heads/main", format.ID{}, base)
		var fork format.RowID
		e.tx(func(tx *sql.Tx) (err error) {
			fork, err = e.s.ForkRepo(bg, tx, e.ana, source, store.RepoRow{Owner: "ana", Name: "fork", Server: e.server})
			return err
		})
		secret := e.commit(source, "secret", map[string]string{"private/key": "hunter2\n"}, base)
		e.set(source, "refs/heads/main", base, secret)
		tagID, tag := e.annotated(source, "private", secret)
		_ = tagID

		public, hidden := e.git(base, source), e.git(secret, source)
		sourceDir := e.copyDir(source)
		ids := []string{hidden, tag.String(), trimmed(t, sourceDir, "rev-parse", hidden+"^{tree}"),
			trimmed(t, sourceDir, "rev-parse", hidden+":private"), trimmed(t, sourceDir, "rev-parse", hidden+":private/key")}
		unknown := strings.Repeat("ab", 20)

		// What the rows allow is what git reaches.
		reachable := func(repo format.RowID, list []string) []bool {
			gits := make([]format.GitID, len(list))
			for i, s := range list {
				_, err := hex.Decode(gits[i][:], []byte(s))
				e.must(err)
			}
			out, err := e.s.Reachable(bg, repo, gits)
			e.must(err)
			return out
		}
		forkDir := e.copyDir(fork)
		for repo, dir := range map[format.RowID]string{source: sourceDir, fork: forkDir} {
			var all []string
			for line := range strings.Lines(taltest.Git(t, dir, "rev-list", "--objects", "--all")) {
				all = append(all, strings.Fields(line)[0])
			}
			if i := slices.Index(reachable(repo, all), false); i >= 0 {
				t.Fatal("an object that the refs reach is refused:", all[i])
			}
		}
		if got := reachable(fork, append(slices.Clone(ids), unknown, format.GitHash("tree", nil).String())); !slices.Equal(got, []bool{false, false, false, false, false, false, true}) {
			t.Fatal("the fork may show:", got)
		}

		work := t.TempDir()
		taltest.Git(t, work, "clone", "--quiet", e.url("ana/fork"), "f")
		dir := filepath.Join(work, "f")
		if got := trimmed(t, dir, "rev-list", "--all"); got != public {
			t.Fatal("the fork gives", got)
		}
		fsck(t, dir)
		fsck(t, forkDir)
		if _, err := stock(t, forkDir, "cat-file", "-e", hidden); err == nil {
			t.Fatal("the copy of the fork holds the secret")
		}
		for _, id := range ids {
			for _, protocol := range []string{"0", "2"} {
				out, err := stock(t, dir, "-c", "protocol.version="+protocol, "fetch", e.url("ana/fork"), id)
				if err == nil || !strings.Contains(out, "not our ref "+id) {
					t.Fatalf("protocol %s, want %s: %v %s", protocol, id, err, out)
				}
			}
			for _, zipped := range []bool{false, true} {
				for protocol, body := range map[string][]byte{"version=2": fetchV2("want "+id, "done"), "version=0": fetchV0(id, nil, nil)} {
					want := pkt("ERR upload-pack: not our ref " + id + "\n")
					if got := e.post("ana/fork", protocol, body, zipped); string(got) != want {
						t.Fatalf("%s: %q", protocol, got)
					}
				}
			}
		}
		// The source gives them.
		taltest.Git(t, dir, "fetch", "--quiet", e.url("ana/src"), hidden)

		// A shallow or a have line with a private commit answers like one with
		// an id that does not exist.
		for name, request := range map[string]func(id string) (string, []byte){
			"shallow v2": func(id string) (string, []byte) {
				return "version=2", fetchV2("thin-pack", "want "+public, "shallow "+id, "deepen 2147483647", "done")
			},
			"shallow v0": func(id string) (string, []byte) {
				return "version=0", fetchV0(public, []string{"shallow " + id, "deepen 2147483647"}, nil)
			},
			"have v2": func(id string) (string, []byte) {
				return "version=2", fetchV2("thin-pack", "want "+public, "have "+id, "done")
			},
			"have v0": func(id string) (string, []byte) { return "version=0", fetchV0(public, nil, []string{id}) },
		} {
			protocol, a := request(hidden)
			_, b := request(unknown)
			// The copy of the source holds the secret, so git itself would act on it.
			ask := func(repo string, request []byte) string { return answer(t, e.post(repo, protocol, request, false)) }
			got, want := ask("ana/fork", a), ask("ana/fork", b)
			if got != want || !strings.Contains(got, "PACK") {
				t.Errorf("%s: %q and %q", name, got, want)
			}
			if strings.HasPrefix(name, "have") && ask("ana/src", a) == ask("ana/src", b) {
				t.Errorf("%s: the source does not see its own id, so the test proves nothing", name)
			}
		}

		// A draft of the fork is fetched by its id, made for this request.
		draft := e.commit(fork, "draft", map[string]string{"new/file": "draft\n"}, base)
		id := e.git(draft, fork)
		taltest.Git(t, dir, "fetch", "--quiet", e.url("ana/fork"), id)
		if got := taltest.Git(t, dir, "cat-file", "-p", id+":new/file"); got != "draft\n" {
			t.Fatalf("the draft: %q", got)
		}
		fsck(t, forkDir)
	})
}

func TestGitDoor(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		a := e.commit(repo, "a", map[string]string{"f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, a)
		var bob access.NewToken
		e.tx(func(tx *sql.Tx) error {
			if _, err := access.PrincipalCreate(bg, tx, e.ana, access.PrincipalCreateInput{Kind: "person", Name: "bob"}); err != nil {
				return err
			}
			var err error
			bob, err = access.TokenCreate(bg, tx, e.ana, access.TokenCreateInput{For: "bob", Label: "bob", Seconds: 3600})
			return err
		})

		get := func(path, password string) (int, string, http.Header) {
			r, err := http.NewRequest("GET", e.web.URL+path, nil)
			e.must(err)
			if password != "" {
				r.SetBasicAuth("x", password)
			}
			res, err := http.DefaultClient.Do(r)
			e.must(err)
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			e.must(err)
			return res.StatusCode, strings.TrimSpace(string(body)), res.Header
		}
		const list = "/ana/r.git/info/refs?service=git-upload-pack"
		refused := func(path, password string, status int, text string) {
			t.Helper()
			got, body, header := get(path, password)
			if got != status || body != text {
				t.Errorf("%s: %d %q, not %d %q", path, got, body, status, text)
			}
			if status == 401 && header.Get("WWW-Authenticate") != `Basic realm="Talea"` {
				t.Errorf("%s: no WWW-Authenticate", path)
			}
			if status == 503 && header.Get("Retry-After") == "" {
				t.Errorf("%s: no Retry-After", path)
			}
		}
		refused(list, "", 401, "login needed")
		refused(list, "tal_nothing", 401, "the token is not valid")
		refused(list, bob.Token, 404, "no such repository, or you may not read it")
		refused("/ana/none.git/info/refs?service=git-upload-pack", e.token, 404, "no such repository, or you may not read it")
		refused("/ana/r.git/info/refs", e.token, 403, "use a git client with the smart HTTP protocol")
		refused("/ana/r.git/info/refs?service=git-receive-pack", e.token, 403, "this server does not take pushes yet")
		// The name in any case, with and without ".git".
		for _, path := range []string{list, "/Ana/R/info/refs?service=git-upload-pack"} {
			if status, body, _ := get(path, e.token); status != 200 || !strings.HasPrefix(body, "001e# service=git-upload-pack\n0000") {
				t.Fatal(path, status, body)
			}
		}
		// The same refusals after the list are git answers.
		post := func(password string, body []byte) string {
			r, err := http.NewRequest("POST", e.web.URL+"/ana/r.git/git-upload-pack", bytes.NewReader(body))
			e.must(err)
			if password != "" {
				r.SetBasicAuth("x", password)
			}
			res, err := http.DefaultClient.Do(r)
			e.must(err)
			defer res.Body.Close()
			out, err := io.ReadAll(res.Body)
			e.must(err)
			if res.StatusCode != 200 {
				t.Fatal(res.StatusCode, string(out))
			}
			return string(out)
		}
		tip := e.git(a, repo)
		for password, text := range map[string]string{"": "login needed", bob.Token: "no such repository, or you may not read it"} {
			if got := post(password, fetchV2("want "+tip, "done")); got != pkt("ERR "+text+"\n") {
				t.Errorf("post: %q", got)
			}
		}
		if got := post(e.token, []byte("0000")); got != "" {
			t.Errorf("the probe of git: %q", got)
		}
		for _, body := range []string{"zzzz", "0003", "00", "0009want", pkt("command=object-info\n") + "0000", pkt("want 12\n"),
			string(fetchV2("want "+tip, "done")) + pkt("want "+tip)} {
			if got := post(e.token, []byte(body)); !strings.Contains(got, "ERR ") {
				t.Errorf("%q passed: %q", body, got)
			}
		}

		// A public repository is read without a login, if the server allows it.
		access.AnonymousRead = true
		defer func() { access.AnonymousRead = false }()
		refused(list, "", 401, "login needed")
		e.exec(`UPDATE repos SET visibility = 'public'`)
		work := t.TempDir()
		taltest.Git(t, work, "clone", "--quiet", e.web.URL+"/ana/r.git", "anon")
		fsck(t, filepath.Join(work, "anon"))

		e.exec(`UPDATE repos SET mode = 'removing'`)
		refused(list, e.token, 503, "data is being removed from this repository; try again in 10 minutes")
	})
}

func TestGitLimits(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		a := e.commit(repo, "a", map[string]string{"f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, a)
		body := fetchV2("want "+e.git(a, repo), "done")
		refusedWith := func(text string) {
			t.Helper()
			if got := string(e.post("ana/r", "version=2", body, false)); got != pkt("ERR "+text+"\n") {
				t.Errorf("%q, not %q", got, text)
			}
		}

		// All runs of the account are taken.
		var budgets []access.Budget
		e.tx(func(tx *sql.Tx) (err error) {
			budgets, err = access.Budgets(bg, tx, e.ana, "git_at_once", netip.Addr{})
			return err
		})
		var held []func()
		for {
			done, ok := e.c.Limiter.Hold("git_at_once", budgets)
			if !ok {
				break
			}
			held = append(held, done)
		}
		refusedWith("too many git operations at once for this account")
		for _, done := range held {
			done()
		}

		// 100 lists of refs at once.
		for range listsAtOnce {
			e.c.lists <- struct{}{}
		}
		r, err := http.NewRequest("GET", e.web.URL+"/ana/r.git/info/refs?service=git-upload-pack", nil)
		e.must(err)
		r.SetBasicAuth("git", e.token)
		res, err := http.DefaultClient.Do(r)
		e.must(err)
		res.Body.Close()
		if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") != "10" {
			t.Error("over the limit of lists:", res.Status, res.Header.Get("Retry-After"))
		}
		for range listsAtOnce {
			<-e.c.lists
		}

		// All slots of the server are taken: a list of refs needs none.
		defer func(d time.Duration) { slotWait = d }(slotWait)
		slotWait = 50 * time.Millisecond
		for range cap(e.c.slots.all) {
			e.c.slots.all <- struct{}{}
		}
		refusedWith(busyText)
		if got := e.post("ana/r", "version=2", []byte(pkt("command=ls-refs\n")+"00010000"), false); !bytes.Contains(got, []byte("refs/heads/main")) {
			t.Errorf("ls-refs: %q", got)
		}
		for range cap(e.c.slots.all) {
			<-e.c.slots.all
		}
		// One repository takes at most half.
		var releases []func()
		for range max(1, cap(e.c.slots.all)/2) {
			release, ok := e.c.slots.take(bg, repo)
			if !ok {
				t.Fatal("no slot")
			}
			releases = append(releases, release)
		}
		refusedWith(busyText)
		if release, ok := e.c.slots.take(bg, format.RowID{1}); !ok {
			t.Error("another repository got none")
		} else {
			release()
		}
		for _, release := range releases {
			release()
		}
		if got := e.post("ana/r", "version=2", body, false); !bytes.Contains(got, []byte("PACK")) {
			t.Fatalf("after the slots are free: %q", got)
		}

		// A client that stops within its request is cut.
		defer func(d time.Duration) { quiet = d }(quiet)
		quiet = 200 * time.Millisecond
		conn, err := net.Dial("tcp", e.web.Listener.Addr().String())
		e.must(err)
		defer conn.Close()
		fmt.Fprintf(conn, "POST /ana/r.git/git-upload-pack HTTP/1.1\r\nHost: x\r\nAuthorization: Basic %s\r\nContent-Length: 100\r\n\r\n0032want",
			basic(e.token))
		conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		answer, err := io.ReadAll(io.LimitReader(conn, 1<<10))
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			t.Fatalf("the server waits for a quiet client: %q", answer)
		}
		if !bytes.Contains(answer, []byte("ERR the request cannot be read")) {
			t.Errorf("a quiet client: %q", answer)
		}
		quiet = time.Minute

		// Ids that were never here count, and then no id is answered.
		e.tx(func(tx *sql.Tx) error {
			two := int64(2)
			return access.LimitSet(bg, tx, e.ana, access.LimitSetInput{Principal: "ana", Name: "unknown_ids_per_day", Value: &two})
		})
		for i := range 3 {
			id := strings.Repeat(fmt.Sprint(i+1), 40)
			text := "upload-pack: not our ref " + id
			if i == 2 {
				text = "too many unknown ids; try again tomorrow"
			}
			if got := string(e.post("ana/r", "version=2", fetchV2("want "+id, "done"), false)); got != pkt("ERR "+text+"\n") {
				t.Errorf("unknown id %d: %q", i, got)
			}
		}
		refusedWith("too many unknown ids; try again tomorrow")
	})
}

func basic(token string) string {
	r, _ := http.NewRequest("GET", "/", nil)
	r.SetBasicAuth("x", token)
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Basic ")
}

// Every program that writes refs holds the lock of data_dir (servers.md).
func TestRefWritersHoldTheLock(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		lock, err := os.Create(filepath.Join(e.data, "lock"))
		e.must(err)
		defer lock.Close()
		e.c.Lock = lock
		real, err := exec.LookPath("git")
		e.must(err)
		bin, seen := t.TempDir(), filepath.Join(t.TempDir(), "seen")
		e.must(os.WriteFile(filepath.Join(bin, "git"), fmt.Appendf(nil, `#!/bin/sh
for a in "$@"; do case "$a" in update-ref|symbolic-ref) echo "$a $(readlink /proc/self/fd/3)" >>%q;; esac; done
exec %q "$@"
`, seen, real), 0o700))
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		repo := e.repo("ana/r")
		a := e.commit(repo, "a", map[string]string{"f": "1\n"})
		e.copyDir(repo)
		e.set(repo, "refs/heads/main", format.ID{}, a)
		out, err := os.ReadFile(seen)
		e.must(err)
		if !strings.Contains(string(out), "update-ref "+lock.Name()) || !strings.Contains(string(out), "symbolic-ref "+lock.Name()) {
			t.Fatalf("without the lock:\n%s", out)
		}
		for line := range strings.Lines(string(out)) {
			if !strings.HasSuffix(line, lock.Name()+"\n") {
				t.Errorf("without the lock: %s", line)
			}
		}
	})
}

// TestCopyCrashChild is the server that TestCopyCrash kills.
func TestCopyCrashChild(t *testing.T) {
	point := os.Getenv("TAL_CRASH")
	if point == "" {
		return
	}
	os.Setenv("TAL_TEST_KILL", point+":1")
	taltest.SetHook()
	repo, next, old := format.RowID{}, format.ID{}, format.ID{}
	words := strings.Fields(os.Getenv("TAL_CRASH_IDS"))
	for i, to := range [][]byte{repo[:], old[:], next[:]} {
		if _, err := hex.Decode(to, []byte(words[i])); err != nil {
			t.Fatal(err)
		}
	}
	d, err := db.Open(bg, os.Getenv("TAL_CRASH_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	s := store.New(d, os.Getenv("TAL_CRASH_DIR"))
	ana := &access.Caller{Via: "http"}
	var id []byte
	if err := d.Read.QueryRow(`SELECT principal_id FROM principals WHERE name='ana'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	ana.Principal, ana.For = format.RowID(id), format.RowID(id)
	c := New(bg, Config{DB: d, Store: s, Limiter: access.NewLimiter(), DataDir: os.Getenv("TAL_CRASH_DIR"), Server: format.RowID{9}})
	switch point {
	case "rebuild.temp_ready", "rebuild.renamed":
		_, err = c.Open(bg, repo)
	case "land.objects_in_copy":
		if _, err = c.Open(bg, repo); err == nil {
			_, err = c.Bring(bg, repo, false, next)
		}
	default:
		if _, err = c.Open(bg, repo); err != nil {
			break
		}
		// main moves, feat goes and feat/x comes: two transactions of git.
		if _, err = c.Bring(bg, repo, false, next); err != nil {
			break
		}
		var out []store.Moved
		out, err = s.MoveRefs(bg, store.MoveCall{Repo: repo, Caller: ana, Epoch: 1, Via: "http", Atomic: true, Moves: []store.Move{
			move("refs/heads/feat", old, format.ID{}), move("refs/heads/feat/x", format.ID{}, next), move("refs/heads/main", old, next)}})
		if err == nil {
			err = c.Sync(bg, repo, out[len(out)-1].EventNo)
		}
	}
	t.Fatal("not killed:", err)
}

func TestCopyCrash(t *testing.T) {
	for _, point := range []string{"move.in_tx", "move.committed", "copy.deletes_done", "copy.refs_set", "move.shown",
		"land.objects_in_copy", "rebuild.temp_ready", "rebuild.renamed"} {
		t.Run(point, func(t *testing.T) {
			eachServed(t, func(t *testing.T, e *served) {
				repo := e.repo("ana/r")
				a := e.commit(repo, "a", map[string]string{"f": "1\n"})
				b := e.commit(repo, "b", map[string]string{"f": "2\n", "g": "g\n"}, a)
				e.set(repo, "refs/heads/main", format.ID{}, a)
				e.set(repo, "refs/heads/feat", format.ID{}, a)
				if strings.HasPrefix(point, "rebuild.") {
					e.must(os.RemoveAll(filepath.Join(e.data, "git")))
				}
				e.c.Close()

				ctx, cancel := context.WithTimeout(bg, 90*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCopyCrashChild$")
				cmd.Env = append(os.Environ(), "TAL_CRASH="+point, "TAL_CRASH_DSN="+e.dsn, "TAL_CRASH_DIR="+e.data,
					fmt.Sprintf("TAL_CRASH_IDS=%s %s %s", repo, a, b))
				out, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					t.Fatalf("the child did not die at %s: %v\n%s", point, err, out)
				}

				// The next start of the server: the next epoch, then the repair.
				e.exec(`UPDATE homes SET epoch = epoch + 1`)
				e.connect()
				ctx, stop := context.WithCancel(bg)
				kept := make(chan struct{})
				go func() { defer close(kept); e.c.KeepCurrent(ctx) }()
				defer func() { stop(); <-kept }()
				dir := e.copyDir(repo)

				tips, err := e.s.RefTips(bg, repo)
				e.must(err)
				var want []string
				for name, id := range tips {
					want = append(want, id.String()+" "+name+"\n")
				}
				slices.SortFunc(want, func(x, y string) int { return strings.Compare(x[41:], y[41:]) })
				if got := taltest.Git(t, dir, "for-each-ref", "--format=%(objectname) %(refname)"); got != strings.Join(want, "") {
					t.Fatalf("after the repair:\n%s\nrows:\n%s", got, strings.Join(want, ""))
				}
				var last, shown int64
				e.must(e.d.Read.QueryRowContext(bg, `SELECT event_no, event_shown FROM repos`).Scan(&last, &shown))
				if last != shown {
					t.Fatalf("events %d, shown %d", last, shown)
				}
				fsck(t, dir)
				if left, _ := filepath.Glob(filepath.Join(e.data, "git", "*", "*.tmp")); len(left) != 0 {
					t.Error("left:", left)
				}
				work := t.TempDir()
				taltest.Git(t, work, "clone", "--quiet", e.url("ana/r"), "c")
				fsck(t, filepath.Join(work, "c"))
			})
		})
	}
}

func FuzzWants(f *testing.F) {
	id := strings.Repeat("a", 40)
	f.Add(fetchV2("want "+id, "have "+id, "done"), true)
	f.Add(fetchV0(id, []string{"shallow " + id}, []string{id}), false)
	f.Add([]byte("0004000000010003ffff"), true)
	f.Fuzz(func(t *testing.T, body []byte, v2 bool) {
		command, ids, err := parseUpload(body, v2)
		if err != nil {
			return
		}
		if v2 && len(body) > 0 && command != "ls-refs" && command != "fetch" {
			t.Fatalf("an unknown command passed: %q", body)
		}
		for _, a := range ids {
			if got, err := hex.DecodeString(string(body[a.at : a.at+40])); err != nil || !bytes.Equal(got, a.id[:]) {
				t.Fatalf("the id is not where it is said to be: %q", body)
			}
		}
	})
}

// A request that read the repository before a change of the default branch, and
// then waited for the copy, does not set HEAD back.
func TestStaleRequestKeepsHead(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		e.set(repo, "refs/heads/main", format.ID{}, e.commit(repo, "one", map[string]string{"a": "1\n"}))
		dir := e.copyDir(repo)
		before, err := e.c.info(bg, repo)
		e.must(err)
		trunk := "refs/heads/trunk"
		_, err = e.s.RepoSet(bg, e.ana, store.RepoSetInput{Repo: "ana/r", DefaultBranch: &trunk})
		e.must(err)
		e.copyDir(repo)
		_, err = e.c.ready(bg, before)
		e.must(err)
		if got := trimmed(t, dir, "symbolic-ref", "HEAD"); got != trunk {
			t.Error("HEAD is", got)
		}
	})
}

// repo_set changes HEAD of an open copy, and the copy of a deleted repository
// still gets its moves.
func TestCopyFollowsRepoChanges(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		one := e.commit(repo, "one", map[string]string{"a": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, one)
		dir := e.copyDir(repo)
		trunk := "refs/heads/trunk"
		_, err := e.s.RepoSet(bg, e.ana, store.RepoSetInput{Repo: "ana/r", DefaultBranch: &trunk})
		e.must(err)
		e.copyDir(repo)
		if got := trimmed(t, dir, "symbolic-ref", "HEAD"); got != trunk {
			t.Error("HEAD is", got)
		}

		e.refs(repo, nil, move("refs/heads/trunk", format.ID{}, one)) // the copy is behind
		_, err = e.s.RepoDelete(bg, e.ana, store.RepoGetInput{Repo: "ana/r"})
		e.must(err)
		e.copyDir(repo)
		last, shown, _, err := e.s.Hidden(bg, repo)
		e.must(err)
		if shown != last {
			t.Errorf("events shown to %d of %d", shown, last)
		}
	})
}

// purge_repo takes the rows and the copy on disk; so does a start that finds a
// copy without a repository.
func TestCopyPurge(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		e.set(repo, "refs/heads/main", format.ID{}, e.commit(repo, "one", map[string]string{"a": "1\n"}))
		dir := filepath.Dir(e.copyDir(repo)) // data_dir/git/<repo>/<epoch>
		dir = filepath.Dir(dir)
		_, err := e.s.RepoDelete(bg, e.ana, store.RepoGetInput{Repo: "ana/r"})
		e.must(err)
		e.tx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(bg, `UPDATE jobs SET run_after=0 WHERE kind='purge_repo'`)
			return err
		})
		j, err := e.s.TakeJob(bg, "purge_repo")
		e.must(err)
		e.must(e.s.RunJob(bg, j, e.c.Purge))
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Error("the copy stays:", err)
		}

		e.must(os.MkdirAll(dir, 0o700))
		e.c.adopt(bg)
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Error("the stray copy stays:", err)
		}
	})
}

// A fork borrows from the base of its pool. It copies nothing of what the base
// has, and shows nothing of it that its own rows do not.
func TestCopyForkBorrows(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := e.repo("ana/src")
		base := e.commit(source, "base", map[string]string{"a": "one\n"})
		e.set(source, "refs/heads/main", format.ID{}, base)
		secret := e.commit(source, "secret", map[string]string{"key": "hunter2\n"}, base)
		e.set(source, "refs/heads/secret", format.ID{}, secret)
		hidden := e.git(secret, source)
		dev := e.commit(source, "dev", map[string]string{"a": "dev\n"}, base)
		e.set(source, "refs/heads/dev", format.ID{}, dev)

		run := func(kind string) {
			t.Helper()
			works := map[string]func(context.Context, *store.Job) (time.Duration, error){"base": e.c.Base,
				"git_copy": e.c.ForkCopy, "repack": e.c.Repack, "split_pool": e.s.Work, "unborrow": e.c.Unborrow}
			j, err := e.s.TakeJob(bg, kind)
			e.must(err)
			if j == nil {
				t.Fatal("no job", kind)
			}
			e.must(e.s.RunJob(bg, j, works[kind]))
		}
		fork := func(name string) (format.RowID, string) {
			t.Helper()
			r, err := e.s.RepoFork(bg, e.ana, e.server, store.RepoForkInput{Repo: "ana/src", To: name})
			e.must(err)
			return r.ID, r.Repo
		}

		first, _ := fork("ana/one")
		// The copy waits for the base, and the events with it.
		run("git_copy")
		if _, err := e.c.Open(bg, first); !errors.Is(err, db.ErrUnavailable) {
			t.Error("open before the base is there:", err)
		}
		run("base")
		e.tx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(bg, `UPDATE jobs SET run_after=0 WHERE kind='git_copy'`)
			return err
		})
		run("git_copy")
		last, shown, _, err := e.s.Hidden(bg, first)
		e.must(err)
		if shown != last || last != 4 {
			t.Errorf("events shown to %d of %d", shown, last)
		}
		dir := e.copyDir(first)
		alternates, err := os.ReadFile(filepath.Join(dir, "objects", "info", "alternates"))
		e.must(err)
		packs, err := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.pack"))
		e.must(err)
		if len(packs) != 0 {
			t.Error("the fork has objects of its own:", packs)
		}
		fsck(t, dir)

		// The second fork does not get the deleted branch, though the base has it.
		e.set(source, "refs/heads/secret", secret, format.ID{})
		second, name := fork("ana/two")
		if j, err := e.s.TakeJob(bg, "base"); j != nil || err != nil {
			t.Error("a second base:", err)
		}
		run("git_copy")
		other := e.copyDir(second)
		if b, err := os.ReadFile(filepath.Join(other, "objects", "info", "alternates")); err != nil || string(b) != string(alternates) {
			t.Error("the second fork borrows elsewhere:", err)
		}
		work := t.TempDir()
		taltest.Git(t, work, "clone", "--quiet", e.url(name), "c")
		clone := filepath.Join(work, "c")
		if out, err := stock(t, clone, "fetch", "origin", hidden); err == nil {
			t.Error("fetched a hidden commit:", out)
		}
		// Nor may a push name what only the base has.
		if out, err := stock(t, clone, "push", "origin", hidden+":refs/heads/mine"); err == nil {
			t.Error("pushed a hidden commit:", out)
		}

		// The repack of a fork copies nothing out of the base.
		commit := e.commit(second, "own", map[string]string{"a": "two\n"}, base)
		e.set(second, "refs/heads/main", base, commit)
		e.tx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(bg, `DELETE FROM jobs WHERE kind='repack'`)
			return err
		})
		e.must(e.s.RepackDue(bg, second))
		run("repack")
		fsck(t, other)
		if count := trimmed(t, other, "count-objects", "-v"); !strings.Contains(count, "in-pack: 3\n") {
			t.Error("the fork copied its base:", count)
		}

		// A fetch that began before a branch went still finds what it reads.
		side := e.commit(second, "side", map[string]string{"a": "side\n"}, commit)
		e.set(second, "refs/heads/side", format.ID{}, side)
		// And one on a commit that only the base holds, once dev has left it.
		young := e.commit(second, "young", map[string]string{"a": "young\n"}, dev)
		e.set(second, "refs/heads/young", format.ID{}, young)
		youngGit := e.git(young, second)
		e.set(second, "refs/heads/dev", dev, format.ID{})
		e.set(second, "refs/heads/young", young, format.ID{})
		_, err = e.c.Open(bg, second)
		e.must(err)
		done := e.c.Reading(second)
		e.set(second, "refs/heads/side", side, format.ID{})

		// A fork that leaves the pool borrows nothing any more.
		public := "public"
		_, err = e.s.RepoSet(bg, e.ana, store.RepoSetInput{Repo: "ana/two", Visibility: &public,
			ConfirmForks: []string{source.String(), first.String()}})
		e.must(err)
		run("split_pool")
		ran := make(chan struct{})
		go func() {
			defer close(ran)
			run("unborrow")
		}()
		select {
		case <-ran:
			t.Error("unborrow did not wait for the run that reads")
		case <-time.After(time.Second):
		}
		done()
		<-ran
		if _, err := os.Stat(filepath.Join(other, "objects", "info", "alternates")); !errors.Is(err, fs.ErrNotExist) {
			t.Error("still borrows:", err)
		}
		fsck(t, other)
		again := t.TempDir()
		taltest.Git(t, again, "clone", "--quiet", e.url(name), "c")
		// A commit that the copy still serves comes with its history.
		if out, err := stock(t, filepath.Join(again, "c"), "fetch", "origin", youngGit); err != nil {
			t.Error("fetch a commit that left its branch:", out)
		}

		// A base without a row goes once no copy borrows from it.
		bases := func() int {
			dirs, err := os.ReadDir(filepath.Join(e.data, "git", "base"))
			e.must(err)
			return len(dirs)
		}
		e.tx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(bg, `DELETE FROM snapshots`)
			return err
		})
		e.c.dropBases(bg)
		if bases() != 1 {
			t.Error("a base that copies borrow from is gone")
		}
		for _, repo := range []format.RowID{first, second} {
			e.must(os.RemoveAll(filepath.Join(e.data, "git", repo.String())))
		}
		e.c.dropBases(bg)
		if bases() != 0 {
			t.Error("an unused base stays")
		}
	})
}

// A move that comes after a request has asked does not hold it back
// (events.md, "Is the copy current?"): under load such moves never stop.
func TestReadyLeavesLaterMoves(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/shop")
		first := e.commit(repo, "one", map[string]string{"a": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, first)
		info, err := e.c.info(bg, repo)
		e.must(err)
		want := e.refs(repo, nil, move("refs/heads/old", format.ID{}, first))
		g := e.c.copyOf(repo)
		g.mu.Lock()
		ready := make(chan error, 1)
		go func() { _, err := e.c.ready(bg, info); ready <- err }()
		// The run is registered after ready has read what it waits for.
		for queued := false; !queued; time.Sleep(time.Millisecond) {
			g.at.Lock()
			queued = len(g.live) > 0
			g.at.Unlock()
		}
		// What a call ahead in the queue does: it shows the move that ready wants.
		e.must(e.c.sync(bg, g, repo, want))
		e.refs(repo, nil, move("refs/heads/later", format.ID{}, first))
		g.mu.Unlock()
		e.must(<-ready)
		if _, shown, _, err := e.s.Hidden(bg, repo); err != nil || shown != want {
			t.Error("shown", shown, "want", want, err)
		}
		// The next request gets the later move.
		_, err = e.c.ready(bg, info)
		e.must(err)
		if last, shown, _, err := e.s.Hidden(bg, repo); err != nil || shown != last || last == want {
			t.Error("shown", shown, "last", last, err)
		}
	})
}

// A copy that needs no work is given while another holds its mutex; every other
// one waits for it.
func TestReadyCurrentCopyDoesNotWait(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/shop")
		first := e.commit(repo, "one", map[string]string{"a": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, first)
		dir := e.copyDir(repo)
		info, err := e.c.info(bg, repo)
		e.must(err)
		g := e.c.copyOf(repo)
		g.mu.Lock()
		got, err := e.c.ready(bg, info)
		g.mu.Unlock()
		if err != nil || got != dir {
			t.Fatal("ready of a current copy:", got, err)
		}
		waits := func(why string) {
			t.Helper()
			info, err := e.c.info(bg, repo)
			e.must(err)
			g.mu.Lock()
			ready := make(chan error, 1)
			go func() { _, err := e.c.ready(bg, info); ready <- err }()
			// Only a ready that queues for the mutex registers a run.
			for queued := false; !queued; time.Sleep(time.Millisecond) {
				select {
				case err := <-ready:
					g.mu.Unlock()
					t.Fatal(why, "did not wait:", err)
				default:
				}
				g.at.Lock()
				queued = len(g.live) > 0
				g.at.Unlock()
			}
			g.mu.Unlock()
			e.must(<-ready)
		}
		e.exec(`UPDATE repos SET mode='removing' WHERE repo_id=$1`, repo[:])
		waits("a removal")
		e.exec(`UPDATE repos SET mode='normal' WHERE repo_id=$1`, repo[:])
		trunk := "refs/heads/trunk"
		_, err = e.s.RepoSet(bg, e.ana, store.RepoSetInput{Repo: "ana/shop", DefaultBranch: &trunk})
		e.must(err)
		waits("a new default branch")
		e.refs(repo, nil, move("refs/heads/old", format.ID{}, first))
		waits("a hidden move")
		e.exec(`UPDATE homes SET epoch=epoch+1 WHERE repo_id=$1`, repo[:])
		waits("another epoch")
	})
}
