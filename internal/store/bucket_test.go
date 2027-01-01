package store

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

var fakes sync.Map // *Bucket to the server that it is of

// inBucket gives s a bucket of its own.
func inBucket(t *testing.T, s *Store) *taltest.S3 {
	t.Helper()
	fake := taltest.NewS3(t)
	b := openTestBucket(t, fake)
	fakes.Store(b, fake)
	s.UseBucket(b)
	return fake
}

func fakeOf(t *testing.T, s *Store) *taltest.S3 {
	t.Helper()
	fake, ok := fakes.Load(s.bucket)
	if !ok {
		t.Fatal("the store has no test bucket")
	}
	return fake.(*taltest.S3)
}

// eachBucket is eachStore with the contents in a bucket.
func eachBucket(t *testing.T, f func(t *testing.T, s *Store, fake *taltest.S3)) {
	quick(t)
	eachStore(t, func(t *testing.T, s *Store) { f(t, s, inBucket(t, s)) })
}

func fromBucket(t *testing.T, s *Store, repo, pool format.RowID, id format.ID) (string, error) {
	t.Helper()
	r, _, err := s.OpenContent(ctx, repo, pool, id)
	if err != nil {
		return "", err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	return string(b), err
}

func TestBucketContents(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo, pool := newRepo(t, s, "r")
		data := strings.Repeat("compress me ", 1000)
		first := commit(t, s, repo, "one", map[string]string{"a": data})
		id, _ := format.HashContent([]byte(data))
		key := fake.Keys("main/contents/")
		if len(key) != 1 || !strings.HasSuffix(key[0], ".gz") {
			t.Fatalf("objects: %v", key)
		}
		if n := len(contentFiles(t, s)); n != 1 {
			t.Fatalf("%d objects, and files in tmp/", n)
		}

		// The first read downloads, the second is from the cache, and several at
		// once share one download.
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if got, err := fromBucket(t, s, repo, pool, id); err != nil || got != data {
					t.Errorf("read: %d bytes, %v", len(got), err)
				}
			})
		}
		wg.Wait()
		if n := fake.Requests("GET", "contents/"); n != 1 {
			t.Fatalf("%d downloads", n)
		}

		// With the bucket away a cached content is read and nothing new is taken.
		fake.Fail(taltest.S3Fault{Status: 503, Times: -1})
		if got, err := fromBucket(t, s, repo, pool, id); err != nil || got != data {
			t.Fatalf("a cached read with the bucket away: %v", err)
		}
		if _, err := s.Upload(ctx, repo, ana.Principal, strings.NewReader("new"), 3); !errors.Is(err, db.ErrUnavailable) {
			t.Fatalf("an upload with the bucket away: %v", err)
		}
		fake.Heal()
		canRead(t, s, repo, []bool{true}, first)

		// A file of the bucket with other bytes is never given out, and a metric
		// counts it.
		up, err := s.Upload(ctx, repo, ana.Principal, strings.NewReader("damaged later"), 13)
		must(t, err)
		up.Cleanup()
		for _, k := range fake.Keys("main/contents/") {
			if strings.Contains(k, up.ID.String()) {
				fake.Set(k, []byte("other bytes!!"), 0)
			}
		}
		if _, err := fromBucket(t, s, repo, pool, up.ID); !errors.Is(err, db.ErrUnavailable) {
			t.Fatalf("a damaged file: %v", err)
		}
		if _, err := fromBucket(t, s, repo, pool, up.ID); !errors.Is(err, db.ErrUnavailable) {
			t.Fatalf("a damaged file was cached: %v", err)
		}
		if _, faults := verify(t, s); len(faults) != 1 || faults[0].Rule != "content_bytes" {
			t.Fatalf("tal verify: %v", faults)
		}
	})
}

