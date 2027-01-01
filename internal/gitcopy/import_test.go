package gitcopy

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

var credentialKeyForTest = bytes.Repeat([]byte{7}, 32)

func (e *served) importer(hosts ...string) *Importer {
	e.t.Helper()
	im, err := NewImporter(bg, e.c, credentialKeyForTest, hosts)
	e.must(err)
	return im
}

// runJob runs the job of an import once, and says whether there was one.
func (e *served) runJob(im *Importer) (ran bool, err error) {
	e.t.Helper()
	j, err := e.s.TakeJob(bg, "import")
	e.must(err)
	if j == nil {
		return false, nil
	}
	return true, e.s.RunJob(bg, j, im.Run)
}

// finished runs the job and gives the row and its report.
func (e *served) finished(im *Importer, name string) (store.Import, importReport) {
	e.t.Helper()
	ran, err := e.runJob(im)
	e.must(err)
	if !ran {
		e.t.Fatal("no import job")
	}
	row, err := e.s.ImportGet(bg, e.ana, store.ImportInput{Repo: name})
	e.must(err)
	var r importReport
	e.must(json.Unmarshal(row.Report, &r))
	if row.State != "done" && row.State != "failed" || row.FinishedAt == nil || row.Progress != nil {
		e.t.Fatalf("row after a run: %+v", row)
	}
	return row, r
}

func (e *served) wantDone(im *Importer, name string) importReport {
	e.t.Helper()
	row, r := e.finished(im, name)
	if row.State != "done" || r.Result != "done" {
		e.t.Fatalf("import: %s %s", row.State, row.Report)
	}
	return r
}

func (e *served) wantFailed(im *Importer, name, reason string) *problem {
	e.t.Helper()
	row, r := e.finished(im, name)
	if row.State != "failed" || r.Problem == nil || r.Problem.Reason != reason {
		e.t.Fatalf("want a failure %q: %s %s", reason, row.State, row.Report)
	}
	return r.Problem
}

func (e *served) bundle(im *Importer, name string, repo format.RowID, source string) {
	e.t.Helper()
	file := filepath.Join(e.t.TempDir(), "b")
	taltest.Git(e.t, source, "bundle", "create", "-q", file, "HEAD", "--branches", "--tags")
	f, err := os.Open(file)
	e.must(err)
	defer f.Close()
	info, err := f.Stat()
	e.must(err)
	_, err = im.Bundle(bg, e.ana, name, repo, f, info.Size())
	e.must(err)
}

// generated makes a repository with what an import has to keep, and what it has
// to leave out.
func generated(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) string { return strings.TrimSpace(taltest.Git(t, dir, args...)) }
	write := func(name, text string) {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(message string) {
		git("add", "-A")
		git("commit", "-q", "-m", message)
	}
	git("init", "-q", "-b", "trunk")
	write("a.txt", "one\n")
	write("dir/sub/b.txt", "b\n")
	commit("one")
	git("checkout", "-q", "-b", "side")
	write("side.txt", "side\n")
	commit("side")
	git("checkout", "-q", "trunk")
	write("a.txt", "two\n")
	commit("two")
	git("merge", "-q", "--no-ff", "-m", "merge", "side")
	git("tag", "light")
	git("tag", "-a", "-m", "release", "v1")
	git("tag", "-a", "-m", "a tag of a tag", "v1-again", "v1")
	git("tag", "onfile", "HEAD:a.txt")
	git("tag", "-a", "-m", "a tree", "ontree", "HEAD^{tree}")
	git("update-ref", "refs/heads/"+strings.Repeat("a", 40), "HEAD")
	git("update-ref", "refs/notes/commits", "HEAD")
	git("update-ref", "refs/pull/1/head", "HEAD")
	return dir
}

var imported = []string{"refs/heads/side", "refs/heads/trunk", "refs/tags/light", "refs/tags/v1", "refs/tags/v1-again"}

