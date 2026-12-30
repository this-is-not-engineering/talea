package store

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// holder is an account with a token and with rights on a repository. A right is
// "name" or "name pattern".
func holder(t testing.TB, s *Store, n byte, name string, repo format.RowID, rights ...string) *access.Caller {
	t.Helper()
	c := person(t, s, n, name, repo)
	c.TokenID = format.RowID{n, 1}
	for _, r := range rights {
		grant(t, s, c, repo, r)
	}
	return c
}

func grant(t testing.TB, s *Store, c *access.Caller, repo format.RowID, right string) {
	t.Helper()
	right, pattern, _ := strings.Cut(right, " ")
	exec(t, s, `INSERT INTO grants (principal_id, scope, right_name, pattern, created_by, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
		c.Principal[:], "repo:"+repo.String(), right, pattern, ana.Principal[:])
}

func set(t testing.TB, s *Store, c *access.Caller, repo string, id format.ID, name, state string) string {
	t.Helper()
	out, err := s.CheckSet(ctx, c, CheckSetInput{Repo: repo, ChangesetID: id.String(), Name: name, State: state})
	must(t, err)
	return out.State
}

func refusedSet(t testing.TB, s *Store, c *access.Caller, in CheckSetInput, code error) error {
	t.Helper()
	_, err := s.CheckSet(ctx, c, in)
	if !errors.Is(err, code) {
		t.Errorf("check_set %+v: got %v, want %v", in, err, code)
	}
	return err
}

func claim(t testing.TB, s *Store, c *access.Caller, name string) *CheckJob {
	t.Helper()
	out, err := s.Claim(ctx, c, ClaimInput{Name: name, Minutes: 10})
	must(t, err)
	return out.Job
}

func checkEvents(t testing.TB, s *Store, repo format.RowID) int {
	t.Helper()
	return one[int](t, s, `SELECT count(*) FROM events WHERE repo_id=$1 AND kind='check'`, repo[:])
}

func rowsOf(t testing.TB, s *Store, repo format.RowID, id format.ID) (out []string) {
	t.Helper()
	must(t, each(ctx, s.db.Read, func(r *sql.Rows) error {
		var name, state string
		var by []byte
		err := r.Scan(&name, &state, &by)
		asker := "server"
		if by != nil {
			asker = "caller"
		}
		out = append(out, name+" "+state+" "+asker)
		return err
	}, `SELECT name, state, requested_by FROM checks WHERE repo_id=$1 AND changeset_id=$2 ORDER BY name`, repo[:], id[:]))
	return out
}

func endLeases(t testing.TB, s *Store) {
	t.Helper()
	exec(t, s, `UPDATE checks SET lease_until=1 WHERE state='running'`)
}

// The table "States and lease" of checks.md.
func TestCheckStates(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "shop")
		id := commit(t, s, repo, "a", map[string]string{"a": "1"})
		dev := holder(t, s, 10, "dev", repo, "read", "check_request")
		run := holder(t, s, 11, "run", repo, "check_report test")
		other := holder(t, s, 12, "other", repo, "check_report test")

		events := 0
		step := func(what string, got, want string, more int) {
			t.Helper()
			events += more
			if got != want {
				t.Errorf("%s: state %s, want %s", what, got, want)
			}
			if n := checkEvents(t, s, repo); n != events {
				t.Errorf("%s: %d events, want %d", what, n, events)
				events = n
			}
		}
		list := func() Check {
			t.Helper()
			out, err := s.CheckList(ctx, dev, CheckListInput{Repo: "ana/shop", Rev: id.String()})
			must(t, err)
			if len(out.Checks) != 1 || out.Missing != nil {
				t.Fatalf("check_list: %+v", out)
			}
			return out.Checks[0]
		}

		step("ask", set(t, s, dev, "ana/shop", id, "test", "requested"), "requested", 1)
		step("ask again", set(t, s, dev, "ana/shop", id, "test", "requested"), "requested", 0)
		job := claim(t, s, run, "test")
		if job == nil || job.ChangesetID != id || job.Attempt != 1 || job.Repo != "ana/shop" ||
			job.Tree != "/v1/repos/ana/shop/archive/"+id.String()+".tar?lfs=true" {
			t.Fatalf("claim: %+v", job)
		}
		step("claim", list().State, "running", 0)
		if claim(t, s, other, "test") != nil {
			t.Error("a job was given out twice")
		}
		step("ask while running", set(t, s, dev, "ana/shop", id, "test", "requested"), "running", 0)

		var why *MoveError
		err := refusedSet(t, s, other, CheckSetInput{Repo: "ana/shop", ChangesetID: id.String(), Name: "test", State: "pass"}, access.ErrConflict)
		if !errors.As(err, &why) || why.Details["reason"] != "claimed" {
			t.Errorf("report while another runs: %v", err)
		}
		step("pass by the holder", set(t, s, run, "ana/shop", id, "test", "pass"), "pass", 1)
		step("ask after pass", set(t, s, dev, "ana/shop", id, "test", "requested"), "pass", 0)
		_, err = s.CheckSet(ctx, other, CheckSetInput{Repo: "ana/shop", ChangesetID: id.String(), Name: "test", State: "pass", Output: "again\x00\xff"})
		must(t, err)
		step("pass again", list().State, "pass", 0)
		if c := list(); c.Output != "again\uFFFD\uFFFD" || c.By == nil || c.By.Name != "other" {
			t.Errorf("check_list: %+v", c)
		}
		step("fail after pass", set(t, s, other, "ana/shop", id, "test", "fail"), "fail", 1)
		step("ask after fail", set(t, s, dev, "ana/shop", id, "test", "requested"), "requested", 1)
		if c := list(); c.Output != "" || c.By != nil {
			t.Errorf("after a new request: %+v", c)
		}

		// A lease ends: the job waits again, and any runner may report.
		claim(t, s, run, "test")
		endLeases(t, s)
		step("lease ended", list().State, "requested", 0)
		if j := claim(t, s, other, "test"); j == nil || j.Attempt != 2 {
			t.Fatalf("second claim: %+v", j)
		}
		must(t, s.LoseChecks(ctx))
		step("second lease runs", list().State, "running", 0)
		endLeases(t, s)
		if claim(t, s, run, "test") != nil {
			t.Error("a third attempt")
		}
		must(t, s.LoseChecks(ctx))
		must(t, s.LoseChecks(ctx))
		step("two runners lost", list().State, "fail", 1)
		if c := list(); c.Output != "Two runners were lost." {
			t.Errorf("output %q", c.Output)
		}

		// A result without a request, and one that comes late.
		b := commit(t, s, repo, "b", map[string]string{"b": "1"})
		step("report without a request", set(t, s, run, "ana/shop", b, "test", "pass"), "pass", 1)
		if got := rowsOf(t, s, repo, b); !slices.Equal(got, []string{"test pass server"}) {
			t.Error(got)
		}
		c := commit(t, s, repo, "c", map[string]string{"c": "1"})
		step("ask c", set(t, s, dev, "ana/shop", c, "test", "requested"), "requested", 1)
		claim(t, s, run, "test")
		endLeases(t, s)
		step("late report", set(t, s, run, "ana/shop", c, "test", "pass"), "pass", 1)

		// Nobody lost the job: a fail is replaced by any token with the right.
		f := commit(t, s, repo, "f", map[string]string{"f": "1"})
		step("ask f", set(t, s, dev, "ana/shop", f, "test", "requested"), "requested", 1)
		claim(t, s, run, "test")
		step("fail of the only runner", set(t, s, run, "ana/shop", f, "test", "fail"), "fail", 1)
		step("pass of another token", set(t, s, other, "ana/shop", f, "test", "pass"), "pass", 1)

		// The fail of the server after two losses is not a runner's.
		g := commit(t, s, repo, "g", map[string]string{"g": "1"})
		step("ask g", set(t, s, dev, "ana/shop", g, "test", "requested"), "requested", 1)
		claim(t, s, run, "test")
		endLeases(t, s)
		claim(t, s, other, "test")
		endLeases(t, s)
		must(t, s.LoseChecks(ctx))
		step("g lost twice", "fail", "fail", 1)
		step("pass of the first runner", set(t, s, run, "ana/shop", g, "test", "pass"), "pass", 1)

		// A runner that lost its job does not turn the next one's fail into a
		// pass: it names the job that claim gave it.
		d := commit(t, s, repo, "d", map[string]string{"d": "1"})
		step("ask d", set(t, s, dev, "ana/shop", d, "test", "requested"), "requested", 1)
		lost := claim(t, s, run, "test")
		endLeases(t, s)
		held := claim(t, s, other, "test")
		report := func(job *CheckJob, state string) CheckSetInput {
			return CheckSetInput{Repo: "ana/shop", ChangesetID: d.String(), Name: "test", State: state,
				Attempt: job.Attempt, RequestedAt: job.RequestedAt}
		}
		send := func(c *access.Caller, in CheckSetInput) string {
			t.Helper()
			out, err := s.CheckSet(ctx, c, in)
			must(t, err)
			return out.State
		}
		step("fail of the second runner", send(other, report(held, "fail")), "fail", 1)
		refusedSet(t, s, run, report(lost, "pass"), access.ErrConflict)
		refusedSet(t, s, run, report(lost, "fail"), access.ErrConflict)
		step("the holder takes it back", send(other, report(held, "pass")), "pass", 1)

		// Nor after a new request, which counts the claims again.
		step("fail again", set(t, s, other, "ana/shop", d, "test", "fail"), "fail", 1)
		step("ask d again", set(t, s, dev, "ana/shop", d, "test", "requested"), "requested", 1)
		now_ := claim(t, s, other, "test")
		step("fail of the new job", send(other, report(now_, "fail")), "fail", 1)
		refusedSet(t, s, run, report(lost, "pass"), access.ErrConflict)
		refusedSet(t, s, other, report(held, "pass"), access.ErrConflict)

		// A product names no job: its word replaces any result, its own too,
		// after two claims as well.
		step("approval", set(t, s, run, "ana/shop", d, "test", "pass"), "pass", 1)
		step("taken back", set(t, s, run, "ana/shop", d, "test", "fail"), "fail", 1)
		step("given again", set(t, s, run, "ana/shop", d, "test", "pass"), "pass", 1)
		h := commit(t, s, repo, "h", map[string]string{"h": "1"})
		step("ask h", set(t, s, dev, "ana/shop", h, "test", "requested"), "requested", 1)
		claim(t, s, other, "test")
		endLeases(t, s)
		claim(t, s, other, "test")
		step("fail of the holder", set(t, s, other, "ana/shop", h, "test", "fail"), "fail", 1)
		step("a product after two claims", set(t, s, run, "ana/shop", h, "test", "pass"), "pass", 1)

		// A row that is gone has no last claim: a report that names a job
		// makes none.
		i := commit(t, s, repo, "i", map[string]string{"i": "1"})
		refusedSet(t, s, run, CheckSetInput{Repo: "ana/shop", ChangesetID: i.String(), Name: "test", State: "pass",
			Attempt: 1, RequestedAt: 5}, access.ErrConflict)
		if n := one[int](t, s, `SELECT count(*) FROM checks WHERE changeset_id=$1`, i[:]); n != 0 {
			t.Error("a report made a row:", n)
		}

		// The end of a long log, cut at a character.
		long := strings.Repeat("é", maxCheckOutput) + "x"
		_, err = s.CheckSet(ctx, run, CheckSetInput{Repo: "ana/shop", ChangesetID: c.String(), Name: "test", State: "pass", Output: long})
		must(t, err)
		kept := one[string](t, s, `SELECT output FROM checks WHERE changeset_id=$1`, c[:])
		if len(kept) != maxCheckOutput-1 || !strings.HasSuffix(long, kept) {
			t.Errorf("kept %d bytes", len(kept))
		}
		// Old logs are emptied; the result stays.
		exec(t, s, `UPDATE checks SET updated_at=1 WHERE changeset_id=$1`, c[:])
		_, err = s.Expire(ctx)
		must(t, err)
		if got := one[string](t, s, `SELECT state || output FROM checks WHERE changeset_id=$1`, c[:]); got != "pass" {
			t.Errorf("after expire: %q", got)
		}
		noFaults(t, s)
	})
}

func TestCheckRefused(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, _ := newRepo(t, s, "shop")
		id := commit(t, s, repo, "a", map[string]string{"a": "1"})
		dev := holder(t, s, 10, "dev", repo, "read", "check_request", "write", "land refs/*")
		run := holder(t, s, 11, "run", repo, "check_report test")
		admin := holder(t, s, 12, "admin", repo, "repo_admin")
		// A run of dev under the identity of the runner: it wrote its own instructions.
		shared := *run
		shared.Launcher = dev.Principal

		in := func(name, state string) CheckSetInput {
			return CheckSetInput{Repo: "ana/shop", ChangesetID: id.String(), Name: name, State: state}
		}
		for _, c := range []*access.Caller{dev, admin, &shared, {Anonymous: true}, nil} {
			refusedSet(t, s, c, in("test", "pass"), access.ErrDenied)
		}
		refusedSet(t, s, run, in("approval/main", "pass"), access.ErrDenied)
		refusedSet(t, s, run, in("test", "requested"), access.ErrDenied) // no check_request
		refusedSet(t, s, dev, in("Test", "requested"), format.ErrInvalid)
		refusedSet(t, s, dev, in("test", "running"), format.ErrInvalid)
		refusedSet(t, s, dev, CheckSetInput{Repo: "ana/shop", ChangesetID: "main", Name: "test", State: "requested"}, format.ErrInvalid)
		refusedSet(t, s, dev, CheckSetInput{Repo: "ana/shop", ChangesetID: format.ID{9}.String(), Name: "test", State: "requested"}, access.ErrNotFound)
		for _, job := range []struct {
			state              string
			attempt, requested int64
		}{{"pass", 1, 0}, {"pass", 0, 1}, {"pass", -1, 1}, {"fail", 1, -1}, {"requested", 1, 1}} {
			named := in("test", job.state)
			named.Attempt, named.RequestedAt = job.attempt, job.requested
			refusedSet(t, s, run, named, format.ErrInvalid)
		}
		sourced := in("test", "pass")
		sourced.SourceRepo = "ana/shop"
		refusedSet(t, s, run, sourced, format.ErrInvalid)
		if n := one[int](t, s, `SELECT count(*) FROM checks`); n != 0 {
			t.Fatalf("%d rows after refused calls", n)
		}

		set(t, s, dev, "ana/shop", id, "test", "requested")
		for _, c := range []*access.Caller{dev, admin, &shared, {Anonymous: true}} {
			if _, err := s.Claim(ctx, c, ClaimInput{Name: "test", Minutes: 1}); !errors.Is(err, access.ErrDenied) {
				t.Errorf("claim by %v: %v", c.Principal, err)
			}
		}
		for _, bad := range []ClaimInput{{Name: "", Minutes: 1}, {Name: "test"}, {Name: "test", Minutes: 361}, {Name: "test", Minutes: 1, WaitS: 26}} {
			if _, err := s.Claim(ctx, run, bad); !errors.Is(err, format.ErrInvalid) {
				t.Errorf("claim %+v: %v", bad, err)
			}
		}
		for _, bad := range []CheckListInput{{Repo: "ana/shop", Rev: "main", WaitS: 26}, {Repo: "ana/shop", Rev: id.String(), Ref: "a..b"}} {
			if _, err := s.CheckList(ctx, dev, bad); !errors.Is(err, format.ErrInvalid) {
				t.Errorf("check_list %+v: %v", bad, err)
			}
		}

		// open_checks: a person has 100, over all its changesets.
		second := commit(t, s, repo, "second", map[string]string{"s": "1"})
		for i := range 99 {
			on := id
			if i%2 == 0 {
				on = second
			}
			set(t, s, dev, "ana/shop", on, fmt.Sprintf("more/%d", i), "requested")
		}
		var limit *LimitError
		if _, err := s.CheckSet(ctx, dev, in("one-more", "requested")); !errors.As(err, &limit) || limit.Limit != "open_checks" || limit.Max != 100 {
			t.Errorf("over the limit: %v", err)
		}
		set(t, s, dev, "ana/shop", id, "test", "requested") // an open one does not count again

		// 100 names for one changeset.
		refusedSet(t, s, run, in("test2", "pass"), access.ErrDenied)
		grant(t, s, run, repo, "check_report over/*")
		for i := 0; one[int](t, s, `SELECT count(*) FROM checks WHERE changeset_id=$1`, id[:]) < maxCheckNames; i++ {
			set(t, s, run, "ana/shop", id, fmt.Sprintf("over/%d", i), "pass")
		}
		refusedSet(t, s, run, in("over/last", "pass"), format.ErrInvalid)

		exec(t, s, `UPDATE repos SET mode='archived' WHERE repo_id=$1`, repo[:])
		refusedSet(t, s, run, in("test", "pass"), access.ErrDenied)
		if claim(t, s, run, "test") != nil {
			t.Error("a job of an archived repository")
		}
	})
}

// 8 runners empty a queue of 600 jobs in 3 repositories. Four of them have no
// right on the third.
func TestClaimQueue(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, pool := newRepo(t, s, "r0")
		repos := []format.RowID{repo, forkOf(t, s, repo, "r1"), forkOf(t, s, repo, "r2")}
		ids := make([]format.ID, 200)
		for i := range ids {
			ids[i] = commit(t, s, repo, fmt.Sprint(i), map[string]string{"f": fmt.Sprint(i)})
		}
		must(t, s.inTx(func(tx *sql.Tx) error {
			for i, id := range ids {
				for j, r := range repos {
					// A fork sees a changeset that came later only as a draft of its own.
					if _, err := tx.ExecContext(ctx, `INSERT INTO drafts (repo_id, changeset_id, pool_id, principal_id, created_at, expires_at)
						VALUES ($1,$2,$3,$4,0,$5) ON CONFLICT (repo_id, changeset_id) DO NOTHING`,
						r[:], id[:], pool[:], ana.Principal[:], now()+draftLife.Microseconds()); err != nil {
						return err
					}
					var state string
					if err := tx.QueryRowContext(ctx, askCheck, r[:], id[:], "test", pool[:], nil, int64(i*3+j+1)).Scan(&state); err != nil {
						return err
					}
				}
			}
			return nil
		}))

		var mu sync.Mutex
		taken := map[string]int{}
		var wg sync.WaitGroup
		for n := range byte(8) {
			run := holder(t, s, 20+n, fmt.Sprint("run", n), repo, "check_report test")
			grant(t, s, run, repos[1], "check_report test")
			if n < 4 {
				grant(t, s, run, repos[2], "check_report test")
			}
			wg.Go(func() {
				for {
					out, err := s.Claim(ctx, run, ClaimInput{Name: "test", Minutes: 30})
					if err != nil {
						t.Error(err)
						return
					}
					if out.Job == nil {
						// Others were faster three times in a row: look again, while
						// a job of a repository of this runner waits.
						mine := repos[:2]
						if n < 4 {
							mine = repos
						}
						left := 0
						for _, r := range mine {
							var waiting int
							if err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM checks WHERE repo_id=$1 AND state='requested'`, r[:]).Scan(&waiting); err != nil {
								t.Error(err)
								return
							}
							left += waiting
						}
						if left > 0 {
							continue
						}
						return
					}
					mu.Lock()
					taken[out.Job.Repo+" "+out.Job.ChangesetID.String()]++
					mu.Unlock()
					if n >= 4 && out.Job.Repo == "ana/r2" {
						t.Errorf("runner %d got a job of ana/r2", n)
					}
					if _, err := s.CheckSet(ctx, run, CheckSetInput{Repo: out.Job.Repo, ChangesetID: out.Job.ChangesetID.String(), Name: "test", State: "pass"}); err != nil {
						t.Error(err)
						return
					}
				}
			})
		}
		wg.Wait()
		if len(taken) != 600 {
			t.Errorf("%d jobs were given out, want 600", len(taken))
		}
		for job, n := range taken {
			if n != 1 {
				t.Errorf("%s was given out %d times", job, n)
			}
		}
		if n := one[int](t, s, `SELECT count(*) FROM checks WHERE state<>'pass'`); n != 0 {
			t.Errorf("%d jobs are left", n)
		}
		noFaults(t, s)
	})
}

