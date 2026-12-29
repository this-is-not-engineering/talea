package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

const main_ = "refs/heads/main"

// to is one move; a zero id is an absent ref.
func to(ref string, old, next format.ID) Move {
	m := Move{Ref: ref}
	if old != (format.ID{}) {
		m.Old = &old
	}
	if next != (format.ID{}) {
		m.New = &next
	}
	return m
}

func forced(m Move) Move {
	m.Force = true
	return m
}

func callOf(repo format.RowID, moves ...Move) MoveCall {
	return MoveCall{Repo: repo, Caller: ana, Epoch: 1, Via: "ref_set", Atomic: true, Moves: moves}
}

// moveAll moves and then shows the events, as a caller of moveRefs does with
// syncCopy.
func moveAll(t testing.TB, s *Store, m MoveCall) []Moved {
	t.Helper()
	out, err := s.MoveRefs(ctx, m)
	must(t, err)
	var last int64
	for _, r := range out {
		must(t, r.Refused)
		last = max(last, r.EventNo)
	}
	if last > 0 {
		must(t, s.ShowEvents(ctx, m.Repo, m.Epoch, last))
	}
	return out
}

func refused(t *testing.T, s *Store, m MoveCall, code error) *MoveError {
	t.Helper()
	before := numbers(t, s, m.Repo)
	out, err := s.MoveRefs(ctx, m)
	if !errors.Is(err, code) {
		t.Errorf("%v: got %v, want %v", m.Moves[0].Ref, err, code)
	}
	for _, r := range out {
		if r.MoveNo != 0 || r.EventNo != 0 {
			t.Errorf("a refused call answers a number: %+v", r)
		}
	}
	if after := numbers(t, s, m.Repo); after != before {
		t.Errorf("a refused call wrote: %v, before %v", after, before)
	}
	why := &MoveError{}
	errors.As(err, &why)
	return why
}

// numbers are what a move writes.
func numbers(t testing.TB, s *Store, repo format.RowID) (n [4]int) {
	t.Helper()
	for i, stmt := range []string{
		`SELECT count(*) FROM ref_moves WHERE repo_id=$1`, `SELECT count(*) FROM events WHERE repo_id=$1`,
		`SELECT count(*) FROM landed WHERE repo_id=$1`, `SELECT count(*) FROM refs WHERE repo_id=$1`,
	} {
		n[i] = one[int](t, s, stmt, repo[:])
	}
	return n
}

func tipOf(t testing.TB, s *Store, repo format.RowID, ref string) format.ID {
	t.Helper()
	var id []byte
	err := s.db.Read.QueryRowContext(ctx, `SELECT changeset_id FROM refs WHERE repo_id=$1 AND name=$2`, repo[:], ref).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return format.ID{}
	}
	must(t, err)
	return format.ID(id)
}

