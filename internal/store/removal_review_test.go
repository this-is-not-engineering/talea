package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// shortSecret has no fingerprint: it is under 20 bytes.
const shortSecret = "pw-4711-abc"

// removalOf is a server_admin, a repository and its block of one literal.
func removalOf(t *testing.T, s *Store, files map[string]string, in RemovalCreateInput) (repo, id format.RowID, tip format.ID) {
	t.Helper()
	owner(t, s)
	serverAdminAccount(t, s, ana)
	app, err := s.RepoCreate(ctx, ana, format.RowID{}, RepoCreateInput{Repo: "ana/app"})
	must(t, err)
	tip = commit(t, s, app.ID, "one", files)
	move(t, s, app.ID, main_, tip)
	in.Repo = "ana/app"
	made, err := s.RemovalCreate(ctx, ana, in)
	must(t, err)
	return app.ID, made.RemovalID, tip
}

func startNow(t *testing.T, s *Store, id format.RowID) {
	t.Helper()
	got, err := s.RemovalGet(ctx, ana, RemovalRef{id})
	must(t, err)
	_, err = s.RemovalStart(ctx, ana, RemovalStartInput{RemovalID: id, PlanID: *got.PlanID})
	must(t, err)
}

var theText = RemovalCreateInput{Literals: []RemovalLiteral{{Find: shortSecret}}}

// A scan that runs again finds what was made after its first start, also below
// the content that it searched last.
func TestRemovalScanAgain(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		files := map[string]string{"s": "S=" + shortSecret}
		for i := range 30 {
			files[fmt.Sprint("clean", i)] = fmt.Sprint("clean ", i)
		}
		repo, id, _ := removalOf(t, s, files, theText)
		since := func() int64 {
			var p progress
			must(t, json.Unmarshal(one[[]byte](t, s, `SELECT position FROM removals WHERE removal_id=$1`, id[:]), &p))
			return p.Since
		}
		// The job dies after its first batch.
		dies, die := context.WithCancel(ctx)
		fault.Hook = func(point string) {
			if point == "removal.scan" {
				die()
			}
		}
		defer func() { fault.Hook = nil }()
		if err := s.RemovalScan(dies, id); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		fault.Hook = nil
		first := since()
		for i := range 8 {
			commit(t, s, repo, fmt.Sprint("later ", i), map[string]string{"s": fmt.Sprint(i, " ", shortSecret)})
		}
		must(t, s.RemovalScan(ctx, id))
		if n := one[int](t, s, `SELECT count(*) FROM removal_targets WHERE removal_id=$1 AND kind='content'`, id[:]); n != 9 {
			t.Errorf("%d of 9 contents are targets", n)
		}
		if first == 0 || since() != first {
			t.Error("the start of the first scan is not kept:", first, since())
		}
	})
}

// A cancel during the scan leaves no request behind.
func TestRemovalCancelDuringScan(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		in := theText
		in.Files = []RemovalFile{{Path: "env"}}
		_, id, _ := removalOf(t, s, map[string]string{"env": "K=1", "s": shortSecret}, in)
		done := false
		fault.Hook = func(point string) {
			if point == "removal.scan" && !done {
				done = true
				_, err := s.RemovalCancel(ctx, ana, RemovalRef{id})
				must(t, err)
			}
		}
		defer func() { fault.Hook = nil }()
		must(t, s.RemovalScan(ctx, id))
		if !done {
			t.Fatal("the point was not reached")
		}
		if n := one[int](t, s, `SELECT count(*) FROM removals WHERE removal_id=$1 AND request IS NOT NULL`, id[:]); n != 0 {
			t.Error("the literal is back in the database")
		}
	})
}