// gated is a repository whose main requires a check, with main at base.
type gated struct {
	s           *Store
	repo        format.RowID
	base        format.ID
	dev, run    *access.Caller
	t           testing.TB
	landedSoFar int
}

func newGated(t testing.TB, s *Store) *gated {
	t.Helper()
	owner(t, s)
	repo, _ := newRepo(t, s, "shop")
	g := &gated{s: s, repo: repo, t: t}
	g.base = commit(t, s, repo, "base", map[string]string{"a": "1", "b": "1", "gone": "1"})
	moveAll(t, s, callOf(repo, to(main_, format.ID{}, g.base)))
	protect(t, s, repo, main_, "test")
	g.dev = holder(t, s, 10, "dev", repo, "read", "write", "land refs/*", "check_request")
	g.run = holder(t, s, 11, "run", repo, "check_report test", "check_report approval/*")
	return g
}

// land is a land of source that would add to to the branch.
func (g *gated) land(old, source, to_ format.ID) MoveCall {
	m := callOf(g.repo, to(main_, old, to_))
	m.Caller, m.Via = g.dev, "land"
	l := &Landing{Source: source, How: "rebase"}
	if source != to_ {
		l.Pairs = []Pair{{From: source, To: to_}}
	}
	m.Moves[0].Land = l
	return m
}