// person makes an account that has these rights on a repository.
func person(t testing.TB, s *Store, n byte, name string, repo format.RowID, rights ...string) *access.Caller {
	t.Helper()
	id := format.RowID{n}
	exec(t, s, `INSERT INTO principals (principal_id, kind, name, display, created_at) VALUES ($1,'person',$2,'',0)
		ON CONFLICT (principal_id) DO NOTHING`, id[:], name)
	for _, right := range rights {
		pattern := ""
		if right == "land" {
			pattern = "refs/*"
		}
		exec(t, s, `INSERT INTO grants (principal_id, scope, right_name, pattern, created_by, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
			id[:], "repo:"+repo.String(), right, pattern, ana.Principal[:])
	}
	return &access.Caller{Principal: id, For: id}
}

func protect(t testing.TB, s *Store, repo format.RowID, pattern, check string) {
	t.Helper()
	exec(t, s, `INSERT INTO ref_rules (repo_id, pattern, check_name, on_result, created_by, created_at) VALUES ($1,$2,$3,0,$4,0)`,
		repo[:], pattern, check, ana.Principal[:])
}

func TestMoveRefs(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		b := commit(t, s, repo, "b", map[string]string{"f": "2"}, a)
		c := commit(t, s, repo, "c", map[string]string{"g": "3"}, a)
		drafts := func(id format.ID) (n int) {
			return one[int](t, s, `SELECT count(*) FROM drafts WHERE changeset_id=$1`, id[:])
		}

		if out := moveAll(t, s, callOf(repo, to(main_, format.ID{}, a))); out[0].MoveNo != 1 || out[0].EventNo != 1 {
			t.Errorf("the first move: %+v", out[0])
		}
		if drafts(a) != 0 || drafts(b) != 1 {
			t.Error("a is on a branch and is still a draft, or b is none")
		}
		moveAll(t, s, callOf(repo, to(main_, a, b)))
		why := refused(t, s, callOf(repo, to(main_, a, c)), access.ErrConflict)
		if why.Details["current"] != b {
			t.Errorf("details: %v", why.Details)
		}
		refused(t, s, callOf(repo, to(main_, b, c)), access.ErrConflict) // c does not contain b
		moveAll(t, s, callOf(repo, forced(to(main_, b, c))))
		// b left the branches: it is a draft for 14 days that nobody made.
		if n := one[int](t, s, `SELECT count(*) FROM drafts WHERE changeset_id=$1 AND principal_id IS NULL`, b[:]); n != 1 || drafts(c) != 0 {
			t.Errorf("drafts of b: %d, of c: %d", n, drafts(c))
		}
		if n := one[int](t, s, `SELECT sum(forced) FROM ref_moves`); n != 1 {
			t.Errorf("%d moves are forced", n)
		}

		// Atomic: one refusal undoes all, and only the refused move has it.
		both := callOf(repo, to("refs/heads/x", format.ID{}, a), to("refs/heads/y", b, a))
		before := numbers(t, s, repo)
		out, err := s.MoveRefs(ctx, both)
		if !errors.Is(err, access.ErrConflict) || out[0] != (Moved{}) || !errors.Is(out[1].Refused, access.ErrConflict) || numbers(t, s, repo) != before {
			t.Errorf("atomic: %+v, %v", out, err)
		}
		// Not atomic: the rest moves, and the numbers have no gap.
		both.Atomic = false
		both.Moves[0], both.Moves[1] = both.Moves[1], both.Moves[0]
		out, err = s.MoveRefs(ctx, both)
		if err != nil || out[0].Refused == nil || out[0].MoveNo != 0 || out[1].MoveNo != 4 || out[1].EventNo != 4 {
			t.Errorf("not atomic: %+v, %v", out, err)
		}
		must(t, s.ShowEvents(ctx, repo, 1, 4))
		// Deleting a branch that is not the default one, and nothing to move.
		if out := moveAll(t, s, callOf(repo, to(main_, c, c))); out[0].MoveNo != 0 {
			t.Errorf("nothing to move: %+v", out)
		}
		moveAll(t, s, callOf(repo, to("refs/heads/x", a, format.ID{})))
		refused(t, s, callOf(repo, to(main_, c, format.ID{})), access.ErrDenied)

		got, err := s.Events(ctx, ana, EventsInput{Repo: "ana/r"})
		must(t, err)
		if len(got.Events) != 5 || got.Repos[0].After != 5 || got.More {
			t.Fatalf("events: %+v", got)
		}
		var git []byte
		must(t, s.db.Read.QueryRowContext(ctx, `SELECT git_id FROM changesets WHERE changeset_id=$1`, a[:]).Scan(&git))
		first := fmt.Sprintf(`{"ref":"refs/heads/main","move_no":1,"old":null,"new":{"changeset_id":"%s","git_id":"%s"},"forced":false,"via":"ref_set"}`,
			a, format.GitID(git))
		if e := got.Events[0]; string(e.Data) != first || e.Kind != "ref" || e.Repo != "ana/r" || e.By.Name != "ana" {
			t.Errorf("event: %+v %s", e, e.Data)
		}
		noFaults(t, s)
	})
}

func TestMoveRefsRefused(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, pool := newRepo(t, s, "r")
		other, _ := newRepo(t, s, "other")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		b := commit(t, s, repo, "b", map[string]string{"f": "2"}, a)
		foreign := commit(t, s, other, "x", map[string]string{"f": "1"})
		tag := format.ID{9}
		exec(t, s, `INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, tail, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
			pool[:], tag[:], tag[:20], a[:], []byte("tag v1\n"))
		moveAll(t, s, callOf(repo, to(main_, format.ID{}, a)))
		moveAll(t, s, callOf(repo, to("refs/heads/topic/one", format.ID{}, a)))
		zero := format.ID{}

		create := func(ref string, id format.ID) MoveCall { return callOf(repo, to(ref, zero, id)) }
		refused(t, s, create("refs/notes/x", a), format.ErrInvalid)
		refused(t, s, create("refs/heads/a..b", a), format.ErrInvalid)
		tagged := create("refs/heads/t", tag)
		tagged.JustStored = []format.ID{tag}
		refused(t, s, tagged, format.ErrInvalid)
		refused(t, s, create("refs/heads/main/x", a), access.ErrConflict)
		refused(t, s, create("refs/heads/topic", a), access.ErrConflict)
		refused(t, s, create("refs/heads/n", format.ID{1, 2}), access.ErrNotFound)
		refused(t, s, create("refs/heads/n", foreign), access.ErrNotFound) // of another repository
		refused(t, s, create("refs/heads/n", tag), access.ErrNotFound)     // nothing reaches the tag

		for _, m := range []MoveCall{{}, {Caller: &access.Caller{Anonymous: true}},
			{Caller: ana, RequestKey: strings.Repeat("k", 256)}, {Caller: ana, Moves: make([]Move, 1001)}} {
			m.Repo, m.Epoch = repo, 1
			if _, err := s.MoveRefs(ctx, m); !errors.Is(err, access.ErrDenied) && !errors.Is(err, format.ErrInvalid) {
				t.Errorf("%+v: %v", m.Caller, err)
			}
		}
		stale := create("refs/heads/n", a)
		stale.Epoch = 2
		refused(t, s, stale, db.ErrUnavailable)
		bob := create("refs/heads/n", a)
		bob.Caller = person(t, s, 3, "bob", repo)
		refused(t, s, bob, access.ErrNotFound) // cannot even read
		bob.Caller = person(t, s, 3, "bob", repo, "read")
		refused(t, s, bob, access.ErrDenied)

		// A tag is created once; only repo_admin deletes it, and only without a rule.
		v1 := create("refs/tags/v1", tag)
		v1.JustStored = []format.ID{tag}
		moveAll(t, s, v1)
		refused(t, s, callOf(repo, forced(to("refs/tags/v1", tag, b))), access.ErrDenied)
		drop := callOf(repo, to("refs/tags/v1", tag, zero))
		drop.Caller = person(t, s, 4, "cy", repo, "land")
		refused(t, s, drop, access.ErrDenied)
		protect(t, s, repo, "refs/tags/*", "")
		refused(t, s, callOf(repo, to("refs/tags/v1", tag, zero)), access.ErrDenied)
		exec(t, s, `DELETE FROM ref_rules`)
		out := moveAll(t, s, callOf(repo, to("refs/tags/v1", tag, zero)))
		if out[0].MoveNo != 4 {
			t.Errorf("the deletion of the tag is move %d", out[0].MoveNo)
		}

		mode := func(mode, via string, code error) {
			t.Helper()
			exec(t, s, `UPDATE repos SET mode=$2 WHERE repo_id=$1`, repo[:], mode)
			m := create("refs/heads/n", a)
			m.Via = via
			refused(t, s, m, code)
		}
		mode("archived", "ref_set", access.ErrDenied)
		mode("following", "git", access.ErrDenied)
		mode("normal", "follow", access.ErrDenied)
		mode("removing", "git", db.ErrUnavailable)
		mode("deleted", "ref_set", access.ErrNotFound)
		// Removing still lets land in, and so does normal again.
		exec(t, s, `UPDATE repos SET mode='removing' WHERE repo_id=$1`, repo[:])
		moveAll(t, s, create("refs/heads/n", a))
	})
}

