package gitcopy

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// wrap puts f around the handler of a remote that has not been asked yet.
func (r *remote) wrap(f func(w http.ResponseWriter, q *http.Request, next http.Handler)) {
	next := r.Config.Handler
	r.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) { f(w, q, next) })
}

// A file with "gitdir:" is a git directory for git. Uploaded as a bundle it
// would be fetched from a repository on the disk of the server.
func TestImportBundleIsNoGitfile(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		secret := generated(t) // stands for the git copy of another repository
		repo := e.repo("ana/app")
		im := e.importer()
		// git ends the path at the NUL; the count of a bundle stands after it.
		file := "gitdir: " + filepath.Join(secret, ".git") + "\x00\n\nPACK\x00\x00\x00\x02\x7f\xff\xff\xff"
		_, err := im.Bundle(bg, e.ana, "ana/app", repo, strings.NewReader(file), int64(len(file)))
		e.must(err)
		_, report := e.finished(im, "ana/app")
		if report.Problem == nil || report.Problem.Reason != "not_git" || report.Source.Refs != 0 || report.Source.DefaultBranch != "" {
			t.Errorf("git read the file: %+v", report)
		}
		here, err := e.s.MovedRefs(bg, repo)
		e.must(err)
		if len(here) != 0 {
			t.Error("refs of another repository arrived:", len(here))
		}
	})
}

// The number of sent objects decides what the origin rule trusts. Neither the
// address nor the source may choose it.
func TestImportSentCount(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		repo := e.repo("ana/app")
		im := e.importer()
		dir, err := im.Open(bg, repo)
		e.must(err)
		const forged = "--pack_header=2,999999"
		for name, path := range map[string]string{"address": "/" + forged + "/app.git", "session-id": "/app.git"} {
			r := newRemote(t)
			r.add(t, strings.TrimPrefix(path, "/"), source)
			if name == "session-id" {
				r.wrap(func(w http.ResponseWriter, q *http.Request, next http.Handler) {
					if q.Method != http.MethodGet {
						next.ServeHTTP(w, q)
						return
					}
					rec := httptest.NewRecorder()
					next.ServeHTTP(rec, q)
					line := "session-id=" + forged + "\n"
					body := strings.Replace(rec.Body.String(), "000eversion 2\n", "000eversion 2\n"+fmt.Sprintf("%04x%s", len(line)+4, line), 1)
					w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
					io.WriteString(w, body)
				})
			}
			im.out = Outgoing{[]string{r.host()}}
			x := &importRun{Importer: im, j: &store.Job{Repo: repo}, row: &store.ImportRun{}, dir: dir,
				base: filepath.Dir(dir), staging: filepath.Join(filepath.Dir(dir), "import.git"), url: r.URL + path}
			e.must(os.RemoveAll(x.staging))
			e.must(x.prepare(bg))
			e.must(x.transfer(bg))
			counts, _ := filepath.Glob(filepath.Join(x.staging, "objects", "pack", "*.count"))
			if len(counts) != 1 {
				t.Fatal(name, "counts:", counts)
			}
			b, err := os.ReadFile(counts[0])
			e.must(err)
			idx, err := os.ReadFile(strings.TrimSuffix(counts[0], ".count") + ".idx")
			e.must(err)
			// The last entry of the fan-out table of an index is its number of objects.
			total := int(idx[8+255*4])<<24 | int(idx[8+255*4+1])<<16 | int(idx[8+255*4+2])<<8 | int(idx[8+255*4+3])
			if string(b) != strconv.Itoa(total) {
				t.Errorf("%s: %s objects were sent, the pack has %d", name, b, total)
			}
		}
	})
}

// A source that gets a new branch during the fetch is not a shallow one.
func TestImportSourceMoves(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		r := newRemote(t)
		there := r.add(t, "app.git", source)
		r.wrap(func(w http.ResponseWriter, q *http.Request, next http.Handler) {
			var body []byte
			if q.Method == http.MethodPost {
				body, _ = io.ReadAll(q.Body)
				q.Body = io.NopCloser(bytes.NewReader(body))
				if z, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
					body, _ = io.ReadAll(z)
				}
			}
			next.ServeHTTP(w, q)
			if bytes.Contains(body, []byte("command=fetch")) {
				taltest.Git(t, there, "update-ref", "refs/heads/late", "refs/heads/side")
			}
		})
		e.repo("ana/app")
		im := e.importer(r.host())
		e.start("ana/app", r.URL+"/app.git", "")
		e.wantDone(im, "ana/app")
	})
}