// same clones name from the server and compares every ref and the whole
// history with the source.
func (e *served) same(source, name string, refs []string) string {
	e.t.Helper()
	clone := filepath.Join(e.t.TempDir(), "clone")
	taltest.Git(e.t, ".", "clone", "-q", "--mirror", e.url(name), clone)
	fsck(e.t, clone)
	got := trimmed(e.t, clone, "for-each-ref", "--format=%(refname)")
	if got != strings.Join(refs, "\n") {
		e.t.Fatalf("refs of the clone:\n%s\nwant:\n%s", got, strings.Join(refs, "\n"))
	}
	for _, ref := range refs {
		if a, b := trimmed(e.t, source, "rev-parse", ref), trimmed(e.t, clone, "rev-parse", ref); a != b {
			e.t.Errorf("%s: %s in the source, %s here", ref, a, b)
		}
		if a, b := trimmed(e.t, source, "log", "--format=raw", ref, "--"), trimmed(e.t, clone, "log", "--format=raw", ref, "--"); a != b {
			e.t.Errorf("log of %s:\n%s\nwant:\n%s", ref, b, a)
		}
	}
	return clone
}

// import.md: an import stops when less than 10 % of the disk is free.
func TestImportFullDisk(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		share := diskShare
		diskShare = func(string) (float64, error) { return 0.09, nil }
		defer func() { diskShare = share }()
		repo := e.repo("ana/app")
		im := e.importer()
		e.bundle(im, "ana/app", repo, generated(t))
		e.wantFailed(im, "ana/app", "disk")
	})
}

func TestImportBundle(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		repo := e.repo("ana/app")
		im := e.importer()

		e.bundle(im, "ana/app", repo, source)
		// A second bundle cannot take the place of the one that waits.
		if _, err := im.Bundle(bg, e.ana, "ana/app", repo, strings.NewReader("x"), 1); !errors.Is(err, access.ErrConflict) {
			t.Error("a second bundle:", err)
		}
		r := e.wantDone(im, "ana/app")
		if r.Refs.Created != len(imported) || r.New.Commits != 4 || r.New.Tags != 2 || r.Source.DefaultBranch != "refs/heads/trunk" || r.Source.Bytes == 0 {
			t.Errorf("report: %+v", r)
		}
		skipped := map[string]string{}
		for _, s := range r.Skipped {
			skipped[s.Ref] = s.Reason
		}
		if len(skipped) != 3 || skipped["refs/heads/"+strings.Repeat("a", 40)] != "name" || skipped["refs/tags/onfile"] != "target" || skipped["refs/tags/ontree"] != "target" {
			t.Error("skipped:", skipped)
		}
		// The repository had no branch: the default branch is that of the source,
		// and it is protected in place of main.
		info, err := e.s.RepoByID(bg, repo)
		e.must(err)
		if info.DefaultBranch != "refs/heads/trunk" {
			t.Error("default branch:", info.DefaultBranch)
		}
		rules, err := e.s.RuleList(bg, e.ana, "ana/app")
		e.must(err)
		if len(rules) != 1 || rules[0].Ref != "refs/heads/trunk" || !rules[0].Protect {
			t.Errorf("rules: %+v", rules)
		}
		clone := e.same(source, "ana/app", imported)
		if head := trimmed(t, clone, "symbolic-ref", "HEAD"); head != "refs/heads/trunk" {
			t.Error("HEAD:", head)
		}
		left, _ := filepath.Glob(filepath.Join(e.data, "git", repo.String(), "*", "import*"))
		if len(left) != 0 {
			t.Error("left after the import:", left)
		}

		// Again: nothing new, and nothing is fetched.
		e.bundle(im, "ana/app", repo, source)
		r = e.wantDone(im, "ana/app")
		if r.Refs.Created != 0 || r.Refs.Moved != 0 || r.Refs.Unchanged != len(imported) || r.New.Commits != 0 || r.New.Contents != 0 {
			t.Errorf("again: %+v", r)
		}

		// A rewind and a new commit in the source move, nobody works here yet.
		taltest.Git(t, source, "reset", "-q", "--hard", "HEAD^")
		taltest.Git(t, source, "commit", "-q", "--allow-empty", "-m", "rewritten")
		e.bundle(im, "ana/app", repo, source)
		r = e.wantDone(im, "ana/app")
		if r.Refs.Moved != 1 || r.New.Commits != 1 || len(r.Kept) != 0 {
			t.Errorf("rewind: %+v", r)
		}
		e.same(source, "ana/app", imported)

		// Somebody here moves a branch and deletes one: both are kept as they are.
		here, err := e.s.MovedRefs(bg, repo)
		e.must(err)
		sideTip, trunk := *here["refs/heads/side"].ID, *here["refs/heads/trunk"].ID
		e.set(repo, "refs/heads/side", sideTip, trunk)
		var none format.ID
		e.set(repo, "refs/tags/light", *here["refs/tags/light"].ID, none)
		e.bundle(im, "ana/app", repo, source)
		r = e.wantDone(im, "ana/app")
		if len(r.Kept) != 2 || r.Kept[0].Ref != "refs/heads/side" || r.Kept[0].Here == "" || r.Kept[1].Ref != "refs/tags/light" || r.Kept[1].Here != "" {
			t.Errorf("kept: %+v", r.Kept)
		}

		// A protected branch is no longer free for the import.
		taltest.Git(t, source, "reset", "-q", "--hard", "HEAD^")
		e.bundle(im, "ana/app", repo, source)
		r = e.wantDone(im, "ana/app")
		if len(r.Refused) != 1 || r.Refused[0].Ref != "refs/heads/trunk" {
			t.Errorf("refused: %+v", r.Refused)
		}
		e.rows()
	})
}

