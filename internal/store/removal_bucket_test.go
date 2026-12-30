package store

// Removals and the files around them with the contents in a bucket.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

const bucketSecret = "token=s3cr3t-marker-value"

// appRepo makes ana/app with a server admin.
func appRepo(t *testing.T, s *Store) format.RowID {
	t.Helper()
	owner(t, s)
	app, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/app"})
	must(t, err)
	return app.ID
}

func uploaded(t *testing.T, s *Store, repo format.RowID, data string) format.ID {
	t.Helper()
	up, err := s.Upload(ctx, repo, ana.Principal, strings.NewReader(data), int64(len(data)))
	must(t, err)
	up.Cleanup()
	return up.ID
}

func drop(t *testing.T, s *Store, ids ...format.ID) {
	t.Helper()
	for _, id := range ids {
		exec(t, s, `UPDATE uploads SET expires_at=1 WHERE content_id=$1`, id[:])
	}
	runExpire(t, s)
}

func keyOf(t *testing.T, fake *taltest.S3, id format.ID) string {
	t.Helper()
	for _, k := range fake.Versions("main/contents/") {
		if strings.Contains(k, id.String()) {
			return k
		}
	}
	t.Fatal("no file of", id)
	return ""
}

// A backup from before a removal, restored over the same bucket, finds files
// gone that its rows name. The removal runs again, to the same git ids, and a
// removal takes no file that does not hold the text.
func TestBucketRestoreAfterRemoval(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		fake := inBucket(t, s)
		repo := appRepo(t, s)
		early := uploaded(t, s, repo, bucketSecret+" early")
		old := uploaded(t, s, repo, "nothing old to hide")
		pending := uploaded(t, s, repo, "nothing pending to hide")
		head := commit(t, s, repo, "one", map[string]string{"a": "before " + bucketSecret + " after"})
		move(t, s, repo, "refs/heads/main", head)
		oldKey := keyOf(t, fake, old)
		oldData := fake.Data(oldKey)
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)

		// The collector: two files are deleted, one waits for its job.
		drop(t, s, early, old)
		unlinkAll(t, s)
		drop(t, s, pending)
		// As the server does it: the record is written after the rewrite.
		serverAdminAccount(t, s, ana)
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Literals: []RemovalLiteral{{Find: bucketSecret}}})
		must(t, err)
		atSwitch(t, s, made.RemovalID, func() { must(t, s.RemovalWriteFile(ctx, made.RemovalID)) })
		must(t, s.RemovalOpened(ctx, made.RemovalID, repo))
		must(t, s.RemovalPhase(ctx, made.RemovalID, "open", "purge"))
		must(t, s.RemovalPurge(ctx, made.RemovalID))
		if fake.Contains(bucketSecret) {
			t.Fatal("the text is still in a version of the bucket")
		}
		if !fake.Contains("nothing old to hide") {
			t.Fatal("the removal took a deleted file without the text")
		}
		if fake.Data(keyOf(t, fake, pending)) == nil {
			t.Fatal("the removal took a file that a job still keeps")
		}
		now := one[[]byte](t, s, `SELECT git_id FROM changesets WHERE changeset_id=$1`, head[:])

		dir, to := t.TempDir(), target(t, s, dsn)
		_, err = Restore(ctx, to, dir, s.bucket, backup, func(Fault) {})
		must(t, err)
		d, err := db.Open(ctx, to)
		must(t, err)
		t.Cleanup(func() { d.Close() })
		again := New(d, dir)
		again.UseBucket(s.bucket)
		fake.Set(oldKey, oldData, 0) // the operator puts the old version back
		must(t, again.RemovalRestore(ctx))
		id := format.RowID(one[[]byte](t, again, `SELECT removal_id FROM removals WHERE state='running'`))
		must(t, again.RemovalScan(ctx, id, nil))
		must(t, again.RemovalRewrite(ctx, id))
		must(t, again.RemovalWriteFile(ctx, id))
		must(t, again.RemovalSwitch(ctx, id, nil))
		must(t, again.RemovalOpened(ctx, id, repo))
		must(t, again.RemovalPhase(ctx, id, "open", "purge"))
		must(t, again.RemovalPurge(ctx, id))
		if state := one[string](t, again, `SELECT state FROM removals WHERE removal_id=$1`, id[:]); state != "done" {
			t.Fatal(state)
		}
		if got := one[[]byte](t, again, `SELECT git_id FROM changesets WHERE changeset_id=$1`, head[:]); !bytes.Equal(got, now) {
			t.Errorf("git id %x, the first run made %x", got, now)
		}
		if fake.Contains(bucketSecret) {
			t.Error("the text is still in a version of the bucket")
		}
		if _, faults := verify(t, again); len(faults) != 0 {
			t.Error(faults)
		}
	})
}

