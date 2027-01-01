package store

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// cacheFiles counts the files of the content cache.
func cacheFiles(t *testing.T, s *Store) (n int) {
	t.Helper()
	filepath.WalkDir(filepath.Join(s.dir, "cache", "contents"), func(_ string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// fillCache reads each content of the pool.
func fillCache(t *testing.T, s *Store, pool format.RowID) {
	t.Helper()
	list, err := s.contentsSince(ctx, pool, 0, nil, 100)
	must(t, err)
	for _, c := range list {
		r, err := s.open(ctx, &c.Content)
		must(t, err)
		must(t, r.Close())
	}
}

func poolOfRemoval(t *testing.T, s *Store, id format.RowID) format.RowID {
	t.Helper()
	return format.RowID(one[[]byte](t, s, `SELECT pool_id FROM removals WHERE removal_id=$1`, id[:]))
}

// The scan reads past the cache, and a server drops what a removal that another
// one ran has taken: by the new removal number of a repository.
func TestRemovalDropRemoved(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, _ *taltest.S3) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret, "clean": "clean"}, theText)
		pool := poolOfRemoval(t, s, id)
		before := cacheFiles(t, s)
		must(t, s.RemovalScan(ctx, id))
		if n := cacheFiles(t, s); n != before {
			t.Error("the scan filled the cache:", before, n)
		}
		fillCache(t, s, pool)
		gone := filepath.Join(s.dir, "cache", "contents", format.RowID{7}.String())
		must(t, os.MkdirAll(gone, 0o700))
		full := cacheFiles(t, s)
		must(t, s.DropRemoved(ctx))
		if n := cacheFiles(t, s); n != full || full == 0 {
			t.Error("without a removal:", full, n)
		}
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Error("the files of a pool that is gone stay")
		}
		for no := range 2 {
			fillCache(t, s, pool)
			exec(t, s, `UPDATE repos SET removal_no=$1 WHERE repo_id=$2`, no+1, repo[:])
			must(t, s.DropRemoved(ctx))
			if n := cacheFiles(t, s); n != 0 {
				t.Error("after removal", no+1, n, "files stay")
			}
			fillCache(t, s, pool)
			must(t, s.DropRemoved(ctx))
			if cacheFiles(t, s) == 0 {
				t.Error("a number that was seen empties the cache again")
			}
		}
	})
}

// A repository that opens before the switch loses the snapshots of its copy,
// which can hold what a repack has pruned since.
func TestRemovalCleanDropsSnapshots(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, _ *taltest.S3) {
		f := newForks(t, s)
		serverAdminAccount(t, s, ana)
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Literals: []RemovalLiteral{{Find: "leaked-and-in-no-content-at-all"}}})
		must(t, err)
		id := made.RemovalID
		for i, repo := range []format.RowID{f.app, f.copy} {
			snapshot := format.RowID{byte(i + 1)}
			exec(t, s, `INSERT INTO snapshots (snapshot_id, repo_id, pool_id, kind, epoch, event_no, removal_no, files, bytes, created_at)
				SELECT $1, repo_id, pool_id, 'copy', 1, 0, 0, '{"files":[],"tips":[]}', 0, 0 FROM repos WHERE repo_id=$2`,
				snapshot[:], repo[:])
		}
		exec(t, s, `DELETE FROM jobs WHERE kind='snapshot'`)
		must(t, s.RemovalScan(ctx, id))
		must(t, s.RemovalOpenClean(ctx, id, f.app))
		if n := one[int](t, s, `SELECT count(*) FROM snapshots WHERE repo_id=$1`, f.app[:]); n != 0 {
			t.Error(n, "snapshots of the opened one stay")
		}
		if n := one[int](t, s, `SELECT count(*) FROM snapshots WHERE repo_id=$1`, f.copy[:]); n != 1 {
			t.Error("the closed one has", n)
		}
		if n := one[int](t, s, `SELECT count(*) FROM jobs WHERE kind='snapshot' AND repo_id=$1`, f.app[:]); n != 1 {
			t.Error("jobs snapshot:", n)
		}
	})
}

