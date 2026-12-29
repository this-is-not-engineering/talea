package access

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// flaky is an issuer whose keys cannot be fetched while down is set.
type flaky struct {
	base http.RoundTripper
	down atomic.Bool
}

func (f *flaky) RoundTrip(r *http.Request) (*http.Response, error) {
	if f.down.Load() && r.URL.Path == "/keys" {
		return nil, errors.New("down")
	}
	return f.base.RoundTrip(r)
}

// A trust is access that lasts: like a token that outlives its maker, it needs
// credentials. Equal calls at once make one row.
func TestTrustSetCredentialsAndRace(t *testing.T) {
	f := taltest.NewIssuer(t)
	eachDB(t, func(e *env) {
		s := signIn(t, f, false)
		e.account("person", "ana")
		e.account("group", "acme")
		e.account("service", "acme.deploy")
		e.grant("ana", "acme/*", "repo_admin", "")
		text := e.login("ana")
		good := TrustSetInput{Service: "acme.deploy", Issuer: f.URL, Claims: map[string]string{"sub": "job"},
			Scope: []ScopeItem{item("*", "read")}}
		set := func(c *Caller, in TrustSetInput) error {
			return e.do(func(tx *sql.Tx) error { _, err := s.TrustSet(ctx, tx, c, in); return err })
		}
		for round := range 10 {
			c := e.caller(text)
			var all sync.WaitGroup
			for range 4 {
				all.Go(func() {
					if err := set(c, good); err != nil {
						t.Error(err)
					}
				})
			}
			all.Wait()
			if n := e.count("trusts"); n != 1 {
				t.Fatal("round", round, "rows:", n)
			}
			remove := good
			remove.Remove, remove.Scope = true, nil
			if err := set(c, remove); err != nil {
				t.Fatal(err)
			}
		}
		if err := set(e.caller(text), good); err != nil {
			t.Fatal(err)
		}

		e.exec(`UPDATE tokens SET created_at = $1`, time.Now().Add(-24*time.Hour).UnixMicro())
		old := e.caller(text)
		if err := set(old, good); !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "credentials") {
			t.Error("a login of yesterday adds a trust:", err)
		}
		// To take access away needs no new sign-in.
		remove := good
		remove.Remove, remove.Scope = true, nil
		for _, issuer := range []string{"a\x00", "\xff"} {
			bad := remove
			bad.Issuer = issuer
			if err := set(old, bad); !errors.Is(err, format.ErrInvalid) {
				t.Errorf("issuer %q: %v", issuer, err)
			}
		}
		if err := set(old, remove); err != nil || e.count("trusts") != 0 {
			t.Error("remove", err)
		}
	})
}

// An access token selects an account and never makes one.
func TestAccessTokenMakesNoAccount(t *testing.T) {
	f := taltest.NewIssuer(t)
	eachDB(t, func(e *env) {
		s := signIn(t, f, true)
		claims := map[string]any{"sub": "1", "aud": "tal-mcp", "preferred_username": "ana", "scope": "read"}
		refused := func(what string) {
			t.Helper()
			accounts := e.count("principals")
			if _, err := s.AccessToken(ctx, e.d, f.Token(claims)); !errors.Is(err, ErrToken) {
				t.Error(what, err)
			}
			if n := e.count("principals"); n != accounts {
				t.Error(what+": accounts made:", n-accounts)
			}
		}
		refused("before the first sign-in")
		e.exchange(s, ExchangeInput{Token: f.Token(with(claims, "aud", "tal"))})
		if _, err := s.AccessToken(ctx, e.d, f.Token(claims)); err != nil {
			t.Fatal(err)
		}
		e.must(func(tx *sql.Tx) error {
			_, err := PrincipalSet(ctx, e.d, tx, e.root, PrincipalSetInput{Name: "ana", Erase: true})
			return err
		})
		refused("after erase")
	})
}

// A provider that cannot be reached is not a bad token, and the failure is not
// remembered.
func TestKeysCannotBeFetched(t *testing.T) {
	f := taltest.NewIssuer(t)
	was := fetchAgain
	t.Cleanup(func() { fetchAgain = was })
	eachDB(t, func(e *env) {
		fetchAgain = time.Hour
		net := &flaky{base: f.Transport()}
		s := signIn(t, f, true)
		s = NewIssuers(s.list, publicURL, net)
		token := func(sub string) string { return f.Token(map[string]any{"sub": sub, "aud": "tal"}) }
		net.down.Store(true)
		for range 2 {
			if _, err := s.Exchange(ctx, e.d, ExchangeInput{Token: token("1")}); err == nil || errors.Is(err, ErrToken) || errors.Is(err, ErrDenied) {
				t.Fatal("the provider is down:", err)
			}
		}
		net.down.Store(false)
		// Far within the minute. The library may hand the failure it just had to
		// a call that follows at once.
		var err error
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err = s.Exchange(ctx, e.d, ExchangeInput{Token: token("1")}); err == nil || time.Now().After(deadline) {
				break
			}
		}
		if err != nil {
			t.Fatal("the provider is back:", err)
		}
		e.noExchange("a subject of 256 bytes", ErrToken, s, ExchangeInput{Token: token(strings.Repeat("a", 256))})
		e.exchange(s, ExchangeInput{Token: token(strings.Repeat("a", 255))})
	})
}