func TestMoveRefsProtected(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		bob := person(t, s, 3, "bob", repo, "write", "land")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		b := commit(t, s, repo, "b", map[string]string{"f": "2"}, a)
		c := commit(t, s, repo, "c", map[string]string{"g": "3"}, a)
		ci := commit(t, s, repo, "ci", map[string]string{"ci/run": "x"}, b)
		after := commit(t, s, repo, "after", map[string]string{"f": "4"}, ci)
		zero := format.ID{}
		moveAll(t, s, callOf(repo, to(main_, zero, b)))
		moveAll(t, s, callOf(repo, to("refs/heads/release/1", zero, b)))
		protect(t, s, repo, main_, "")
		protect(t, s, repo, "refs/heads/release/*", "")

		refused(t, s, callOf(repo, forced(to(main_, b, c))), access.ErrConflict)
		refused(t, s, callOf(repo, forced(to(main_, b, a))), access.ErrConflict)
		refused(t, s, callOf(repo, to("refs/heads/release/1", b, zero)), access.ErrDenied)

		// A path rule protects too, and holds for each changeset that comes in,
		// also on a branch that is new.
		exec(t, s, `INSERT INTO path_rules (repo_id, pattern, path, principal_id, created_by, created_at) VALUES ($1,'refs/heads/*',$2,$3,$4,0)`,
			repo[:], []byte("ci"), ana.Principal[:], ana.Principal[:])
		for _, m := range []Move{to(main_, b, after), to("refs/heads/new", zero, after)} {
			call := callOf(repo, m)
			call.Caller = bob
			why := refused(t, s, call, access.ErrDenied)
			if why.Details["path"] != "ci/run" || why.Details["changeset_id"] != ci || !slices.Equal(why.Details["groups"].([]string), []string{"ana"}) {
				t.Errorf("details: %v", why.Details)
			}
		}
		// What a protected branch reaches already is not asked about again.
		moveAll(t, s, callOf(repo, to(main_, b, after)))
		next := callOf(repo, to("refs/heads/release/2", zero, after))
		next.Caller = bob
		moveAll(t, s, next)

		// A token with a scope is asked about its paths.
		scoped := callOf(repo, to(main_, after, commit(t, s, repo, "d", map[string]string{"f": "5"}, after)))
		scoped.Caller = &access.Caller{Principal: ana.Principal, For: ana.For, Layers: [][]access.ScopeItem{{{
			Rights: []string{"land"}, In: []string{"repo:" + repo.String()}, Refs: []string{"refs/*"}, Paths: []string{"docs"},
		}}}}
		refused(t, s, scoped, access.ErrDenied)

		// A required check is missing: nothing moves, and the check is asked for,
		// which is the one thing that a refused call writes.
		protect(t, s, repo, "refs/heads/m*", "test")
		want := numbers(t, s, repo)
		want[1]++ // the event of the request
		_, err := s.MoveRefs(ctx, callOf(repo, to(main_, after, *scoped.Moves[0].New)))
		var why *MoveError
		if !errors.As(err, &why) || !errors.Is(err, ErrChecksMissing) || !slices.Equal(why.Details["missing"].([]string), []string{"test"}) {
			t.Errorf("got %v", err)
		}
		if got := numbers(t, s, repo); got != want {
			t.Errorf("wrote %v, want %v", got, want)
		}
		noFaults(t, s)
	})
}

