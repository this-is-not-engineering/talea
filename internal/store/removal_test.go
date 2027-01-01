package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func serverAdminAccount(t *testing.T, s *Store, c *access.Caller) {
	t.Helper()
	exec(t, s, `INSERT INTO grants (principal_id, scope, right_name, pattern, created_by, created_at)
		VALUES ($1,'server','server_admin','',$1,0)`, c.Principal[:])
}

// blocked says whether the repository holds back a content that it has.
func blocked(t *testing.T, s *Store, repo format.RowID, data string) bool {
	t.Helper()
	got, err := content(s, repo, data)
	must(t, err)
	r, _, err := s.OpenContent(ctx, repo, poolID(t, s, repo), got.ID)
	if errors.Is(err, ErrBlocked) {
		return true
	}
	must(t, err)
	r.Close()
	return false
}

// A content that is named blocks in the pool that was split off too.
func TestRemovalNamedInSplitPools(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		serverAdminAccount(t, s, ana)
		_, err := visibility(t, s, "ana/app", "private", f.copy.String())
		must(t, err)
		runJobs(t, s, "split_pool")
		if poolID(t, s, f.app) == poolID(t, s, f.copy) {
			t.Fatal("no split")
		}
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Files: []RemovalFile{{Path: "dir/a", Rev: "main"}}, Changesets: []format.ID{f.first}})
		must(t, err)
		if len(made.Blocked) != 2 {
			t.Fatalf("%+v", made)
		}
		for _, b := range made.Blocked {
			if n := one[int](t, s, `SELECT count(*) FROM removal_targets WHERE removal_id=$1`, b.RemovalID[:]); n != 2 {
				t.Errorf("%v has %d targets, want 2", b.Repositories, n)
			}
		}
		for _, repo := range []format.RowID{f.app, f.copy} {
			if !blocked(t, s, repo, "1") {
				t.Errorf("%s still serves the content", repo)
			}
		}
		// A pool gets no target for what it does not have.
		other, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/copy", Changesets: []format.ID{f.own}, From: &made.Blocked[0].RemovalID})
		must(t, err)
		var counts []int
		for _, b := range other.Blocked {
			counts = append(counts, one[int](t, s, `SELECT count(*) FROM removal_targets WHERE removal_id=$1`, b.RemovalID[:]))
		}
		slices.Sort(counts)
		if !slices.Equal(counts, []int{2, 3}) {
			t.Error("targets after from:", counts)
		}
		if n := one[int](t, s, `SELECT count(*) FROM removals WHERE state='blocked'`); n != 2 {
			t.Error("open rows after from on a case:", n)
		}
	})
}

// from on a block: only its creator or a server_admin, also a server_admin's own
// one, and no new mask brings back a text of the block.
func TestRemovalFrom(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		bob := holder(t, s, 7, "bob", f.app, "repo_admin")
		eve := holder(t, s, 8, "eve", f.app, "repo_admin")
		const first, second = "first-secret", "second-secret"
		for _, repo := range []format.RowID{f.app, f.copy} {
			commit(t, s, repo, "texts", map[string]string{"dir/one": "a " + first, "dir/two": "b " + second}, f.tagged)
		}
		one1, err := s.RemovalCreate(ctx, bob, RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: first}}})
		must(t, err)
		if _, err := s.RemovalCreate(ctx, eve, RemovalCreateInput{From: &one1.RemovalID}); !errors.Is(err, access.ErrDenied) {
			t.Error("from on the block of another repo_admin:", err)
		}
		mask := "x" + first
		if _, err := s.RemovalCreate(ctx, bob, RemovalCreateInput{From: &one1.RemovalID,
			Literals: []RemovalLiteral{{Find: second, Mask: &mask}}}); !errors.Is(err, format.ErrInvalid) {
			t.Error("a mask with a literal of the block:", err)
		}
		if _, err := s.RemovalCreate(ctx, bob, RemovalCreateInput{From: &one1.RemovalID, Reason: first,
			Literals: []RemovalLiteral{{Find: second}}}); !errors.Is(err, format.ErrInvalid) {
			t.Error("a reason with a literal of the block:", err)
		}
		serverAdminAccount(t, s, ana)
		whole, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{From: &one1.RemovalID})
		must(t, err)
		// The server_admin adds a second text to the own removal.
		if _, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Literals: []RemovalLiteral{{Find: second}}}); !errors.Is(err, access.ErrConflict) {
			t.Error("a second removal without from:", err)
		}
		both, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{From: &whole.RemovalID, Literals: []RemovalLiteral{{Find: second}}})
		must(t, err)
		got, err := s.RemovalGet(ctx, ana, RemovalRef{both.RemovalID})
		must(t, err)
		if got.State != "blocked" {
			t.Error(got.State)
		}
		for _, text := range []string{first, second} {
			prefix := map[string]string{first: "a ", second: "b "}[text]
			if !blocked(t, s, f.app, prefix+text) || !blocked(t, s, f.copy, prefix+text) {
				t.Errorf("%s is served", text)
			}
		}
	})
}

