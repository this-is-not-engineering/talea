package access

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

func TestGrants(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		set := func(what string, kind error, c *Caller, in GrantSetInput) {
			e.refused(what, kind, func(tx *sql.Tx) error { _, err := GrantSet(ctx, e.d, tx, c, in); return err })
		}
		set("to an agent", format.ErrInvalid, e.root, GrantSetInput{Principal: "ana.claude", In: "acme/shop", Right: "read"})
		// Test 15: no grant on the server for a name with a dot.
		set("acme.core on the server", ErrNotFound, e.root, GrantSetInput{Principal: "acme.core", In: "*", Right: "read"})
		set("acme.bot on the server", format.ErrInvalid, e.root, GrantSetInput{Principal: "acme.bot", In: "*", Right: "read"})
		set("server_admin in a repository", format.ErrInvalid, e.root, GrantSetInput{Principal: "bob", In: "acme/shop", Right: "server_admin"})
		set("assume outside a service", format.ErrInvalid, e.root, GrantSetInput{Principal: "bob", In: "acme/shop", Right: "assume"})
		set("another right in a service", format.ErrInvalid, e.root, GrantSetInput{Principal: "bob", In: "service:acme.bot", Right: "read"})
		set("land without a pattern", format.ErrInvalid, e.root, GrantSetInput{Principal: "bob", In: "acme/shop", Right: "land"})
		set("read with a pattern", format.ErrInvalid, e.root, GrantSetInput{Principal: "bob", In: "acme/shop", Right: "read", Pattern: "x"})
		set("credentials", format.ErrInvalid, e.root, GrantSetInput{Principal: "bob", In: "*", Right: "credentials"})
		past := time.Now().Add(-time.Hour)
		set("expired already", format.ErrInvalid, e.root, GrantSetInput{Principal: "bob", In: "*", Right: "read", Expires: &past})
		set("remove nothing", ErrNotFound, e.root, GrantSetInput{Principal: "bob", In: "acme/shop", Right: "read", Remove: true})
		set("by a member", ErrDenied, w.bob, GrantSetInput{Principal: "bob", In: "acme/shop", Right: "repo_admin"})
		set("on the server by a repo_admin", ErrDenied, w.ana, GrantSetInput{Principal: "bob", In: "*", Right: "read"})
		set("on the owner by a repo_admin of one repository", ErrDenied, w.ana, GrantSetInput{Principal: "bob", In: "acme/*", Right: "read"})
		set("assume by a repo_admin of one repository", ErrDenied, w.ana, GrantSetInput{Principal: "bob", In: "service:acme.bot", Right: "assume"})

		out := get(e, func(tx *sql.Tx) (Grant, error) {
			return GrantSet(ctx, e.d, tx, w.ana, GrantSetInput{Principal: "acme.bot", In: "acme/shop", Right: "read"})
		})
		if out.Owner != "acme" {
			t.Errorf("grant_set does not name the owner: %+v", out)
		}
		list := func(c *Caller, in GrantListInput) (rows []Grant, next string) {
			e.must(func(tx *sql.Tx) (err error) { rows, next, err = GrantList(ctx, tx, c, in); return })
			return
		}
		rows, _ := list(w.ana, GrantListInput{In: "acme/shop"})
		if len(rows) != 4 || rows[0].In != "acme/shop" {
			t.Errorf("grants of shop: %+v", rows)
		}
		if rows, _ := list(w.bob, GrantListInput{Principal: "bob"}); len(rows) != 2 || rows[0].In != "bob/*" {
			t.Errorf("about oneself: %+v", rows)
		}
		if rows, _ := list(e.root, GrantListInput{In: "service:acme.bot"}); len(rows) != 1 || rows[0].Principal != "acme" || rows[0].In != "service:acme.bot" {
			t.Errorf("who may assume: %+v", rows)
		}
		e.refused("about another", ErrDenied, func(tx *sql.Tx) error {
			_, _, err := GrantList(ctx, tx, w.bob, GrantListInput{Principal: "ana"})
			return err
		})
		for i := range 110 {
			e.grant("acme.runner", "acme/*", "check_report", strings.Repeat("x", i+1))
		}
		first, next := list(e.root, GrantListInput{Principal: "acme.runner"})
		second, end := list(e.root, GrantListInput{Principal: "acme.runner", Cursor: next})
		if len(first) != 100 || len(second) != 11 || end != "" {
			t.Errorf("pages of %d and %d", len(first), len(second))
		}

		// Changes of access are recorded, without a token text.
		before := time.Now()
		e.grant("bob", "acme/shop", "read", "")
		changes := func(c *Caller, in AccessChangeListInput) (rows []AccessChange) {
			e.must(func(tx *sql.Tx) (err error) { rows, _, err = AccessChangeList(ctx, tx, c, in); return })
			return
		}
		got := changes(w.ana, AccessChangeListInput{Repo: "acme/shop"})
		if len(got) != 5 || got[3].Operation != "grant_set" || got[3].Account != "ana" || got[3].TokenID == nil {
			t.Errorf("changes of shop: %+v", got)
		}
		if got := changes(e.root, AccessChangeListInput{After: &before}); len(got) != 1 {
			t.Errorf("after a time: %d", len(got))
		}
		for _, x := range changes(e.root, AccessChangeListInput{}) {
			if strings.Contains(x.Input, tokenPrefix) && x.Operation != "admin_init" {
				t.Errorf("a token in the record: %s", x.Input)
			}
		}
		e.refused("all changes", ErrDenied, func(tx *sql.Tx) error {
			_, _, err := AccessChangeList(ctx, tx, w.ana, AccessChangeListInput{})
			return err
		})
	})
}