// identity_set: how an account that exists, the first administrator included,
// gets a sign-in.
func TestIdentitySet(t *testing.T) {
	f := taltest.NewIssuer(t)
	eachDB(t, func(e *env) {
		s := signIn(t, f, true)
		e.account("person", "ana")
		e.account("person", "bob")
		e.account("service", "ana.ci")
		set := func(c *Caller, in IdentitySetInput) error {
			return e.do(func(tx *sql.Tx) error { _, err := s.IdentitySet(ctx, tx, c, in); return err })
		}
		good := IdentitySetInput{Principal: "operator", Issuer: f.URL, Subject: "1"}
		no := func(what string, kind error, c *Caller, change func(*IdentitySetInput)) {
			t.Helper()
			in := good
			change(&in)
			if err := set(c, in); !errors.Is(err, kind) {
				t.Errorf("%s: got %v, want %v", what, err, kind)
			}
		}
		same := func(*IdentitySetInput) {}
		ana := e.caller(e.login("ana"))
		no("without server_admin", ErrDenied, ana, same)
		no("a service", format.ErrInvalid, e.root, func(in *IdentitySetInput) { in.Principal = "ana.ci" })
		no("no account", ErrNotFound, e.root, func(in *IdentitySetInput) { in.Principal = "eve" })
		no("another issuer", format.ErrInvalid, e.root, func(in *IdentitySetInput) { in.Issuer = "https://elsewhere.example" })
		for _, bad := range []string{"", "a\x00", "\xff", strings.Repeat("a", 256)} {
			no("subject "+bad, format.ErrInvalid, e.root, func(in *IdentitySetInput) { in.Subject = bad })
		}
		no("remove what is not there", ErrNotFound, e.root, func(in *IdentitySetInput) { in.Remove = true })

		for range 2 {
			if err := set(e.root, good); err != nil {
				t.Fatal(err)
			}
		}
		claims := map[string]any{"sub": "1", "aud": "tal", "preferred_username": "operator"}
		if got := e.exchange(s, ExchangeInput{Token: f.Token(claims)}); got.Account != "operator" {
			t.Error("signed in as", got.Account)
		}
		no("taken", ErrConflict, e.root, func(in *IdentitySetInput) { in.Principal = "bob" })
		no("remove of another", ErrNotFound, e.root, func(in *IdentitySetInput) { in.Principal, in.Remove = "bob", true })

		e.exec(`UPDATE tokens SET created_at = $1`, time.Now().Add(-24*time.Hour).UnixMicro())
		e.exec(`UPDATE tokens SET scope = 'null'`)
		old := e.caller(e.rootToken)
		no("an old login adds", ErrDenied, old, func(in *IdentitySetInput) { in.Subject = "2" })
		remove := good
		remove.Remove = true
		if err := set(old, remove); err != nil || e.count("identities") != 0 {
			t.Error("remove", err)
		}
	})
}

// Two identities of one account can sign in at once: one address is primary.
func TestOnePrimaryEmail(t *testing.T) {
	f := taltest.NewIssuer(t)
	eachDB(t, func(e *env) {
		s := signIn(t, f, false)
		for round := range 10 {
			name := "p" + string(rune('a'+round))
			e.account("person", name)
			var all sync.WaitGroup
			for _, n := range []string{"1", "2", "3"} {
				e.must(func(tx *sql.Tx) error {
					_, err := s.IdentitySet(ctx, tx, e.root, IdentitySetInput{Principal: name, Issuer: f.URL, Subject: name + n})
					return err
				})
				token := f.Token(map[string]any{"sub": name + n, "aud": "tal", "email_verified": true,
					"email": name + n + "@example.com"})
				all.Go(func() {
					if _, err := s.Exchange(ctx, e.d, ExchangeInput{Token: token}); err != nil {
						t.Error(err)
					}
				})
			}
			all.Wait()
			var primaries int
			e.must(func(tx *sql.Tx) error {
				return tx.QueryRowContext(ctx, `SELECT count(*) FROM emails m JOIN principals p
					ON p.principal_id = m.principal_id WHERE p.name = $1 AND m.is_primary = 1`, name).Scan(&primaries)
			})
			if primaries != 1 {
				t.Fatal("round", round, "primary addresses:", primaries)
			}
		}
	})
}