func TestMoveRefsFirstParent(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		main := commit(t, s, repo, "main", map[string]string{"f": "2"}, a)
		topic := commit(t, s, repo, "topic", map[string]string{"g": "3"}, a)
		wrong := commit(t, s, repo, "wrong way", map[string]string{"f": "2", "g": "3"}, topic, main)
		right := commit(t, s, repo, "right way", map[string]string{"f": "2", "g": "3"}, main, topic)
		moveAll(t, s, callOf(repo, to(main_, format.ID{}, main)))
		protect(t, s, repo, main_, "")
		refused(t, s, callOf(repo, to(main_, main, wrong)), access.ErrConflict)
		moveAll(t, s, callOf(repo, to(main_, main, right)))
		// Without the rule, containing the old value is enough, over any parent.
		moveAll(t, s, callOf(repo, to("refs/heads/free", format.ID{}, main)))
		moveAll(t, s, callOf(repo, to("refs/heads/free", main, wrong)))
		if n := one[int](t, s, `SELECT count(*) FROM ref_moves WHERE forced=1`); n != 0 {
			t.Errorf("%d forced", n)
		}
		for _, c := range []struct {
			tip, id format.ID
			want    bool
		}{{wrong, a, true}, {wrong, topic, true}, {wrong, right, false}, {main, topic, false}, {a, main, false}} {
			ok, err := s.Contains(ctx, one1(t, s, repo), c.tip, c.id)
			must(t, err)
			if ok != c.want {
				t.Errorf("Contains(%s, %s) = %v", c.tip, c.id, ok)
			}
		}
		noFaults(t, s)
	})
}

func one1(t testing.TB, s *Store, repo format.RowID) format.RowID {
	t.Helper()
	pool, err := poolOf(ctx, s.db.Read, repo)
	must(t, err)
	return pool
}

