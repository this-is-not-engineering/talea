package store

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

func TestRefListAndLog(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, pool := newRepo(t, s, "r")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		b := commit(t, s, repo, "b", map[string]string{"f": "2"}, a)
		c := commit(t, s, repo, "c", map[string]string{"g": "3"}, a)
		both := commit(t, s, repo, "both", map[string]string{"f": "2", "g": "3"}, c, b)
		tag := format.ID{9}
		exec(t, s, `INSERT INTO tags (pool_id, tag_id, git_id, changeset_id, tail, created_at) VALUES ($1,$2,$3,$4,$5,0)`,
			pool[:], tag[:], tag[:20], a[:], []byte("tag v1\n"))
		zero := format.ID{}
		first := callOf(repo, to(main_, zero, b), to("refs/heads/c", zero, c), to("refs/heads/merge", zero, both), to("refs/tags/v1", zero, tag))
		first.JustStored = []format.ID{tag}
		moveAll(t, s, first)

		names := func(in RefListInput) (out []string) {
			t.Helper()
			in.Repo = "ana/r"
			list, err := s.RefList(ctx, ana, in)
			must(t, err)
			for _, r := range list.Refs {
				out = append(out, r.Ref)
			}
			return out
		}
		list, err := s.RefList(ctx, ana, RefListInput{Repo: "ana/r"})
		must(t, err)
		v1 := list.Refs[3]
		if len(list.Refs) != 4 || list.EventNo != 4 || list.DefaultBranch != main_ || list.Mode != "normal" || list.Cursor != "" ||
			v1.ChangesetID != a || *v1.TagID != tag || v1.GitID != format.GitID(tag[:20]) || v1.By != "ana" || v1.MovedAt == 0 || list.Refs[0].TagID != nil {
			t.Errorf("ref_list: %+v", list)
		}
		if got := names(RefListInput{Prefix: "refs/heads/m"}); !slices.Equal(got, []string{main_, "refs/heads/merge"}) {
			t.Errorf("prefix: %v", got)
		}
		// Over any parent: b is in the history of both, c is not in that of main.
		for rev, want := range map[string][]string{
			b.String(): {main_, "refs/heads/merge"},
			c.String(): {"refs/heads/c", "refs/heads/merge"},
			"main":     {main_, "refs/heads/merge"},
			a.String(): {"refs/heads/c", main_, "refs/heads/merge", "refs/tags/v1"},
		} {
			if got := names(RefListInput{Contains: rev}); !slices.Equal(got, want) {
				t.Errorf("contains %s: %v", rev, got)
			}
		}
		page, err := s.RefList(ctx, ana, RefListInput{Repo: "ana/r", Contains: a.String(), Prefix: "refs/heads/", Limit: 2})
		must(t, err)
		if len(page.Refs) != 2 || page.Cursor == "" {
			t.Fatalf("first page: %+v", page)
		}
		if got := names(RefListInput{Contains: a.String(), Prefix: "refs/heads/", Limit: 2, Cursor: page.Cursor}); !slices.Equal(got, []string{"refs/heads/merge"}) {
			t.Errorf("second page: %v", got)
		}

		moveAll(t, s, callOf(repo, forced(to(main_, b, c))))
		moves, next, err := s.RefLog(ctx, ana, RefLogInput{Repo: "ana/r", Ref: main_})
		must(t, err)
		if len(moves) != 2 || next != "" {
			t.Fatalf("ref_log: %+v", moves)
		}
		if m := moves[0]; m.MoveNo != 5 || m.Old.ChangesetID != b || m.New.ChangesetID != c || m.New.GitID == nil || !m.Forced ||
			m.Via != "ref_set" || m.By != "ana" || m.ActingFor != "test run" || m.LaunchedBy != "" || m.At == 0 || moves[1].Old != nil || moves[1].Forced {
			t.Errorf("ref_log: %+v", m)
		}
		var all []int64
		for cursor := ""; ; {
			moves, next, err := s.RefLog(ctx, ana, RefLogInput{Repo: "ana/r", Limit: 2, Cursor: cursor})
			must(t, err)
			for _, m := range moves {
				all = append(all, m.MoveNo)
				if m.Ref == "refs/tags/v1" && (*m.New.TagID != tag || *m.New.GitID != format.GitID(tag[:20]) || m.New.ChangesetID != a) {
					t.Errorf("tag: %+v", m.New)
				}
			}
			if cursor = next; cursor == "" {
				break
			}
		}
		if !slices.Equal(all, []int64{5, 4, 3, 2, 1}) {
			t.Errorf("all moves: %v", all)
		}

		bob := person(t, s, 3, "bob", repo)
		if _, err := s.RefList(ctx, bob, RefListInput{Repo: "ana/r"}); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("ref_list without read: %v", err)
		}
		if _, err := s.RefList(ctx, bob, RefListInput{Repo: "ana/r", Contains: "main"}); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("ref_list with contains without read: %v", err)
		}
		if _, _, err := s.RefLog(ctx, bob, RefLogInput{Repo: "ana/r"}); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("ref_log without read: %v", err)
		}
		for _, in := range []RefListInput{{Limit: 1001}, {Cursor: "!"}, {Prefix: "a\x00"}} {
			in.Repo = "ana/r"
			if _, err := s.RefList(ctx, ana, in); !errors.Is(err, format.ErrInvalid) {
				t.Errorf("%+v: %v", in, err)
			}
		}
		if _, _, err := s.RefLog(ctx, ana, RefLogInput{Repo: "ana/r", Cursor: nextPage("x")}); !errors.Is(err, format.ErrInvalid) {
			t.Errorf("a bad cursor: %v", err)
		}
		if _, err := s.RefList(ctx, ana, RefListInput{Repo: "ana/r", Contains: strings.Repeat("0", 64)}); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("an unknown revision: %v", err)
		}
		noFaults(t, s)
	})
}