// Drafts that come one after another on an affected parent do not keep the
// switch away (removal.md, test 12).
func TestRemovalOneWriterAtTheSwitch(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		serverAdminAccount(t, s, ana)
		app, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/app"})
		must(t, err)
		const secret = "leaked-0123456789-abcdefgh"
		tip := commit(t, s, app.ID, "one", map[string]string{"s": "S=" + secret})
		move(t, s, app.ID, main_, tip)
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: secret}}})
		must(t, err)
		id := made.RemovalID
		err = s.RemovalScan(ctx, id)
		must(t, err)
		got, err := s.RemovalGet(ctx, ana, RemovalRef{id})
		must(t, err)
		_, err = s.RemovalStart(ctx, ana, RemovalStartInput{RemovalID: id, PlanID: *got.PlanID})
		must(t, err)
		must(t, s.RemovalRewrite(ctx, id))

		// The writer builds on its own last draft, before each switch.
		last, made2 := tip, 0
		create := func(parent format.ID) (format.ID, error) {
			made2++
			out, err := s.StoreChangeset(ctx, input(t, s, app.ID, fmt.Sprint("draft ", made2), map[string]string{"d": fmt.Sprint(made2)}, parent))
			if err != nil {
				return format.ID{}, err
			}
			out.Cleanup()
			return out.ID, nil
		}
		refused := 0
		fault.Hook = func(point string) {
			if point != "removal.switch_round" {
				return
			}
			next, err := create(last)
			switch {
			case err == nil:
				last = next
			case errors.Is(err, db.ErrUnavailable):
				refused++
			default:
				t.Error(err)
			}
		}
		defer func() { fault.Hook = nil }()
		must(t, s.RemovalHold(ctx, id))
		must(t, s.RemovalSwitch(ctx, id, nil))
		fault.Hook = nil
		if refused == 0 {
			t.Error("nothing was refused")
		}
		if phase := one[string](t, s, `SELECT phase FROM removals WHERE removal_id=$1`, id[:]); phase != "open" {
			t.Error("phase", phase)
		}
	})
}

