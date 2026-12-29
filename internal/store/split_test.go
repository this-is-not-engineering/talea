package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// forks is a public ana/app with a tag and a draft, and its fork ana/copy with
// a branch of its own.
type forks struct {
	app, copy                 format.RowID
	first, tagged, draft, own format.ID
}

func newForks(t *testing.T, s *Store) (f forks) {
	t.Helper()
	owner(t, s)
	app, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/app", Visibility: "public"})
	must(t, err)
	f.app = app.ID
	f.first = commit(t, s, f.app, "one", map[string]string{"dir/a": "1"})
	f.tagged = commit(t, s, f.app, "two", map[string]string{"dir/a": "1", "dir/b": "2"}, f.first)
	pool := one[[]byte](t, s, `SELECT pool_id FROM repos WHERE repo_id=$1`, f.app[:])
	tag := format.ID{9}
	exec(t, s, `INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, tail, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
		pool, tag[:], tag[:20], f.tagged[:], []byte("tag v1\n"))
	first := callOf(f.app, to(main_, format.ID{}, f.tagged), to("refs/tags/v1", format.ID{}, tag))
	first.JustStored = []format.ID{tag}
	moveAll(t, s, first)
	fork, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/copy"})
	must(t, err)
	f.copy = fork.ID
	f.own = commit(t, s, f.copy, "of the fork", map[string]string{"dir/secret": "hunter2"}, f.tagged)
	moveAll(t, s, callOf(f.copy, to("refs/heads/own", format.ID{}, f.own)))
	f.draft = commit(t, s, f.app, "a draft", map[string]string{"dir/c": "3"}, f.tagged)
	return f
}

func visibility(t *testing.T, s *Store, repo, v string, confirm ...string) (Repository, error) {
	t.Helper()
	return s.RepoSet(ctx, ana, RepoSetInput{Repo: repo, Visibility: &v, ConfirmForks: confirm})
}

func poolID(t *testing.T, s *Store, repo format.RowID) format.RowID {
	t.Helper()
	return format.RowID(one[[]byte](t, s, `SELECT pool_id FROM repos WHERE repo_id=$1`, repo[:]))
}

// soundButTags is sound; the tag of these tests has bytes that are made up.
func soundButTags(t *testing.T, s *Store) {
	t.Helper()
	age(t, s)
	must(t, s.Sweep(ctx))
	sum, faults := verify(t, s)
	faults = slices.DeleteFunc(faults, func(f Fault) bool { return f.Rule == "tag_bytes" })
	if len(faults) != 0 || sum.FilesWithoutRow != 0 {
		t.Fatalf("faults: %+v %v", sum, faults)
	}
}

// lower makes the batches of the split small.
func lower(t *testing.T, n int) {
	was := splitBatch
	splitBatch = n
	t.Cleanup(func() { splitBatch = was })
}

func TestSplit(t *testing.T) {
	lower(t, 1)
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		old := poolID(t, s, f.app)

		var move *MoveError
		_, err := visibility(t, s, "ana/app", "private")
		if !errors.As(err, &move) || !errors.Is(err, access.ErrConflict) ||
			!slices.Equal(move.Details["forks"].([]string), []string{f.copy.String()}) {
			t.Fatal("without confirm_forks:", err)
		}
		if _, err := visibility(t, s, "ana/app", "private", f.app.String()); !errors.Is(err, access.ErrConflict) {
			t.Error("another list:", err)
		}
		if _, err := visibility(t, s, "ana/app", "hidden"); !errors.Is(err, format.ErrInvalid) {
			t.Error("a word that is none:", err)
		}
		out, err := visibility(t, s, "ana/app", "private", f.copy.String())
		must(t, err)
		if out.Visibility != "private" || !out.Splitting || poolID(t, s, f.app) != old {
			t.Errorf("before the split: %+v", out)
		}
		if _, err := visibility(t, s, "ana/app", "public", f.copy.String()); !errors.Is(err, db.ErrUnavailable) {
			t.Error("while the pool is split:", err)
		}
		// expire leaves it alone meanwhile.
		exec(t, s, `UPDATE drafts SET expires_at=1 WHERE changeset_id=$1`, f.draft[:])
		runExpire(t, s)
		if one[int](t, s, `SELECT count(*) FROM drafts WHERE changeset_id=$1`, f.draft[:]) != 1 {
			t.Fatal("expire took a draft of a repository that is being split")
		}
		exec(t, s, `UPDATE drafts SET expires_at=$2 WHERE changeset_id=$1`, f.draft[:], now()+draftLife.Microseconds())

		if n := runJobs(t, s, "split_pool"); n != 1 {
			t.Fatal("jobs:", n)
		}
		to := poolID(t, s, f.app)
		if to == old || poolID(t, s, f.copy) != old {
			t.Fatal("pools", old, to)
		}
		if got := one[string](t, s, `SELECT string_agg(kind, ' ' ORDER BY kind) FROM jobs WHERE kind IN ('split_pool','unborrow','collect')`); got != "collect unborrow" {
			t.Error("jobs after:", got)
		}
		// The new pool has what the repository has, and nothing of the fork.
		for id, want := range map[format.ID]int{f.first: 1, f.tagged: 1, f.draft: 1, f.own: 0} {
			if n := one[int](t, s, `SELECT count(*) FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, to[:], id[:]); n != want {
				t.Errorf("%s in the new pool: %d, want %d", id, n, want)
			}
		}
		if n := one[int](t, s, `SELECT count(*) FROM changesets WHERE pool_id=$1 AND chain_id<0`, to[:]); n != 0 {
			t.Error("chains without their number:", n)
		}
		runJobs(t, s, "collect")
		for id, want := range map[format.ID]int{f.tagged: 1, f.own: 1, f.draft: 0} {
			if n := one[int](t, s, `SELECT count(*) FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, old[:], id[:]); n != want {
				t.Errorf("%s in the old pool: %d, want %d", id, n, want)
			}
		}
		if got := one[string](t, s, `SELECT data FROM events WHERE repo_id=$1 ORDER BY event_no DESC LIMIT 1`, f.app[:]); got !=
			`{"change":"visibility","from":"public","to":"private"}` {
			t.Error("event", got)
		}
		unlinkAll(t, s)
		soundButTags(t, s)
		faults, err := s.CheckRows(ctx)
		must(t, err)
		if len(faults) > 0 {
			t.Error(faults)
		}
		// Both still work.
		commit(t, s, f.app, "more", map[string]string{"dir/d": "4"}, f.tagged)
		commit(t, s, f.copy, "more", map[string]string{"dir/d": "5"}, f.own)

		// To private, alone in its pool: at once.
		out, err = visibility(t, s, "ana/copy", "private")
		must(t, err)
		if out.Visibility != "private" || out.Splitting {
			t.Errorf("alone: %+v", out)
		}
		// To public: the split comes first. The source of ana/copy is private.
		_, err = s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/copy", To: "ana/third"})
		must(t, err)
		third := one[[]byte](t, s, `SELECT repo_id FROM repos WHERE name='third'`)
		if _, err := visibility(t, s, "ana/copy", "public", format.RowID(third).String()); !errors.Is(err, access.ErrDenied) {
			t.Error("a fork of a private repository, not by a server_admin:", err)
		}
		exec(t, s, `INSERT INTO grants (principal_id, scope, right_name, pattern, created_by, created_at)
			VALUES ($1,'server','server_admin','',$1,0)`, ana.Principal[:])
		out, err = visibility(t, s, "ana/copy", "public", format.RowID(third).String())
		must(t, err)
		if out.Visibility != "private" || !out.Splitting {
			t.Errorf("before the split: %+v", out)
		}
		runJobs(t, s, "split_pool")
		if got := one[string](t, s, `SELECT visibility FROM repos WHERE repo_id=$1`, f.copy[:]); got != "public" || poolID(t, s, f.copy) == old {
			t.Error("after the split:", got)
		}
		if got := one[string](t, s, `SELECT data FROM events WHERE repo_id=$1 ORDER BY event_no DESC LIMIT 1`, f.copy[:]); !strings.Contains(got, `"to":"public"`) {
			t.Error("event", got)
		}
		soundButTags(t, s)
	})
}

// A removal that begins in the middle of a split leaves no copy behind, and the
// split starts again when it has ended. What is new at the end goes along.
func TestSplitRemovalAndWriters(t *testing.T) {
	lower(t, 1)
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		old := poolID(t, s, f.app)
		_, err := visibility(t, s, "ana/app", "private", f.copy.String())
		must(t, err)
		j := take(t, s, "split_pool")
		p := &splitter{s: s, j: j, repo: f.app}
		must(t, p.unpack())
		done, wait, err := p.begin(ctx)
		must(t, err)
		if done || wait != 0 || p.to == (format.RowID{}) {
			t.Fatal("begin", done, wait)
		}
		copyOne := func() {
			t.Helper()
			must(t, p.tx(ctx, func(tx *sql.Tx) error {
				_, err := p.copy(ctx, tx, 1)
				return err
			}))
		}
		copyOne()

		exec(t, s, `INSERT INTO removals (removal_id, case_id, pool_id, state, phase, whole_repo, reason, created_by, created_at)
			VALUES ($1,$1,$2,'running','scan',0,'test',$3,1)`, f.app[:], old[:], ana.Principal[:])
		made := p.to
		exec(t, s, `UPDATE jobs SET lease_until=0, run_after=0 WHERE job_key=$1`, j.Key)
		runJobs(t, s, "split_pool")
		if poolID(t, s, f.app) != old {
			t.Fatal("split during a removal")
		}
		if n := one[int](t, s, `SELECT (SELECT count(*) FROM changesets WHERE pool_id=$1) + (SELECT count(*) FROM pools WHERE pool_id=$1)`, made[:]); n != 0 {
			t.Error("the new pool stays:", n)
		}
		exec(t, s, `UPDATE removals SET state='done'`)
		exec(t, s, `UPDATE jobs SET lease_until=0, run_after=0 WHERE job_key=$1`, j.Key)

		j = take(t, s, "split_pool")
		p = &splitter{s: s, j: j, repo: f.app}
		must(t, p.unpack())
		_, _, err = p.begin(ctx)
		must(t, err)
		copyOne()
		// A move and a draft after their turn.
		late := commit(t, s, f.app, "late", map[string]string{"dir/late": "6"}, f.tagged)
		moveAll(t, s, callOf(f.app, to(main_, f.tagged, late)))
		removal, err := p.end(context.Background())
		must(t, err)
		if removal || poolID(t, s, f.app) != p.to {
			t.Fatal("no switch", removal)
		}
		for _, id := range []format.ID{f.first, f.tagged, f.draft, late} {
			to := p.to
			if n := one[int](t, s, `SELECT count(*) FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, to[:], id[:]); n != 1 {
				t.Error("not in the new pool:", id)
			}
		}
		soundButTags(t, s)
		faults, err := s.CheckRows(ctx)
		must(t, err)
		if len(faults) > 0 {
			t.Error(faults)
		}
	})
}

