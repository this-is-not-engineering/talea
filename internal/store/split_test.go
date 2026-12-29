package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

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