// A file above the limit of the cache is streamed. Its hash is checked before
// the last bytes go out; a range of it is not checked.
func TestBucketStream(t *testing.T) {
	was, held := cachedUpTo, heldBack
	cachedUpTo, heldBack = 100, 10
	t.Cleanup(func() { cachedUpTo, heldBack = was, held })
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo, pool := newRepo(t, s, "r")
		raw := make([]byte, 1000) // does not compress, so it is stored as it is
		rand.Read(raw)
		data := string(raw)
		up, err := s.Upload(ctx, repo, ana.Principal, strings.NewReader(data), int64(len(data)))
		must(t, err)
		key := fake.Keys("main/contents/")[0]
		stored := fake.Data(key)
		if strings.HasSuffix(key, ".gz") {
			t.Fatal("compressed") // the test needs raw bytes
		}
		if got, err := fromBucket(t, s, repo, pool, up.ID); err != nil || got != data {
			t.Fatalf("streamed: %d bytes, %v", len(got), err)
		}
		bad := bytes.Clone(stored)
		bad[5] ^= 1
		fake.Set(key, bad, 0)
		got, err := fromBucket(t, s, repo, pool, up.ID)
		if !errors.Is(err, db.ErrUnavailable) || len(got) > len(data)-10 {
			t.Fatalf("a damaged streamed file: %d bytes, %v", len(got), err)
		}
		r, _, err := s.OpenContent(ctx, repo, pool, up.ID)
		must(t, err)
		defer r.Close()
		_, err = r.Seek(990, io.SeekStart)
		must(t, err)
		if tail, err := io.ReadAll(r); err != nil || string(tail) != data[990:] {
			t.Fatalf("a range: %q %v", tail, err)
		}
		if files, err := os.ReadDir(filepath.Join(s.dir, "cache", "contents")); err == nil && len(files) != 0 {
			t.Fatal("a streamed file is in the cache")
		}
	})
}

func TestBucketCacheDropsTheOldest(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo, pool := newRepo(t, s, "r")
		s.cache.max = 25
		var ids []format.ID
		for _, data := range []string{"aaaaaaaaaa", "bbbbbbbbbb", "cccccccccc"} {
			up, err := s.Upload(ctx, repo, ana.Principal, strings.NewReader(data), 10)
			must(t, err)
			ids = append(ids, up.ID)
		}
		for _, i := range []int{0, 1, 0, 2, 0, 1} {
			_, err := fromBucket(t, s, repo, pool, ids[i])
			must(t, err)
		}
		// a, b, a (cached), c drops b, a (cached), b again.
		if n := fake.Requests("GET", "contents/"); n != 4 {
			t.Fatalf("%d downloads, want 4", n)
		}
		// A new process fills its list from the directory.
		if again := newCache(s); again.used.Len() == 0 {
			t.Fatal("the cache forgot its files")
		}
	})
}

// Design test 20: the sweep keeps an old file that a waiting job unlink names.
func TestBucketSweep(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo, _ := newRepo(t, s, "r")
		commit(t, s, repo, "one", map[string]string{"a": "kept"})
		exec(t, s, `UPDATE drafts SET expires_at=1`)
		runExpire(t, s)
		fake.Set("main/contents/junk", []byte("x"), strayKept+time.Hour)
		fake.Set("main/contents/young", []byte("x"), time.Hour)
		fake.Set("main/removals/old.json", []byte("{}"), strayKept+time.Hour)
		fake.Age(strayKept + time.Hour)
		fake.Set("main/contents/young", []byte("x"), time.Hour)
		must(t, s.Sweep(ctx))
		var left []string
		for _, k := range fake.Keys("main/") {
			left = append(left, strings.TrimPrefix(k, "main/"))
		}
		if len(left) != 3 || !strings.HasPrefix(left[0], "contents/") || left[1] != "contents/young" || left[2] != "removals/old.json" {
			t.Fatalf("after the sweep: %v", left)
		}
		unlinkAll(t, s)
		if n := files(t, s); n != 1 {
			t.Fatalf("%d files after unlink", n)
		}
	})
}

// A removal leaves the text in no version that the bucket keeps.
func TestBucketRemoval(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		owner(t, s)
		app, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/app"})
		must(t, err)
		repo := app.ID
		const secret = "token=s3cr3t-marker-value"
		// Also a copy that the collector has deleted before: an old version keeps it.
		up, err := s.Upload(ctx, repo, ana.Principal, strings.NewReader(secret+" early"), int64(len(secret)+6))
		must(t, err)
		exec(t, s, `UPDATE uploads SET expires_at=1`)
		runExpire(t, s)
		unlinkAll(t, s)
		_ = up
		head := commit(t, s, repo, "one", map[string]string{"a": "before " + secret + " after"})
		move(t, s, repo, "refs/heads/main", head)
		remove(t, s, repo, secret)
		if fake.Contains(secret) {
			t.Fatal("the text is still in a version of the bucket")
		}
		if len(fake.Keys("main/removals/")) != 1 {
			t.Fatalf("records: %v", fake.Keys("main/removals/"))
		}
		if _, faults := verify(t, s); len(faults) != 0 {
			t.Fatal(faults)
		}
	})
}