// An upload that commits while a batch copies the contents waits for the next
// look, which links its file: a row without one would lose the object.
func TestSplitUploadDuringCopy(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		if !s.db.Postgres() {
			return // SQLite has one writer
		}
		f := newForks(t, s)
		put := func(data string) format.ID {
			t.Helper()
			oid, _ := pointerTo(data)
			cleanup, err := s.PutObject(ctx, f.app, ana.Principal, oid, strings.NewReader(data), int64(len(data)))
			must(t, err)
			cleanup()
			return oid
		}
		p := began(t, s, f)
		put("there before the batch")
		late, err := s.WriteContent(ctx, f.app, strings.NewReader("sent during the batch"), 21, MaxObject)
		must(t, err)

		// The copy stops at its first row, with its files linked.
		block, err := s.db.Write.BeginTx(ctx, nil)
		must(t, err)
		defer block.Rollback()
		_, err = block.ExecContext(ctx, `LOCK TABLE contents IN SHARE ROW EXCLUSIVE MODE`)
		must(t, err)
		copied := make(chan error, 1)
		go func() {
			copied <- p.tx(ctx, func(tx *sql.Tx) error {
				_, err := p.copy(ctx, tx, 500)
				return err
			})
		}()
		for one[int](t, s, `SELECT count(*) FROM pg_locks WHERE relation='contents'::regclass AND NOT granted`) == 0 {
			select {
			case err := <-copied:
				t.Fatal("the copy did not wait:", err)
			case <-time.After(10 * time.Millisecond):
			}
		}
		_, err = s.insertContent(ctx, block, p.from, late)
		must(t, err)
		must(t, insertObject(ctx, block, f.app, p.from, ana.Principal, late.ID))
		must(t, block.Commit())
		must(t, <-copied)
		switched(t, s, p)
		if _, ok, err := s.OpenContent(ctx, f.app, p.to, late.ID); err != nil {
			t.Error("the late object:", ok, err)
		}
	})
}