// A value that changes between the read and the write of the exchange stays.
func TestRemovalExchangeKeepsNewerValue(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		_, pool := newRepo(t, s, "r")
		id := format.RowID{5}
		exec(t, s, `INSERT INTO removals (removal_id, case_id, pool_id, state, phase, whole_repo, reason, created_by, created_at)
			VALUES ($1,$1,$2,'running','purge',0,'',$3,0)`, id[:], pool[:], ana.Principal[:])
		set := func(v string) {
			exec(t, s, `UPDATE principals SET display=$1 WHERE principal_id=$2`, v, ana.Principal[:])
		}
		set("old leaked-secret")
		changed := false
		clean := func(v string) string {
			if !changed {
				changed = true
				set("new leaked-secret")
			}
			return strings.ReplaceAll(v, "leaked-secret", "*")
		}
		col := textColumn{table: "principals", column: "display", key: "principal_id", scope: ofAll}
		must(t, s.exchangeColumn(ctx, &job{removalRow: &removalRow{id: id, pool: pool}}, col, clean, map[string]string{}))
		if got := one[string](t, s, `SELECT display FROM principals WHERE principal_id=$1`, ana.Principal[:]); got != "new *" {
			t.Errorf("display %q", got)
		}
	})
}

// A restore has prints and no literals, and masks with them.
func TestRemovalRestoreMasks(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "1"}, theText)
		p := printOf([]byte(shortSecret), []byte("*"), [32]byte{1})
		p.Key = append([]byte{1}, make([]byte, 31)...)
		b, err := json.Marshal(&request{Prints: []restorePrint{p}})
		must(t, err)
		exec(t, s, `UPDATE removals SET request=$1 WHERE removal_id=$2`, b, id[:])
		m, err := s.MaskOf(ctx, ana, repo.String())
		must(t, err)
		if m == nil {
			t.Fatal("no mask")
		}
		if got := string(m.Text([]byte("a " + shortSecret))); got != "a *" {
			t.Errorf("text %q", got)
		}
		if got := string(m.JSON([]byte(`{"a":"x ` + shortSecret + `"}`))); got != `{"a":"x *"}` {
			t.Errorf("json %q", got)
		}
	})
}

// A content or a path with a text that comes between the last round and the
// switch is rewritten too, also where no parent is affected.
func TestRemovalLateContent(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		other := commit(t, s, repo, "not affected", map[string]string{"o": "o"})
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		must(t, s.RemovalRewrite(ctx, id))
		done := false
		fault.Hook = func(point string) {
			if point == "removal.switch_round" && !done {
				done = true
				commit(t, s, repo, "late", map[string]string{"l": "x " + shortSecret, "n-" + shortSecret: "y"}, other)
			}
		}
		defer func() { fault.Hook = nil }()
		must(t, s.RemovalSwitch(ctx, id, nil))
		for kind, want := range map[string]int{"content": 2, "name": 1} {
			if n := one[int](t, s, `SELECT count(*) FROM removal_targets WHERE removal_id=$1 AND kind=$2`, id[:], kind); n != want {
				t.Errorf("%d targets of kind %s, want %d", n, kind, want)
			}
		}
		if n := one[int](t, s, `SELECT count(*) FROM removal_targets t JOIN changeset_files f
			ON f.pool_id=t.pool_id AND f.content_id=t.target_id WHERE t.removal_id=$1`, id[:]); n != 0 {
			t.Error(n, "files still have a removed content")
		}
	})
}

// A late path that only as a whole has the text does not keep the switch away.
func TestRemovalLatePathAcrossNames(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		const across = "private/name1"
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + across},
			RemovalCreateInput{Literals: []RemovalLiteral{{Find: across}}})
		other := commit(t, s, repo, "not affected", map[string]string{"o": "o"})
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		must(t, s.RemovalRewrite(ctx, id))
		done := false
		fault.Hook = func(point string) {
			if point == "removal.switch_round" && !done {
				done = true
				commit(t, s, repo, "late", map[string]string{across: "y"}, other)
			}
		}
		defer func() { fault.Hook = nil }()
		must(t, s.RemovalSwitch(ctx, id, nil))
	})
}