// A second run of tal contents copy takes out what a removal between the runs
// deleted, also when the pool is gone by then.
func TestCopyContentsAfterRemoval(t *testing.T) {
	for _, pool := range []string{"kept", "collected"} {
		t.Run(pool, func(t *testing.T) { copyAfterRemoval(t, pool == "collected") })
	}
}

func copyAfterRemoval(t *testing.T, collected bool) {
	quick(t)
	eachStore(t, func(t *testing.T, s *Store) {
		repo := appRepo(t, s)
		head := commit(t, s, repo, "one", map[string]string{"a": "before " + bucketSecret + " after"})
		move(t, s, repo, "refs/heads/main", head)
		fake := taltest.NewS3(t)
		b := openTestBucket(t, fake)
		_, err := s.CopyContents(ctx, b, t.TempDir())
		must(t, err)
		remove(t, s, repo, bucketSecret)
		if collected {
			_, err := s.RepoDelete(ctx, ana, RepoGetInput{Repo: "ana/app"})
			must(t, err)
			exec(t, s, `UPDATE jobs SET run_after=0 WHERE kind='purge_repo'`)
			j, err := s.TakeJob(ctx, "purge_repo")
			must(t, err)
			gone, _, err := s.PurgeRepo(ctx, j)
			must(t, err)
			if !gone {
				t.Fatal("the repository stays")
			}
			runJobs(t, s, "collect")
			if n := one[int](t, s, `SELECT count(*) FROM pools`); n != 0 {
				t.Fatal("the pool stays")
			}
		}
		other := "main/contents/" + strings.Repeat("ab", 16) + "/cd/other"
		fake.Set(other, []byte("of another installation"), 0)
		_, err = s.CopyContents(ctx, b, t.TempDir())
		must(t, err)
		if fake.Contains(bucketSecret) {
			t.Fatal("the text is still in the bucket")
		}
		if fake.Data(other) == nil {
			t.Fatal("a file of another installation is gone")
		}
		must(t, b.Delete(ctx, strings.TrimPrefix(other, "main/"), true))
		moved := New(s.db, t.TempDir())
		moved.UseBucket(b)
		if _, faults := verify(t, moved); len(faults) != 0 {
			t.Fatal(faults)
		}
	})
}

// A content that comes while the switch is near is read from the bucket before
// the transaction: writers do not wait for the download.
func TestBucketSwitchDownloadsOutside(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo := appRepo(t, s)
		head := commit(t, s, repo, "one", map[string]string{"a": bucketSecret})
		move(t, s, repo, "refs/heads/main", head)
		_, other := newRepo(t, s, "other")
		serverAdminAccount(t, s, ana)
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Literals: []RemovalLiteral{{Find: bucketSecret}}})
		must(t, err)
		var waited time.Duration
		var wg sync.WaitGroup
		defer func() { fault.Hook = nil }()
		atSwitch(t, s, made.RemovalID, func() {
			commit(t, s, repo, "late", map[string]string{"b": "harmless late text"})
			id, _ := format.HashContent([]byte("harmless late text"))
			fake.Fail(taltest.S3Fault{Method: "GET", Key: id.String(), Times: 1, Delay: 2 * time.Second})
			wg.Go(func() {
				for fake.Requests("GET", id.String()) == 0 {
					time.Sleep(10 * time.Millisecond)
				}
				start := time.Now()
				exec(t, s, `UPDATE pools SET pool_id=pool_id WHERE pool_id=$1`, other[:])
				waited = time.Since(start)
			})
		})
		wg.Wait()
		if waited > time.Second {
			t.Errorf("a writer waited %v", waited)
		}
		if phase := one[string](t, s, `SELECT phase FROM removals WHERE removal_id=$1`, made.RemovalID[:]); phase != "open" {
			t.Fatal(phase)
		}
	})
}