// missing lands and wants checks_missing with these names.
func (g *gated) missing(m MoveCall, missing, onSource []string) {
	t := g.t.(*testing.T)
	t.Helper()
	before := tipOf(t, g.s, g.repo, main_)
	_, err := g.s.MoveRefs(ctx, m)
	var why *MoveError
	if !errors.As(err, &why) || !errors.Is(err, ErrChecksMissing) {
		t.Fatalf("got %v, want checks_missing", err)
	}
	if got := why.Details["missing"].([]string); !slices.Equal(got, missing) {
		t.Errorf("missing %v, want %v", got, missing)
	}
	if got := why.Details["on_source"].([]string); !slices.Equal(got, onSource) {
		t.Errorf("on_source %v, want %v", got, onSource)
	}
	if why.Details["not_requested"] != nil {
		t.Errorf("not requested: %v", why.Details["not_requested"])
	}
	if tipOf(t, g.s, g.repo, main_) != before {
		t.Error("a refused land moved the branch")
	}
}

func (g *gated) pass(id format.ID, name string) {
	g.t.Helper()
	set(g.t, g.s, g.run, "ana/shop", id, name, "pass")
}

// report is pass for another goroutine: it may not end the test.
func (g *gated) report(id format.ID, state string) {
	if _, err := g.s.CheckSet(ctx, g.run, CheckSetInput{Repo: "ana/shop", ChangesetID: id.String(), Name: "test", State: state}); err != nil {
		g.t.Error(err)
	}
}