// A follow of a fork that the scan opened ends with the start, and the mode with
// it.
func TestRemovalEndsFollowOfOpenFork(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		serverAdminAccount(t, s, ana)
		secret := commit(t, s, f.app, "secret", map[string]string{"s": shortSecret}, f.tagged)
		move(t, s, f.app, main_, secret)
		exec(t, s, `INSERT INTO follows (repo_id, direction, url, principal_id, state, skipped, failures, pushed_move, last_try_at, created_at)
			VALUES ($1,'in','https://example.invalid/x.git',$2,'running','[]',0,0,0,0)`, f.copy[:], ana.Principal[:])
		exec(t, s, `UPDATE repos SET mode='following' WHERE repo_id=$1`, f.copy[:])
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", Literals: theText.Literals})
		must(t, err)
		must(t, s.RemovalScan(ctx, made.RemovalID))
		openClean(t, s, made.RemovalID)
		startNow(t, s, made.RemovalID)
		if mode := one[string](t, s, `SELECT mode FROM repos WHERE repo_id=$1`, f.copy[:]); mode != "normal" {
			t.Error("mode", mode)
		}
	})
}

// The phase hold lets a deletion through.
func TestRemovalHoldDeletion(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		_, pool := newRepo(t, s, "r")
		b, err := json.Marshal(&request{Literals: []removalText{{Find: []byte(shortSecret)}}, Paths: [][]byte{[]byte("erased")}})
		must(t, err)
		id := format.RowID{5}
		exec(t, s, `INSERT INTO removals (removal_id, case_id, pool_id, state, phase, whole_repo, request, reason, created_by,
			created_at, started_at) VALUES ($1,$1,$2,'running','hold',0,$3,'',$4,0,0)`, id[:], pool[:], b, ana.Principal[:])
		held := func(path string, mode format.Mode) error {
			return s.inTx(func(tx *sql.Tx) error {
				return heldForRewrite(ctx, tx, pool, nil, []byte("x"), []format.Change{{Path: []byte(path), Mode: mode}}, searched{})
			})
		}
		must(t, held(shortSecret, format.ModeDeleted))
		must(t, held("erased", format.ModeDeleted))
		// Also a call that was searched before the removal ran.
		if err := held("erased", format.ModeFile); !errors.Is(err, db.ErrUnavailable) {
			t.Error("a new version of an erased path:", err)
		}
	})
}

// longFiles gives many files with long paths below one directory.
func longFiles() map[string]string {
	files := map[string]string{}
	long := strings.Repeat("d", 2000)
	for i := range 400 {
		files[fmt.Sprint(long, i)] = "same"
	}
	return files
}

// shortTransaction stores the files and fails if the write transaction took as
// long as a search of their paths.
func shortTransaction(t *testing.T, s *Store, repo format.RowID, tip format.ID, ns needles) {
	t.Helper()
	files := longFiles()
	next := input(t, s, repo, "many", files, tip)
	var began time.Time
	var took time.Duration
	next.Check = func(*sql.Tx) error { began = time.Now(); return nil }
	fault.Hook = func(point string) {
		if point == "changeset.in_tx" {
			took = time.Since(began)
		}
	}
	defer func() { fault.Hook = nil }()
	store(t, s, next)
	fault.Hook = nil
	start := time.Now()
	m := ns.matcher()
	for path := range files {
		m.find([]byte(path))
	}
	// The search inside would take longer than the search alone.
	if search := time.Since(start); took > search*4/5 {
		t.Errorf("the transaction took %v, the search alone takes %v", took, search)
	}
}

// manyPrints are restore prints of as many lengths.
func manyPrints() (out []restorePrint) {
	for i := range 100 {
		p := printOf(fmt.Appendf(nil, "%0*d", 20+i, i), nil, [32]byte{1})
		p.Key = append([]byte{1}, make([]byte, 31)...)
		out = append(out, p)
	}
	return out
}

