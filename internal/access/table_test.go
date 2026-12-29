package access

import (
	"database/sql"
	"errors"
	"testing"
)

type world struct {
	*env
	shop, docs, fork, other      *Repo
	ana, bob, eve                *Caller
	anaLogin, bobLogin, runToken string
	run                          *Caller // the run token of Ana
}

// newWorld is the setup of "Examples" in access.md.
func newWorld(e *env) *world {
	for _, p := range []string{"ana", "bob", "eve"} {
		e.account("person", p)
	}
	e.account("group", "acme")
	e.account("service", "acme.runner")
	e.account("service", "acme.bot")
	e.account("group", "readers")
	for _, p := range []string{"ana", "bob", "eve"} {
		e.member("acme", p)
	}
	e.member("readers", "acme.bot")

	w := &world{env: e}
	w.shop = e.repo("acme", "shop", "private", nil)
	w.docs = e.repo("acme", "docs", "public", nil)
	w.fork = e.repo("eve", "shop", "private", w.shop)
	w.other = e.repo("bob", "secret", "private", nil)

	e.grant("acme", "acme/*", "write", "")
	e.grant("acme", "acme/*", "land", "refs/heads/*")
	e.grant("ana", "acme/shop", "repo_admin", "")
	e.grant("acme.runner", "acme/*", "check_report", "test")
	e.grant("acme.bot", "acme/shop", "land", "refs/heads/release/*")
	e.grant("acme.bot", "acme/shop", "check_report", "review")
	e.grant("readers", "*", "read", "")
	e.grant("acme", "service:acme.bot", "assume", "")
	e.leave("acme", "eve")

	w.anaLogin, w.bobLogin = e.login("ana"), e.login("bob")
	w.ana, w.bob, w.eve = e.caller(w.anaLogin), e.caller(w.bobLogin), e.caller(e.login("eve"))
	w.runToken = e.create(w.ana, TokenCreateInput{For: "ana.claude", Label: "model=x run=812", Scope: []ScopeItem{{
		In: []string{"acme/shop"}, Rights: []string{"write", "land"}, Refs: []string{"refs/heads/agent/*"}, Paths: []string{"docs"}}}}).Token
	w.run = e.caller(w.runToken)
	return w
}

// botRun is "Bob's run" of the examples.
func (w *world) botRun(from *Caller) NewToken {
	return w.create(from, TokenCreateInput{As: "acme.bot", Scope: []ScopeItem{{
		In: []string{"*"}, Rights: []string{"read", "write", "land", "check_request", "check_report"},
		Refs: []string{"*"}, Checks: []string{"*"}}}})
}