// A worker that lost its job leaves the files to the one that has it now.
func TestImportLostJobKeepsBundle(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		repo := e.repo("ana/app")
		im := e.importer()
		e.bundle(im, "ana/app", repo, source)
		j, err := e.s.TakeJob(bg, "import")
		e.must(err)
		j.Attempts-- // another worker has taken the job since
		if _, err := im.Run(bg, j); err == nil {
			t.Error("the run of a lost job ended the job")
		}
		if left, _ := filepath.Glob(filepath.Join(e.data, "git", repo.String(), "*", "import.bundle")); len(left) != 1 {
			t.Error("the bundle is gone:", left)
		}
	})
}

// A name that no ref here can have is left out, and the others come.
func TestImportLongRefName(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		long := "refs/heads/" + strings.Repeat("x", 300)
		r := newRemote(t)
		there := r.add(t, "app.git", source)
		head := trimmed(t, there, "rev-parse", "HEAD")
		// Only packed refs hold a name that is too long for a file.
		taltest.Git(t, there, "pack-refs", "--all")
		f, err := os.OpenFile(filepath.Join(there, "packed-refs"), os.O_APPEND|os.O_WRONLY, 0)
		e.must(err)
		_, err = fmt.Fprintf(f, "%s %s\n", head, long)
		e.must(errors.Join(err, f.Close()))
		e.repo("ana/app")
		im := e.importer(r.host())
		e.start("ana/app", r.URL+"/app.git", "")
		report := e.wantDone(im, "ana/app")
		found := false
		for _, s := range report.Skipped {
			found = found || s.Ref == long && s.Reason == "name"
		}
		if !found || report.Refs.Created != len(imported) {
			t.Errorf("report: %+v", report)
		}
	})
}

// The report is bounded however many kinds of refs a source has.
func TestImportOtherRefsBounded(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		head := trimmed(t, source, "rev-parse", "HEAD")
		var in strings.Builder
		for i := range 3 * maxListed {
			fmt.Fprintf(&in, "create refs/k%d/x %s\n", i, head)
		}
		cmd := Command{GitDir: filepath.Join(source, ".git"), Args: []string{"update-ref", "--stdin"}, Stdin: strings.NewReader(in.String())}
		e.must(Run(bg, cmd))
		repo := e.repo("ana/app")
		im := e.importer()
		file := filepath.Join(t.TempDir(), "b")
		taltest.Git(t, source, "bundle", "create", "-q", file, "--all")
		f, err := os.Open(file)
		e.must(err)
		defer f.Close()
		info, err := f.Stat()
		e.must(err)
		_, err = im.Bundle(bg, e.ana, "ana/app", repo, f, info.Size())
		e.must(err)
		r := e.wantDone(im, "ana/app")
		total := 0
		for _, n := range r.OtherRefs {
			total += n
		}
		if len(r.OtherRefs) > maxListed+1 || total < 3*maxListed {
			t.Error("kinds:", len(r.OtherRefs), "refs:", total)
		}
	})
}

// A run that was stopped can still read the uploaded file. A new one must not
// take its place meanwhile: the check of the run was of the old bytes.
func TestImportBundleWhileARunReads(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		repo := e.repo("ana/app")
		im := e.importer()
		mu, _ := im.runs.LoadOrStore(repo, &sync.Mutex{})
		mu.(*sync.Mutex).Lock() // a run that has not ended yet
		defer mu.(*sync.Mutex).Unlock()
		file := filepath.Join(t.TempDir(), "b")
		taltest.Git(t, source, "bundle", "create", "-q", file, "HEAD", "--branches", "--tags")
		b, err := os.ReadFile(file)
		e.must(err)
		if _, err := im.Bundle(bg, e.ana, "ana/app", repo, bytes.NewReader(b), int64(len(b))); !errors.Is(err, access.ErrConflict) {
			t.Error("a bundle took the place of one that is read:", err)
		}
	})
}