// rows fails if a rule about the rows is broken.
func (e *served) rows() {
	e.t.Helper()
	faults, err := e.s.CheckRows(bg)
	e.must(err)
	if len(faults) != 0 {
		e.t.Error("row rules:", faults)
	}
}

// remote is a git server over HTTPS, with the protocol of git.
type remote struct {
	*httptest.Server
	root     string
	password string // "": open
	block    chan struct{}
	asked    chan struct{}
	// onlyPush: block holds pushes only, not the list of refs before them.
	onlyPush bool
}

func newRemote(t *testing.T) *remote {
	t.Helper()
	r := &remote{root: t.TempDir(), asked: make(chan struct{}, 100)}
	backend, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	r.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if r.password != "" {
			if user, password, ok := q.BasicAuth(); !ok || user != "ana" || password != r.password {
				w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		if rest, ok := strings.CutPrefix(q.URL.Path, "/moved/"); ok {
			http.Redirect(w, q, r.URL+"/moved.git/"+rest+"?"+q.URL.RawQuery, http.StatusMovedPermanently)
			return
		}
		if r.block != nil && q.Method == http.MethodPost && (!r.onlyPush || strings.HasSuffix(q.URL.Path, "/git-receive-pack")) {
			r.asked <- struct{}{}
			select {
			case <-r.block:
			case <-q.Context().Done():
			}
			return
		}
		(&cgi.Handler{Path: backend, Args: []string{"http-backend"}, Env: []string{
			"GIT_PROJECT_ROOT=" + r.root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=/nonexistent",
			"GIT_PROTOCOL=" + q.Header.Get("Git-Protocol"),
		}}).ServeHTTP(w, q)
	}))
	t.Cleanup(r.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: r.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	old := importCA
	importCA = ca
	t.Cleanup(func() { importCA = old })
	return r
}

func (r *remote) host() string { return r.Listener.Addr().String() }

// add serves a copy of source under name.
func (r *remote) add(t *testing.T, name, source string) string {
	t.Helper()
	dir := filepath.Join(r.root, name)
	taltest.Git(t, ".", "clone", "-q", "--mirror", source, dir)
	taltest.Git(t, dir, "config", "http.receivepack", "true")
	return dir
}

func (e *served) start(name, url string, password string) {
	e.t.Helper()
	in := store.ImportStartInput{Repo: name, URL: url}
	if password != "" {
		in.Credential = &store.ImportCredential{User: "ana", Password: password}
	}
	_, err := e.s.ImportStart(bg, e.ana, in, credentialKeyForTest)
	e.must(err)
}