// A removal that was cancelled after the new pool went, and whose transaction
// failed, leaves rows without files: the pool is made again.
func TestSplitCancelledRemovalAfterThrowAway(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		old := poolID(t, s, f.app)
		p := began(t, s, f)
		exec(t, s, `INSERT INTO removals (removal_id, case_id, pool_id, state, phase, whole_repo, reason, created_by, created_at)
			VALUES ($1,$1,$2,'blocked','scan',0,'test',$3,1)`, f.app[:], old[:], ana.Principal[:])
		lost := errors.New("the commit does not happen")
		if err := p.tx(ctx, func(tx *sql.Tx) error {
			if gone, err := p.removal(ctx, tx); err != nil || !gone {
				t.Error("removal:", gone, err)
			}
			return lost
		}); !errors.Is(err, lost) {
			t.Fatal(err)
		}
		exec(t, s, `UPDATE removals SET state='cancelled'`)
		exec(t, s, `UPDATE jobs SET lease_until=0, run_after=0 WHERE job_key=$1`, p.j.Key)
		runJobs(t, s, "split_pool")
		exec(t, s, `UPDATE jobs SET lease_until=0, run_after=0 WHERE kind='split_pool'`)
		runJobs(t, s, "split_pool")
		if poolID(t, s, f.app) == old {
			t.Fatal("no switch")
		}
		runJobs(t, s, "collect")
		soundButTags(t, s)
	})
}