// Commits that differ from their parent only in the form of a tree keep their git
// ids, also in a copy that is built again from the rows.
func TestImportTreeForms(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		blob := trimmed(t, source, "rev-parse", "HEAD:a.txt")
		standard := hashTree(t, source, "100644 blob "+blob+"\tf\n")
		grouped := hashTree(t, source, "100664 blob "+blob+"\tf\n")
		padded := hashTree(t, source, "040000 tree "+standard+"\td\n")
		plain := hashTree(t, source, "40000 tree "+standard+"\td\n")
		head := ""
		for _, tree := range []string{plain, padded, plain, grouped, standard, grouped} {
			args := []string{"commit-tree", "-m", tree, tree}
			if head != "" {
				args = append(args, "-p", head)
			}
			head = trimmed(t, source, args...)
			taltest.Git(t, source, "update-ref", "refs/heads/forms", head)
		}
		repo := e.repo("ana/app")
		im := e.importer()
		e.bundle(im, "ana/app", repo, source)
		e.wantDone(im, "ana/app")
		e.rows()
		want := trimmed(t, source, "log", "--format=raw", "--raw", "forms")
		same := func() {
			t.Helper()
			clone := filepath.Join(t.TempDir(), "clone")
			taltest.Git(t, ".", "clone", "-q", "--mirror", e.url("ana/app"), clone)
			if got := trimmed(t, clone, "rev-parse", "forms"); got != head {
				t.Fatal("forms is", got, "and not", head)
			}
			if got := trimmed(t, clone, "log", "--format=raw", "--raw", "forms"); got != want {
				t.Error("log of forms:", got)
			}
		}
		same()
		// Built from the rows alone.
		e.must(os.RemoveAll(filepath.Join(e.data, "git")))
		e.copyDir(repo)
		same()
	})
}

// A source cannot take what only a private fork of the pool has.
func TestImportPrivateFork(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		source := generated(t)
		base := e.repo("ana/base")
		im := e.importer()
		var fork, other format.RowID
		info, err := e.s.RepoByID(bg, base)
		e.must(err)
		for name, to := range map[string]*format.RowID{"secret": &fork, "other": &other} {
			e.tx(func(tx *sql.Tx) (err error) {
				*to, err = e.s.ForkRepo(bg, tx, e.ana, base, store.RepoRow{Pool: info.Pool, Owner: "ana", Name: name, Visibility: "private",
					DefaultBranch: "refs/heads/main", Server: e.server})
				return err
			})
		}
		e.bundle(im, "ana/base", base, source)
		e.wantDone(im, "ana/base")
		taltest.Git(t, source, "checkout", "-q", "-b", "hidden")
		e.must(os.WriteFile(filepath.Join(source, "secret.txt"), []byte("secret\n"), 0o600))
		taltest.Git(t, source, "add", "secret.txt")
		taltest.Git(t, source, "commit", "-q", "-m", "secret")
		secret := trimmed(t, source, "rev-parse", "HEAD")
		e.bundle(im, "ana/secret", fork, source)
		e.wantDone(im, "ana/secret")

		// A bundle that names the commit as the value of a branch and sends nothing.
		empty := "PACK\x00\x00\x00\x02\x00\x00\x00\x00"
		sum := sha1.Sum([]byte(empty))
		file := "# v2 git bundle\n" + secret + " refs/heads/steal\n\n" + empty + string(sum[:])
		_, err = im.Bundle(bg, e.ana, "ana/other", other, strings.NewReader(file), int64(len(file)))
		e.must(err)
		row, report := e.finished(im, "ana/other")
		here, err := e.s.MovedRefs(bg, other)
		e.must(err)
		if _, moved := here["refs/heads/steal"]; moved || row.State != "failed" {
			t.Errorf("a commit of a private fork arrived: %s %+v", row.State, report)
		}
	})
}