func TestImportURL(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		r := newRemote(t)
		there := r.add(t, "app.git", source)
		r.add(t, "moved.git", source)
		r.password = "s3cret-password"
		e.repo("ana/app")

		// Without outgoing_hosts the address of this machine is refused.
		e.start("ana/app", r.URL+"/app.git", r.password)
		e.wantFailed(e.importer(), "ana/app", "address")
		im := e.importer(r.host())

		e.start("ana/app", r.URL+"/app.git", "wrong-password")
		p := e.wantFailed(im, "ana/app", "credential")
		if strings.Contains(p.Text, "wrong-password") {
			t.Error("the password is in the report:", p.Text)
		}

		// A redirect to the address with ".git" is followed once.
		e.start("ana/app", r.URL+"/moved", r.password)
		report := e.wantDone(im, "ana/app")
		if report.Refs.Created != len(imported) || report.OtherRefs["refs/notes"] != 1 || report.OtherRefs["refs/pull"] != 1 || report.Source.Bytes == 0 {
			t.Errorf("report: %+v", report)
		}
		row, err := e.s.ImportGet(bg, e.ana, store.ImportInput{Repo: "ana/app"})
		e.must(err)
		if row.URL != r.URL+"/moved" {
			t.Error("the row keeps the address of the call:", row.URL)
		}
		var credentials int
		e.must(e.d.Read.QueryRowContext(bg, `SELECT count(*) FROM imports WHERE credential IS NOT NULL`).Scan(&credentials))
		if credentials != 0 {
			t.Error("the credential stayed")
		}
		e.same(source, "ana/app", imported)

		// Only the new commit travels.
		taltest.Git(t, source, "commit", "-q", "--allow-empty", "-m", "more")
		taltest.Git(t, there, "fetch", "-q", source, "+refs/heads/trunk:refs/heads/trunk")
		e.start("ana/app", r.URL+"/app.git", r.password)
		report = e.wantDone(im, "ana/app")
		if report.Refs.Moved != 1 || report.New.Commits != 1 || report.New.Contents != 0 {
			t.Errorf("one more commit: %+v", report)
		}
		e.same(source, "ana/app", imported)
		e.rows()
	})
}

func TestImportRefused(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		r := newRemote(t)
		im := e.importer(r.host())

		// A tree with ".git" in it: no ref moves.
		bad := generated(t)
		blob := trimmed(t, bad, "rev-parse", "HEAD:a.txt")
		tree := hashTree(t, bad, "100644 blob "+blob+"\t.git\n")
		commit := trimmed(t, bad, "commit-tree", "-m", "bad", tree)
		taltest.Git(t, bad, "update-ref", "refs/heads/bad", commit)
		r.add(t, "bad.git", bad)
		repo := e.repo("ana/bad")
		e.start("ana/bad", r.URL+"/bad.git", "")
		p := e.wantFailed(im, "ana/bad", "bad_object")
		if p.Object != tree {
			t.Error("object:", p.Object, p.Text)
		}
		here, err := e.s.MovedRefs(bg, repo)
		e.must(err)
		if len(here) != 0 {
			t.Error("refs moved:", here)
		}
		// The same in a bundle.
		e.bundle(im, "ana/bad", repo, bad)
		e.wantFailed(im, "ana/bad", "bad_object")

		empty := t.TempDir()
		taltest.Git(t, empty, "init", "-q")
		r.add(t, "empty.git", empty)
		e.start("ana/bad", r.URL+"/empty.git", "")
		e.wantFailed(im, "ana/bad", "empty")

		shallow := filepath.Join(r.root, "shallow.git")
		taltest.Git(t, ".", "clone", "-q", "--bare", "--depth=1", "file://"+generated(t), shallow)
		e.start("ana/bad", r.URL+"/shallow.git", "")
		e.wantFailed(im, "ana/bad", "shallow")

		// A server of plain files.
		plain := r.add(t, "plain.git", generated(t))
		taltest.Git(t, plain, "update-server-info")
		files := httptest.NewTLSServer(http.FileServer(http.Dir(r.root)))
		t.Cleanup(files.Close)
		e.start("ana/bad", files.URL+"/plain.git", "")
		e.wantFailed(e.importer(files.Listener.Addr().String()), "ana/bad", "not_git")

		// Nobody answers: five more runs, then the import fails.
		closed, err := net.Listen("tcp", "127.0.0.1:0")
		e.must(err)
		dead := closed.Addr().String()
		closed.Close()
		e.start("ana/bad", "https://"+dead+"/x.git", "")
		gone := e.importer(dead)
		for run := 1; run < unreachableRuns; run++ {
			ran, err := e.runJob(gone)
			if !ran || err == nil {
				t.Fatal("run", run, ran, err)
			}
			e.exec(`UPDATE jobs SET run_after=0 WHERE kind='import'`)
		}
		e.wantFailed(gone, "ana/bad", "unreachable")

		if left, _ := filepath.Glob(filepath.Join(e.data, "git", repo.String(), "*", "import*")); len(left) != 0 {
			t.Error("left after failures:", left)
		}

		// What a call cannot start.
		for _, url := range []string{"http://example.com/a.git", "file:///etc", "/etc", "https://u:p@example.com/a", "https://example.com/a?x=1",
			"https://example.com/a#b", "https://example.com", "ssh://example.com/a", "https://exa mple.com/a"} {
			if _, err := e.s.ImportStart(bg, e.ana, store.ImportStartInput{Repo: "ana/bad", URL: url}, credentialKeyForTest); !errors.Is(err, format.ErrInvalid) {
				t.Error("url", url, err)
			}
		}
		e.start("ana/bad", "https://example.com/a.git", "")
		if _, err := e.s.ImportStart(bg, e.ana, store.ImportStartInput{Repo: "ana/bad", URL: "https://example.com/b.git"}, credentialKeyForTest); !errors.Is(err, access.ErrConflict) {
			t.Error("another address:", err)
		}
		e.start("ana/bad", "https://example.com/a.git", "") // the same one is returned
		row, err := e.s.ImportStop(bg, e.ana, store.ImportInput{Repo: "ana/bad"})
		e.must(err)
		if row.State != "stopped" || row.FinishedAt == nil {
			t.Errorf("stop: %+v", row)
		}
		ran, err := e.runJob(im) // the job of a stopped import ends
		e.must(err)
		if !ran {
			t.Error("no job")
		}
		if ran, _ := e.runJob(im); ran {
			t.Error("the job stayed")
		}
		e.rows()
	})
}