// The wipe of old snapshots leaves a file of the present number: a snapshot
// puts its files before its row.
func TestBucketWipeKeepsUploading(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo, _ := newRepo(t, s, "r")
		exec(t, s, `UPDATE repos SET removal_no=1 WHERE repo_id=$1`, repo[:])
		late, uploading := "main/"+SnapshotObject(repo, 0, "late"), "main/"+SnapshotObject(repo, 1, "uploading")
		fake.Set(late, []byte("x"), 0)
		fake.Set(uploading, []byte("y"), 0)
		must(t, s.update(ctx, func(tx *sql.Tx) error {
			return s.AddJob(ctx, tx, "wipe_git/test", wipeKind, format.RowID{}, wipeWork{Repos: []format.RowID{repo}}, 0)
		}))
		runJobs(t, s, wipeKind)
		if left := fake.Versions("main/git/"); len(left) != 1 || left[0] != uploading {
			t.Fatal(left)
		}
	})
}

// A body of which nothing comes, or of which the bucket takes nothing, is cut.
// A reader that is slow itself is not.
func TestBucketStalledBody(t *testing.T) {
	quick(t)
	fake := taltest.NewS3(t)
	b := openTestBucket(t, fake)
	data := strings.Repeat("0123456789", 3<<20)
	must(t, putBytes(ctx, t, b, "contents/a", data))
	// Long enough for a loaded machine to move the next bytes.
	was, tries := idleTimeout, bucketTries
	idleTimeout, bucketTries = time.Second, 1
	t.Cleanup(func() { idleTimeout, bucketTries = was, tries })

	r, err := b.Get(ctx, "contents/a", 0, -1)
	must(t, err)
	first := make([]byte, 10)
	_, err = io.ReadFull(r, first)
	must(t, err)
	time.Sleep(2 * idleTimeout)
	rest, err := io.ReadAll(r)
	r.Close()
	if err != nil || len(rest) != len(data)-10 {
		t.Fatalf("a slow reader: %d bytes, %v", len(rest), err)
	}

	for _, method := range []string{"GET", "PUT"} {
		fake.Fail(taltest.S3Fault{Method: method, Times: 1, Stall: 6 * time.Second})
		start := time.Now()
		if method == "PUT" {
			err = putBytes(ctx, t, b, "contents/b", data)
		} else if r, err = b.Get(ctx, "contents/a", 0, -1); err == nil {
			_, err = io.ReadAll(r)
			r.Close()
		}
		if took := time.Since(start); err == nil || took > 5*time.Second {
			t.Errorf("a stalled %s: %v after %v", method, err, took)
		}
	}
}

// A cached file that lost its bytes is downloaded again, also by a new process.
func TestBucketCacheDamaged(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo, pool := newRepo(t, s, "r")
		commit(t, s, repo, "one", map[string]string{"a": "0123456789"})
		id, _ := format.HashContent([]byte("0123456789"))
		read := func(what string) {
			t.Helper()
			if got, err := fromBucket(t, s, repo, pool, id); err != nil || got != "0123456789" {
				t.Fatalf("%s: %q %v", what, got, err)
			}
		}
		read("first")
		files, err := filepath.Glob(filepath.Join(s.cache.dir(), pool.String(), "*", "*"))
		must(t, err)
		if len(files) != 1 {
			t.Fatal(files)
		}
		must(t, os.Truncate(files[0], 0))
		read("a cut file")
		must(t, os.WriteFile(files[0], make([]byte, 10), 0o600))
		s.cache = newCache(s)
		read("zeros after a start")
	})
}

// Readers that wait for one download share its failure.
func TestBucketReadersShareFailure(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo, pool := newRepo(t, s, "r")
		commit(t, s, repo, "one", map[string]string{"a": "x", "b": "y"})
		x, _ := format.HashContent([]byte("x"))
		y, _ := format.HashContent([]byte("y"))
		fake.Fail(taltest.S3Fault{Method: "GET", Status: 503, Times: -1, Delay: 20 * time.Millisecond})
		read := func(id format.ID) {
			if _, err := fromBucket(t, s, repo, pool, id); err == nil {
				t.Error("read with the bucket away")
			}
		}
		read(x)
		alone := fake.Requests("GET", "contents/")
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() { read(y) })
		}
		wg.Wait()
		if n := fake.Requests("GET", "contents/") - alone; n != alone {
			t.Errorf("%d requests, want those of one download: %d", n, alone)
		}
	})
}

func TestBucketVerifyCutAnswer(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo, _ := newRepo(t, s, "r")
		commit(t, s, repo, "one", map[string]string{"a": strings.Repeat("compress me ", 100)})
		fake.Fail(taltest.S3Fault{Method: "GET", Key: "contents/", Times: 1, Cut: true})
		if _, faults := verify(t, s); len(faults) != 0 {
			t.Fatal(faults)
		}
	})
}

