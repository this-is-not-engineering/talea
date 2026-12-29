package access

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

const publicURL = "https://tal.example"

// signIn is an issuer of persons and of /mcp, as the server configures one.
func signIn(t *testing.T, f *taltest.Issuer, signUp bool) *Issuers {
	t.Helper()
	list := []Issuer{{URL: f.URL, People: &People{ClientID: "tal", WebClients: []string{"forge"}, SignUp: signUp},
		MCPAudience: "tal-mcp"}}
	if err := CheckIssuers(list, publicURL); err != nil {
		t.Fatal(err)
	}
	return NewIssuers(list, publicURL, f.Transport())
}

func (e *env) exchange(s *Issuers, in ExchangeInput) NewToken {
	e.t.Helper()
	out, err := s.Exchange(ctx, e.d, in)
	if err != nil {
		var r *Refused
		errors.As(err, &r)
		e.t.Fatal(err, r)
	}
	return out
}

func (e *env) noExchange(what string, kind error, s *Issuers, in ExchangeInput) string {
	e.t.Helper()
	out, err := s.Exchange(ctx, e.d, in)
	if !errors.Is(err, kind) || out.Token != "" {
		e.t.Errorf("%s: got %v, want %v", what, err, kind)
		return ""
	}
	return err.Error()
}

func (e *env) count(table string) (n int) {
	e.t.Helper()
	e.must(func(tx *sql.Tx) error { return tx.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&n) })
	return
}

func with(claims map[string]any, name string, value any) map[string]any {
	out := maps.Clone(claims)
	out[name] = value
	return out
}

func TestCheckIssuers(t *testing.T) {
	people := &People{ClientID: "tal", WebClients: []string{"forge"}}
	for name, list := range map[string][]Issuer{
		"http":                       {{URL: "http://idp.example"}},
		"no URL":                     {{}},
		"a query":                    {{URL: "https://idp.example/?a=1"}},
		"twice":                      {{URL: "https://idp.example"}, {URL: "https://idp.example"}},
		"no client id":               {{URL: "https://idp.example", People: &People{}}},
		"an empty web client":        {{URL: "https://idp.example", People: &People{ClientID: "tal", WebClients: []string{""}}}},
		"mcp_audience is the client": {{URL: "https://idp.example", People: people, MCPAudience: "tal"}},
		"mcp_audience is a web one":  {{URL: "https://idp.example", People: people, MCPAudience: "forge"}},
		"mcp_audience is public_url": {{URL: "https://idp.example", MCPAudience: publicURL}},
	} {
		if CheckIssuers(list, publicURL) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Test 7 of access.md.
func TestTokenExchangeRefuses(t *testing.T) {
	f, other := taltest.NewIssuer(t), taltest.NewIssuer(t)
	was := fetchAgain
	t.Cleanup(func() { fetchAgain = was })
	eachDB(t, func(e *env) {
		fetchAgain = time.Hour
		s := signIn(t, f, true)
		claims := map[string]any{"sub": "1", "aud": "tal", "preferred_username": "ana"}
		e.exchange(s, ExchangeInput{Token: f.Token(claims)})
		e.exchange(s, ExchangeInput{Token: f.Sign("ES256", claims)})
		e.exchange(s, ExchangeInput{Token: f.Token(with(claims, "aud", []string{"other", "forge"}))})

		good := f.Token(claims)
		parts := strings.Split(good, ".")
		changed := parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(
			`{"iss":"`+f.URL+`","sub":"2","aud":"tal","iat":1,"exp":99999999999}`)) + "." + parts[2]
		now := time.Now().Unix()
		tokens := e.count("tokens")
		for what, token := range map[string]string{
			"empty":                "",
			"not a JWT":            "hello",
			"wrong audience":       f.Token(with(claims, "aud", "other")),
			"no audience":          f.Token(with(claims, "aud", nil)),
			"another azp":          f.Token(with(claims, "azp", "other")),
			"for /mcp":             f.Token(with(claims, "aud", []string{"tal", "tal-mcp"})),
			"wrong issuer":         other.Token(claims),
			"signed by another":    other.Token(with(claims, "iss", f.URL)),
			"expired":              f.Token(with(claims, "exp", now-120)),
			"no exp":               f.Token(with(claims, "exp", nil)),
			"not yet":              f.Token(with(claims, "nbf", now+600)),
			"issued in the future": f.Token(with(claims, "iat", now+600)),
			"11 minutes old":       f.Token(with(with(claims, "iat", now-700), "exp", now+600)),
			"no iat":               f.Token(with(claims, "iat", nil)),
			"no subject":           f.Token(with(claims, "sub", "")),
			"alg none":             f.Sign("none", claims),
			"HS256 with the key":   f.Sign("HS256", claims),
			"a changed payload":    changed,
		} {
			e.noExchange(what, ErrToken, s, ExchangeInput{Token: token})
		}
		if e.count("tokens") != tokens {
			t.Error("a refused token made a token")
		}
		e.noExchange("8 days", format.ErrInvalid, s, ExchangeInput{Token: good, Seconds: 8 * 24 * 3600})
		e.noExchange("negative", format.ErrInvalid, s, ExchangeInput{Token: good, Seconds: -1})
		e.noExchange("label", format.ErrInvalid, s, ExchangeInput{Token: good, Label: "a\nb"})

		// The tolerance of one minute for the clock.
		e.exchange(s, ExchangeInput{Token: f.Token(with(claims, "exp", now-30))})

		// 50 forged tokens cause no more than one fetch of the keys, and a new
		// key is accepted once the minute is over.
		before := f.KeyFetches()
		f.Rotate()
		for range 50 {
			e.noExchange("a new key within the minute", ErrToken, s, ExchangeInput{Token: f.Token(claims)})
		}
		if n := f.KeyFetches() - before; n > 1 {
			t.Errorf("%d fetches", n)
		}
		fetchAgain = 0
		// The library may hand the fetch it just had to a call that follows at once.
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := s.Exchange(ctx, e.d, ExchangeInput{Token: f.Token(claims)}); err == nil {
				break
			}
		}
		e.exchange(s, ExchangeInput{Token: f.Token(claims)})
	})
}

