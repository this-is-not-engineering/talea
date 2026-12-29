package access

import (
	"database/sql"
	"math/rand/v2"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

func (w *world) pathRule(pattern, path, holder string) {
	w.t.Helper()
	w.exec(`INSERT INTO path_rules (repo_id, pattern, path, principal_id, created_by, created_at)
		SELECT $1, $2, $3, principal_id, principal_id, 1 FROM principals WHERE name = $4
		ON CONFLICT DO NOTHING`, w.shop.ID[:], pattern, []byte(path), holder)
}

func (w *world) refRule(pattern, check string) {
	w.t.Helper()
	w.exec(`INSERT INTO ref_rules (repo_id, pattern, check_name, on_result, created_by, created_at)
		VALUES ($1, $2, $3, 0, $4, 1) ON CONFLICT DO NOTHING`, w.shop.ID[:], pattern, check, w.shop.Owner[:])
}

func (w *world) protected(ref string) bool {
	w.t.Helper()
	return get(w.env, func(tx *sql.Tx) (bool, error) { return Protected(ctx, tx, w.shop.ID, ref) })
}

// allows asks for a move of main that changes one path.
func (w *world) allows(c *Caller, ref string, created bool, paths ...string) *Refusal {
	w.t.Helper()
	var changed [][]byte
	for _, p := range paths {
		changed = append(changed, []byte(p))
	}
	r, err := w.paths(c, w.shop, ref, created, Step{Changeset: format.ID{1}, Paths: changed})
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

// The path rules of "Which path rule counts".
func TestPathRules(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		e.account("group", "acme.core")
		e.account("group", "acme.docs-team")
		e.account("person", "cat")
		e.account("person", "dan")
		e.member("acme.core", "cat")
		e.member("acme.docs-team", "dan")
		cat, dan := e.caller(e.login("cat")), e.caller(e.login("dan"))

		const main = "refs/heads/main"
		if w.protected(main) {
			t.Error("protected without a row")
		}
		w.pathRule(main, "", "acme.core")
		w.pathRule(main, "docs", "acme.docs-team")
		if !w.protected(main) || w.protected("refs/heads/other") {
			t.Error("a path rule protects the refs that it matches")
		}

		check := func(what string, got *Refusal, groups ...string) {
			t.Helper()
			switch {
			case got == nil && groups == nil:
			case got == nil || !slices.Equal(got.Groups, groups):
				t.Errorf("%s: %+v, want groups %v", what, got, groups)
			}
		}
		check("docs team in docs", w.allows(dan, main, false, "docs/a"))
		check("docs team outside", w.allows(dan, main, false, "docs/a", "src/x"), "acme.core")
		check("core outside docs", w.allows(cat, main, false, "src/x", "docsx"))
		check("core in docs", w.allows(cat, main, false, "docs/a"), "acme.docs-team")
		check("folded", w.allows(cat, main, false, "DOCS/a"), "acme.docs-team")
		check("no rule on the ref", w.allows(cat, "refs/heads/other", false, "docs/a"))
		check("no path changes: who may land", w.allows(dan, main, false), "acme.core")
		check("the ref is created", w.allows(dan, main, true, "docs/a"), "acme.core")
		check("core creates", w.allows(cat, main, true, "src/x"))
		if r := w.allows(dan, main, false, "docs/a", "src/x"); r == nil || string(r.Path) != "src/x" || r.Changeset != (format.ID{1}) {
			t.Errorf("the first refused path: %+v", r)
		}

		w.pathRule(main, "docs", "acme.core")
		check("core in docs, added", w.allows(cat, main, false, "docs/a", "src/x"))
		check("docs team, the same", w.allows(dan, main, false, "docs/a"))

		// Every pattern must agree: a wider rule never opens what main closed.
		w.pathRule("refs/heads/*", "", "acme.docs-team")
		check("another pattern", w.allows(cat, main, false, "src/x"), "acme.docs-team")
		check("it does not open main", w.allows(dan, main, false, "src/x"), "acme.core")

		// A scope of the token refuses without groups. For an agent the owner counts.
		w.exec(`DELETE FROM path_rules WHERE pattern = $1`, "refs/heads/*")
		w.pathRule("refs/heads/agent/*", "", "ana")
		check("the run of Ana in docs", w.allows(w.run, "refs/heads/agent/1", false, "docs/a"))
		if r := w.allows(w.run, "refs/heads/agent/1", false, "src/x"); r == nil || len(r.Groups) != 0 || string(r.Path) != "src/x" {
			t.Errorf("the paths of the token: %+v", r)
		}
	})
}