func TestLandTwoForks(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		moveAll(t, s, callOf(repo, to(main_, format.ID{}, a)))
		fork := forkOf(t, s, repo, "fork")
		mine := commit(t, s, fork, "mine", map[string]string{"g": "2"}, a)

		land := callOf(repo, to(main_, a, mine))
		land.Via = "land"
		refused(t, s, land, access.ErrNotFound) // the source repository is not named
		land.Moves[0].Land = &Landing{Source: mine, SourceRepo: &fork, How: "rebase", Pairs: []Pair{{From: mine, To: mine}}}
		moveAll(t, s, land)
		if got := one[[]byte](t, s, `SELECT landed_id FROM landed WHERE repo_id=$1 AND ref=$2 AND source_id=$3`, repo[:], main_, mine[:]); format.ID(got) != mine {
			t.Errorf("landed: %x", got)
		}
		canRead(t, s, repo, []bool{true}, mine)
		// The numbers are those of each repository.
		if n := numbers(t, s, fork); n != [4]int{1, 0, 0, 1} || tipOf(t, s, fork, main_) != a {
			t.Errorf("the fork: %v", n)
		}
		got, err := s.Events(ctx, ana, EventsInput{Repos: []EventsAfter{{Repo: "ana/r"}, {Repo: "ana/fork"}, {Repo: "ana/no"}}})
		must(t, err)
		if len(got.Events) != 2 || got.Repos[0].After != 2 || got.Repos[1].After != 0 || got.Repos[2].Error.Code != "not_found" {
			t.Errorf("events: %+v", got)
		}
		if e := got.Events[1]; !strings.Contains(string(e.Data), `"how":"rebase","source_id":"`+mine.String()+`","merged_files":0`) {
			t.Errorf("event of the land: %s", e.Data)
		}
		noFaults(t, s)
	})
}

// A landing answers for every earlier version of a change, but not through a
// pick, a revert or a resolution.
func TestLandedThroughRewrites(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, pool := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		moveAll(t, s, callOf(repo, to(main_, format.ID{}, a)))
		version := map[string]format.ID{}
		for i, name := range []string{"first", "second", "picked", "resolved", "new"} {
			version[name] = commit(t, s, repo, name, map[string]string{"g": fmt.Sprint(i)}, a)
		}
		rewrite := func(from, next, how string, resolved int) {
			t.Helper()
			id, source := version[next], version[from]
			exec(t, s, `INSERT INTO rewrites (repo_id, changeset_id, from_id, pool_id, how, onto_id, principal_id, merged_files, resolved_files, created_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7,0,$8,0)`, repo[:], id[:], source[:], pool[:], how, a[:], ana.Principal[:], resolved)
		}
		rewrite("first", "second", "rebase", 0)
		rewrite("picked", "second", "pick", 0)
		rewrite("resolved", "second", "rebase", 1)
		rewrite("second", "new", "squash", 0)
		land := callOf(repo, to(main_, a, version["new"]))
		land.Via = "land"
		land.Moves[0].Land = &Landing{Source: version["second"], How: "rebase", Pairs: []Pair{{From: version["second"], To: version["new"]}}}
		moveAll(t, s, land)
		landedAs := func(name string) (got format.ID) {
			id := version[name]
			var b []byte
			err := s.db.Read.QueryRowContext(ctx, `SELECT landed_id FROM landed WHERE repo_id=$1 AND ref=$2 AND source_id=$3`,
				repo[:], main_, id[:]).Scan(&b)
			if !errors.Is(err, sql.ErrNoRows) {
				must(t, err)
				got = format.ID(b)
			}
			return got
		}
		has := func(name string) bool { return landedAs(name) == version["new"] }
		if !has("second") || !has("first") || has("picked") || has("resolved") {
			t.Error("landed follows the wrong rows")
		}
		// The row stays while the tip has its result, and is replaced after that.
		later := commit(t, s, repo, "later", map[string]string{"h": "1"}, version["new"])
		again := callOf(repo, to(main_, version["new"], later))
		again.Via = "land"
		again.Moves[0].Land = &Landing{Source: version["second"], How: "rebase", Pairs: []Pair{{From: version["second"], To: later}}}
		moveAll(t, s, again)
		if !has("second") {
			t.Error("a row whose result is on the branch was replaced")
		}
		moveAll(t, s, callOf(repo, forced(to(main_, later, a))))
		moveAll(t, s, callOf(repo, to(main_, a, version["picked"])))
		third := callOf(repo, to(main_, version["picked"], version["picked"]))
		third.Via = "land"
		third.Moves[0].Land = &Landing{Source: version["second"], How: "rebase", Pairs: []Pair{{From: version["second"], To: version["picked"]}}}
		moveAll(t, s, third) // nothing to move: the row takes the tip and its number
		got := landedAs("second")
		source := version["second"]
		if n := one[int](t, s, `SELECT move_no FROM landed WHERE source_id=$1`, source[:]); got != version["picked"] || n != 5 {
			t.Errorf("after the forced push: %s at move %d", got, n)
		}
		noFaults(t, s)
	})
}

