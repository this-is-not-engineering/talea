package access

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

func TestTokenText(t *testing.T) {
	text, _ := newToken()
	if !regexp.MustCompile(`^tal_[a-z2-7]{58}$`).MatchString(text) || !wellFormed(text) {
		t.Fatalf("bad token %q", text)
	}
	// The made-up example of access.md.
	const example = "tal_sq67pu6dp6huv2zci3gvugij7gxhrplnqvq2vrncbjs46vae2qpiaai75m"
	if !wellFormed(example) {
		t.Error("the example of the design is refused")
	}
	for _, bad := range []string{"", "tal_", example[:61], example + "a", "x" + example[1:],
		strings.Replace(example, "sq67", "sq76", 1), strings.ToUpper(example)} {
		if wellFormed(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
}

// Test 3, without SSH keys and git-lfs, which come later.
func TestChain(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		scope := []ScopeItem{item("acme/shop", "read")}
		chain := func() (login, run, sub string) {
			login = e.login("ana")
			run = e.create(e.caller(login), TokenCreateInput{For: "ana.claude", Scope: scope}).Token
			sub = e.create(e.caller(run), TokenCreateInput{Scope: scope}).Token
			return
		}
		revoke := func(c *Caller, id format.RowID, onlyThis bool) int64 {
			return get(e, func(tx *sql.Tx) (int64, error) {
				return TokenRevoke(ctx, tx, c, TokenRevokeInput{TokenID: id, OnlyThis: onlyThis})
			})
		}

		login, run, sub := chain()
		c := e.caller(login)
		if n := revoke(c, c.TokenID, true); n != 1 {
			t.Errorf("logout stopped %d", n)
		}
		e.dead("after logout", login)
		e.caller(run)
		e.caller(sub)

		login, run, sub = chain()
		if n := revoke(w.ana, e.caller(login).TokenID, false); n != 3 {
			t.Errorf("revoke stopped %d, want 3", n)
		}
		for _, token := range []string{login, run, sub} {
			e.dead("after revoke", token)
		}

		// A chain has at most 4 tokens.
		_, _, sub = chain()
		fourth := e.create(e.caller(sub), TokenCreateInput{Scope: scope}).Token
		last := e.caller(fourth)
		e.refused("a fifth token", format.ErrInvalid, func(tx *sql.Tx) error {
			_, err := TokenCreate(ctx, tx, last, TokenCreateInput{Scope: scope})
			return err
		})

		login, run, sub = chain()
		e.exec(`UPDATE principals SET disabled_at = 1 WHERE name = 'ana'`)
		for _, token := range []string{login, run, sub} {
			e.dead("the owner is disabled", token)
		}
		e.exec(`UPDATE principals SET disabled_at = NULL WHERE name = 'ana'`)

		// Expiry counts for the token that is sent, not for its parents.
		login, run, _ = chain()
		id := e.caller(login).TokenID
		e.exec(`UPDATE tokens SET expires_at = 1 WHERE token_id = $1`, id[:])
		e.dead("expired", login)
		e.caller(run)

		// The other ways to name a token.
		get(e, func(tx *sql.Tx) (*Caller, error) {
			return Resolve(ctx, tx, Credential{TokenID: id, NoExpiry: true}, "")
		})
		for name, cr := range map[string]Credential{
			"none": {}, "two": {Token: run, Anonymous: true}, "expired by id": {TokenID: id},
			"an SSH key": {Fingerprint: make([]byte, 32)}, "OAuth": {OAuth: &OAuthToken{}},
		} {
			e.refused(name, ErrToken, func(tx *sql.Tx) error { _, err := Resolve(ctx, tx, cr, "http"); return err })
		}
		runID := e.caller(run).TokenID
		e.exec(`UPDATE tokens SET ssh_key_id = $1 WHERE token_id = $2`, runID[:], runID[:])
		e.dead("a token of an SSH key, whose rows come later", run)

		e.must(func(tx *sql.Tx) error { return Touch(ctx, tx, w.ana.TokenID) })
	})
}