// Fingerprints are searched before the write transaction, those of the block
// list and, in the phase hold, those of a restore.
func TestRemovalSearchBeforeTransaction(t *testing.T) {
	ns := (&request{Prints: manyPrints()}).needles()
	eachStore(t, func(t *testing.T, s *Store) {
		var in RemovalCreateInput
		for i := range 100 {
			in.Literals = append(in.Literals, RemovalLiteral{Find: fmt.Sprintf("%0*d", 20+i, i)})
		}
		repo, id, tip := removalOf(t, s, map[string]string{"s": "1"}, in)
		shortTransaction(t, s, repo, tip, ns)
		// A text is still refused.
		bad := input(t, s, repo, "with "+in.Literals[3].Find, map[string]string{"t": "t"}, tip)
		var removed *RemovedError
		if _, err := s.StoreChangeset(ctx, bad); !errors.As(err, &removed) {
			t.Error("a message with a removed text:", err)
		}
		b, err := json.Marshal(&request{Prints: manyPrints()})
		must(t, err)
		exec(t, s, `DELETE FROM removal_prints`)
		exec(t, s, `UPDATE removals SET state='running', phase='hold', started_at=0, request=$1 WHERE removal_id=$2`, b, id[:])
		shortTransaction(t, s, repo, commit(t, s, repo, "two", map[string]string{"u": "u"}), ns)
		if _, err := s.StoreChangeset(ctx, bad); !errors.Is(err, db.ErrUnavailable) {
			t.Error("a message with a text in the phase hold:", err)
		}
	})
}

// Times in rows come from the clock of the server that wrote them. Two clocks
// can differ by 120 s, and the transaction can take 60 s: what a slow server
// writes after the last search is still seen.
func TestRemovalLateFromSlowClock(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, tip := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		other := commit(t, s, repo, "not affected", map[string]string{"o": "o"})
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		must(t, s.RemovalRewrite(ctx, id))
		gitOf := func(c format.ID) string {
			return string(one[[]byte](t, s, `SELECT git_id FROM changesets WHERE changeset_id=$1`, c[:]))
		}
		var onOld format.ID
		var before string
		done := false
		fault.Hook = func(point string) {
			if point != "removal.switch_searched" || done {
				return
			}
			done = true
			onOld = commit(t, s, repo, "on the old tip", map[string]string{"t": "1"}, tip)
			before = gitOf(onOld)
			late := commit(t, s, repo, "new text", map[string]string{"l": "x " + shortSecret}, other)
			for _, c := range []format.ID{onOld, late} {
				exec(t, s, `UPDATE changesets SET created_at=created_at-175000000 WHERE changeset_id=$1`, c[:])
			}
			exec(t, s, `UPDATE contents SET created_at=created_at-175000000`)
		}
		defer func() { fault.Hook = nil }()
		must(t, s.RemovalSwitch(ctx, id, nil))
		if gitOf(onOld) == before {
			t.Error("a child of a rewritten changeset keeps its git id")
		}
		if n := one[int](t, s, `SELECT count(*) FROM removal_targets WHERE removal_id=$1 AND kind='content'`, id[:]); n != 2 {
			t.Errorf("%d of 2 contents with the text are targets", n)
		}
	})
}

// atSwitch runs the removal up to the switch. late runs after its last round.
func atSwitch(t *testing.T, s *Store, id format.RowID, late func()) {
	t.Helper()
	must(t, s.RemovalScan(ctx, id))
	startNow(t, s, id)
	must(t, s.RemovalRewrite(ctx, id))
	done := false
	fault.Hook = func(point string) {
		if point == "removal.switch_round" && !done {
			done = true
			late()
		}
	}
	defer func() { fault.Hook = nil }()
	must(t, s.RemovalSwitch(ctx, id, nil))
}

// stillThere counts the files that hold a content which the removal takes out.
func stillThere(t *testing.T, s *Store, id format.RowID) int {
	t.Helper()
	return one[int](t, s, `SELECT count(*) FROM removal_targets t JOIN changeset_files f
		ON f.pool_id=t.pool_id AND f.content_id=t.target_id WHERE t.removal_id=$1`, id[:])
}

// A late changeset with the text in a path is rewritten, also when its content
// was in the pool long before.
func TestRemovalLatePathOldContent(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		other := commit(t, s, repo, "not affected", map[string]string{"o": "o"})
		exec(t, s, `UPDATE contents SET created_at=0`)
		atSwitch(t, s, id, func() {
			commit(t, s, repo, "late", map[string]string{"n-" + shortSecret: "o"}, other)
		})
		if n := one[int](t, s, `SELECT count(*) FROM removal_targets WHERE removal_id=$1 AND kind='name'`, id[:]); n != 1 {
			t.Errorf("%d targets of kind name", n)
		}
	})
}