func TestPrincipals(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		create := func(what string, kind error, c *Caller, k, name, display string) {
			e.refused(what, kind, func(tx *sql.Tx) error {
				_, err := PrincipalCreate(ctx, tx, c, PrincipalCreateInput{k, name, display})
				return err
			})
		}
		for _, name := range []string{"admin", "api", "git", "hooks", "mcp", "root", "system", "tal", "v1", "v1beta",
			"Zed", "-x", "a.b.c", "a_b", "", strings.Repeat("a", 40)} {
			create(name, format.ErrInvalid, e.root, "person", name, "")
		}
		create("a person with a dot", format.ErrInvalid, e.root, "person", "a.b", "")
		create("an agent without a dot", format.ErrInvalid, e.root, "agent", "zed", "")
		create("kind retired", format.ErrInvalid, e.root, "retired", "zed", "")
		create("display", format.ErrInvalid, e.root, "person", "zed", "a <b>")
		create("taken", ErrConflict, e.root, "person", "ana", "")
		create("a person by a person", ErrDenied, w.bob, "person", "zed", "")
		create("a team without repo_admin", ErrDenied, w.bob, "group", "acme.core", "")
		create("another's agent", ErrDenied, e.root, "agent", "ana.other", "")
		create("an agent of a group", ErrDenied, e.root, "agent", "acme.x", "")
		create("no owner", ErrNotFound, e.root, "service", "nobody.x", "")

		set := func(c *Caller, in PrincipalSetInput) PrincipalSetOutput {
			return get(e, func(tx *sql.Tx) (PrincipalSetOutput, error) { return PrincipalSet(ctx, e.d, tx, c, in) })
		}
		refused := func(what string, kind error, c *Caller, in PrincipalSetInput) {
			e.refused(what, kind, func(tx *sql.Tx) error { _, err := PrincipalSet(ctx, e.d, tx, c, in); return err })
		}
		str := func(s string) *string { return &s }
		yes := true
		set(w.bob, PrincipalSetInput{Name: "bob", Display: str("Bob B")})
		refused("another's display", ErrDenied, w.bob, PrincipalSetInput{Name: "ana", Display: str("x")})
		refused("rename oneself", ErrDenied, w.bob, PrincipalSetInput{Name: "bob", NewName: str("robert")})
		refused("a bad display", format.ErrInvalid, w.bob, PrincipalSetInput{Name: "bob", Display: str("a\nb")})

		// Test 15: principal_admin cannot change an account with a grant on the server.
		e.account("service", "forge")
		e.grant("forge", "*", "principal_admin", "")
		forge := e.caller(e.create(e.root, TokenCreateInput{For: "forge"}).Token)
		refused("a group with a grant on the server", ErrDenied, forge, PrincipalSetInput{Name: "readers", Disabled: &yes})
		refused("a member of it", ErrDenied, forge, PrincipalSetInput{Name: "acme.bot", Disabled: &yes})
		refused("the owner of a member", ErrDenied, forge, PrincipalSetInput{Name: "acme", NewName: str("acme2")})
		refused("the administrator", ErrDenied, forge, PrincipalSetInput{Name: "operator", Disabled: &yes})
		refused("erase", ErrDenied, forge, PrincipalSetInput{Name: "eve", Erase: true})

		// A person who leaves made a token for a service: it is left.
		e.grant("ana", "acme/*", "repo_admin", "")
		left := e.create(w.ana, TokenCreateInput{For: "acme.runner"})
		if out := set(forge, PrincipalSetInput{Name: "ana", Disabled: &yes}); len(out.Left) != 1 || out.Left[0].ID != left.ID || !out.Account.Disabled {
			t.Errorf("left: %+v", out)
		}
		e.dead("disabled", w.anaLogin)
		e.dead("disabled, the agent", w.runToken)
		e.caller(left.Token)
		no := false
		set(forge, PrincipalSetInput{Name: "ana", Disabled: &no})
		e.caller(w.runToken)

		// Rename: the dotted names and the repositories go along, old names stay blocked.
		refused("the part before the dot", format.ErrInvalid, e.root, PrincipalSetInput{Name: "ana.claude", NewName: str("bob.claude")})
		refused("a dot", format.ErrInvalid, e.root, PrincipalSetInput{Name: "ana", NewName: str("an.a")})
		refused("a taken name", ErrConflict, e.root, PrincipalSetInput{Name: "ana", NewName: str("bob")})
		refused("a reserved name", format.ErrInvalid, e.root, PrincipalSetInput{Name: "ana", NewName: str("git")})
		set(e.root, PrincipalSetInput{Name: "acme", NewName: str("apex")})
		var shop, bot int
		e.must(func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM repos WHERE owner = 'apex'),
				(SELECT count(*) FROM principals WHERE name IN ('apex.bot', 'apex.runner'))`).Scan(&shop, &bot)
		})
		if shop != 2 || bot != 2 {
			t.Errorf("repositories %d, dotted names %d", shop, bot)
		}
		create("an old name", ErrConflict, e.root, "group", "acme", "")

		// Erase.
		email := func(c *Caller, in EmailSetInput) ([]Email, error) {
			var out []Email
			err := e.do(func(tx *sql.Tx) (err error) { out, err = EmailSet(ctx, tx, c, in); return })
			return out, err
		}
		if _, err := email(forge, EmailSetInput{Principal: "ana", Email: "Ana@Example.com", Primary: true}); err != nil {
			t.Fatal(err)
		}
		set(e.root, PrincipalSetInput{Name: "ana", NewName: str("anna")})
		out := set(e.root, PrincipalSetInput{Name: "anna", Erase: true})
		if !strings.HasPrefix(out.Account.Name, "gone-") || len(out.Account.Name) != 13 || !out.Account.Disabled {
			t.Errorf("erased: %+v", out.Account)
		}
		var readable, rows int
		e.must(func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM principals WHERE name IN ('ana', 'anna') OR name LIKE '%.claude' AND kind = 'retired' AND name NOT LIKE 'erased:%'),
				(SELECT count(*) FROM emails)`).Scan(&readable, &rows)
		})
		if readable != 0 || rows != 0 {
			t.Errorf("old names %d, addresses %d", readable, rows)
		}
		create("an erased name", ErrConflict, e.root, "person", "ana", "")
		create("a renamed and erased name", ErrConflict, e.root, "person", "anna", "")
		refused("erase a group", format.ErrInvalid, e.root, PrincipalSetInput{Name: "apex", Erase: true})
	})
}