// hashTree writes a tree that git mktree refuses.
func hashTree(t *testing.T, dir, line string) string {
	t.Helper()
	meta, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
	f := strings.Fields(meta)
	var id format.GitID
	if err := id.UnmarshalText([]byte(f[2])); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "hash-object", "-t", "tree", "-w", "--stdin", "--literally")
	cmd.Dir, cmd.Stdin = dir, bytes.NewReader(append([]byte(f[0]+" "+name+"\x00"), id[:]...))
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func TestImportStop(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		old := watchEvery
		watchEvery = 50 * time.Millisecond
		t.Cleanup(func() { watchEvery = old })
		r := newRemote(t)
		source := generated(t)
		r.add(t, "app.git", source)
		r.block = make(chan struct{})
		defer close(r.block)
		im := e.importer(r.host())
		repo := e.repo("ana/app")
		e.start("ana/app", r.URL+"/app.git", "")
		done := make(chan error, 1)
		j, err := e.s.TakeJob(bg, "import")
		e.must(err)
		go func() { done <- e.s.RunJob(bg, j, im.Run) }()
		select {
		case <-r.asked: // git waits for the answer to its fetch
		case err := <-done:
			t.Fatal("the run ended:", err)
		case <-time.After(30 * time.Second):
			t.Fatal("git never fetched")
		}
		_, err = e.s.ImportStop(bg, e.ana, store.ImportInput{Repo: "ana/app"})
		e.must(err)
		select {
		case err := <-done:
			e.must(err)
		case <-time.After(20 * time.Second):
			t.Fatal("the stop did not end git")
		}
		row, err := e.s.ImportGet(bg, e.ana, store.ImportInput{Repo: "ana/app"})
		e.must(err)
		if row.State != "stopped" || row.Report != nil {
			t.Errorf("row: %+v", row)
		}
		if left, _ := filepath.Glob(filepath.Join(e.data, "git", repo.String(), "*", "import*")); len(left) != 0 {
			t.Error("left after the stop:", left)
		}
		e.rows()
	})
}

// A branch that lies in the base of the pool and is not readable in the fork:
// git borrows it and loads nothing, so the run fetches once more.
func TestImportRefetch(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		base := e.repo("ana/base")
		im := e.importer()
		var fork format.RowID
		e.tx(func(tx *sql.Tx) (err error) {
			info, err := e.s.RepoByID(bg, base)
			if err != nil {
				return err
			}
			fork, err = e.s.ForkRepo(bg, tx, e.ana, base, store.RepoRow{Pool: info.Pool, Owner: "ana", Name: "fork", Visibility: "private",
				DefaultBranch: "refs/heads/main", Server: e.server})
			return err
		})
		e.bundle(im, "ana/base", base, source)
		e.wantDone(im, "ana/base")
		e.copyDir(base)
		e.bundle(im, "ana/fork", fork, source)
		r := e.wantDone(im, "ana/fork")
		if r.Refs.Created != len(imported) || r.New.Commits != 0 {
			t.Errorf("fork: %+v", r)
		}
		e.same(source, "ana/fork", imported)
		e.rows()
	})
}