// A late tag with the text in its own message is rewritten, also on a
// changeset that stays.
func TestRemovalLateTag(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		other := commit(t, s, repo, "not affected", map[string]string{"o": "o"})
		target := format.GitID(one[[]byte](t, s, `SELECT git_id FROM changesets WHERE changeset_id=$1`, other[:]))
		text := []byte("tag v1\ntagger ana <ana@example.com> 1700000000 +0000\n\n" + shortSecret + "\n")
		git := format.GitHash("tag", format.TagBytes(target, format.TargetChangeset, text))
		var tag format.ID
		atSwitch(t, s, id, func() {
			b, err := s.NewBulk(ctx, repo, nil)
			must(t, err)
			ids, _, err := b.Tags(ctx, []Tag{{Git: git, Target: target, Kind: format.TargetChangeset, Tail: text}})
			must(t, err)
			tag = ids[git]
		})
		if got := one[[]byte](t, s, `SELECT tail FROM tags WHERE tag_id=$1`, tag[:]); strings.Contains(string(got), shortSecret) {
			t.Errorf("the tag still says %q", got)
		}
	})
}

// A late version of a path that is erased in every version is erased too.
func TestRemovalLateVersionOfPath(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"env": "K=1"},
			RemovalCreateInput{Files: []RemovalFile{{Path: "env"}}})
		other := commit(t, s, repo, "not affected", map[string]string{"o": "o"})
		atSwitch(t, s, id, func() {
			commit(t, s, repo, "late", map[string]string{"env": "K=2"}, other)
		})
		if n := one[int](t, s, `SELECT count(*) FROM removal_targets WHERE removal_id=$1 AND kind='content'`, id[:]); n != 2 {
			t.Errorf("%d of 2 versions are targets", n)
		}
		if n := stillThere(t, s, id); n != 0 {
			t.Error(n, "files still have a removed content")
		}
	})
}

// The plan warns when an empty content goes: every empty file is that content.
func TestRemovalWarnsOfEmptyContent(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		_, id, _ := removalOf(t, s, map[string]string{"env": ""}, RemovalCreateInput{Files: []RemovalFile{{Path: "env"}}})
		must(t, s.RemovalScan(ctx, id))
		got, err := s.RemovalGet(ctx, ana, RemovalRef{id})
		must(t, err)
		if got.Plan == nil || !slices.ContainsFunc(got.Plan.Warnings, func(w string) bool { return strings.Contains(w, "empty") }) {
			t.Errorf("%+v", got.Plan)
		}
	})
}

// A late version of an erased path that a rewritten changeset holds at another
// path is left: that changeset gets no new form again, and the copy would keep
// the content.
func TestRemovalLateVersionAtAnotherPath(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"env": "K=1", "env.example": "K="},
			RemovalCreateInput{Files: []RemovalFile{{Path: "env"}}})
		other := commit(t, s, repo, "not affected", map[string]string{"o": "o"})
		atSwitch(t, s, id, func() {
			commit(t, s, repo, "late", map[string]string{"env": "K="}, other)
		})
		if n := one[int](t, s, `SELECT count(*) FROM removal_targets WHERE removal_id=$1 AND kind='content'`, id[:]); n != 1 {
			t.Errorf("%d targets, want the first version only", n)
		}
		if n := stillThere(t, s, id); n != 0 {
			t.Error(n, "files still have a removed content")
		}
	})
}

// After the plan, a draft that gives an erased path the bytes of another file,
// or no bytes, does not take that file or every empty file with it.
func TestRemovalDraftAtErasedPath(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, tip := removalOf(t, s, map[string]string{"env": "K=1", "LICENSE": "MIT"},
			RemovalCreateInput{Files: []RemovalFile{{Path: "env"}}})
		must(t, s.RemovalScan(ctx, id))
		commit(t, s, repo, "copy", map[string]string{"env": "MIT"}, tip)
		commit(t, s, repo, "emptied", map[string]string{"env": ""}, tip)
		startNow(t, s, id)
		must(t, s.RemovalRewrite(ctx, id))
		must(t, s.RemovalSwitch(ctx, id, nil))
		if n := one[int](t, s, `SELECT count(*) FROM removal_targets WHERE removal_id=$1 AND kind='content'`, id[:]); n != 1 {
			t.Errorf("%d targets, want the version of the plan only", n)
		}
	})
}