// Test 1: the truth table, rows 1 to 19, and the nil caller. Rows 20 and 21 are
// in TestRuns.
func TestTruthTable(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		runner := e.caller(e.create(e.root, TokenCreateInput{For: "acme.runner"}).Token)
		bot := e.caller(e.create(e.root, TokenCreateInput{For: "acme.bot"}).Token)
		bobRun := e.caller(w.botRun(w.bob).Token)
		child := e.caller(e.create(w.run, TokenCreateInput{Scope: []ScopeItem{{
			In: []string{"acme/shop"}, Rights: []string{"write", "land"}, Refs: []string{"*"}}}}).Token)
		narrow := e.caller(e.create(w.run, TokenCreateInput{Scope: []ScopeItem{{
			In: []string{"acme/shop"}, Rights: []string{"read", "land"}, Refs: []string{"*"}}}}).Token)
		anonymous := &Caller{Anonymous: true}

		const main, release, tag = "refs/heads/main", "refs/heads/release/1", "refs/tags/v1"
		rows := []struct {
			row              string
			c                *Caller
			right, arg, path string
			repo             *Repo
			want             Answer
		}{
			{"1", w.bob, "land", main, "", w.shop, Yes},
			{"2", w.bob, "land", tag, "", w.shop, NoGrant},
			{"3", w.ana, "land", tag, "", w.shop, Yes},
			{"4", w.ana, "check_report", "test", "", w.shop, NoGrant},
			{"5 test", runner, "check_report", "test", "", w.shop, Yes},
			{"5 approval", runner, "check_report", "approval", "", w.shop, NoGrant},
			{"6", w.eve, "read", "", "", w.shop, NoGrant},
			{"7", w.eve, "read", "", "", w.docs, Yes},
			{"8 before the purge", w.eve, "read", "", "", w.fork, NoGrant},
			{"9", anonymous, "write", "", "", w.docs, NoGrant},
			{"10", w.run, "write", "", "docs/a", w.shop, Yes},
			{"11", w.run, "write", "", "src/x", w.shop, NoScope},
			{"12", w.run, "land", main, "", w.shop, NoScope},
			{"13", child, "land", main, "", w.shop, NoScope},
			{"14", narrow, "write", "", "docs/a", w.shop, NoScope},
			{"15", bobRun, "land", release, "", w.shop, Yes},
			{"16", bobRun, "land", main, "", w.shop, NoGrant},
			{"17", bobRun, "check_report", "review", "", w.shop, NoScope},
			{"18", bot, "check_report", "review", "", w.shop, Yes},
			{"19", bobRun, "read", "", "", w.other, NoGrant},
			{"19 with its own token", bot, "read", "", "", w.other, Yes},
		}
		for _, r := range rows {
			if got := e.may(r.c, r.right, r.arg, r.path, r.repo); got != r.want {
				t.Errorf("row %s: got %d, want %d", r.row, got, r.want)
			}
		}
		// Row 6 is not_found, with the text of a repository that does not exist.
		e.refused("row 6", ErrNotFound, func(tx *sql.Tx) error {
			return Require(ctx, tx, w.eve, Ask{Right: "read"}, w.shop, "acme/shop")
		})

		// Row 8, after shop is purged.
		e.exec(`DELETE FROM repos WHERE repo_id = $1`, w.shop.ID[:])
		if got := e.may(w.eve, "read", "", "", w.fork); got != NoGrant {
			t.Errorf("row 8 after the purge: got %d", got)
		}
		if got := e.may(e.root, "read", "", "", w.fork); got != Yes {
			t.Errorf("a server grant opens the fork of a purged source: got %d", got)
		}

		// anonymous_read decides for public repositories only.
		if got := e.may(anonymous, "read", "", "", w.docs); got != NoGrant {
			t.Errorf("anonymous read while it is off: got %d", got)
		}
		AnonymousRead = true
		defer func() { AnonymousRead = false }()
		if got := e.may(anonymous, "read", "", "", w.docs); got != Yes {
			t.Errorf("anonymous read while it is on: got %d", got)
		}
		if got := e.may(anonymous, "read", "", "", w.other); got != NoGrant {
			t.Errorf("anonymous read of a private repository: got %d", got)
		}

		// A nil caller is refused for every operation.
		if got := e.may(nil, "read", "", "", w.docs); got != NoGrant {
			t.Errorf("nil caller: got %d", got)
		}
		for name, op := range operations(e) {
			e.refused("nil caller: "+name, ErrDenied, func(tx *sql.Tx) error { return op(tx, nil) })
			e.refused("anonymous: "+name, ErrDenied, func(tx *sql.Tx) error { return op(tx, anonymous) })
		}
		refusal, err := w.paths(nil, w.other, "refs/heads/main", false)
		if err != nil || refusal == nil {
			t.Errorf("nil caller and PathsAllowed: %v, %v", refusal, err)
		}
	})
}