// remove runs a removal of one literal from ana/app to its end, without git.
func remove(t *testing.T, s *Store, repo format.RowID, find string) {
	t.Helper()
	serverAdminAccount(t, s, ana)
	made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: find}}})
	must(t, err)
	must(t, s.RemovalWriteFile(ctx, made.RemovalID))
	atSwitch(t, s, made.RemovalID, func() {})
	must(t, s.RemovalOpened(ctx, made.RemovalID, repo))
	must(t, s.RemovalPhase(ctx, made.RemovalID, "open", "purge"))
	must(t, s.RemovalPurge(ctx, made.RemovalID))
	if got, err := s.RemovalGet(ctx, ana, RemovalRef{made.RemovalID}); err != nil || got.State != "done" {
		t.Fatalf("removal: %+v %v", got, err)
	}
}

// bucketed makes eachStore put the contents into a bucket.
var bucketed bool

// The behaviour tests of the parts that touch the files, again with a bucket.
func TestInBucket(t *testing.T) {
	quick(t)
	bucketed = true
	t.Cleanup(func() { bucketed = false })
	for name, test := range map[string]func(*testing.T){
		"changesets": TestStoreChangeset, "refused": TestRemovedIsRefused, "expire": TestExpireDraftStack,
		"collector": TestCollectorRaces, "split": TestSplit, "split and removal": TestSplitRemovalAndWriters,
		"split thrown away": TestSplitCancelledRemovalAfterThrowAway, "split with a tag": TestSplitTagDuringSplit,
		"removal from": TestRemovalFrom, "removal and forks": TestRemovalForkLeaks, "removal blocks": TestRemovalTwoBlocks,
	} {
		t.Run(name, test)
	}
}

// With a bucket a backup is the database and removals/. A restore wants the bucket.
func TestBucketBackup(t *testing.T) {
	quick(t)
	eachBackup(t, func(t *testing.T, s *Store, dsn string) {
		fake := inBucket(t, s)
		someHistory(t, s)
		must(t, s.writeObject(ctx, "removals/one.json", []byte("{}")))
		backup, err := s.Backup(ctx, dsn, filepath.Join(t.TempDir(), "backups"))
		must(t, err)
		if _, err := os.Stat(filepath.Join(backup, "contents")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("contents in the backup: %v", err)
		}
		if _, err := Restore(ctx, target(t, s, dsn), t.TempDir(), nil, backup, nil); !errors.Is(err, format.ErrInvalid) {
			t.Fatalf("a restore without the bucket: %v", err)
		}
		// The record of a removal comes back into the bucket.
		must(t, s.bucket.Delete(ctx, "removals/one.json", true))
		sum, err := Restore(ctx, target(t, s, dsn), t.TempDir(), s.bucket, backup, func(f Fault) { t.Error(f) })
		must(t, err)
		if sum.Contents == 0 || len(fake.Keys("main/removals/")) != 1 {
			t.Fatalf("restored: %+v %v", sum, fake.Keys("main/removals/"))
		}
	})
}

// tal contents copy, from disk to a bucket and back.
func TestCopyContents(t *testing.T) {
	quick(t)
	eachStore(t, func(t *testing.T, s *Store) {
		someHistory(t, s)
		must(t, s.writeObject(ctx, "removals/one.json", []byte("{}")))
		fake := taltest.NewS3(t)
		b := openTestBucket(t, fake)
		n, err := s.CopyContents(ctx, b, t.TempDir())
		must(t, err)
		if n != files(t, s)+1 || len(fake.Keys("main/")) != n {
			t.Fatalf("%d copied, %d files, %v", n, files(t, s), fake.Keys("main/"))
		}
		if again, err := s.CopyContents(ctx, b, t.TempDir()); err != nil || again != 0 {
			t.Fatalf("a second run: %d %v", again, err)
		}
		// The bucket alone serves it.
		moved := New(s.db, t.TempDir())
		moved.UseBucket(b)
		if _, faults := verify(t, moved); len(faults) != 0 {
			t.Fatal(faults)
		}
		// And back into an empty directory.
		back := New(s.db, t.TempDir())
		moved.dir = back.dir
		if copied, err := moved.CopyContents(ctx, nil, t.TempDir()); err != nil || copied != n {
			t.Fatalf("to another directory: %d %v", copied, err)
		}
		if _, faults := verify(t, back); len(faults) != 0 {
			t.Fatal(faults)
		}
	})
}