// A masked file that would be a content which is removed whole is erased whole:
// else the new copy has a removed object for ever.
func TestRemovalMaskEqualsErased(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		in := theText
		in.Files = []RemovalFile{{Path: "env"}}
		_, id, _ := removalOf(t, s, map[string]string{"env": "K=***REMOVED***", "s": "K=" + shortSecret}, in)
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		must(t, s.RemovalRewrite(ctx, id))
		must(t, s.RemovalSwitch(ctx, id, nil))
		if n := stillThere(t, s, id); n != 0 {
			t.Error(n, "files have a removed content")
		}
	})
}

// A text that the last round found but came too late to rewrite keeps the switch
// back. The hook makes what such a round leaves: a target and no row.
func TestRemovalLateKnownText(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		other := commit(t, s, repo, "not affected", map[string]string{"o": "o"})
		pool := poolID(t, s, repo)
		var late format.ID
		atSwitch(t, s, id, func() {
			late = commit(t, s, repo, shortSecret, map[string]string{"l": "l"}, other)
			must(t, s.inTx(func(tx *sql.Tx) error { return insertTarget(ctx, tx, id, pool, "tail", late) }))
		})
		if got := one[[]byte](t, s, `SELECT tail FROM changesets WHERE changeset_id=$1`, late[:]); strings.Contains(string(got), shortSecret) {
			t.Errorf("the message still says %q", got)
		}
	})
}

// A changeset that comes during the round of a view, after its search, is not in
// the view: the copy must not take it.
func TestRemovalViewLeavesUnsearched(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		other := commit(t, s, repo, "not affected", map[string]string{"o": "o"})
		must(t, s.RemovalScan(ctx, id))
		startNow(t, s, id)
		must(t, s.RemovalRewrite(ctx, id))
		var late format.ID
		done := false
		fault.Hook = func(point string) {
			if point == "removal.searched" && !done {
				done = true
				late = commit(t, s, repo, "late", map[string]string{"n-" + shortSecret: "y"}, other)
				move(t, s, repo, "refs/heads/late", late)
			}
		}
		defer func() { fault.Hook = nil }()
		view, err := s.RemovalRound(ctx, id)
		must(t, err)
		if !done {
			t.Fatal("the point was not reached")
		}
		git := format.GitID(one[[]byte](t, s, `SELECT git_id FROM changesets WHERE changeset_id=$1`, late[:]))
		if _, ok := view.Map(git); ok {
			t.Error("the view takes a changeset that no round searched")
		}
	})
}

// After the switch the texts of changesets and tags have their new form, so the
// repair of a copy reads them.
func TestRemovalReadsTextsAfterSwitch(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		other := commit(t, s, repo, "not affected", map[string]string{"o": "o"})
		pool := poolID(t, s, repo)
		target := format.GitID(one[[]byte](t, s, `SELECT git_id FROM changesets WHERE changeset_id=$1`, other[:]))
		text := []byte("tag v1\ntagger ana <ana@example.com> 1700000000 +0000\n\n" + shortSecret + "\n")
		git := format.GitHash("tag", format.TagBytes(target, format.TargetChangeset, text))
		var late, tag format.ID
		atSwitch(t, s, id, func() {
			late = commit(t, s, repo, shortSecret, map[string]string{"l": "l"}, other)
			b, err := s.NewBulk(ctx, repo, nil)
			must(t, err)
			ids, _, err := b.Tags(ctx, []Tag{{Git: git, Target: target, Kind: format.TargetChangeset, Tail: text}})
			must(t, err)
			tag = ids[git]
		})
		message, err := s.ReadTail(ctx, repo, pool, late)
		must(t, err)
		named, err := s.ReadTag(ctx, repo, pool, tag)
		must(t, err)
		if strings.Contains(string(message)+string(named), shortSecret) {
			t.Errorf("%q %q", message, named)
		}
	})
}