func TestEmails(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		set := func(c *Caller, in EmailSetInput) []Email {
			return get(e, func(tx *sql.Tx) ([]Email, error) { return EmailSet(ctx, tx, c, in) })
		}
		refused := func(what string, kind error, c *Caller, in EmailSetInput) {
			e.refused(what, kind, func(tx *sql.Tx) error { _, err := EmailSet(ctx, tx, c, in); return err })
		}
		ident := func(c *Caller) string {
			return get(e, func(tx *sql.Tx) (string, error) {
				name, email, err := Ident(ctx, tx, c.Principal)
				return name + " <" + email + ">", err
			})
		}
		if got := ident(w.bob); got != "bob <bob@users.tal.example>" {
			t.Error(got)
		}
		refused("add by oneself", ErrDenied, w.bob, EmailSetInput{Principal: "bob", Email: "bob@example.com"})
		for _, bad := range []string{"", "bob", "@x", "bob@", "a b@x\n", "<b@x>"} {
			refused(bad, format.ErrInvalid, e.root, EmailSetInput{Principal: "bob", Email: bad})
		}
		refused("a built-in address", format.ErrInvalid, e.root, EmailSetInput{Principal: "bob", Email: "ana@Users.tal.example"})
		refused("for an agent", format.ErrInvalid, e.root, EmailSetInput{Principal: "ana.claude", Email: "a@x"})

		set(e.root, EmailSetInput{Principal: "bob", Email: "Bob@Example.com", Primary: true})
		if got := ident(w.bob); got != "bob <Bob@Example.com>" {
			t.Error(got)
		}
		if rows := set(e.root, EmailSetInput{Principal: "bob", Email: "b2@example.com"}); len(rows) != 2 {
			t.Errorf("%+v", rows)
		}
		refused("an administrator takes the primary", ErrDenied, e.root, EmailSetInput{Principal: "bob", Email: "b3@example.com", Primary: true})
		refused("another account's address", ErrConflict, e.root, EmailSetInput{Principal: "ana", Email: "bob@example.com"})
		set(w.bob, EmailSetInput{Principal: "bob", Email: "b2@example.com", Primary: true})
		if got := ident(w.bob); got != "bob <b2@example.com>" {
			t.Error(got)
		}
		// Without credentials, which a login allows for 10 minutes only.
		late := *w.bob
		late.Credentials = false
		refused("remove without credentials", ErrDenied, &late, EmailSetInput{Principal: "bob", Email: "b2@example.com", Remove: true})
		refused("remove another's", ErrNotFound, w.bob, EmailSetInput{Principal: "bob", Email: "none@example.com", Remove: true})
		if rows := set(w.bob, EmailSetInput{Principal: "bob", Email: "B2@example.com", Remove: true}); len(rows) != 1 || rows[0].Primary {
			t.Errorf("%+v", rows)
		}
		if got := ident(w.run); got != "ana.claude <ana.claude@users.tal.example>" {
			t.Error(got)
		}
	})
}