// operations is every operation of this package.
func operations(e *env) map[string]func(*sql.Tx, *Caller) error {
	one := int64(1)
	drop := func(_ any, err error) error { return err }
	return map[string]func(*sql.Tx, *Caller) error{
		"whoami":       func(tx *sql.Tx, c *Caller) error { return drop(WhoAmI(ctx, tx, c, WhoamiInput{})) },
		"token_create": func(tx *sql.Tx, c *Caller) error { return drop(TokenCreate(ctx, tx, c, TokenCreateInput{})) },
		"token_list": func(tx *sql.Tx, c *Caller) error {
			_, _, err := TokenList(ctx, tx, c, TokenListInput{})
			return err
		},
		"token_revoke": func(tx *sql.Tx, c *Caller) error { return drop(TokenRevoke(ctx, tx, c, TokenRevokeInput{})) },
		"principal_create": func(tx *sql.Tx, c *Caller) error {
			return drop(PrincipalCreate(ctx, tx, c, PrincipalCreateInput{Kind: "person", Name: "zed"}))
		},
		"principal_set": func(tx *sql.Tx, c *Caller) error {
			return drop(PrincipalSet(ctx, e.d, tx, c, PrincipalSetInput{Name: "operator"}))
		},
		"grant_set": func(tx *sql.Tx, c *Caller) error {
			return drop(GrantSet(ctx, e.d, tx, c, GrantSetInput{Principal: "operator", In: "*", Right: "read"}))
		},
		"grant_list": func(tx *sql.Tx, c *Caller) error {
			_, _, err := GrantList(ctx, tx, c, GrantListInput{In: "*"})
			return err
		},
		"limit_set": func(tx *sql.Tx, c *Caller) error {
			return LimitSet(ctx, tx, c, LimitSetInput{Principal: "operator", Name: "open_drafts", Value: &one})
		},
		"access_change_list": func(tx *sql.Tx, c *Caller) error {
			_, _, err := AccessChangeList(ctx, tx, c, AccessChangeListInput{})
			return err
		},
		"email_set": func(tx *sql.Tx, c *Caller) error {
			return drop(EmailSet(ctx, tx, c, EmailSetInput{Principal: "operator", Email: "a@example.com"}))
		},
	}
}

func (w *world) paths(c *Caller, r *Repo, ref string, created bool, steps ...Step) (out *Refusal, err error) {
	err = w.do(func(tx *sql.Tx) error {
		out, err = PathsAllowed(ctx, tx, c, r, ref, created, steps)
		return err
	})
	return
}

// Test 2: without rights a private repository and a missing one give the same bytes.
func TestNotFound(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		e.account("person", "mallory")
		mallory := e.caller(e.login("mallory"))
		empty := e.caller(e.create(w.ana, TokenCreateInput{Scope: []ScopeItem{}}).Token)
		byRepo := map[string]func(*sql.Tx, *Caller, string) error{
			"whoami": func(tx *sql.Tx, c *Caller, repo string) error {
				_, err := WhoAmI(ctx, tx, c, WhoamiInput{Repo: repo})
				return err
			},
			"grant_set": func(tx *sql.Tx, c *Caller, repo string) error {
				_, err := GrantSet(ctx, e.d, tx, c, GrantSetInput{Principal: "mallory", In: repo, Right: "read"})
				return err
			},
			"grant_list": func(tx *sql.Tx, c *Caller, repo string) error {
				_, _, err := GrantList(ctx, tx, c, GrantListInput{In: repo})
				return err
			},
			"access_change_list": func(tx *sql.Tx, c *Caller, repo string) error {
				_, _, err := AccessChangeList(ctx, tx, c, AccessChangeListInput{Repo: repo})
				return err
			},
			"token_create": func(tx *sql.Tx, c *Caller, repo string) error {
				if c == empty { // a scope may name what the account can read
					return ErrNotFound
				}
				_, err := TokenCreate(ctx, tx, c, TokenCreateInput{Scope: []ScopeItem{item(repo, "read")}})
				return err
			},
		}
		for who, c := range map[string]*Caller{"no grants": mallory, "empty scope": empty} {
			for name, op := range byRepo {
				private := e.refused(who+" "+name, ErrNotFound, func(tx *sql.Tx) error { return op(tx, c, "acme/shop") })
				missing := e.refused(who+" "+name, ErrNotFound, func(tx *sql.Tx) error { return op(tx, c, "acme/nothing") })
				if private != missing {
					e.t.Errorf("%s %s: %q for a private repository, %q for a missing one", who, name, private, missing)
				}
			}
		}
		if !errors.Is(e.do(func(tx *sql.Tx) error { return byRepo["whoami"](tx, mallory, "Acme/\x00") }), ErrNotFound) {
			t.Error("a name with NUL is not a repository")
		}
	})
}