func TestGate(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		g := newGated(t, s)
		c := func(message string, files map[string]string, parent format.ID) format.ID {
			return commit(t, s, g.repo, message, files, parent)
		}
		source := c("s", map[string]string{"a": "2", "gone": gone}, g.base)
		other := c("o", map[string]string{"b": "2"}, g.base)
		g.pass(other, "test")
		moveAll(t, s, callOf(g.repo, to(main_, g.base, other)))

		// The candidate has what the source has at every path that it changes.
		clean := c("s rebased", map[string]string{"a": "2", "gone": gone}, other)
		g.missing(g.land(other, source, clean), []string{"test"}, []string{"test"})
		if got := rowsOf(t, s, g.repo, source); !slices.Equal(got, []string{"test requested caller"}) {
			t.Error(got)
		}
		// Other content, one more path, or a path that is not deleted: it is
		// tested itself.
		for i, files := range []map[string]string{
			{"a": "3", "gone": gone}, {"a": "2", "gone": gone, "more": "1"}, {"a": gone, "gone": gone},
		} {
			differs := c(fmt.Sprint("d", i), files, other)
			g.missing(g.land(other, source, differs), []string{"test"}, []string{})
			if got := rowsOf(t, s, g.repo, differs); !slices.Equal(got, []string{"test requested caller"}) {
				t.Error(i, got)
			}
		}
		g.pass(source, "test")
		moveAll(t, s, g.land(other, source, clean))
		if tipOf(t, s, g.repo, main_) != clean {
			t.Fatal("not landed")
		}
		// Nobody claimed the source: the result is an approval, and the new tip
		// is not asked for.
		if got := rowsOf(t, s, g.repo, clean); got != nil {
			t.Error(got)
		}

		// A push has no source; the check is on the new value. A new branch that a
		// rule names is refused too.
		pushed := c("p", map[string]string{"b": "3"}, clean)
		g.missing(callOf(g.repo, to(main_, clean, pushed)), []string{"test"}, []string{})
		g.pass(pushed, "test")
		moveAll(t, s, callOf(g.repo, to(main_, clean, pushed)))
		protect(t, s, g.repo, "refs/heads/rel/*", "test")
		g.missing(callOf(g.repo, to("refs/heads/rel/1", format.ID{}, clean)), []string{"test"}, []string{})
		protect(t, s, g.repo, "refs/heads/tmp", "test")
		tmp := c("t", map[string]string{"t": "1"}, pushed)
		g.pass(tmp, "test")
		moveAll(t, s, callOf(g.repo, to("refs/heads/tmp", format.ID{}, tmp)))

		// on_result: only a result on the new tip itself counts.
		exec(t, s, `UPDATE ref_rules SET on_result=1 WHERE pattern=$1`, main_)
		src := c("x", map[string]string{"x": "1"}, pushed)
		cand := c("x rebased", map[string]string{"x": "1"}, pushed)
		cand2 := c("x rebased again", map[string]string{"x": "1"}, pushed)
		g.pass(src, "test")
		g.missing(g.land(pushed, src, cand), []string{"test"}, []string{})
		g.pass(cand, "test")
		g.missing(g.land(pushed, src, cand2), []string{"test"}, []string{})
		moveAll(t, s, g.land(pushed, src, cand))
		noFaults(t, s)
	})
}

