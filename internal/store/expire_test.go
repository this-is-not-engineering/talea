package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func expireNow(t testing.TB, s *Store, ids ...format.ID) {
	t.Helper()
	for _, id := range ids {
		exec(t, s, `UPDATE drafts SET expires_at=1 WHERE changeset_id=$1`, id[:])
	}
}

func runExpire(t testing.TB, s *Store) (full bool) {
	t.Helper()
	full, err := s.Expire(ctx)
	must(t, err)
	noFaults(t, s)
	return full
}

// runJobs runs every job of the kind that is due now.
func runJobs(t testing.TB, s *Store, kind string) (n int) {
	t.Helper()
	for {
		j, err := s.TakeJob(ctx, kind)
		must(t, err)
		if j == nil {
			return n
		}
		must(t, s.RunJob(ctx, j, s.Work))
		n++
	}
}

func files(t testing.TB, s *Store) (n int) {
	t.Helper()
	must(t, filesBelow(filepath.Join(s.dir, "contents"), func(string) error { n++; return nil }))
	return n
}

// unlinkAll brings the 14 days of every job unlink to an end and runs them.
func unlinkAll(t testing.TB, s *Store) {
	t.Helper()
	left := one[int](t, s, `SELECT count(*) FROM jobs WHERE kind='unlink'`)
	if left == 0 {
		return
	}
	if due := one[int](t, s, `SELECT count(*) FROM jobs WHERE kind='unlink' AND run_after<$1`, now()+(fileKept/2).Microseconds()); due != 0 {
		t.Fatalf("%d jobs unlink run before 14 days", due)
	}
	exec(t, s, `UPDATE jobs SET run_after=0 WHERE kind='unlink'`)
	runJobs(t, s, "unlink")
}

// wide is so many files that the list of their directory is stored as a
// difference to the one before.
func wide() map[string]string {
	out := map[string]string{}
	for i := range 60 {
		out[fmt.Sprintf("dir/file%02d", i)] = "same"
	}
	return out
}

func empty(t testing.TB, s *Store) {
	t.Helper()
	for _, table := range []string{"changesets", "trees", "contents", "drafts", "uploads", "origins"} {
		if n := count(t, s, table); n != 0 {
			t.Errorf("%d rows left in %s", n, table)
		}
	}
}

func TestExpireDraftStack(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "r")
		first := commit(t, s, repo, "one", wide())
		two := commit(t, s, repo, "two", map[string]string{"dir/file00": "two", "b": "b"}, first)
		three := commit(t, s, repo, "three", map[string]string{"dir/file01": "three"}, two)
		if n := one[int](t, s, `SELECT count(*) FROM trees WHERE base_id IS NOT NULL`); n == 0 {
			t.Fatal("no tree has a base: the test does not look at bases")
		}
		runExpire(t, s)
		if count(t, s, "changesets") != 3 {
			t.Fatal("a draft that has not ended was collected")
		}

		// A parent stays while its child is there.
		expireNow(t, s, first, two)
		runExpire(t, s)
		if count(t, s, "changesets") != 3 || count(t, s, "drafts") != 1 {
			t.Fatal("a parent of a draft was collected")
		}
		canRead(t, s, repo, []bool{false, false, true}, first, two, three)

		expireNow(t, s, three)
		runExpire(t, s)
		empty(t, s)
		// The files stay for 14 days, named by a job.
		if files(t, s) == 0 {
			t.Fatal("the files are gone at once")
		}
		if found, err := s.strays(ctx); err != nil || len(found) != 0 {
			t.Fatalf("files that the job unlink names count as strays: %v %v", found, err)
		}
		unlinkAll(t, s)
		if n := files(t, s); n != 0 {
			t.Errorf("%d files left", n)
		}
		noFaults(t, s)
	})
}

// What a ref of any repository of the pool reaches stays, and so does what a
// draft that goes on shares with it.
func TestExpireKeeps(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "r")
		base := commit(t, s, repo, "base", map[string]string{"a": "shared", "d/e": "deep"})
		move(t, s, repo, "refs/heads/main", base)
		fork := forkOf(t, s, repo, "f")
		draft := commit(t, s, repo, "draft", map[string]string{"new": "only here", "copy": "shared"}, base)
		mine := commit(t, s, fork, "mine", map[string]string{"other": "of the fork"}, base)
		_, _, err := moveRef(s, repo, "refs/heads/main", nil, nil)
		must(t, err)

		expireNow(t, s, base, draft)
		runExpire(t, s)
		canRead(t, s, fork, []bool{true, false, true}, base, draft, mine)
		if n := count(t, s, "changesets"); n != 2 {
			t.Errorf("%d changesets, want base and mine", n)
		}
		if n := count(t, s, "contents"); n != 3 {
			t.Errorf("%d contents, want shared, deep and that of the fork", n)
		}
		unlinkAll(t, s)
		sum, faults := verify(t, s)
		if len(faults) != 0 || sum.FilesWithoutRow != 0 {
			t.Errorf("%+v %v", sum, faults)
		}
	})
}