func TestOutgoing(t *testing.T) {
	for address, want := range map[string]bool{
		"93.184.216.34": true, "2606:4700::1111": true, "172.32.0.1": true,
		"0.0.0.0": false, "10.1.2.3": false, "100.64.0.1": false, "127.0.0.1": false, "168.63.129.16": false, "169.254.169.254": false,
		"172.16.0.1": false, "192.0.0.1": false, "192.0.2.1": false, "192.88.99.1": false, "192.168.1.1": false, "198.19.0.1": false,
		"198.51.100.1": false, "203.0.113.1": false, "224.0.0.1": false, "255.255.255.255": false,
		"::1": false, "::": false, "::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false, "fe80::1": false, "fc00::1": false, "ff02::1": false,
		"64:ff9b::7f00:1": false, "2001::1": false, "2001:db8::1": false, "2002:7f00:1::": false, "3fff::1": false, "2606:4700::1%eth0": false,
	} {
		if got := public(netip.MustParseAddr(address)); got != want {
			t.Errorf("public(%s) = %v", address, got)
		}
	}
	// Names and odd forms are checked on the address that is connected to.
	for _, host := range []string{"localhost", "127.0.0.1", "2130706433", "0x7f.1", "::ffff:127.0.0.1", "169.254.169.254", "::1"} {
		conn, err := Outgoing{}.Dial(bg, host, "443")
		if err == nil {
			conn.Close()
			t.Error("connected to", host)
		}
	}
	if _, err := (Outgoing{}).Dial(bg, "example.com", "22"); !errors.Is(err, ErrAddress) {
		t.Error("another port:", err)
	}

	ctx, cancel := context.WithTimeout(bg, time.Minute)
	defer cancel()
	p, err := startProxy(ctx, Outgoing{}, func(int) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	_, at, _ := strings.Cut(p.url, "@")
	ask := func(request string) string {
		conn, err := net.Dial("tcp", at)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		io.WriteString(conn, request)
		buf := make([]byte, 12)
		io.ReadFull(conn, buf)
		return string(buf)
	}
	good := "Proxy-Authorization: " + p.auth + "\r\n"
	for request, want := range map[string]string{
		"GET http://127.0.0.1/ HTTP/1.1\r\nHost: x\r\n" + good + "\r\n":                 "HTTP/1.1 405",
		"CONNECT 127.0.0.1:443 HTTP/1.1\r\nHost: x\r\n\r\n":                             "HTTP/1.1 407",
		"CONNECT 127.0.0.1:443 HTTP/1.1\r\nProxy-Authorization: Basic dGFsOng=\r\n\r\n": "HTTP/1.1 407",
		"CONNECT 127.0.0.1:443 HTTP/1.1\r\n" + good + "\r\n":                            "HTTP/1.1 403",
	} {
		if got := ask(request); got != want {
			t.Errorf("%q: %q, want %q", request, got, want)
		}
	}
}

// A relaxed message of the strict check passes and stands in the report, and the
// commit keeps its id.
func TestImportWarnings(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		tree := trimmed(t, source, "rev-parse", "HEAD^{tree}")
		cmd := exec.Command("git", "hash-object", "-t", "commit", "-w", "--stdin", "--literally")
		cmd.Dir = source
		cmd.Stdin = strings.NewReader("tree " + tree + "\nauthor a <a@example.com> 1700000000 +051800\n" +
			"committer a <a@example.com> 1700000000 +0000\n\nodd zone\n")
		out, err := cmd.Output()
		e.must(err)
		odd := strings.TrimSpace(string(out))
		taltest.Git(t, source, "update-ref", "refs/heads/odd", odd)

		repo := e.repo("ana/app")
		im := e.importer()
		e.bundle(im, "ana/app", repo, source)
		r := e.wantDone(im, "ana/app")
		if len(r.Warnings) != 1 || r.Warnings[0].Message != "badTimezone" || r.Warnings[0].Count != 1 || r.Warnings[0].Objects[0].String() != odd {
			t.Errorf("warnings: %+v", r.Warnings)
		}
		clone := filepath.Join(t.TempDir(), "clone")
		taltest.Git(t, ".", "clone", "-q", "--mirror", e.url("ana/app"), clone)
		if got := trimmed(t, clone, "rev-parse", "refs/heads/odd"); got != odd {
			t.Error("the commit has another id:", got)
		}
	})
}