// began splits ana/app of newForks up to the point after its batches.
func began(t *testing.T, s *Store, f forks) *splitter {
	t.Helper()
	_, err := visibility(t, s, "ana/app", "private", f.copy.String())
	must(t, err)
	p := &splitter{s: s, j: take(t, s, "split_pool"), repo: f.app}
	must(t, p.unpack())
	_, _, err = p.begin(ctx)
	must(t, err)
	must(t, p.tx(ctx, func(tx *sql.Tx) error {
		_, err := p.copy(ctx, tx, 500)
		return err
	}))
	return p
}

// switched ends the split of began and runs its jobs.
func switched(t *testing.T, s *Store, p *splitter) {
	t.Helper()
	removal, err := p.end(ctx)
	must(t, err)
	if removal || poolID(t, s, p.repo) != p.to {
		t.Fatal("no switch", removal)
	}
	exec(t, s, `DELETE FROM jobs WHERE kind='split_pool'`)
	runJobs(t, s, "collect")
	unlinkAll(t, s)
	soundButTags(t, s)
	faults, err := s.CheckRows(ctx)
	must(t, err)
	if len(faults) > 0 {
		t.Error(faults)
	}
}

func inPool(t *testing.T, s *Store, table, column string, pool format.RowID, id []byte) int {
	t.Helper()
	return one[int](t, s, `SELECT count(*) FROM `+table+` WHERE pool_id=$1 AND `+column+`=$2`, pool[:], id)
}