// A worker that lost its job while it searched writes no row of the removal.
func TestRemovalRewriteWithoutLease(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		_, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		position := one[[]byte](t, s, `SELECT position FROM removals WHERE removal_id=$1`, id[:])
		fault.Hook = func(point string) {
			if point == "removal.searched" {
				exec(t, s, `UPDATE jobs SET lease_until=0 WHERE kind='removal_run'`)
			}
		}
		defer func() { fault.Hook = nil }()
		var got error
		must(t, s.RunJob(ctx, take(t, s, "removal_run"), func(working context.Context, _ *Job) (time.Duration, error) {
			got = s.RemovalRewrite(working, id)
			return Once, nil
		}))
		if got == nil || !strings.Contains(got.Error(), errLease.Error()) {
			t.Error("rewrite:", got)
		}
		if n := one[int](t, s, `SELECT count(*) FROM removal_rewrites`); n != 0 {
			t.Error(n, "rows were written")
		}
		if now := one[[]byte](t, s, `SELECT position FROM removals WHERE removal_id=$1`, id[:]); string(now) != string(position) {
			t.Errorf("the position moved: %s", now)
		}
		if phase := one[string](t, s, `SELECT phase FROM removals WHERE removal_id=$1`, id[:]); phase != "rewrite" {
			t.Error("phase", phase)
		}
	})
}

// The view from the rows writes nothing: what came after the last round and has
// no new form is not in it.
func TestRemovalViewOf(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, tip := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		must(t, s.RemovalRewrite(ctx, id))
		later := commit(t, s, repo, "later", map[string]string{"t": "1"}, tip)
		gitOf := func(c format.ID) format.GitID {
			return format.GitID(one[[]byte](t, s, `SELECT git_id FROM changesets WHERE changeset_id=$1`, c[:]))
		}
		rows := one[int](t, s, `SELECT count(*) FROM removal_rewrites`)
		view, err := s.RemovalViewOf(ctx, id)
		must(t, err)
		if to, ok := view.Map(gitOf(tip)); !ok || to == gitOf(tip) {
			t.Error("the rewritten one:", to, ok)
		}
		if _, ok := view.Map(gitOf(later)); ok {
			t.Error("the view knows what was not searched")
		}
		if n := one[int](t, s, `SELECT count(*) FROM removal_rewrites`); n != rows {
			t.Error("the view wrote:", n-rows)
		}
	})
}

// The new base of a running removal stays without a row.
func TestRemovalBaseStays(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		_, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		base := format.RowID{6}
		_, err := s.RemovalBase(ctx, id, &NewBase{ID: base})
		must(t, err)
		bases, err := s.Bases(ctx)
		must(t, err)
		if !bases[base] {
			t.Error("the base of a running removal is not kept")
		}
		exec(t, s, `UPDATE removals SET state='done'`)
		if bases, err = s.Bases(ctx); err != nil || bases[base] {
			t.Error("after the removal:", bases[base], err)
		}
	})
}

// A step that nobody takes shows in removal_get.
func TestRemovalStepsWait(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		must(t, s.AddRemovalSteps(ctx, id, "copy", []format.RowID{repo}))
		left, err := s.RemovalStepsLeft(ctx, id)
		must(t, err)
		if left != 1 {
			t.Fatal("steps:", left)
		}
		got, err := s.RemovalGet(ctx, ana, RemovalRef{id})
		must(t, err)
		if got.LastError != "" {
			t.Error("at once:", got.LastError)
		}
		exec(t, s, `UPDATE jobs SET run_after=1 WHERE kind='removal_repo'`)
		_, err = s.RemovalStepsLeft(ctx, id)
		must(t, err)
		got, err = s.RemovalGet(ctx, ana, RemovalRef{id})
		must(t, err)
		if !strings.Contains(got.LastError, "waits for its home") {
			t.Error("after long:", got.LastError)
		}
		must(t, s.inTx(func(tx *sql.Tx) error { return dropSteps(ctx, tx, id) }))
		if left, err = s.RemovalStepsLeft(ctx, id); err != nil || left != 0 {
			t.Error("left:", left, err)
		}
	})
}

