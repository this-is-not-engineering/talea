package gitcopy

// Removals and uploads when files are missing or a bucket is slow.

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// The files of a base are lost and its row stays: the copies are built from the
// rows, and a removal ends.
func TestRemovalBaseLost(t *testing.T) {
	t.Run("disk", func(t *testing.T) { removalBaseLost(t, false) })
	// git/ is lost, then tal contents copy ran: the bucket never got the base.
	t.Run("bucket", func(t *testing.T) { removalBaseLost(t, true) })
}

func removalBaseLost(t *testing.T, inBucket bool) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "leaked-0123456789-abcdefgh"
		app := e.repo("ana/app")
		e.set(app, "refs/heads/main", format.ID{}, e.commit(app, "one", map[string]string{"s.env": "S=" + secret}))
		_, err := e.s.RepoFork(bg, e.ana, e.server, store.RepoForkInput{Repo: "ana/app", To: "ana/fork"})
		e.must(err)
		e.forkJobs("base", "git_copy")
		pool, err := e.c.pool(bg, app)
		e.must(err)
		b, _, err := e.s.BaseOf(bg, pool, format.RowID{})
		e.must(err)
		if b == nil {
			t.Fatal("no base")
		}
		looked := e.data
		fake := taltest.NewS3(t)
		if inBucket {
			e.must(os.RemoveAll(filepath.Join(e.data, "git")))
			looked = filepath.Join(e.data, "git") // the old files of contents/ stay
			bucket := fakeBucket(e, fake)
			_, err := e.s.CopyContents(bg, bucket, filepath.Join(e.data, "git", "base"))
			e.must(err)
			e.s.UseBucket(bucket)
		} else {
			e.must(os.RemoveAll(e.c.baseDir(b.ID)))
		}

		id := e.block(secret)
		e.startRemoval(id)
		e.removalJobs()
		e.removalDone(id)
		for _, name := range []string{"ana/app", "ana/fork"} {
			dir := t.TempDir()
			trimmed(t, dir, "clone", "--quiet", e.url(name), "now")
			if log := trimmed(t, dir+"/now", "log", "--all", "-p"); strings.Contains(log, secret) || !strings.Contains(log, "one") {
				t.Error("the clone of", name, log)
			}
		}
		if found := holding(t, looked, secret); len(found) > 0 {
			t.Error("the text is still in", found)
		}
		if fake.Contains(secret) {
			t.Error("the text is still in the bucket")
		}
	})
}

// The same, when only a fork has the text: the base does not change, and its new
// copy must not borrow from the missing directory.
func TestRemovalBaseLostWithoutTheText(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		const secret = "leaked-0123456789-abcdefgh"
		app := e.repo("ana/app")
		clean := e.commit(app, "clean", map[string]string{"f": "1\n"})
		e.set(app, "refs/heads/main", format.ID{}, clean)
		fork, err := e.s.RepoFork(bg, e.ana, e.server, store.RepoForkInput{Repo: "ana/app", To: "ana/fork"})
		e.must(err)
		e.forkJobs("base", "git_copy")
		e.set(fork.ID, "refs/heads/main", clean, e.commit(fork.ID, "secret", map[string]string{"s.env": "S=" + secret}, clean))
		pool, err := e.c.pool(bg, app)
		e.must(err)
		b, _, err := e.s.BaseOf(bg, pool, format.RowID{})
		e.must(err)
		if b == nil {
			t.Fatal("no base")
		}
		// As after a restore: the rows are there and git/ is not. The fork gets a
		// complete copy when it is asked for.
		e.must(os.RemoveAll(filepath.Join(e.data, "git")))
		e.must(e.c.Hooks())
		trimmed(t, t.TempDir(), "clone", "--quiet", e.url("ana/fork"), "was")

		id := e.block(secret)
		e.startRemoval(id)
		e.removalJobs()
		e.removalDone(id)
		dir := t.TempDir()
		trimmed(t, dir, "clone", "--quiet", e.url("ana/fork"), "now")
		if log := trimmed(t, dir+"/now", "log", "--all", "-p"); strings.Contains(log, secret) || !strings.Contains(log, "secret") {
			t.Error("the clone of the fork:", log)
		}
	})
}

func fakeBucket(e *served, fake *taltest.S3) *store.Bucket {
	e.t.Helper()
	cfg, err := store.ParseContents([]byte(fake.Contents("main")))
	e.must(err)
	bucket, err := store.OpenBucket(*cfg)
	e.must(err)
	return bucket
}

// git-lfs gives up on a server that says nothing while the object goes to the
// bucket. The object is stored all the same, so the next try finds it.
func TestLFSPutOutlivesClient(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		e.c.PublicURL = e.web.URL
		e.repo("ana/r")
		fake := taltest.NewS3(t)
		e.s.UseBucket(fakeBucket(e, fake))
		data := strings.Repeat("large ", 1000)
		oid, size := oidOf(data), len(data)
		fake.Fail(taltest.S3Fault{Method: "PUT", Times: 1, Delay: time.Second})

		ctx, cancel := context.WithTimeout(bg, 300*time.Millisecond)
		defer cancel()
		r, err := http.NewRequestWithContext(ctx, "PUT", e.web.URL+"/ana/r.git/info/lfs/objects/"+oid, strings.NewReader(data))
		e.must(err)
		r.SetBasicAuth("git", e.token)
		if res, err := http.DefaultClient.Do(r); err == nil {
			t.Fatal("the answer came:", res.Status)
		}
		for until := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			a := e.batch("ana/r", e.token, "upload", oid, size)
			if a.Error == nil && a.Actions == nil {
				break
			}
			if time.Now().After(until) {
				t.Fatalf("the object never came: %+v", a)
			}
		}
	})
}