func TestRequestKey(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		b := commit(t, s, repo, "b", map[string]string{"f": "2"}, a)
		c := commit(t, s, repo, "c", map[string]string{"f": "3"}, b)
		moveAll(t, s, callOf(repo, to(main_, format.ID{}, a)))
		call := callOf(repo, to(main_, a, b))
		call.RequestKey = "once"
		results := make([]Moved, 8)
		var wg sync.WaitGroup
		for i := range results {
			wg.Go(func() {
				out, err := s.MoveRefs(ctx, call)
				if err != nil {
					t.Error(err)
					return
				}
				results[i] = out[0]
			})
		}
		wg.Wait()
		for _, r := range results {
			if r != (Moved{MoveNo: 2, EventNo: 2}) {
				t.Errorf("the same request_key: %+v", r)
			}
		}
		if n := numbers(t, s, repo); n != [4]int{2, 2, 0, 1} {
			t.Errorf("rows: %v", n)
		}
		e, err := s.Requested(ctx, repo, ana, "once", main_)
		must(t, err)
		if e.MoveNo != 2 || *e.Old != a || *e.New != b {
			t.Errorf("Requested: %+v", e)
		}
		if e, err := s.Requested(ctx, repo, ana, "never", main_); e != nil || err != nil {
			t.Errorf("an unused key: %+v, %v", e, err)
		}
		// The result is still there after the branch moved on.
		moveAll(t, s, callOf(repo, to(main_, b, c)))
		if out := moveAll(t, s, call); out[0] != (Moved{MoveNo: 2, EventNo: 2}) {
			t.Errorf("after the branch moved on: %+v", out)
		}
		starter := *ana
		starter.Launcher = format.RowID{8}
		shared := call
		shared.Caller = &starter
		refused(t, s, shared, format.ErrInvalid)
		moveAll(t, s, callOf(repo, forced(to(main_, c, a))))
		why := refused(t, s, call, format.ErrInvalid)
		if why.Details["reason"] != "request_key" {
			t.Errorf("a dropped result: %v", why)
		}

		gone := callOf(repo, to("refs/heads/x", format.ID{}, a))
		moveAll(t, s, gone)
		gone = callOf(repo, to("refs/heads/x", a, format.ID{}))
		gone.RequestKey = "delete"
		first := moveAll(t, s, gone)
		if again := moveAll(t, s, gone); again[0] != first[0] {
			t.Errorf("a deletion again: %+v, first %+v", again, first)
		}
		noFaults(t, s)
	})
}