func TestExpireUpload(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "r")
		upload := func(data string) format.ID {
			u, err := s.Upload(ctx, repo, ana.Principal, strings.NewReader(data), int64(len(data)))
			must(t, err)
			u.Cleanup()
			return u.ID
		}
		alone, used, later := upload("alone"), upload("used"), upload("later")
		commit(t, s, repo, "one", map[string]string{"a": "used"})
		exec(t, s, `UPDATE uploads SET expires_at=1 WHERE content_id<>$1`, later[:])
		runExpire(t, s)
		for id, want := range map[format.ID]int{alone: 0, used: 1, later: 1} {
			if got := one[int](t, s, `SELECT count(*) FROM contents WHERE content_id=$1`, id[:]); got != want {
				t.Errorf("content %s: %d rows, want %d", id, got, want)
			}
		}
		if count(t, s, "uploads") != 1 {
			t.Error("the uploads that ended stay")
		}
		// The same upload again extends the row, and an ended one that was extended stays.
		upload("later")
		exec(t, s, `UPDATE uploads SET expires_at=1`)
		upload("later")
		runExpire(t, s)
		if count(t, s, "uploads") != 1 {
			t.Error("an extended upload was deleted")
		}
	})
}

// A batch of 100 asks for another run, and a chain of more than 200 goes on in a
// job of its own.
func TestCollectInParts(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "r")
		const n = 250
		var ids []format.ID
		var parents []format.ID
		for i := range n {
			id := commit(t, s, repo, fmt.Sprint(i), map[string]string{"a": fmt.Sprint(i % 3)}, parents...)
			ids, parents = append(ids, id), []format.ID{id}
		}
		expireNow(t, s, ids[:n-1]...)
		if !runExpire(t, s) || !runExpire(t, s) || runExpire(t, s) {
			t.Error("full is not told for two full batches of 249 drafts")
		}
		if got := count(t, s, "changesets"); got != n {
			t.Fatalf("%d changesets before the tip ends, want %d", got, n)
		}
		expireNow(t, s, ids[n-1])
		runExpire(t, s)
		if got := count(t, s, "changesets"); got != n-collectBatch {
			t.Errorf("%d changesets after one transaction, want %d", got, n-collectBatch)
		}
		if ran := runJobs(t, s, "collect"); ran != 1 {
			t.Errorf("%d jobs collect, want 1", ran)
		}
		empty(t, s)
		noFaults(t, s)
	})
}