func TestRuleSetAndList(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		owner(t, s)
		repo, _ := newRepo(t, s, "r")
		bob := person(t, s, 3, "bob", repo, "land")
		a := commit(t, s, repo, "a", map[string]string{"f": "1"})
		b := commit(t, s, repo, "b", map[string]string{"f": "2"})
		moveAll(t, s, callOf(repo, to(main_, format.ID{}, a), to("refs/tags/v1", format.ID{}, a), to("refs/heads/release/1", format.ID{}, a)))
		set := func(rule BranchRule, remove bool) (RuleSetOutput, error) {
			return s.RuleSet(ctx, ana, RuleSetInput{Repo: "ana/r", BranchRule: rule, Remove: remove})
		}
		events := func() int { return one[int](t, s, `SELECT count(*) FROM events WHERE kind='rule'`) }
		ci, root := "ci", ""

		out, err := set(BranchRule{Ref: "refs/heads/*", Protect: true}, false)
		must(t, err)
		if !slices.Equal(out.Branches, []string{main_, "refs/heads/release/1"}) {
			t.Errorf("protects: %v", out.Branches)
		}
		refused(t, s, callOf(repo, forced(to(main_, a, b))), access.ErrConflict)
		for _, rule := range []BranchRule{
			{Ref: "refs/heads/*", Protect: true}, // so already: no second event
			{Ref: main_, Check: "test"}, {Ref: main_, Check: "test", OnResult: true}, {Ref: main_, Check: "test", OnResult: true},
			{Ref: main_, Path: &ci, Principal: "Bob"}, {Ref: "refs/*", Path: &root, Principal: "ana"},
		} {
			_, err := set(rule, false)
			must(t, err)
		}
		if n := events(); n != 5 {
			t.Errorf("%d events", n)
		}
		if n := one[int](t, s, `SELECT count(*) FROM access_changes WHERE operation='rule_set'`); n != 5 {
			t.Errorf("%d rows of access_changes", n)
		}
		got := one[string](t, s, `SELECT data FROM events WHERE kind='rule' AND event_no=(SELECT max(event_no) FROM events WHERE kind='rule' AND data LIKE '%changed%')`)
		if got != `{"change":"changed","what":"ref_rule"}` {
			t.Errorf("event: %s", got)
		}
		rules, err := s.RuleList(ctx, bob, "ana/r")
		must(t, err)
		if len(rules) != 4 || rules[0].Ref != "refs/heads/*" || !rules[0].Protect || rules[1].Check != "test" || !rules[1].OnResult ||
			rules[2].Ref != "refs/*" || *rules[2].Path != "" || rules[2].Principal != "ana" || *rules[3].Path != "ci" || rules[3].Principal != "bob" {
			t.Errorf("rule_list: %+v", rules)
		}
		for _, rule := range rules {
			_, err := set(rule, true)
			must(t, err)
		}
		if _, err := set(BranchRule{Ref: main_, Protect: true}, true); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("removing what is not there: %v", err)
		}
		if rules, err = s.RuleList(ctx, ana, "ana/r"); err != nil || len(rules) != 0 {
			t.Errorf("after removal: %+v %v", rules, err)
		}
		moveAll(t, s, callOf(repo, forced(to(main_, a, b))))

		bad := ".git"
		dotted := "a/"
		for _, rule := range []BranchRule{
			{Ref: main_}, {Ref: main_, Protect: true, Check: "x"}, {Ref: "main", Protect: true}, {Ref: "refs/notes/*", Protect: true},
			{Ref: "refs/heads/a*b", Protect: true}, {Ref: "refs/heads//*", Protect: true}, {Ref: main_, Check: "Bad Name"},
			{Ref: main_, Check: strings.Repeat("a", 101)}, {Ref: main_, Protect: true, OnResult: true},
			{Ref: main_, Path: &ci}, {Ref: main_, Principal: "bob"}, {Ref: main_, Path: &bad, Principal: "bob"},
			{Ref: main_, Path: &dotted, Principal: "bob"},
		} {
			if _, err := set(rule, false); !errors.Is(err, format.ErrInvalid) {
				t.Errorf("%+v: %v", rule, err)
			}
		}
		if _, err := set(BranchRule{Ref: main_, Path: &ci, Principal: "nobody"}, false); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("an unknown account: %v", err)
		}
		exec(t, s, `INSERT INTO principals (principal_id, kind, name, display, owner_id, created_at) VALUES ($1,'agent','ana.bot','',$2,0)`,
			[]byte{5, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, ana.Principal[:])
		if _, err := set(BranchRule{Ref: main_, Path: &ci, Principal: "ana.bot"}, false); !errors.Is(err, format.ErrInvalid) {
			t.Errorf("an agent in a path rule: %v", err)
		}
		in := RuleSetInput{Repo: "ana/r", BranchRule: BranchRule{Ref: main_, Protect: true}}
		if _, err := s.RuleSet(ctx, bob, in); !errors.Is(err, access.ErrDenied) {
			t.Errorf("without repo_admin: %v", err)
		}
		run := *ana
		run.Launcher = format.RowID{8}
		if _, err := s.RuleSet(ctx, &run, in); !errors.Is(err, access.ErrDenied) {
			t.Errorf("a run under a shared identity: %v", err)
		}
		nobody := person(t, s, 4, "cy", repo)
		if _, err := s.RuleSet(ctx, nobody, in); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("without read: %v", err)
		}
		if _, err := s.RuleList(ctx, nobody, "ana/r"); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("rule_list without read: %v", err)
		}
		noFaults(t, s)
	})
}