// The branch moves between the check and the land: the result of the source
// still counts when the same files come in, and the new tip is tested again by
// one job per branch.
func TestTipAfterCheck(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		g := newGated(t, s)
		var sources []format.ID
		for _, path := range []string{"x", "y", "z"} {
			id := commit(t, s, g.repo, path, map[string]string{path: "1"}, g.base)
			set(t, s, g.dev, "ana/shop", id, "test", "requested")
			sources = append(sources, id)
		}
		for range sources { // a runner passes them: these are tests
			job := claim(t, s, g.run, "test")
			g.pass(job.ChangesetID, "test")
		}
		tip := g.base
		var tips []format.ID
		for i, path := range []string{"x", "y", "z"} {
			next := commit(t, s, g.repo, path+" on the tip", map[string]string{path: "1"}, tip)
			moveAll(t, s, g.land(tip, sources[i], next))
			tip, tips = next, append(tips, next)
		}
		for _, id := range tips[:2] {
			if got := rowsOf(t, s, g.repo, id); got != nil {
				t.Error("a request for an old tip waits:", got)
			}
		}
		if got := rowsOf(t, s, g.repo, tip); !slices.Equal(got, []string{"test requested server"}) {
			t.Fatal(got)
		}
		// A caller who asks too makes the request its own, and it stays.
		set(t, s, g.dev, "ana/shop", tip, "test", "requested")
		late := commit(t, s, g.repo, "w", map[string]string{"w": "1"}, g.base)
		set(t, s, g.dev, "ana/shop", late, "test", "requested")
		for job := claim(t, s, g.run, "test"); job != nil; job = claim(t, s, g.run, "test") {
			if job.ChangesetID == late {
				g.pass(late, "test")
			}
		}
		next := commit(t, s, g.repo, "w on the tip", map[string]string{"w": "1"}, tip)
		moveAll(t, s, g.land(tip, late, next))
		if got := rowsOf(t, s, g.repo, tip); !slices.Equal(got, []string{"test running caller"}) {
			t.Error(got)
		}
		if got := rowsOf(t, s, g.repo, next); !slices.Equal(got, []string{"test requested server"}) {
			t.Error(got)
		}

		// A file of the change moved on the branch: what would land was never
		// tested, so it is asked for itself.
		moved := commit(t, s, g.repo, "a on the branch", map[string]string{"a": "9"}, next)
		g.pass(moved, "test")
		moveAll(t, s, callOf(g.repo, to(main_, next, moved)))
		src := commit(t, s, g.repo, "a", map[string]string{"a": "8"}, g.base)
		g.pass(src, "test")
		merged := commit(t, s, g.repo, "a merged", map[string]string{"a": "89"}, moved)
		g.missing(g.land(moved, src, merged), []string{"test"}, []string{})
		g.pass(merged, "test")
		moveAll(t, s, g.land(moved, src, merged))
		noFaults(t, s)
	})
}