func TestInitAgain(t *testing.T) {
	eachDB(t, func(e *env) {
		e.exec(`UPDATE principals SET disabled_at = 1`)
		e.dead("disabled", e.rootToken)
		again := get(e, func(tx *sql.Tx) (string, error) { return Init(ctx, tx, "operator", "") })
		e.caller(again)
		e.refused("a dotted name", format.ErrInvalid, func(tx *sql.Tx) error { _, err := Init(ctx, tx, "a.b", ""); return err })
		e.account("group", "acme")
		e.refused("a group", format.ErrInvalid, func(tx *sql.Tx) error { _, err := Init(ctx, tx, "acme", ""); return err })
	})
}

func TestMembers(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		set := func(c *Caller, group, name string, remove bool) (MemberSetOutput, error) {
			var out MemberSetOutput
			err := e.do(func(tx *sql.Tx) (err error) {
				out, err = MemberSet(ctx, tx, c, MemberSetInput{group, name, remove})
				return err
			})
			return out, err
		}
		refused := func(what string, kind error, c *Caller, group, name string, remove bool) {
			e.t.Helper()
			if _, err := set(c, group, name, remove); !errors.Is(err, kind) {
				e.t.Errorf("%s: got %v, want %v", what, err, kind)
			}
		}
		e.account("person", "zed")
		e.account("group", "acme.core")
		refused("by a stranger", ErrDenied, w.bob, "acme.core", "zed", false)
		refused("a group as member", format.ErrInvalid, e.root, "acme.core", "acme", false)
		refused("a person as group", format.ErrInvalid, e.root, "zed", "bob", false)
		refused("an unknown account", ErrNotFound, e.root, "acme.core", "nobody", false)
		refused("not a member", ErrNotFound, e.root, "acme.core", "zed", true)
		for range 2 { // twice is once
			if _, err := set(e.root, "acme.core", "zed", false); err != nil {
				t.Fatal(err)
			}
		}
		// What zed made for a service of acme goes on without zed.
		e.account("service", "acme.ci")
		e.account("service", "beta")
		e.grant("zed", "acme/*", "repo_admin", "")
		e.grant("zed", "*", "server_admin", "")
		zed := e.caller(e.login("zed"))
		for _, name := range []string{"acme.ci", "beta"} {
			e.create(zed, TokenCreateInput{For: name, Scope: []ScopeItem{{In: []string{"*"}, Rights: []string{"read"}}}})
		}
		out, err := set(e.root, "acme.core", "zed", true)
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Left) != 1 || out.Left[0].Account != "acme.ci" {
			t.Errorf("left: %+v", out.Left)
		}
		e.account("person", "pat")
		e.grant("pat", "*", "principal_admin", "")
		pat := e.caller(e.login("pat"))
		if _, err := set(pat, "acme.core", "zed", false); err != nil {
			t.Fatal(err)
		}
		e.grant("acme", "*", "principal_admin", "")
		refused("a group with a grant on the server", ErrDenied, pat, "acme", "zed", false)
	})
}