// A step that a dead home took and that nobody takes again waits too; one that a
// server works on does not.
func TestRemovalStepsOfDeadHome(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		must(t, s.AddRemovalSteps(ctx, id, "copy", []format.RowID{repo}))
		cause := func(lease int64) string {
			t.Helper()
			exec(t, s, `UPDATE jobs SET attempts=1, run_after=1, lease_until=$1 WHERE kind='removal_repo'`, lease)
			_, err := s.RemovalStepsLeft(ctx, id)
			must(t, err)
			got, err := s.RemovalGet(ctx, ana, RemovalRef{id})
			must(t, err)
			return got.LastError
		}
		if got := cause(now() + time.Minute.Microseconds()); got != "" {
			t.Error("a step that runs:", got)
		}
		if got := cause(1); !strings.Contains(got, "waits for its home") {
			t.Error("a lease that ended long ago:", got)
		}
	})
}

// A worker that asked before the switch and stalled reads after its server saw
// the new number. What that puts into a cache goes when the removal is done.
func TestRemovalStalledReader(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, _ *taltest.S3) {
		repo, id, tip := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		other := New(s.db, t.TempDir()) // a second server
		other.UseBucket(s.bucket)
		pool := poolOfRemoval(t, s, id)
		held, err := s.contentsSince(ctx, pool, 0, nil, 100)
		must(t, err)
		root := format.ID(one[[]byte](t, s, `SELECT tree_id FROM changesets WHERE changeset_id=$1`, tip[:]))
		atSwitch(t, s, id, func() { must(t, s.RemovalWriteFile(ctx, id)) })
		for _, server := range []*Store{s, other} {
			must(t, server.DropRemoved(ctx))
			for _, c := range held {
				r, err := server.open(ctx, &c.Content)
				must(t, err)
				must(t, r.Close())
			}
			_, err := server.tree(ctx, pool, root)
			must(t, err)
			if cacheFiles(t, server) == 0 || server.trees[treeKey{pool, root}] == nil {
				t.Fatal("the late reads filled no cache")
			}
		}
		must(t, s.RemovalOpened(ctx, id, repo))
		must(t, s.RemovalPhase(ctx, id, "open", "purge"))
		must(t, s.RemovalPurge(ctx, id))
		for name, server := range map[string]*Store{"the server of the job": s, "another": other} {
			must(t, server.DropRemoved(ctx))
			if n := cacheFiles(t, server); n != 0 {
				t.Error(name, "keeps files in its cache:", n)
			}
			if server.trees[treeKey{pool, root}] != nil {
				t.Error(name, "keeps the old tree")
			}
		}
	})
}

// A download that runs while its server drops the cache after a removal puts
// nothing into it.
func TestRemovalDownloadOverDrop(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, fake *taltest.S3) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		other := New(s.db, t.TempDir()) // a second server
		other.UseBucket(s.bucket)
		held, err := s.contentsSince(ctx, poolOfRemoval(t, s, id), 0, nil, 100)
		must(t, err)
		atSwitch(t, s, id, func() { must(t, s.RemovalWriteFile(ctx, id)) })
		must(t, other.DropRemoved(ctx))
		asked := fake.Requests("GET", "contents/")
		// The body stops in the middle, long enough for the removal to end.
		fake.Fail(taltest.S3Fault{Method: "GET", Key: "contents/", Times: 1, Stall: 15 * time.Second})
		done := make(chan error, 1)
		go func() {
			r, err := other.open(ctx, &held[0].Content)
			if err == nil {
				err = r.Close()
			}
			done <- err
		}()
		for start := time.Now(); fake.Requests("GET", "contents/") == asked; time.Sleep(time.Millisecond) {
			if time.Since(start) > 10*time.Second {
				t.Fatal("the download did not start")
			}
		}
		must(t, s.RemovalOpened(ctx, id, repo))
		must(t, s.RemovalPhase(ctx, id, "open", "purge"))
		must(t, s.RemovalPurge(ctx, id))
		must(t, other.DropRemoved(ctx))
		select {
		case err := <-done:
			t.Fatal("the download ended before the drop:", err)
		default:
		}
		must(t, <-done)
		if n := cacheFiles(t, other); n != 0 {
			t.Error("the cache keeps files:", n)
		}
	})
}