// Only check_set and a refused move ask again after a fail. The land that the
// source allows leaves a failed result of the new tip and its log.
func TestTipKeepsFail(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		g := newGated(t, s)
		source := commit(t, s, g.repo, "x", map[string]string{"x": "1"}, g.base)
		set(t, s, g.dev, "ana/shop", source, "test", "requested")
		claim(t, s, g.run, "test")
		g.pass(source, "test")
		next := commit(t, s, g.repo, "x on the tip", map[string]string{"x": "1"}, g.base)
		set(t, s, g.run, "ana/shop", next, "test", "fail")
		moveAll(t, s, g.land(g.base, source, next))
		if got := rowsOf(t, s, g.repo, next); !slices.Equal(got, []string{"test fail server"}) {
			t.Error(got)
		}
		noFaults(t, s)
	})
}

// A change cannot approve itself: not its author, not a run under an identity
// that may approve, and an approval does not go to a changed change.
func TestSelfApproval(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		g := newGated(t, s)
		protect(t, s, g.repo, main_, "approval/main")
		approver := holder(t, s, 12, "lead", g.repo, "read", "check_report approval/main")
		change := commit(t, s, g.repo, "c", map[string]string{"a": "2"}, g.base)
		g.pass(change, "test")
		g.missing(g.land(g.base, change, change), []string{"approval/main"}, []string{"approval/main"})

		shared := *approver
		shared.Launcher = g.dev.Principal
		approve := CheckSetInput{Repo: "ana/shop", ChangesetID: change.String(), Name: "approval/main", State: "pass"}
		refusedSet(t, s, g.dev, approve, access.ErrDenied)
		refusedSet(t, s, &shared, approve, access.ErrDenied)
		g.missing(g.land(g.base, change, change), []string{"approval/main"}, []string{"approval/main"})

		set(t, s, approver, "ana/shop", change, "approval/main", "pass")
		amended := commit(t, s, g.repo, "c amended", map[string]string{"a": "3"}, g.base)
		g.pass(amended, "test")
		g.missing(g.land(g.base, amended, amended), []string{"approval/main"}, []string{"approval/main"})
		// The old approval does not count for a new source with the same ids.
		g.missing(g.land(g.base, change, amended), []string{"approval/main"}, []string{})
		moveAll(t, s, g.land(g.base, change, change))
		noFaults(t, s)
	})
}