// Many movers at once, on one branch, on their own branches and in two forks:
// nobody waits for ever, and both numbers are without a gap.
func TestMovesAtOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		moveAll(t, s, callOf(repo, to(main_, format.ID{}, a)))
		forks := []format.RowID{repo, forkOf(t, s, repo, "fork")}
		const movers, rounds = 8, 4
		limited, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		var wg sync.WaitGroup
		for i := range movers {
			in := forks[i%2]
			own := fmt.Sprintf("refs/heads/own-%d", i)
			// The changesets are made here: only the moves run at once.
			var mine []format.ID
			last := a
			for n := range rounds {
				last = commit(t, s, in, fmt.Sprintf("%d/%d", i, n), map[string]string{fmt.Sprint("own", i): fmt.Sprint(n)}, last)
				mine = append(mine, last)
			}
			wg.Go(func() {
				old := format.ID{}
				for n, next := range mine {
					// Its own branch, with the default branch in the same call.
					shared := tipOf(t, s, in, main_)
					call := callOf(in, to(own, old, next), forced(to(main_, shared, next)))
					call.Atomic = false
					out, err := s.MoveRefs(limited, call)
					if err != nil || out[0].Refused != nil {
						t.Errorf("mover %d, round %d: %v %v", i, n, err, out)
						return
					}
					if r := out[1].Refused; r != nil && !errors.Is(r, access.ErrConflict) {
						t.Errorf("the shared branch: %v", r)
					}
					old = next
					if err := s.ShowEvents(limited, in, 1, max(out[0].EventNo, out[1].EventNo)); err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
		for _, in := range forks {
			var moves, events []int64
			for table, into := range map[string]*[]int64{`SELECT move_no FROM ref_moves WHERE repo_id=$1 ORDER BY 1`: &moves,
				`SELECT event_no FROM events WHERE repo_id=$1 ORDER BY 1`: &events} {
				must(t, each(ctx, s.db.Read, func(rows *sql.Rows) error {
					var n int64
					err := rows.Scan(&n)
					*into = append(*into, n)
					return err
				}, table, in[:]))
			}
			for i, n := range moves {
				if n != int64(i+1) {
					t.Fatalf("move numbers: %v", moves)
				}
			}
			for i, n := range events {
				if n != int64(i+1) {
					t.Fatalf("event numbers: %v", events)
				}
			}
			if len(moves) < movers/2*rounds+1 {
				t.Errorf("%d moves", len(moves))
			}
			if shown, last := one[int](t, s, `SELECT event_shown FROM repos WHERE repo_id=$1`, in[:]), one[int](t, s, `SELECT event_no FROM repos WHERE repo_id=$1`, in[:]); shown != last {
				t.Errorf("shown %d of %d", shown, last)
			}
		}
		noFaults(t, s)
	})
}

func TestDefaultBranchFollows(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		made, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/first"})
		must(t, err)
		repo := made.ID
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		// The first push brings master only.
		push := callOf(repo, to("refs/heads/master", format.ID{}, a))
		push.Via = "git"
		push.JustStored = []format.ID{a}
		moveAll(t, s, push)
		if got := one[string](t, s, `SELECT default_branch FROM repos WHERE repo_id=$1`, repo[:]); got != "refs/heads/master" {
			t.Errorf("default branch %s", got)
		}
		if got := one[string](t, s, `SELECT pattern FROM ref_rules WHERE repo_id=$1`, repo[:]); got != "refs/heads/master" {
			t.Errorf("the rule protects %s", got)
		}
		got, err := s.Events(ctx, ana, EventsInput{Repo: "ana/first"})
		must(t, err)
		want := `{"change":"default_branch","from":"refs/heads/main","to":"refs/heads/master"}`
		if n := len(got.Events); n != 3 || string(got.Events[2].Data) != want || got.Events[2].Kind != "repo" {
			t.Errorf("events: %+v", got.Events)
		}
		noFaults(t, s)
	})
}