// A server that went back from a bucket to its disk drops the cache that it had:
// no removal would look there.
func TestRemovalCacheWithoutBucket(t *testing.T) {
	eachBucket(t, func(t *testing.T, s *Store, _ *taltest.S3) {
		repo, pool := newRepo(t, s, "r")
		commit(t, s, repo, "one", map[string]string{"a": "0123456789"})
		fillCache(t, s, pool)
		_, err := s.CopyContents(ctx, nil, t.TempDir())
		must(t, err)
		if cacheFiles(t, s) == 0 {
			t.Fatal("nothing was cached")
		}
		disk := New(s.db, s.dir)
		must(t, disk.DropRemoved(ctx))
		if n := cacheFiles(t, disk); n != 0 {
			t.Error("the cache keeps files:", n)
		}
	})
}

// removal_get says that steps wait, also of a blocked removal, which no job
// looks at. A step that a stopping home gave back and one behind others at a
// home that lives do not wait.
func TestRemovalGetWaiting(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		must(t, s.RemovalScan(ctx, id))
		must(t, s.AddRemovalSteps(ctx, id, "clean", []format.RowID{repo}))
		cause := func() string {
			t.Helper()
			got, err := s.RemovalGet(ctx, ana, RemovalRef{id})
			must(t, err)
			if got.State != "blocked" {
				t.Fatal(got.State)
			}
			return got.LastError
		}
		old := func() { exec(t, s, `UPDATE jobs SET run_after=1 WHERE kind='removal_repo'`) }
		old()
		if got := cause(); !strings.Contains(got, "waits for its home") {
			t.Error("a step that nobody takes:", got)
		}
		stop, cancel := context.WithCancel(ctx)
		defer cancel()
		if err := s.RunJob(stop, take(t, s, "removal_repo"), func(context.Context, *Job) (time.Duration, error) {
			cancel()
			return Once, nil
		}); err != context.Canceled {
			t.Fatal(err)
		}
		if got := cause(); got != "" {
			t.Error("given back just now:", got)
		}
		old()
		server := serverOf(t, s, "a", time.Hour, 0)
		exec(t, s, `UPDATE homes SET server_id=$1 WHERE repo_id=$2`, server[:], repo[:])
		if got := cause(); got != "" {
			t.Error("behind others at a home that lives:", got)
		}
		// Only PostgreSQL reads the lease of a home.
		exec(t, s, `UPDATE servers SET lease_until=1`)
		if got := cause(); (got != "") != s.db.Postgres() {
			t.Error("behind others at a home whose lease ended:", got)
		}
	})
}

// A node that is read while a removal drops the trees is not kept: it may be one
// of those that went.
func TestTreeReadDuringDrop(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		if !s.db.Postgres() {
			return // no way to hold a read of SQLite
		}
		repo, pool := newRepo(t, s, "r")
		tip := commit(t, s, repo, "one", map[string]string{"a": "1"})
		root := format.ID(one[[]byte](t, s, `SELECT tree_id FROM changesets WHERE changeset_id=$1`, tip[:]))
		key := treeKey{pool, root}
		s.dropTrees()
		hold, err := s.db.Write.BeginTx(ctx, nil)
		must(t, err)
		defer hold.Rollback()
		_, err = hold.ExecContext(ctx, `LOCK TABLE trees IN ACCESS EXCLUSIVE MODE`)
		must(t, err)
		done := make(chan struct{})
		var read error
		go func() {
			defer close(done)
			_, read = s.tree(ctx, pool, root)
		}()
		waitForLock(t, s, done)
		s.dropTrees()
		must(t, hold.Rollback())
		<-done
		must(t, read)
		if s.trees[key] != nil {
			t.Error("the node of a read from before the drop is kept")
		}
		_, err = s.tree(ctx, pool, root)
		must(t, err)
		if s.trees[key] == nil {
			t.Error("no node is kept")
		}
	})
}

// RemovalOpenClean opens only before the switch of a removal that runs, and only
// what is closed.
func TestRemovalOpenCleanChecks(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		stays := func(state, phase, held string) {
			t.Helper()
			exec(t, s, `UPDATE removals SET state=$1, phase=$2`, state, phase)
			exec(t, s, `UPDATE removal_repos SET state=$1`, held)
			must(t, s.RemovalOpenClean(ctx, id, repo))
			if got := one[string](t, s, `SELECT state FROM removal_repos`); got != held {
				t.Error("opened in", state, phase, "a repository that was", held)
			}
		}
		stays("running", "copies", "closed")
		stays("cancelled", "ready", "closed")
		stays("running", "rewrite", "built")
	})
}