func TestFoldPath(t *testing.T) {
	for _, same := range [][2]string{{"SRC/x", "src/x"}, {"é/x", "É/x"}, {"Straße", "STRASSE"}} {
		if a, b := FoldPath([]byte(same[0])), FoldPath([]byte(same[1])); string(a) != string(b) {
			t.Errorf("%q and %q: %q, %q", same[0], same[1], a, b)
		}
	}
	// A name that is not UTF-8 stays, and does not stop the folding of the others.
	if got := string(FoldPath([]byte("SRC/\xffA"))); got != "src/\xffA" {
		t.Errorf("%q", got)
	}
}

// Test 12: a new row of ref_rules, or one of path_rules with a new pattern,
// never turns a refusal into an acceptance.
func TestRulesOnlyNarrow(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		refs := []string{"refs/heads/main", "refs/heads/release/1", "refs/heads/agent/1"}
		patterns := []string{"refs/heads/*", "refs/heads/main", "refs/heads/release/*", "refs/heads/r*", "refs/heads/agent/*", "refs/*", "*"}
		paths := []string{"", "docs", "docs/a", "src", "SRC/x"}
		holders := []string{"ana", "bob", "acme", "acme.bot"}
		changed := [][]string{nil, {"docs/a"}, {"src/x"}, {"docs/a", "src/x"}}
		r := rand.New(rand.NewPCG(1, 2))
		pick := func(s []string) string { return s[r.IntN(len(s))] }
		callers := []*Caller{w.ana, w.bob, w.run}
		refusedCount := 0
		for round := range 10 {
			w.exec(`DELETE FROM path_rules`)
			w.exec(`DELETE FROM ref_rules`)
			unused := slices.Clone(patterns)
			r.Shuffle(len(unused), func(i, j int) { unused[i], unused[j] = unused[j], unused[i] })
			for len(unused) > 0 {
				ref, c, p, created := pick(refs), callers[r.IntN(3)], changed[r.IntN(4)], r.IntN(4) == 0
				before := w.protected(ref) && w.allows(c, ref, created, p...) != nil
				pattern := unused[0]
				unused = unused[1:]
				if r.IntN(3) == 0 {
					w.refRule(pattern, "")
				} else {
					for range 1 + r.IntN(2) {
						w.pathRule(pattern, pick(paths), pick(holders))
					}
				}
				if before {
					refusedCount++
					if !w.protected(ref) || w.allows(c, ref, created, p...) == nil {
						t.Fatalf("round %d: a row for %s opened %s", round, pattern, ref)
					}
				}
			}
		}
		if refusedCount == 0 {
			t.Error("no case was refused; the test proves nothing")
		}
	})
}