// A follow, and the first import, only need the right import: the other side has
// decided.
func TestMoveRefsFollowAndImport(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, pool := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		b := commit(t, s, repo, "b", map[string]string{"ci/x": "2"})
		tag := format.ID{9}
		exec(t, s, `INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, tail, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
			pool[:], tag[:], tag[:20], a[:], []byte("tag v1\n"))
		zero := format.ID{}
		protect(t, s, repo, main_, "test")
		protect(t, s, repo, "refs/tags/*", "")
		importer := person(t, s, 3, "bob", repo, "import")
		as := func(via string, moves ...Move) MoveCall {
			m := callOf(repo, moves...)
			m.Via, m.Caller, m.JustStored = via, importer, []format.ID{a, b, tag}
			return m
		}

		// Nobody has moved a ref: an import writes what it has, past every rule.
		moveAll(t, s, as("import", to(main_, zero, a), to("refs/tags/v1", zero, tag)))
		moveAll(t, s, as("import", forced(to(main_, a, b)), forced(to("refs/tags/v1", tag, b))))
		refused(t, s, as("import", to("refs/heads/t", zero, tag)), format.ErrInvalid)
		bad := as("import", to(main_, b, a))
		bad.DefaultBranch = "refs/heads/dev"
		refused(t, s, bad, format.ErrInvalid)
		moveAll(t, s, callOf(repo, to("refs/heads/other", zero, a)))
		// Now somebody has: an import is a mover like any other.
		refused(t, s, as("import", forced(to(main_, b, a))), access.ErrDenied)

		exec(t, s, `UPDATE repos SET mode='following' WHERE repo_id=$1`, repo[:])
		follow := as("follow", to("refs/heads/dev", zero, a), forced(to(main_, b, a)))
		follow.DefaultBranch = "refs/heads/dev"
		moveAll(t, s, follow)
		if got := one[string](t, s, `SELECT default_branch FROM repos WHERE repo_id=$1`, repo[:]); got != "refs/heads/dev" {
			t.Errorf("default branch %s", got)
		}
		if n := one[int](t, s, `SELECT count(*) FROM ref_rules WHERE pattern='refs/heads/dev'`); n != 1 {
			t.Errorf("%d rules of the new default branch", n)
		}
		// The default branch alone, and not by one without the right.
		alone := as("follow")
		alone.DefaultBranch = main_
		stranger := alone
		stranger.Caller = person(t, s, 4, "cy", repo, "read")
		if _, err := s.MoveRefs(ctx, stranger); !errors.Is(err, access.ErrDenied) {
			t.Errorf("without import: %v", err)
		}
		moveAll(t, s, alone)
		exec(t, s, `UPDATE repos SET mode='normal' WHERE repo_id=$1`, repo[:])
		if _, err := s.MoveRefs(ctx, alone); !errors.Is(err, access.ErrDenied) {
			t.Errorf("a repository that does not follow: %v", err)
		}
		noFaults(t, s)
	})
}

// The dry run of land: the same answers, and nothing written.
func TestCheckMove(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		bob := person(t, s, 3, "bob", repo, "land")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		b := commit(t, s, repo, "b", map[string]string{"f": "2"}, a)
		moveAll(t, s, callOf(repo, to(main_, format.ID{}, a)))
		protect(t, s, repo, main_, "")
		exec(t, s, `INSERT INTO path_rules (repo_id, pattern, path, principal_id, created_by, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
			repo[:], main_, []byte("ci"), ana.Principal[:], ana.Principal[:])
		before := numbers(t, s, repo)
		call := callOf(repo, to(main_, a, b))
		call.Caller, call.Via = bob, "land"
		must(t, s.CheckMove(ctx, call, nil))
		// What land would still write on top of the new value counts.
		err := s.CheckMove(ctx, call, []access.Step{{Paths: [][]byte{[]byte("ci/x")}}})
		if !errors.Is(err, access.ErrDenied) {
			t.Errorf("a planned path: %v", err)
		}
		call.Moves[0] = to(main_, b, a)
		if err := s.CheckMove(ctx, call, nil); !errors.Is(err, access.ErrConflict) {
			t.Errorf("a stale value: %v", err)
		}
		call.Epoch = 7
		if err := s.CheckMove(ctx, call, nil); !errors.Is(err, db.ErrUnavailable) {
			t.Errorf("another home: %v", err)
		}
		if numbers(t, s, repo) != before {
			t.Error("a dry run wrote")
		}
		noFaults(t, s)
	})
}

// A repeated land finds the draft that it made before, and no other.
func TestLandCandidates(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		source := commit(t, s, repo, "source", map[string]string{"g": "2"}, a)
		made := func(message, via, how string, by *access.Caller) format.ID {
			in := input(t, s, repo, message, map[string]string{"g": "2"}, a)
			in.Via, in.Caller = via, by
			in.Rewrite = &Rewrite{From: []format.ID{source}, How: how, Onto: a}
			return store(t, s, in).ID
		}
		run := *ana
		run.Launcher = format.RowID{8}
		old := made("older", "land", "rebase", ana)
		next := made("newer", "land", "rebase", ana)
		made("combined", "mcp", "rebase", ana)
		made("squashed", "land", "squash", ana)
		ran := made("of a run", "land", "rebase", &run)
		find := func(by *access.Caller, onto format.ID) []format.ID {
			ids, err := s.LandCandidates(ctx, repo, by, source, onto, "rebase")
			must(t, err)
			return ids
		}
		if got := find(ana, a); !slices.Equal(got, []format.ID{next, old}) {
			t.Errorf("candidates: %v", got)
		}
		if got := find(&run, a); !slices.Equal(got, []format.ID{ran}) {
			t.Errorf("of the run: %v", got)
		}
		if got := find(ana, source); got != nil {
			t.Errorf("on another tip: %v", got)
		}
		exec(t, s, `UPDATE drafts SET expires_at=0 WHERE changeset_id=$1`, next[:])
		if got := find(ana, a); !slices.Equal(got, []format.ID{old}) {
			t.Errorf("after expiry: %v", got)
		}
		noFaults(t, s)
	})
}