func TestSignUp(t *testing.T) {
	f := taltest.NewIssuer(t)
	eachDB(t, func(e *env) {
		closed, open := signIn(t, f, false), signIn(t, f, true)
		ana := map[string]any{"sub": "1", "aud": "tal", "preferred_username": "Ana!", "name": "Ana <A>\n",
			"email": "Ana@example.com", "email_verified": true}
		if got := e.noExchange("sign_up is off", ErrDenied, closed, ExchangeInput{Token: f.Token(ana)}); got != "denied: no account; ask the operator" &&
			!strings.Contains(got, "no account; ask the operator") {
			t.Error(got)
		}
		first := e.exchange(open, ExchangeInput{Token: f.Token(ana)})
		if first.Account != "ana" || first.ID == (format.RowID{}) {
			t.Error(first.Account)
		}
		if left := time.Until(first.Expires); left < 7*24*time.Hour-time.Minute || left > 7*24*time.Hour {
			t.Error("expires in", left)
		}
		c := e.caller(first.Token)
		if c.For != c.Principal || !c.Credentials || c.Launcher != (format.RowID{}) {
			t.Errorf("%+v", c)
		}
		// The account is there now, also where nobody may sign up.
		if again := e.exchange(closed, ExchangeInput{Token: f.Token(with(ana, "preferred_username", "bob"))}); again.Account != "ana" {
			t.Error(again.Account)
		}
		var display, shown string
		e.must(func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT p.display, m.shown FROM principals p JOIN emails m
				ON m.principal_id = p.principal_id WHERE p.name = 'ana' AND m.is_primary = 1`).Scan(&display, &shown)
		})
		if display != "Ana A" || shown != "Ana@example.com" {
			t.Errorf("%q %q", display, shown)
		}

		// An email never selects an account, and a taken one stays where it is.
		second := e.exchange(open, ExchangeInput{Token: f.Token(with(ana, "sub", "2"))})
		if second.Account != "ana-2" || e.count("emails") != 1 {
			t.Error(second.Account, e.count("emails"))
		}
		for i, c := range []struct {
			claims map[string]any
			name   string
		}{
			{map[string]any{"preferred_username": "admin"}, "admin-2"},
			{map[string]any{"email": "bob@example.org", "email_verified": "true"}, "bob"},
			{map[string]any{"preferred_username": "ORG"}, "org-2"},
		} {
			claims := maps.Clone(c.claims)
			claims["sub"], claims["aud"] = "s"+string(rune('a'+i)), "tal"
			if got := e.exchange(open, ExchangeInput{Token: f.Token(claims)}); got.Account != c.name {
				if c.name != "org-2" || got.Account != "org" {
					t.Error(got.Account, "want", c.name)
				}
			}
		}
		if e.count("emails") != 1 {
			t.Error("an address that is not verified has a row")
		}
		if got := e.exchange(open, ExchangeInput{Token: f.Token(map[string]any{"sub": "x", "aud": "tal"})}); !strings.HasPrefix(got.Account, "user-") || len(got.Account) != 11 {
			t.Error(got.Account)
		}

		// A scope and a shorter life, as in token_create.
		narrow := e.exchange(open, ExchangeInput{Token: f.Token(ana), Seconds: 60, Label: "web",
			Scope: []ScopeItem{item("*", "read")}})
		if c := e.caller(narrow.Token); c.Credentials || len(c.Layers) != 1 || c.Label != "web" || time.Until(narrow.Expires) > time.Minute {
			t.Errorf("%+v", c)
		}

		// A disabled account signs in no more.
		e.must(func(tx *sql.Tx) error {
			yes := true
			_, err := PrincipalSet(ctx, e.d, tx, e.root, PrincipalSetInput{Name: "ana", Disabled: &yes})
			return err
		})
		e.noExchange("disabled", ErrToken, open, ExchangeInput{Token: f.Token(ana)})
	})
}

// Access tokens of the identity provider on /mcp.
func TestAccessToken(t *testing.T) {
	f := taltest.NewIssuer(t)
	eachDB(t, func(e *env) {
		s := signIn(t, f, true)
		claims := func(scope string) map[string]any {
			return map[string]any{"sub": "1", "aud": "tal-mcp", "preferred_username": "ana", "scope": scope, "client_id": "editor"}
		}
		// ana signed in before.
		e.exchange(s, ExchangeInput{Token: f.Token(with(claims(""), "aud", "tal"))})
		resolve := func(scope string) (c *Caller, err error) {
			token, err := s.AccessToken(ctx, e.d, f.Token(claims(scope)))
			if err != nil {
				return nil, err
			}
			err = e.do(func(tx *sql.Tx) error { c, err = Resolve(ctx, tx, Credential{OAuth: token}, "mcp"); return err })
			return c, err
		}
		for what, token := range map[string]map[string]any{
			"an ID token":      with(claims("read"), "aud", "tal"),
			"another audience": with(claims("read"), "aud", "other"),
			"25 hours":         with(claims("read"), "exp", time.Now().Add(25*time.Hour).Unix()),
			"expired":          with(claims("read"), "exp", time.Now().Add(-time.Hour).Unix()),
		} {
			if _, err := s.AccessToken(ctx, e.d, f.Token(token)); !errors.Is(err, ErrToken) {
				t.Errorf("%s: %v", what, err)
			}
		}
		if _, err := s.AccessToken(ctx, e.d, f.Token(with(claims("read"), "sub", "2"))); !errors.Is(err, ErrToken) {
			t.Error("no account:", err)
		}

		c, err := resolve("read land openid repo_admin")
		if err != nil {
			t.Fatal(err)
		}
		if c.Label != "oauth client editor" || c.Credentials || c.TokenID != (format.RowID{}) || c.For != c.Principal ||
			len(c.Layers) != 1 || !slices.Equal(c.Layers[0][0].Rights, []string{"read", "land"}) {
			t.Errorf("%+v", c)
		}
		repo := e.repo("ana", "shop", "private", nil)
		for right, want := range map[string]bool{"read": true, "write": false, "land": true, "repo_admin": false, "rewrite": false} {
			arg := ""
			if right != "read" && right != "repo_admin" {
				arg = "refs/heads/main"
			}
			if got := e.may(c, right, arg, "", repo) == Yes; got != want {
				t.Error(right, got)
			}
		}
		for _, scope := range []string{"", "openid profile", "repo_admin"} {
			c, err := resolve(scope)
			if err != nil {
				t.Fatal(err)
			}
			if e.may(c, "read", "", "", repo) == Yes {
				t.Errorf("%q reads", scope)
			}
		}
		e.must(func(tx *sql.Tx) error {
			yes := true
			_, err := PrincipalSet(ctx, e.d, tx, e.root, PrincipalSetInput{Name: "ana", Disabled: &yes})
			return err
		})
		if _, err := resolve("read"); !errors.Is(err, ErrToken) {
			t.Error("a disabled account:", err)
		}
	})
}

// CI jobs without a stored secret.
func TestTrusts(t *testing.T) {
	f := taltest.NewIssuer(t)
	eachDB(t, func(e *env) {
		s := signIn(t, f, false)
		for kind, name := range map[string]string{"person": "bob", "group": "acme"} {
			e.account(kind, name)
		}
		e.account("service", "acme.deploy")
		e.account("service", "acme.other")
		e.account("person", "ana")
		e.grant("ana", "acme/*", "repo_admin", "")
		ana, bob := e.caller(e.login("ana")), e.caller(e.login("bob"))
		claims := map[string]string{"repository_id": "123456", "ref": "refs/heads/main"}
		good := TrustSetInput{Service: "acme.deploy", Issuer: f.URL, Claims: claims, Scope: []ScopeItem{item("*", "read")}}
		set := func(c *Caller, in TrustSetInput) (out Trust, err error) {
			err = e.do(func(tx *sql.Tx) error { out, err = s.TrustSet(ctx, tx, c, in); return err })
			return
		}
		no := func(what string, kind error, c *Caller, change func(*TrustSetInput)) {
			t.Helper()
			in := good
			change(&in)
			if _, err := set(c, in); !errors.Is(err, kind) {
				t.Errorf("%s: got %v, want %v", what, err, kind)
			}
		}
		no("without the right", ErrDenied, bob, func(*TrustSetInput) {})
		no("only a ref", format.ErrInvalid, ana, func(in *TrustSetInput) { in.Claims = map[string]string{"ref": "refs/heads/main"} })
		no("no claim", format.ErrInvalid, ana, func(in *TrustSetInput) { in.Claims = nil })
		no("an empty value", format.ErrInvalid, ana, func(in *TrustSetInput) { in.Claims = map[string]string{"sub": ""} })
		no("another issuer", format.ErrInvalid, ana, func(in *TrustSetInput) { in.Issuer = "https://elsewhere.example" })
		no("no scope", format.ErrInvalid, ana, func(in *TrustSetInput) { in.Scope = nil })
		no("credentials", format.ErrInvalid, ana, func(in *TrustSetInput) { in.Scope = []ScopeItem{item("*", "credentials")} })
		no("a person", format.ErrInvalid, ana, func(in *TrustSetInput) { in.Service = "bob" })
		no("no service", ErrNotFound, ana, func(in *TrustSetInput) { in.Service = "acme.none" })
		no("remove what is not there", ErrNotFound, ana, func(in *TrustSetInput) { in.Remove = true })

		first, err := set(ana, good)
		if err != nil {
			t.Fatal(err)
		}
		if again, err := set(ana, good); err != nil || again.ID != first.ID || e.count("trusts") != 1 {
			t.Error("set twice", err)
		}
		if first.Service != "acme.deploy" || first.CreatedBy != "ana" || string(first.Claims) != `{"ref":"refs/heads/main","repository_id":"123456"}` {
			t.Errorf("%+v %s", first, first.Claims)
		}
		list := get(e, func(tx *sql.Tx) ([]Trust, error) {
			return TrustList(ctx, tx, ana, TrustListInput{Service: "acme.deploy"})
		})
		if len(list) != 1 || list[0].ID != first.ID {
			t.Error(list)
		}
		e.refused("the list of another", ErrDenied, func(tx *sql.Tx) error {
			_, err := TrustList(ctx, tx, bob, TrustListInput{Service: "acme.deploy"})
			return err
		})

		job := map[string]any{"aud": publicURL, "sub": "job", "repository_id": "123456", "ref": "refs/heads/main", "extra": true}
		made := e.exchange(s, ExchangeInput{Token: f.Token(job), As: "acme.deploy"})
		c := e.caller(made.Token)
		if made.Account != "acme.deploy" || c.Credentials || len(c.Layers) != 1 || time.Until(made.Expires) > time.Hour {
			t.Errorf("%+v %v", c, made)
		}
		e.exchange(s, ExchangeInput{Token: f.Token(job), As: "acme.deploy", Seconds: 12 * 3600})
		e.noExchange("13 hours", format.ErrInvalid, s, ExchangeInput{Token: f.Token(job), As: "acme.deploy", Seconds: 13 * 3600})
		e.noExchange("a scope", format.ErrInvalid, s, ExchangeInput{Token: f.Token(job), As: "acme.deploy", Scope: []ScopeItem{}})

		same := e.noExchange("another ref", ErrDenied, s,
			ExchangeInput{Token: f.Token(with(job, "ref", "refs/heads/other")), As: "acme.deploy"})
		for what, in := range map[string]ExchangeInput{
			"a number":           {Token: f.Token(with(job, "repository_id", 123456)), As: "acme.deploy"},
			"a claim is missing": {Token: f.Token(with(job, "ref", nil)), As: "acme.deploy"},
			"a service without":  {Token: f.Token(job), As: "acme.other"},
			"not a service":      {Token: f.Token(job), As: "ana"},
			"no such account":    {Token: f.Token(job), As: "acme.none"},
		} {
			got := e.noExchange(what, ErrDenied, s, in)
			if strings.ReplaceAll(got, in.As, "acme.deploy") != same {
				t.Errorf("%s: %q tells more than %q", what, got, same)
			}
		}
		for what, aud := range map[string]any{"a login": "tal", "two audiences": []string{publicURL, "tal"}, "a slash": publicURL + "/"} {
			e.noExchange(what, ErrToken, s, ExchangeInput{Token: f.Token(with(job, "aud", aud)), As: "acme.deploy"})
		}

		// What is left behind when its maker goes.
		var out PrincipalSetOutput
		e.must(func(tx *sql.Tx) (err error) {
			yes := true
			out, err = PrincipalSet(ctx, e.d, tx, e.root, PrincipalSetInput{Name: "ana", Disabled: &yes})
			return err
		})
		if len(out.Trusts) != 1 || out.Trusts[0].ID != first.ID {
			t.Errorf("left %+v", out.Trusts)
		}

		in := good
		in.Remove, in.Scope = true, nil
		if _, err := set(e.root, in); err != nil || e.count("trusts") != 0 {
			t.Error("remove", err)
		}
		e.noExchange("removed", ErrDenied, s, ExchangeInput{Token: f.Token(job), As: "acme.deploy"})
	})
}