func TestSplitTagDuringSplit(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		p := began(t, s, f)
		tag, forks := format.ID{8}, format.ID{7}
		for _, id := range []format.ID{tag, forks} {
			exec(t, s, `INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, tail, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
				p.from[:], id[:], id[:20], f.tagged[:], []byte("tag v2\n"))
		}
		for repo, id := range map[format.RowID]format.ID{f.app: tag, f.copy: forks} {
			call := callOf(repo, to("refs/tags/v2", format.ID{}, id))
			call.JustStored = []format.ID{id}
			moveAll(t, s, call)
		}
		switched(t, s, p)
		if inPool(t, s, "tags", "tag_id", p.to, tag[:]) != 1 {
			t.Error("the tag stayed behind")
		}
		// On a shared changeset, but only the fork names it.
		if inPool(t, s, "tags", "tag_id", p.to, forks[:]) != 0 {
			t.Error("a tag of the fork went along")
		}
	})
}

func TestSplitGitTrees(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		old := poolID(t, s, f.app)
		kept := func(git format.GitID, data []byte) {
			exec(t, s, `INSERT INTO git_trees (pool_id, git_id, data) VALUES ($1,$2,$3)`, old[:], git[:], data)
		}
		received, hollow, other := format.GitID{1}, format.GitID{2}, format.GitID{3}
		// The root of the first changeset as if it had been received, with a
		// directory that no entry of the node names.
		exec(t, s, `UPDATE trees SET git_id=$2 WHERE tree_id=(SELECT tree_id FROM changesets WHERE changeset_id=$1)`,
			f.first[:], received[:])
		clear(s.trees)
		kept(received, append([]byte("40000 hollow\x00"), hollow[:]...))
		kept(hollow, []byte{})
		kept(other, []byte("of the fork"))

		p := began(t, s, f)
		removal, err := p.end(ctx)
		must(t, err)
		if removal {
			t.Fatal("no switch")
		}
		for git, want := range map[format.GitID]int{received: 1, hollow: 1, other: 0} {
			if n := inPool(t, s, "git_trees", "git_id", p.to, git[:]); n != want {
				t.Errorf("%x in the new pool: %d, want %d", git[0], n, want)
			}
		}
	})
}

// A draft and an LFS object that end during a split: expire leaves them alone,
// and what went anyway does not stay in the new pool.
func TestSplitExpiry(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		const data = "a large file"
		oid := format.ID(sha256.Sum256([]byte(data)))
		_, err := s.PutObject(ctx, f.app, ana.Principal, oid, strings.NewReader(data), int64(len(data)))
		must(t, err)
		exec(t, s, `UPDATE lfs_objects SET created_at=1`)
		p := began(t, s, f)
		exec(t, s, `UPDATE drafts SET expires_at=1 WHERE changeset_id=$1`, f.draft[:])
		row := expiredRow{repo: f.app, pool: p.from, id: f.draft}
		// As if the list was read before the job appeared.
		must(t, s.update(ctx, func(tx *sql.Tx) error { return s.expireRow(ctx, tx, row, now()) }))
		s.objectsSwept.Store(0)
		must(t, s.expireObjects(ctx, now()))
		if one[int](t, s, `SELECT (SELECT count(*) FROM drafts WHERE changeset_id=$1) + (SELECT count(*) FROM lfs_objects)`, f.draft[:]) != 2 {
			t.Fatal("expire took a row of a repository that is being split")
		}
		// They go all the same, as when the job appears during the delete.
		must(t, s.update(ctx, func(tx *sql.Tx) error {
			for _, stmt := range []string{`DELETE FROM drafts WHERE changeset_id=$1`, `DELETE FROM lfs_objects WHERE oid<>$1`} {
				if _, err := tx.ExecContext(ctx, stmt, f.draft[:]); err != nil {
					return err
				}
			}
			return s.collect(ctx, tx, p.from, []format.ID{f.draft}, []format.ID{oid})
		}))
		switched(t, s, p)
		if inPool(t, s, "changesets", "changeset_id", p.to, f.draft[:]) != 0 || inPool(t, s, "contents", "content_id", p.to, oid[:]) != 0 {
			t.Error("the new pool keeps what expired")
		}
	})
}

// A delete that waited for the switch does not take a draft of the new pool.
func TestSplitExpiryAfterSwitch(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		p := began(t, s, f)
		exec(t, s, `UPDATE drafts SET expires_at=1 WHERE changeset_id=$1`, f.draft[:])
		_, err := p.end(ctx)
		must(t, err)
		exec(t, s, `DELETE FROM jobs WHERE kind='split_pool'`)
		row := expiredRow{repo: f.app, pool: p.from, id: f.draft}
		must(t, s.update(ctx, func(tx *sql.Tx) error { return s.expireRow(ctx, tx, row, now()) }))
		if one[int](t, s, `SELECT count(*) FROM drafts WHERE changeset_id=$1`, f.draft[:]) != 1 {
			t.Error("the draft went, and its changeset stays in the new pool")
		}
	})
}

// The first try of begin loses a race. Only PostgreSQL can be made to: the
// count of the tries must not go back with the transaction.
func TestSplitBeginAgain(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		if !s.db.Postgres() {
			return
		}
		f := newForks(t, s)
		_, err := visibility(t, s, "ana/app", "private", f.copy.String())
		must(t, err)
		exec(t, s, `CREATE SEQUENCE tries`)
		exec(t, s, `CREATE FUNCTION race() RETURNS trigger AS $$ BEGIN
			IF nextval('tries') = 1 THEN RAISE SQLSTATE '40001'; END IF; RETURN NEW; END $$ LANGUAGE plpgsql`)
		exec(t, s, `CREATE TRIGGER race BEFORE UPDATE OF payload ON jobs FOR EACH ROW EXECUTE FUNCTION race()`)
		p := &splitter{s: s, j: take(t, s, "split_pool"), repo: f.app}
		must(t, p.unpack())
		_, _, err = p.begin(ctx)
		must(t, err)
		if one[int](t, s, `SELECT count(*) FROM pools WHERE pool_id=$1`, p.to[:]) != 1 {
			t.Fatal("no new pool after the second try")
		}
	})
}

func TestSplitFork(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		_, err := visibility(t, s, "ana/app", "private", f.copy.String())
		must(t, err)
		fork := func() error {
			_, err := s.RepoFork(ctx, ana, format.RowID{}, RepoForkInput{Repo: "ana/app", To: "ana/late"})
			return err
		}
		if err := fork(); !errors.Is(err, db.ErrUnavailable) {
			t.Fatal("a fork while the pool is split:", err)
		}
		runJobs(t, s, "split_pool")
		must(t, fork())
		if late := format.RowID(one[[]byte](t, s, `SELECT repo_id FROM repos WHERE name='late'`)); poolID(t, s, late) != poolID(t, s, f.app) {
			t.Error("the fork is in another pool than its source")
		}
	})
}