// In the phase hold a changeset is refused that builds on one which is being
// rewritten, also through one that has no row yet; others are not. So is an
// annotated tag, and both with the header x-duplicate.
func TestRemovalHold(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		serverAdminAccount(t, s, ana)
		app, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/app"})
		must(t, err)
		const secret = "leaked-short"
		keep := false
		tip := commit(t, s, app.ID, "one", map[string]string{"s": "S=" + secret})
		other := commit(t, s, app.ID, "not affected", map[string]string{"o": "o"})
		move(t, s, app.ID, main_, tip)
		pool := poolID(t, s, app.ID)
		gitOf := func(c format.ID) format.GitID {
			return format.GitID(one[[]byte](t, s, `SELECT git_id FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, pool[:], c[:]))
		}
		tag := func(kind format.TargetKind, target format.GitID, message string, extra ...string) (format.GitID, error) {
			text := []byte("tag v\ntagger ana <ana@example.com> 1700000000 +0000\n\n" + message + "\n")
			for _, name := range extra {
				text = format.AppendHeader(text, name, []byte("1"))
			}
			id := format.GitHash("tag", format.TagBytes(target, kind, text))
			b, err := s.NewBulk(ctx, app.ID, nil)
			must(t, err)
			_, _, err = b.Tags(ctx, []Tag{{Git: id, Target: target, Kind: kind, Tail: text}})
			return id, err
		}
		// A tag whose message changes, on a commit that does not.
		inner, err := tag(format.TargetChangeset, gitOf(other), secret)
		must(t, err)
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Literals: []RemovalLiteral{{Find: secret, KeepOut: &keep}}})
		must(t, err)
		id := made.RemovalID
		err = s.RemovalScan(ctx, id)
		must(t, err)
		got, err := s.RemovalGet(ctx, ana, RemovalRef{id})
		must(t, err)
		_, err = s.RemovalStart(ctx, ana, RemovalStartInput{RemovalID: id, PlanID: *got.PlanID})
		must(t, err)
		must(t, s.RemovalRewrite(ctx, id))
		late := commit(t, s, app.ID, "after the last round", map[string]string{"l": "l"}, tip)
		elsewhere := commit(t, s, app.ID, "after the last round too", map[string]string{"e": "e"}, other)
		exec(t, s, `UPDATE removals SET phase='hold' WHERE removal_id=$1`, id[:])
		refused := func(message string, parent format.ID, extra ...string) bool {
			// Not the message: a content with a literal is refused too.
			in := input(t, s, app.ID, message, map[string]string{"n": message[:1]}, parent)
			for _, name := range extra {
				in.Tail = format.AppendHeader(in.Tail, name, []byte("1"))
			}
			out, err := s.StoreChangeset(ctx, in)
			if errors.Is(err, db.ErrUnavailable) {
				return true
			}
			must(t, err)
			out.Cleanup()
			return false
		}
		for name, c := range map[string]struct {
			message string
			parent  format.ID
			refused bool
		}{
			"on a rewritten one":                 {"a", tip, true},
			"through one without a row":          {"b", late, true},
			"on an unaffected one":               {"c", other, false},
			"on a new unaffected one":            {"d", elsewhere, false},
			"with the literal that has no print": {"x " + secret, other, true},
		} {
			if got := refused(c.message, c.parent); got != c.refused {
				t.Errorf("%s: refused %v", name, got)
			}
		}
		if !refused("f", other, "x-duplicate") {
			t.Error("x-duplicate: accepted")
		}
		for name, c := range map[string]struct {
			kind    format.TargetKind
			target  format.GitID
			message string
			extra   []string
			refused bool
		}{
			"on a rewritten one":                 {format.TargetChangeset, gitOf(tip), "g", nil, true},
			"through one without a row":          {format.TargetChangeset, gitOf(late), "h", nil, true},
			"on a rewritten tag":                 {format.TargetTag, inner, "i", nil, true},
			"on an unaffected one":               {format.TargetChangeset, gitOf(other), "j", nil, false},
			"with the literal that has no print": {format.TargetChangeset, gitOf(other), secret + " k", nil, true},
			"with x-duplicate":                   {format.TargetChangeset, gitOf(other), "l", []string{"x-duplicate"}, true},
		} {
			_, err := tag(c.kind, c.target, c.message, c.extra...)
			if err != nil && !errors.Is(err, db.ErrUnavailable) {
				t.Fatal(name, err)
			}
			if got := err != nil; got != c.refused {
				t.Errorf("tag %s: refused %v", name, got)
			}
		}
	})
}

// A mask and what stands beside it do not make the text again, and masking a
// JSON text touches its strings only.
func TestMasking(t *testing.T) {
	ns := needles{{lit: []byte("secret")}}
	if got := string(ns.replace([]byte("a secsecretret b"))); got != "a  b" {
		t.Errorf("an empty mask: %q", got)
	}
	grows := needles{{lit: []byte("zz***R"), mask: []byte("***REMOVED***")}}
	if got := grows.replace([]byte(strings.Repeat("zz", 40) + "zz***R")); grows.in(got) {
		t.Errorf("a mask that begins the text: %q", got)
	}
	m := &Mask{text: needles{{lit: []byte("123456"), mask: []byte("*")}, {lit: []byte("a<b \"c\""), mask: []byte("*")}}}
	quoted, err := json.Marshal(map[string]any{"at": 1234567, "s": "x123456y", "q": `a<b "c"`, "123456": `\`})
	must(t, err)
	want := `{"*":"\\","at":1234567,"q":"*","s":"x*y"}`
	if got := string(m.JSON(quoted)); got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

// The texts of many rows are exchanged in a time that grows with their number.
func TestRemovalManyTexts(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, pool := newRepo(t, s, "r")
		id := format.RowID{5}
		exec(t, s, `INSERT INTO removals (removal_id, case_id, pool_id, state, phase, whole_repo, reason, created_by, created_at)
			VALUES ($1,$1,$2,'running','purge',0,'',$3,0)`, id[:], pool[:], ana.Principal[:])
		exec(t, s, `INSERT INTO removal_repos (removal_id, repo_id, old_mode, state) VALUES ($1,$2,'normal','open')`, id[:], repo[:])
		const rows = 8000
		must(t, s.inTx(func(tx *sql.Tx) error {
			for i := range rows {
				if _, err := tx.ExecContext(ctx, `INSERT INTO events (repo_id, event_no, kind, data, created_at)
					VALUES ($1,$2,'repo',$3,0)`, repo[:], i+1, fmt.Sprintf(`{"n":%d,"s":"leaked-secret %d"}`, i, i)); err != nil {
					return err
				}
			}
			return nil
		}))
		j := &job{removalRow: &removalRow{id: id, pool: pool}, ns: needles{{lit: []byte("leaked-secret"), mask: []byte("*")}}}
		start := time.Now()
		must(t, s.exchangeTexts(ctx, j))
		// By the value each write read the whole table: 15 s on SQLite.
		if took := time.Since(start); took > 6*time.Second {
			t.Errorf("%d rows took %v", rows, took)
		}
		if n := one[int](t, s, `SELECT count(*) FROM events WHERE data LIKE '%"s":"* %'`); n != rows {
			t.Errorf("%d of %d rows are masked", n, rows)
		}
	})
}

// What one fork's administrator reads says nothing about another fork.
func TestRemovalForkLeaks(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		serverAdminAccount(t, s, ana)
		const secret = "leaked-0123456789-abcdefgh"
		shared := commit(t, s, f.app, "shared", map[string]string{"s": "1 " + secret})
		move(t, s, f.app, main_, shared)
		eve := holder(t, s, 9, "eve", f.copy, "repo_admin")
		bob := holder(t, s, 8, "bob", f.copy, "repo_admin")
		made, err := s.RemovalCreate(ctx, bob, RemovalCreateInput{Repo: "ana/copy", Literals: []RemovalLiteral{{Find: secret}}, Reason: "why bob"})
		must(t, err)
		got, err := s.RemovalGet(ctx, bob, RemovalRef{made.RemovalID})
		must(t, err)
		if got.Reason != "why bob" {
			t.Error("the creator does not read the reason:", got.Reason)
		}
		got, err = s.RemovalGet(ctx, eve, RemovalRef{made.RemovalID})
		must(t, err)
		list, err := s.RemovalList(ctx, eve, RemovalListInput{})
		must(t, err)
		if got.Reason != "" || len(list.Removals) != 1 || list.Removals[0].Reason != "" {
			t.Errorf("another administrator reads the reason: %+v %+v", got.Removal, list.Removals)
		}

		// A removed commit whose successor only the fork has.
		git := func(n byte) (g format.GitID) { g[0] = n; return }
		exec(t, s, `UPDATE removals SET state='done' WHERE removal_id=$1`, made.RemovalID[:])
		pool := poolID(t, s, f.app)
		only := commit(t, s, f.copy, "only in the fork", map[string]string{"p": "private"}, f.first)
		move(t, s, f.copy, "refs/heads/private", only)
		id1, old := git(1), git(2)
		exec(t, s, `UPDATE changesets SET git_id=$1 WHERE pool_id=$2 AND changeset_id=$3`, id1[:], pool[:], only[:])
		exec(t, s, `INSERT INTO retired_git_ids (pool_id, git_id, kind, native_id, removal_id) VALUES ($1,$2,'commit',$3,$4)`,
			pool[:], old[:], only[:], made.RemovalID[:])
		for name, want := range map[string]bool{"ana/app": false, "ana/copy": true} {
			out, err := s.GitIDLookup(ctx, ana, GitIDLookupInput{Repo: name, IDs: []string{old.String()}})
			must(t, err)
			if got := out.IDs[0].NewID != nil; got != want {
				t.Errorf("%s gives a new id: %v", name, got)
			}
		}

		p := &RemovalPlan{Paths: []PlanPath{{Path: "s", Versions: 3, Repos: []string{"ana/app", "ana/copy"}}}}
		if n := p.only([]string{"ana/app"}).Paths[0].Versions; n != 0 {
			t.Error("versions of the whole pool:", n)
		}
	})
}

// openClean does the steps "clean" of a scan, as a home without a git copy does.
func openClean(t *testing.T, s *Store, id format.RowID) (opened int) {
	t.Helper()
	repos, err := rowIDs(ctx, s.db.Read, `SELECT repo_id FROM jobs WHERE job_key LIKE $1 AND job_key LIKE '%clean'`, stepJobs(id))
	must(t, err)
	for _, repo := range repos {
		must(t, s.RemovalOpenClean(ctx, id, repo))
	}
	return len(repos)
}

// Git opens where nothing changes by a step for each such repository, which the
// scan adds with the phase ready (removal.md, "Step 4: the scan").
func TestRemovalScanOpensCleanByStep(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		serverAdminAccount(t, s, ana)
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app",
			Literals: []RemovalLiteral{{Find: "leaked-and-in-no-content-at-all"}}})
		must(t, err)
		id := made.RemovalID
		closed := func() int {
			return one[int](t, s, `SELECT count(*) FROM removal_repos WHERE removal_id=$1 AND state='closed'`, id[:])
		}
		all := closed()
		// Not before the scan is over: what is clean is not known yet.
		must(t, s.RemovalOpenClean(ctx, id, f.app))
		if closed() != all {
			t.Fatal("opened before the scan")
		}
		must(t, s.RemovalScan(ctx, id))
		if closed() != all {
			t.Error("the scan itself opened")
		}
		opened := openClean(t, s, id)
		if closed() != 0 || opened != all {
			t.Error(closed(), "closed", opened, "opened of", all)
		}
		if mode := one[string](t, s, `SELECT mode FROM repos WHERE repo_id=$1`, f.app[:]); mode != "normal" {
			t.Error("mode", mode)
		}
	})
}

// Two blocks hold one repository: git opens only after the last one, with the
// mode from before the first, whichever ends first (removal.md, test 10).
func TestRemovalTwoBlocks(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		serverAdminAccount(t, s, ana)
		app, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/app"})
		must(t, err)
		admins := []*access.Caller{holder(t, s, 8, "bob", app.ID, "repo_admin"), holder(t, s, 9, "eve", app.ID, "repo_admin")}
		yes := true
		_, err = s.RepoSet(ctx, ana, RepoSetInput{Repo: "ana/app", Archived: &yes})
		must(t, err)
		mode := func() string { return one[string](t, s, `SELECT mode FROM repos WHERE repo_id=$1`, app.ID[:]) }
		for _, order := range [][2]int{{0, 1}, {1, 0}} {
			var ids [2]format.RowID
			for i, admin := range admins {
				made, err := s.RemovalCreate(ctx, admin, RemovalCreateInput{Repo: "ana/app",
					Literals: []RemovalLiteral{{Find: fmt.Sprintf("leaked-%d-%d-abcdefghijklmnop", order[0], i)}}})
				must(t, err)
				ids[i] = made.RemovalID
			}
			for n, i := range order {
				if got := mode(); got != "removing" {
					t.Errorf("order %v, before cancel %d: mode %s", order, n, got)
				}
				_, err := s.RemovalCancel(ctx, admins[i], RemovalRef{ids[i]})
				must(t, err)
			}
			if got := mode(); got != "archived" {
				t.Errorf("order %v: mode %s", order, got)
			}
		}
	})
}

// The cause of a failed step may hold what git printed, which need not be UTF-8.
func TestRemovalCauseIsText(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		serverAdminAccount(t, s, ana)
		app, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/app"})
		must(t, err)
		const secret = "leaked-short"
		move(t, s, app.ID, main_, commit(t, s, app.ID, "one", map[string]string{"s": "S=" + secret}))
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", Literals: []RemovalLiteral{{Find: secret}}})
		must(t, err)
		must(t, s.RemovalScan(ctx, made.RemovalID))
		_ = s.RemovalFailed(ctx, made.RemovalID, errors.New("git: \xff and \x00"))
		got, err := s.RemovalGet(ctx, ana, RemovalRef{made.RemovalID})
		must(t, err)
		if want := "git: \uFFFD and \uFFFD"; got.LastError != want {
			t.Errorf("last_error %q, want %q", got.LastError, want)
		}
	})
}