// TestImportKillChild is the server that TestImportKill kills.
func TestImportKillChild(t *testing.T) {
	point := os.Getenv("TAL_CRASH")
	if point == "" {
		return
	}
	os.Setenv("TAL_TEST_KILL", point+":1")
	taltest.SetHook()
	d, err := db.Open(bg, os.Getenv("TAL_CRASH_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	data := os.Getenv("TAL_CRASH_DIR")
	s := store.New(d, data)
	c := New(bg, Config{DB: d, Store: s, Limiter: access.NewLimiter(), DataDir: data, Server: format.RowID{9}})
	im, err := NewImporter(bg, c, credentialKeyForTest, nil)
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.TakeJob(bg, "import")
	if err != nil || j == nil {
		t.Fatal("no job:", err)
	}
	t.Fatal("not killed:", s.RunJob(bg, j, im.Run))
}

// A server that dies during an import goes on with it after its next start.
func TestImportKill(t *testing.T) {
	for _, point := range []string{"import.batch", "import.before_refs"} {
		t.Run(point, func(t *testing.T) {
			eachServed(t, func(t *testing.T, e *served) {
				source := generated(t)
				repo := e.repo("ana/app")
				e.bundle(e.importer(), "ana/app", repo, source)
				e.c.Close()

				ctx, cancel := context.WithTimeout(bg, 90*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestImportKillChild$")
				cmd.Env = append(os.Environ(), "TAL_CRASH="+point, "TAL_CRASH_DSN="+e.dsn, "TAL_CRASH_DIR="+e.data)
				out, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					t.Fatalf("the child did not die at %s: %v\n%s", point, err, out)
				}

				// The next start: the next epoch, and the lease has ended.
				e.exec(`UPDATE homes SET epoch = epoch + 1`)
				e.exec(`UPDATE jobs SET lease_until = 0, run_after = 0`)
				e.connect()
				r := e.wantDone(e.importer(), "ana/app")
				if r.Refs.Created != len(imported) {
					t.Errorf("after the kill: %+v", r)
				}
				e.same(source, "ana/app", imported)
				e.rows()
			})
		})
	}
}

// A stop just before the refs move waits for that transaction, or ends it: the
// refs do not move after import_stop has answered.
func TestImportStopAtTheMove(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/app")
		im := e.importer()
		e.bundle(im, "ana/app", repo, generated(t))
		stopped := make(chan error, 1)
		var once sync.Once
		fault.Hook = func(point string) {
			if point != "move.in_tx" {
				return
			}
			once.Do(func() {
				go func() {
					_, err := e.s.ImportStop(bg, e.ana, store.ImportInput{Repo: "ana/app"})
					stopped <- err
				}()
				select {
				case err := <-stopped:
					t.Error("import_stop answered while the refs were moving:", err)
					stopped <- err
				case <-time.After(500 * time.Millisecond):
				}
			})
		}
		t.Cleanup(func() { fault.Hook = nil })
		ran, err := e.runJob(im)
		e.must(err)
		if !ran {
			t.Fatal("no job")
		}
		select {
		case err := <-stopped:
			e.must(err)
		case <-time.After(20 * time.Second):
			t.Fatal("the stop did not end, or no ref moved")
		}
	})
}

// The staging of another import is not used again: its objects would count as
// sent to this repository. The staging of this one stays after a crash.
func TestPrepareStaging(t *testing.T) {
	dir := t.TempDir()
	x := &importRun{row: &store.ImportRun{StartedAt: 1}, staging: filepath.Join(dir, "import.git")}
	left := filepath.Join(x.staging, "objects", "left")
	prepare := func(want bool) {
		t.Helper()
		if err := x.prepare(bg); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(left); (err == nil) != want {
			t.Errorf("import %d: the file is there: %v", x.row.StartedAt, err == nil)
		}
		if err := os.WriteFile(left, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prepare(false)
	prepare(true)
	x.row.StartedAt = 2
	prepare(false)

	// The row of a follow has no start: follow_stop and follow_start of another
	// source must not find the pack of the old one.
	x.row.StartedAt, x.follow = 0, &store.FollowRow{CreatedAt: 3}
	prepare(false)
	prepare(true)
	x.follow.CreatedAt = 4
	prepare(false)
}