// A changeset of a fork is asked for through source_repo, and a result of a
// fork does not count in the source.
func TestCheckFork(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		g := newGated(t, s)
		fork := forkOf(t, s, g.repo, "fork")
		for _, right := range []string{"read", "check_request", "check_report test", "write"} {
			grant(t, s, g.dev, fork, right)
		}
		id := commit(t, s, fork, "f", map[string]string{"a": "2"}, g.base)
		in := CheckSetInput{Repo: "ana/shop", ChangesetID: id.String(), Name: "test", State: "requested"}
		refusedSet(t, s, g.dev, in, access.ErrNotFound)
		set(t, s, g.dev, "ana/fork", id, "test", "pass")
		in.SourceRepo = "ana/fork"
		out, err := s.CheckSet(ctx, g.dev, in)
		must(t, err)
		if out.State != "requested" {
			t.Error(out)
		}
		if n := one[int](t, s, `SELECT count(*) FROM drafts WHERE repo_id=$1 AND changeset_id=$2`, g.repo[:], id[:]); n != 1 {
			t.Error("no draft in the source")
		}
		land := g.land(g.base, id, id)
		land.Moves[0].Land.SourceRepo = &fork
		g.missing(land, []string{"test"}, []string{"test"})

		// A refused land shows the source of a fork as check_set does.
		other := commit(t, s, fork, "g", map[string]string{"b": "2"}, g.base)
		land = g.land(g.base, other, other)
		land.Moves[0].Land.SourceRepo = &fork
		g.missing(land, []string{"test"}, []string{"test"})
		if got := rowsOf(t, s, g.repo, other); !slices.Equal(got, []string{"test requested caller"}) {
			t.Error(got)
		}
		noFaults(t, s)
	})
}

// git prints what a runner wrote: no control characters reach the terminal.
func TestCheckLines(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		g := newGated(t, s)
		next := commit(t, s, g.repo, "n", map[string]string{"a": "2"}, g.base)
		push := callOf(g.repo, to(main_, g.base, next))
		lines := func() string {
			t.Helper()
			_, err := s.MoveRefs(ctx, push)
			var why *MoveError
			if !errors.As(err, &why) {
				t.Fatal(err)
			}
			return strings.Join(why.CheckLines(), "\n")
		}
		if got := lines(); !strings.Contains(got, `main needs the check "test". It was not requested before; it is now.`) ||
			!strings.Contains(got, "kept for 14 days") {
			t.Error(got)
		}
		if got := lines(); !strings.Contains(got, "It is requested.") {
			t.Error(got)
		}
		log := strings.Repeat("early\n", 30) + "\x1b[2Jbad\r\u202eline\n"
		_, err := s.CheckSet(ctx, g.run, CheckSetInput{Repo: "ana/shop", ChangesetID: next.String(), Name: "test", State: "fail", Output: log})
		must(t, err)
		got := lines()
		if !strings.Contains(got, "It failed") || !strings.HasSuffix(strings.TrimSuffix(got, "\nYour commits are kept for 14 days. Push again when the checks have passed."), "  [2Jbadline") ||
			strings.ContainsAny(got, "\x1b\r\u202e") || strings.Count(got, "early") != logLines-1 {
			t.Errorf("%q", got)
		}
		if got := rowsOf(t, s, g.repo, next); !slices.Equal(got, []string{"test requested caller"}) {
			t.Error(got)
		}
	})
}