// A removal runs while the bytes of an upload are on their way to the bucket:
// they were searched before there was anything to look for.
func TestBucketUploadDuringRemoval(t *testing.T) {
	quick(t)
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo := appRepo(t, s)
		head := commit(t, s, repo, "one", map[string]string{"a": bucketSecret})
		move(t, s, repo, "refs/heads/main", head)
		late := "late " + bucketSecret
		id, _ := format.HashContent([]byte(late))
		upload := func() error {
			up, err := s.Upload(ctx, repo, ana.Principal, strings.NewReader(late), int64(len(late)))
			if err == nil {
				up.Cleanup()
			}
			return err
		}
		fake.Fail(taltest.S3Fault{Method: "PUT", Key: id.String(), Times: 1, Delay: 5 * time.Second})
		got := make(chan error, 1)
		go func() { got <- upload() }()
		for fake.Requests("PUT", id.String()) == 0 {
			time.Sleep(10 * time.Millisecond)
		}
		remove(t, s, repo, bucketSecret)
		if len(got) != 0 {
			t.Fatal("the upload ended before the removal")
		}
		if err := <-got; !errors.Is(err, db.ErrUnavailable) {
			t.Error("the upload:", err)
		}
		if fake.Contains(bucketSecret) {
			t.Error("the text is in a version of the bucket")
		}
		var removed *RemovedError
		if err := upload(); !errors.As(err, &removed) {
			t.Error("sent again:", err)
		}
		noFaults(t, s)
		if _, faults := verify(t, s); len(faults) != 0 {
			t.Error(faults)
		}
	})
}

// The same for a changeset whose bytes were stored before the removal came.
func TestBucketChangesetDuringRemoval(t *testing.T) {
	quick(t)
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo := appRepo(t, s)
		head := commit(t, s, repo, "one", map[string]string{"a": bucketSecret})
		move(t, s, repo, "refs/heads/main", head)
		in := input(t, s, repo, "late", map[string]string{"b": "late " + bucketSecret}, head)
		remove(t, s, repo, bucketSecret)
		if _, err := s.StoreChangeset(ctx, in); !errors.Is(err, db.ErrUnavailable) {
			t.Error("the changeset:", err)
		}
		if fake.Contains(bucketSecret) {
			t.Error("the text is in a version of the bucket")
		}
	})
}

// A file that is not there is not asked for again and again: a removal after a
// restore meets such files, and waited for each.
func TestBucketMissingAskedOnce(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo, pool := newRepo(t, s, "r")
		commit(t, s, repo, "one", map[string]string{"a": "0123456789"})
		id, _ := format.HashContent([]byte("0123456789"))
		must(t, s.bucket.Delete(ctx, strings.TrimPrefix(keyOf(t, fake, id), "main/"), true))
		_, err := fromBucket(t, s, repo, pool, id)
		if n := fake.Requests("GET", id.String()); err == nil || n > 2 {
			t.Errorf("%d requests: %v", n, err)
		}
	})
}

// A bucket that does not answer takes a minute for each content: after the
// first failure, or the end of the context, no more reads begin.
func TestBucketSearchStopsAtFailure(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		pool := format.RowID{1}
		list := make([]*Content, 100)
		for i := range list {
			id := format.ID{byte(i)}
			list[i] = &Content{pool: pool, ID: id, Size: 1, name: id.String()[:2] + "/" + id.String() + ".raw"}
		}
		ns := needles{{lit: []byte(shortSecret)}}
		search := func(ctx context.Context) {
			t.Helper()
			_, errs := s.searchEach(ctx, ns, list)
			for i, err := range errs {
				if err == nil {
					t.Fatal("content", i, "counts as searched")
				}
			}
		}
		stopped, cancel := context.WithCancel(ctx)
		cancel()
		search(stopped)
		if n := fake.Requests("GET", "contents/"); n != 0 {
			t.Error("reads after the end of the context:", n)
		}
		fake.Fail(taltest.S3Fault{Method: "GET", Times: -1, Status: 500})
		search(ctx)
		if fake.Requests("GET", list[0].name) == 0 {
			t.Error("nothing was read")
		}
		// Each read in the first slots fails, so none of the later ones begins.
		for _, c := range list[searchers:] {
			if n := fake.Requests("GET", c.name); n != 0 {
				t.Fatal("a read began after a failure:", c.name, n)
			}
		}
	})
}