// A draft of a pool with a removal stays: the removal has it in its plan. It
// expires after the removal.
func TestRemovalKeepsDrafts(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		repo, id, _ := removalOf(t, s, map[string]string{"s": "S=" + shortSecret}, theText)
		draft := commit(t, s, repo, "draft", map[string]string{"d": "d " + shortSecret})
		must(t, s.RemovalScan(ctx, id))
		drafts := func() int {
			t.Helper()
			return one[int](t, s, `SELECT count(*) FROM drafts WHERE changeset_id=$1`, draft[:])
		}
		expire := func() {
			t.Helper()
			exec(t, s, `UPDATE drafts SET expires_at=0 WHERE changeset_id=$1`, draft[:])
			_, err := s.Expire(ctx)
			must(t, err)
		}
		expire()
		if drafts() != 1 {
			t.Fatal("the draft of a blocked removal is gone")
		}
		startNow(t, s, id)
		must(t, s.RemovalRewrite(ctx, id))
		expire()
		if drafts() != 1 {
			t.Fatal("the draft of a running removal is gone")
		}
		must(t, s.RemovalSwitch(ctx, id, nil))
		exec(t, s, `UPDATE removals SET state='done', phase='', request=NULL WHERE removal_id=$1`, id[:])
		expire()
		if drafts() != 0 {
			t.Error("the draft did not expire after the removal")
		}
	})
}

// The request holds the text itself. After the end the file of the database has
// it in no form, also not in a page that is free.
func TestRemovalLeavesNoRequestInTheFile(t *testing.T) {
	quick(t)
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d, err := db.Open(ctx, dsn)
		must(t, err)
		defer d.Close()
		if d.Postgres() {
			t.Skip("PostgreSQL has no VACUUM of ours")
		}
		s := New(d, t.TempDir())
		exec(t, s, `INSERT INTO principals (principal_id, kind, name, display, created_at) VALUES ($1,'person','ana','',0)`, ana.Principal[:])
		repo := appRepo(t, s)
		serverAdminAccount(t, s, ana)
		text := strings.Repeat("a long key ", 1000)
		move(t, s, repo, "refs/heads/main", commit(t, s, repo, "used "+text, map[string]string{"a": "a"}))
		removed(t, s, repo, text)
		for _, file := range []string{dsn, dsn + "-wal"} {
			b, err := os.ReadFile(file)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			for _, form := range []string{text, base64.StdEncoding.EncodeToString([]byte(text))} {
				if bytes.Contains(b, []byte(form[:300])) {
					t.Error(filepath.Base(file), "still holds the text")
				}
			}
		}
	})
}

// A scan that runs again takes back the steps of the one before: a repository
// that was clean then may not be now, and the old step would open it.
func TestRemovalScanAgainDropsSteps(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		f := newForks(t, s)
		serverAdminAccount(t, s, ana)
		secret := commit(t, s, f.app, "secret", map[string]string{"s": shortSecret}, f.tagged)
		move(t, s, f.app, main_, secret)
		made, err := s.RemovalCreate(ctx, ana, RemovalCreateInput{Repo: "ana/app", Literals: theText.Literals})
		must(t, err)
		id := made.RemovalID
		must(t, s.RemovalScan(ctx, id))
		steps := func() int {
			return one[int](t, s, `SELECT count(*) FROM jobs WHERE job_key LIKE $1 AND repo_id=$2`, stepJobs(id), f.copy[:])
		}
		if steps() != 1 {
			t.Fatal("no step for the clean fork")
		}
		// As after the purge of an earlier removal, and meanwhile the fork got the
		// secret.
		exec(t, s, `UPDATE removals SET phase='scan', plan_id=NULL, position=NULL WHERE removal_id=$1`, id[:])
		exec(t, s, `UPDATE refs SET changeset_id=$1 WHERE repo_id=$2`, secret[:], f.copy[:])
		must(t, s.RemovalScan(ctx, id))
		if n := steps(); n != 0 {
			t.Error(n, "steps would open the fork")
		}
	})
}