// checks.md, "Tests that prove it", 4: a result and a move come one after the
// other. A branch never moves to a changeset after its failure is in the log.
func TestReportRace(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		g := newGated(t, s)
		tip, moved := g.base, 0
		for i := range 200 {
			next := commit(t, s, g.repo, fmt.Sprint("n", i), map[string]string{"a": fmt.Sprint("n", i)}, tip)
			g.pass(next, "test")
			var wg sync.WaitGroup
			var out []Moved
			var err error
			both := []func(){
				func() { out, err = s.MoveRefs(ctx, callOf(g.repo, to(main_, tip, next))) },
				func() { g.report(next, "fail") },
			}
			if i%2 == 1 { // so that each comes first in some rounds
				slices.Reverse(both)
			}
			for _, f := range both {
				wg.Go(f)
			}
			wg.Wait()
			if err != nil {
				if !errors.Is(err, ErrChecksMissing) {
					t.Fatal(err)
				}
				continue
			}
			tip = next
			moved++
			// The second report has its event after the event of the move.
			var failed int64
			must(t, s.db.Read.QueryRowContext(ctx, `SELECT max(event_no) FROM events WHERE repo_id=$1 AND kind='check'`, g.repo[:]).Scan(&failed))
			if failed < out[0].EventNo {
				t.Fatalf("round %d: the move %d followed the failure %d", i, out[0].EventNo, failed)
			}
		}
		t.Logf("%d of 200 moves came first", moved)
		noFaults(t, s)
	})
}

// checks.md, "Tests that prove it", 3: the gate's comparison of ids agrees with
// a comparison of the files, for 1,000 random candidates.
func TestSameAsSource(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, pool := newRepo(t, s, "r")
		// Files and directories that can take each other's place.
		paths := []string{"a", "b", "d", "d/x", "d/y", "e/z/w"}
		random := rand.New(rand.NewPCG(1, 2))
		tree := func() map[string]string {
			out := map[string]string{}
			for _, i := range random.Perm(len(paths)) {
				p := paths[i]
				if _, file := out["d"]; file && strings.HasPrefix(p, "d/") || p == "d" && (out["d/x"] != "" || out["d/y"] != "") {
					continue
				}
				if random.IntN(2) == 0 {
					out[p] = fmt.Sprint(random.IntN(2))
				}
			}
			return out
		}
		changes := func(from, to map[string]string) map[string]string {
			out := map[string]string{}
			for p := range from {
				if _, ok := to[p]; !ok {
					out[p] = gone
				}
			}
			for p, v := range to {
				if from[p] != v {
					out[p] = v
				}
			}
			return out
		}
		made := map[string]format.ID{}
		child := func(parent format.ID, from, to map[string]string) format.ID {
			key := fmt.Sprint(parent, to)
			if id, ok := made[key]; ok {
				return id
			}
			made[key] = commit(t, s, repo, "c", changes(from, to), parent)
			return made[key]
		}
		empty := commit(t, s, repo, "empty", nil)
		agreed, rounds := [2]int{}, 1000
		if s.db.Postgres() {
			rounds = 200 // the comparison is the same; 1,000 commits there cost a minute under -race
		}
		for range rounds {
			onto, source := tree(), tree()
			// A candidate near its source, so that both answers come often.
			candidate := maps.Clone(source)
			if random.IntN(2) == 0 {
				candidate = tree()
			}
			ontoID := child(empty, nil, onto)
			sourceID, candidateID := child(empty, nil, source), child(ontoID, onto, candidate)
			if sourceID == candidateID {
				continue
			}
			want := true
			for p, v := range changes(onto, candidate) {
				at, there := source[p]
				if v == gone {
					want = want && !there
				} else {
					want = want && there && at == v
				}
			}
			got, err := s.sameAsSource(ctx, pool, &Move{Land: &Landing{Pairs: []Pair{{From: sourceID, To: candidateID}}}})
			must(t, err)
			if got != want {
				t.Fatalf("onto %v, source %v, candidate %v: same = %v", onto, source, candidate, got)
			}
			if got {
				agreed[0]++
			} else {
				agreed[1]++
			}
		}
		if agreed[0] < rounds/20 || agreed[1] < rounds/20 {
			t.Error("one answer is rare:", agreed)
		}
	})
}