// The last job collect of a pool without repositories takes the pool with it,
// as purge_repo will need it. Tags and erased rows go with their changesets.
func TestCollectPool(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, pool := newRepo(t, s, "r")
		tip := commit(t, s, repo, "one", map[string]string{"a": "1"})
		p := pool[:]
		tag, removal := format.ID{9}, format.RowID{7}
		exec(t, s, `INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, tail, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
			p, tag[:], tag[:20], tip[:], []byte("tag v1\n"))
		for _, object := range []format.ID{tag, tip} {
			exec(t, s, `INSERT INTO erased (pool_id, object_id, removal_id, record) VALUES ($1,$2,$3,$4)`, p, object[:], removal[:], []byte("x"))
		}
		exec(t, s, `INSERT INTO git_trees (pool_id, git_id, data) VALUES ($1,$2,$3)`, p, tag[:20], []byte{})
		exec(t, s, `DELETE FROM drafts`)
		exec(t, s, `DELETE FROM homes`)
		exec(t, s, `DELETE FROM change_versions`)
		exec(t, s, `DELETE FROM changes`)
		exec(t, s, `DELETE FROM repos`)
		must(t, s.inTx(func(tx *sql.Tx) error {
			return s.AddJob(ctx, tx, "collect/x", "collect", format.RowID{}, collectWork{Pool: pool, Changesets: []format.ID{tip}}, 0)
		}))
		runJobs(t, s, "collect")
		empty(t, s)
		for _, table := range []string{"pools", "tags", "erased", "git_trees"} {
			if n := count(t, s, table); n != 0 {
				t.Errorf("%d rows left in %s", n, table)
			}
		}
		unlinkAll(t, s)
		if n := files(t, s); n != 0 {
			t.Errorf("%d files left", n)
		}
	})
}

func TestExpireTokens(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		token := func(n byte, parent any, expires int64) {
			hash, id := append([]byte{n}, make([]byte, 31)...), append([]byte{n}, make([]byte, 15)...)
			exec(t, s, `INSERT INTO tokens (token_hash, token_id, principal_id, parent_id, scope, label, created_by, created_at, expires_at)
				VALUES ($1,$2,$3,$4,'null','',$3,0,$5)`, hash, id, ana.Principal[:], parent, expires)
		}
		long := now() - (tokenKept + 24*3600e9).Microseconds()
		short := now() - (tokenKept - 24*3600e9).Microseconds()
		token(1, nil, long) // a parent of 2
		token(2, append([]byte{1}, make([]byte, 15)...), short)
		token(3, nil, long)
		token(4, nil, short)
		for n, expires := range []int64{long, short} {
			exec(t, s, `INSERT INTO ssh_keys (fingerprint, key_id, principal_id, token_id, public_key, scope, label, created_at, expires_at)
				VALUES ($1,$2,$3,$2,$2,'null','',0,$4)`, append([]byte{byte(n)}, make([]byte, 31)...),
				append([]byte{byte(n)}, make([]byte, 15)...), ana.Principal[:], expires)
		}
		runExpire(t, s)
		if count(t, s, "tokens") != 3 || count(t, s, "ssh_keys") != 1 {
			t.Errorf("%d tokens and %d keys, want 3 and 1", count(t, s, "tokens"), count(t, s, "ssh_keys"))
		}
	})
}

// held runs f in a transaction, starts second while it is open, waits until that
// one waits for a lock, and commits.
func held(t *testing.T, s *Store, f func(tx *sql.Tx) error, second func() error) error {
	t.Helper()
	tx, err := s.db.Write.BeginTx(ctx, nil)
	must(t, err)
	defer tx.Rollback()
	must(t, f(tx))
	done := make(chan struct{})
	var failed error
	go func() {
		defer close(done)
		failed = second()
	}()
	waitForLock(t, s, done)
	must(t, tx.Commit())
	<-done
	return failed
}

// quality.md, "Races in a fixed order": the collector. SQLite has one writer, so
// only PostgreSQL can have them.
func TestCollectorBesideWriters(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		if !s.db.Postgres() {
			return
		}
		repo, pool := newRepo(t, s, "r")
		collect := func(ids ...format.ID) func(tx *sql.Tx) error {
			return func(tx *sql.Tx) error {
				for _, id := range ids {
					if _, err := tx.ExecContext(ctx, `DELETE FROM drafts WHERE changeset_id=$1`, id[:]); err != nil {
						return err
					}
				}
				return s.collect(ctx, tx, pool, ids, nil)
			}
		}

		// A create on the parent that the collector takes: it finds it gone.
		parent := commit(t, s, repo, "parent", map[string]string{"a": "parent"})
		in := input(t, s, repo, "child", map[string]string{"b": "child"}, parent)
		err := held(t, s, collect(parent), func() error { _, err := s.StoreChangeset(ctx, in); return err })
		if !errors.Is(err, access.ErrNotFound) {
			t.Errorf("a create on a parent that was collected: %v", err)
		}
		noFaults(t, s)

		// A create with the content that the collector takes: it writes it again.
		old := commit(t, s, repo, "old", map[string]string{"a": "again"})
		in = input(t, s, repo, "new", map[string]string{"b": "again"})
		must(t, held(t, s, collect(old), func() error { _, err := s.StoreChangeset(ctx, in); return err }))
		noFaults(t, s)
		if data, _, _ := fileBytes(t, s, in.Contents[0].ID); string(data) != "again" {
			t.Errorf("content %q", data)
		}

		// Two collectors, each for one of two children: the parent goes.
		root := commit(t, s, repo, "root", map[string]string{"r": "r"})
		left := commit(t, s, repo, "left", map[string]string{"l": "l"}, root)
		right := commit(t, s, repo, "right", map[string]string{"x": "x"}, root)
		exec(t, s, `DELETE FROM drafts WHERE changeset_id=$1`, root[:])
		must(t, held(t, s, collect(left), func() error { return s.inTx(collect(right)) }))
		if n := one[int](t, s, `SELECT count(*) FROM changesets WHERE changeset_id=$1`, root[:]); n != 0 {
			t.Error("the parent of two collected children stays")
		}
		noFaults(t, s)
	})
}