// Test 19, without the server.
func TestLimits(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		budgets := func(c *Caller, name, addr string) []Budget {
			return get(e, func(tx *sql.Tx) ([]Budget, error) { return Budgets(ctx, tx, c, name, netip.MustParseAddr(addr)) })
		}
		agent := func(name string) *Caller {
			return e.caller(e.create(w.ana, TokenCreateInput{For: name, Scope: []ScopeItem{item("*", "read")}}).Token)
		}
		const calls = "calls_per_minute"
		person := budgets(w.bob, calls, "192.0.2.1")
		a1, a2, a3 := budgets(agent("ana.a1"), calls, "192.0.2.1"), budgets(agent("ana.a2"), calls, "192.0.2.1"), budgets(agent("ana.a3"), calls, "192.0.2.1")
		anonymous := budgets(nil, calls, "2001:db8::1")
		if anonymous[0] != budgets(&Caller{Anonymous: true}, calls, "2001:db8::ffff")[0] || anonymous[0].Max != 60 {
			t.Errorf("one IPv6 /64 is one address: %+v", anonymous)
		}
		run := budgets(e.caller(w.botRun(w.bob).Token), calls, "192.0.2.1")
		if len(run) != 2 || run[1].Key != person[0].Key {
			t.Errorf("a run counts for the service and its starter: %+v", run)
		}
		if len(a1) != 2 || a1[0].Max != 300 || a1[1].Max != 600 || len(person) != 1 || person[0].Max != 600 {
			t.Fatalf("budgets: %+v %+v", a1, person)
		}

		synctest.Test(t, func(t *testing.T) {
			l := NewLimiter()
			take := func(b []Budget, times int) (ok int) {
				for range times {
					if _, took := l.Take(calls, b, 1); took {
						ok++
					}
				}
				return
			}
			if n := take(person, 600); n != 600 {
				t.Errorf("%d of 600", n)
			}
			if wait, ok := l.Take(calls, person, 1); ok || wait != 100*time.Millisecond {
				t.Errorf("call 601: %v, %v", wait, ok)
			}
			time.Sleep(100 * time.Millisecond)
			if n := take(person, 2); n != 1 {
				t.Errorf("after the wait: %d", n)
			}
			// Two agents together cannot pass the owner's limit.
			if n := take(a1, 301) + take(a2, 301); n != 600 {
				t.Errorf("two agents: %d", n)
			}
			if n := take(a3, 1); n != 0 {
				t.Error("a third agent passed the limit of the owner")
			}
			// Calls with bad tokens count for the address, not for good tokens from it.
			bad := []Budget{{"addr:192.0.2.9", 60}}
			if n := take(bad, 100); n != 60 {
				t.Errorf("bad tokens: %d", n)
			}
			if n := take(run[:1], 1); n != 1 {
				t.Error("a good token was stopped")
			}

			if _, ok := l.Take("upload_bytes_per_day", []Budget{{"x", 0}}, 1); ok {
				t.Error("an upload without a token")
			}
			if wait, ok := l.Take("upload_bytes_per_day", []Budget{{"y", 10}}, 11); ok || wait != 24*time.Hour {
				t.Errorf("more than a day allows: %v", wait)
			}

			at := []Budget{{"a", 2}, {"b", 1}}
			release, ok := l.Hold("calls_at_once", at)
			if !ok {
				t.Fatal("not held")
			}
			if _, ok := l.Hold("calls_at_once", at); ok {
				t.Error("held above the limit of b")
			}
			// The refused one counted nothing for a.
			if _, ok := l.Hold("calls_at_once", at[:1]); !ok {
				t.Error("a was counted")
			}
			release()
			release()
			if _, ok := l.Hold("calls_at_once", at[1:]); !ok {
				t.Error("not released")
			}

			for i := range maxEntries + 1 {
				l.Take(calls, []Budget{{"k" + time.Duration(i).String(), 1}}, 1)
			}
			if len(l.entries) != maxEntries || l.used.Len() != maxEntries {
				t.Errorf("%d entries", len(l.entries))
			}
		})

		// limit_set overrides the number of one account.
		limit := func(name, who string) int64 {
			a := get(e, func(tx *sql.Tx) (*account, error) { return accountByName(ctx, tx, who) })
			return get(e, func(tx *sql.Tx) (int64, error) { return Limit(ctx, tx, a.id, name) })
		}
		set := func(c *Caller, in LimitSetInput) error {
			return e.do(func(tx *sql.Tx) error { return LimitSet(ctx, tx, c, in) })
		}
		seven := int64(7)
		if err := set(e.root, LimitSetInput{"bob", "open_drafts", &seven}); err != nil {
			t.Fatal(err)
		}
		if limit("open_drafts", "bob") != 7 || limit("open_drafts", "ana") != 2000 || limit("open_drafts", "ana.a1") != 500 ||
			limit("owned_repos", "ana") != 100 || limit("owned_repos", "acme") != NoLimit {
			t.Error("wrong numbers")
		}
		if err := set(e.root, LimitSetInput{Principal: "bob", Name: "open_drafts"}); err != nil || limit("open_drafts", "bob") != 2000 {
			t.Error("the row is not removed", err)
		}
		minus := int64(-1)
		e.refused("a negative limit", format.ErrInvalid, func(tx *sql.Tx) error {
			return LimitSet(ctx, tx, e.root, LimitSetInput{"bob", "open_drafts", &minus})
		})
		e.refused("no such limit", format.ErrInvalid, func(tx *sql.Tx) error {
			return LimitSet(ctx, tx, e.root, LimitSetInput{"bob", "open_doors", &seven})
		})
		e.refused("by oneself", ErrDenied, func(tx *sql.Tx) error {
			return LimitSet(ctx, tx, w.bob, LimitSetInput{"bob", "open_drafts", &seven})
		})
	})
}