// Test 4.
func TestCredentials(t *testing.T) {
	eachDB(t, func(e *env) {
		e.account("person", "ana")
		long := TokenCreateInput{Seconds: 90 * 24 * 3600}
		at := func(minutes int) string {
			token := e.login("ana")
			id := e.caller(token).TokenID
			e.exec(`UPDATE tokens SET created_at = $1 WHERE token_id = $2`,
				time.Now().Add(-time.Duration(minutes)*time.Minute).UnixMicro(), id[:])
			return token
		}
		longRefused := func(what, token string) {
			c := e.caller(token)
			e.refused(what, ErrDenied, func(tx *sql.Tx) error { _, err := TokenCreate(ctx, tx, c, long); return err })
		}
		made := e.create(e.caller(at(9)), long)
		if time.Until(made.Expires) < 89*24*time.Hour {
			t.Errorf("in minute 9: expires %v", made.Expires)
		}
		longRefused("minute 11", at(11))

		late := at(20)
		child := e.create(e.caller(late), TokenCreateInput{Scope: []ScopeItem{item("*", "credentials")}})
		longRefused("a child with credentials of a login of minute 20", child.Token)

		// Without a number the new token ends with the one that made it.
		short := e.create(e.caller(late), TokenCreateInput{})
		if time.Until(short.Expires) > 7*24*time.Hour {
			t.Errorf("outlives its maker: %v", short.Expires)
		}
		// The first token names credentials.
		if made := e.create(e.root, long); time.Until(made.Expires) < 89*24*time.Hour {
			t.Errorf("the token of admin init: %v", made.Expires)
		}
	})
}

// Tests 5 and 6, and what token_create refuses.
func TestTokenCreateRefuses(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		scope := []ScopeItem{item("acme/shop", "read")}
		refused := func(what string, kind error, c *Caller, in TokenCreateInput) {
			e.refused(what, kind, func(tx *sql.Tx) error { _, err := TokenCreate(ctx, tx, c, in); return err })
		}
		refused("an agent for its owner", ErrDenied, w.run, TokenCreateInput{For: "ana", Scope: scope})
		// Also the agent of an administrator, with all of the server.
		operator := e.caller(e.create(e.root, TokenCreateInput{For: "operator.bot", Scope: []ScopeItem{item("*", "server_admin")}}).Token)
		refused("the agent of an administrator", ErrDenied, operator, TokenCreateInput{For: "operator", Scope: scope})

		refused("for another person", ErrDenied, w.bob, TokenCreateInput{For: "ana"})
		refused("for another's agent", ErrDenied, w.bob, TokenCreateInput{For: "ana.claude", Scope: scope})
		refused("a service without repo_admin on its owner", ErrDenied, w.bob, TokenCreateInput{For: "acme.runner"})
		refused("a group", format.ErrInvalid, e.root, TokenCreateInput{For: "acme"})
		refused("an unknown account", ErrNotFound, w.bob, TokenCreateInput{For: "nobody"})
		refused("for and as", format.ErrInvalid, w.bob, TokenCreateInput{For: "bob", As: "acme.bot", Scope: scope})
		refused("an agent without a list", format.ErrInvalid, w.bob, TokenCreateInput{For: "bob.x"})
		refused("a run without a list", format.ErrInvalid, w.bob, TokenCreateInput{As: "acme.bot"})
		refused("a long label", format.ErrInvalid, w.bob, TokenCreateInput{Label: strings.Repeat("x", 201)})
		refused("too long for an agent", format.ErrInvalid, w.bob, TokenCreateInput{For: "bob.x", Scope: scope, Seconds: 8 * 24 * 3600})
		refused("negative", format.ErrInvalid, w.bob, TokenCreateInput{Seconds: -1})
		refused("assume of nothing", ErrDenied, w.bob, TokenCreateInput{As: "acme.nothing", Scope: scope})
		refused("assume without the grant", ErrDenied, w.eve, TokenCreateInput{As: "acme.bot", Scope: scope})

		for what, s := range map[string]ScopeItem{
			"land without refs":           item("*", "land"),
			"check_report without checks": item("*", "check_report"),
			"no such right":               item("*", "fly"),
			"no rights":                   item("*"),
			"no place":                    {Rights: []string{"read"}},
			"assume with another right":   item("service:acme.bot", "assume", "read"),
			"assume outside a service":    item("*", "assume"),
			"a service without assume":    item("service:acme.bot", "read"),
			"a star in the middle":        {In: []string{"*"}, Rights: []string{"land"}, Refs: []string{"refs/*/main"}},
			"a path with a slash":         {In: []string{"*"}, Rights: []string{"write"}, Paths: []string{"docs/"}},
			"a path with two dots":        {In: []string{"*"}, Rights: []string{"write"}, Paths: []string{"../x"}},
		} {
			refused(what, format.ErrInvalid, w.bob, TokenCreateInput{Scope: []ScopeItem{s}})
		}

		// Test 6: a new repository with an old name.
		token := e.create(w.bob, TokenCreateInput{Scope: []ScopeItem{item("bob/secret", "read")}}).Token
		if e.may(e.caller(token), "read", "", "", w.other) != Yes {
			t.Error("the token does not read its repository")
		}
		e.exec(`DELETE FROM repos WHERE repo_id = $1`, w.other.ID[:])
		again := e.repo("bob", "secret", "private", nil)
		if got := e.may(e.caller(token), "read", "", "", again); got != NoScope {
			t.Errorf("the token moved to the new repository: %d", got)
		}

		// The agent account was made on first use, and no run row is in the record.
		var agents, creates int
		e.must(func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM principals WHERE name = 'ana.claude' AND kind = 'agent'),
				(SELECT count(*) FROM access_changes WHERE operation = 'token_create' AND input LIKE '%ana.claude%')`).Scan(&agents, &creates)
		})
		if agents != 1 || creates != 0 {
			t.Errorf("agents %d, records of agent runs %d", agents, creates)
		}
	})
}

func TestListRevokeWhoami(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		list := func(c *Caller, in TokenListInput) (rows []TokenInfo, next string) {
			e.must(func(tx *sql.Tx) (err error) { rows, next, err = TokenList(ctx, tx, c, in); return })
			return
		}
		accounts := func(rows []TokenInfo) (out []string) {
			for _, r := range rows {
				out = append(out, r.Account)
			}
			slices.Sort(out)
			return slices.Compact(out)
		}
		w.botRun(w.run.without(e, w.anaLogin))
		w.botRun(w.bob)
		rows, next := list(w.ana, TokenListInput{})
		if got := accounts(rows); !slices.Equal(got, []string{"acme.bot", "ana", "ana.claude"}) || len(rows) != 3 || next != "" {
			t.Errorf("Ana sees %v, %d rows", got, len(rows))
		}
		if rows, _ := list(w.ana, TokenListInput{Principal: "ana.claude"}); len(rows) != 1 || rows[0].Label != "model=x run=812" {
			t.Errorf("the tokens of the agent: %+v", rows)
		}
		if rows, _ := list(w.ana, TokenListInput{Principal: "acme.bot"}); len(rows) != 1 || rows[0].CreatedBy != "ana" {
			t.Errorf("Ana's runs of the service: %+v", rows)
		}
		if rows, _ := list(e.root, TokenListInput{Principal: "acme.bot"}); len(rows) != 2 {
			t.Errorf("an administrator sees all runs: %d", len(rows))
		}
		e.refused("list of another person", ErrDenied, func(tx *sql.Tx) error {
			_, _, err := TokenList(ctx, tx, w.bob, TokenListInput{Principal: "ana"})
			return err
		})
		e.refused("revoke another person's token", ErrNotFound, func(tx *sql.Tx) error {
			_, err := TokenRevoke(ctx, tx, w.bob, TokenRevokeInput{TokenID: w.ana.TokenID})
			return err
		})
		e.refused("revoke no token", ErrNotFound, func(tx *sql.Tx) error {
			_, err := TokenRevoke(ctx, tx, w.bob, TokenRevokeInput{TokenID: newID()})
			return err
		})

		for range 105 {
			e.create(w.eve, TokenCreateInput{})
		}
		first, next := list(w.eve, TokenListInput{})
		second, end := list(w.eve, TokenListInput{Cursor: next})
		seen := map[format.RowID]bool{}
		for _, r := range append(first, second...) {
			seen[r.ID] = true
		}
		if len(first) != 100 || len(seen) != 106 || end != "" {
			t.Errorf("pages of %d and %d, %d tokens", len(first), len(second), len(seen))
		}
		e.refused("a bad cursor", format.ErrInvalid, func(tx *sql.Tx) error {
			_, _, err := TokenList(ctx, tx, w.eve, TokenListInput{Cursor: "x!"})
			return err
		})

		whoami := func(c *Caller, repo string) string {
			out := get(e, func(tx *sql.Tx) (Whoami, error) { return WhoAmI(ctx, tx, c, WhoamiInput{Repo: repo}) })
			if out.Expires.IsZero() {
				t.Error("no expiry")
			}
			out.Expires = time.Time{}
			b, _ := json.Marshal(out)
			return string(b)
		}
		want := `{"account":"ana.claude","owner":"ana","label":"model=x run=812","expires":"0001-01-01T00:00:00Z","rights":[` +
			`{"right":"read"},{"right":"write"},{"right":"land","pattern":"refs/heads/agent/*"}]}`
		if got := whoami(w.run, "acme/shop"); got != want {
			t.Errorf("whoami of the run:\n%s\nwant\n%s", got, want)
		}
		if got := whoami(w.bob, "ACME/Shop"); !strings.Contains(got, `{"right":"land","pattern":"refs/heads/*"}`) || strings.Contains(got, "repo_admin") {
			t.Errorf("whoami of Bob: %s", got)
		}
	})
}

// without returns the caller of another token; it keeps the list test short.
func (*Caller) without(e *env, token string) *Caller { return e.caller(token) }

// Test 21 and rows 20 and 21 of the truth table.
func TestRuns(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		// Row 20: the run token of Ana does not name assume.
		e.refused("row 20", ErrDenied, func(tx *sql.Tx) error {
			_, err := TokenCreate(ctx, tx, w.run, TokenCreateInput{As: "acme.bot", Scope: []ScopeItem{}})
			return err
		})

		made := w.botRun(w.bob)
		run := e.caller(made.Token)
		bob := get(e, func(tx *sql.Tx) (*account, error) { return accountByName(ctx, tx, "bob") })
		if run.Launcher != bob.id || run.Principal == bob.id || run.Credentials {
			t.Errorf("launcher %v", run.Launcher)
		}
		if got := time.Until(made.Expires); got > 2*time.Hour {
			t.Errorf("a run lasts %v", got)
		}

		// A child asks for more than its parent and gets nothing more.
		narrow := e.create(w.bob, TokenCreateInput{As: "acme.bot", Scope: []ScopeItem{item("acme/shop", "read")}})
		wide := e.caller(e.create(e.caller(narrow.Token), TokenCreateInput{Scope: []ScopeItem{{
			In: []string{"*"}, Rights: []string{"read", "land"}, Refs: []string{"*"}}}}).Token)
		if got := e.may(wide, "land", "refs/heads/release/1", "", w.shop); got != NoScope {
			t.Errorf("the child got %d", got)
		}
		if wide.Launcher != bob.id {
			t.Error("a child of a run has the same starter")
		}

		other := w.botRun(w.ana)
		for what, op := range map[string]func(*sql.Tx) error{
			"as": func(tx *sql.Tx) error {
				_, err := TokenCreate(ctx, tx, run, TokenCreateInput{As: "acme.runner", Scope: []ScopeItem{}})
				return err
			},
			"a token for another account": func(tx *sql.Tx) error {
				_, err := TokenCreate(ctx, tx, run, TokenCreateInput{For: "bob", Scope: []ScopeItem{}})
				return err
			},
			"grant_list": func(tx *sql.Tx) error {
				_, _, err := GrantList(ctx, tx, run, GrantListInput{In: "acme/shop"})
				return err
			},
			"principal_set": func(tx *sql.Tx) error {
				_, err := PrincipalSet(ctx, e.d, tx, run, PrincipalSetInput{Name: "acme.bot", Display: new(string)})
				return err
			},
		} {
			e.refused("in a run: "+what, ErrDenied, op)
		}
		e.refused("revoke another run", ErrNotFound, func(tx *sql.Tx) error {
			_, err := TokenRevoke(ctx, tx, run, TokenRevokeInput{TokenID: other.ID})
			return err
		})
		var rows []TokenInfo
		e.must(func(tx *sql.Tx) (err error) { rows, _, err = TokenList(ctx, tx, run, TokenListInput{}); return })
		if len(rows) != 1 || rows[0].ID != made.ID {
			t.Errorf("a run lists %d tokens", len(rows))
		}
		e.must(func(tx *sql.Tx) (err error) {
			rows, _, err = TokenList(ctx, tx, run, TokenListInput{Principal: "bob"})
			return
		})
		if len(rows) != 0 {
			t.Errorf("a run lists %d tokens of its starter", len(rows))
		}
		get(e, func(tx *sql.Tx) (Whoami, error) { return WhoAmI(ctx, tx, run, WhoamiInput{Repo: "acme/shop"}) })

		// The run ends after each of these alone.
		e.exec(`UPDATE tokens SET revoked_at = 1 WHERE token_id = $1`, w.bob.TokenID[:])
		e.dead("the starter's token is revoked", made.Token)
		e.exec(`UPDATE tokens SET revoked_at = NULL WHERE token_id = $1`, w.bob.TokenID[:])

		e.exec(`UPDATE principals SET disabled_at = 1 WHERE name = 'bob'`)
		e.dead("the starter is disabled", made.Token)
		e.exec(`UPDATE principals SET disabled_at = NULL WHERE name = 'bob'`)

		byAgent := w.botRun(e.caller(e.create(w.bob, TokenCreateInput{For: "bob.claude", Scope: []ScopeItem{
			{In: []string{"*"}, Rights: []string{"read"}}, item("service:acme.bot", "assume")}}).Token))
		agent := get(e, func(tx *sql.Tx) (*account, error) { return accountByName(ctx, tx, "bob.claude") })
		if c := e.caller(byAgent.Token); c.Launcher != agent.id {
			t.Error("the agent started the run")
		}
		e.exec(`UPDATE principals SET disabled_at = 1 WHERE name = 'bob'`)
		e.dead("the owner of a starting agent is disabled", byAgent.Token)
		e.exec(`UPDATE principals SET disabled_at = NULL WHERE name = 'bob'`)

		e.exec(`UPDATE grants SET expires_at = 1 WHERE right_name = 'assume'`)
		e.dead("the grant expired", made.Token)
		e.exec(`UPDATE grants SET expires_at = NULL WHERE right_name = 'assume'`)
		e.caller(made.Token)

		// Row 21.
		e.leave("acme", "bob")
		e.dead("row 21: Bob left acme", made.Token)
		e.dead("row 21, the run of his agent", byAgent.Token)
		if _, err := e.resolve(other.Token); errors.Is(err, ErrToken) {
			t.Error("Ana's run ended with Bob's")
		}
	})
}

// A token without a parent has no chain that asks its maker for credentials,
// so a maker without them cannot hand them out. Else an old login makes a
// service of its own and, from that service, a token for a year.
func TestNoCredentialsWithoutAParent(t *testing.T) {
	eachDB(t, func(e *env) {
		e.account("person", "ana")
		login := e.login("ana")
		id := e.caller(login).TokenID
		e.exec(`UPDATE tokens SET created_at = $1 WHERE token_id = $2`, time.Now().Add(-time.Hour).UnixMicro(), id[:])
		old := e.caller(login)
		get(e, func(tx *sql.Tx) (Account, error) {
			return PrincipalCreate(ctx, tx, old, PrincipalCreateInput{Kind: "service", Name: "ana.bot"})
		})
		admin := e.caller(e.create(e.root, TokenCreateInput{For: "operator", Scope: []ScopeItem{item("*", "server_admin")}}).Token)

		for what, x := range map[string]struct {
			c  *Caller
			in TokenCreateInput
		}{
			"a service, named":   {old, TokenCreateInput{For: "ana.bot", Scope: []ScopeItem{item("*", "credentials")}}},
			"a service, null":    {old, TokenCreateInput{For: "ana.bot"}},
			"a person, by admin": {admin, TokenCreateInput{For: "ana"}},
		} {
			e.refused(what, ErrDenied, func(tx *sql.Tx) error { _, err := TokenCreate(ctx, tx, x.c, x.in); return err })
		}
		made := e.create(old, TokenCreateInput{For: "ana.bot", Scope: []ScopeItem{item("*", "read")}})
		if e.caller(made.Token).Credentials {
			t.Error("a token of an old login has credentials")
		}
	})
}

// token_create must not tell whether a repository exists to someone who cannot
// read it, also not to a run whose service reads it through the server.
func TestTokenCreateHidesRepositories(t *testing.T) {
	eachDB(t, func(e *env) {
		w := newWorld(e)
		run := e.caller(w.botRun(w.bob).Token)
		for what, x := range map[string]struct {
			c     *Caller
			right string
		}{
			"assume in a repository":   {w.eve, "assume"},
			"a run, server grant only": {run, "read"},
		} {
			answer := func(repo string) string {
				err := e.do(func(tx *sql.Tx) error {
					_, err := TokenCreate(ctx, tx, x.c, TokenCreateInput{Scope: []ScopeItem{item(repo, x.right)}})
					return err
				})
				if err == nil {
					return "made"
				}
				return err.Error()
			}
			if there, missing := answer("bob/secret"), answer("bob/nothing"); there != missing {
				t.Errorf("%s: %q for a repository, %q for none", what, there, missing)
			}
		}
	})
}
