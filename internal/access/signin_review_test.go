package access

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// flaky is an issuer whose keys cannot be fetched while down is set, and which
// shows a page instead of them while page is set.
type flaky struct {
	base http.RoundTripper
	down atomic.Bool
	page atomic.Bool
}

func (f *flaky) RoundTrip(r *http.Request) (*http.Response, error) {
	if f.page.Load() && r.URL.Path == "/keys" {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader("<html>maintenance</html>"))}, nil
	}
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
		// Far within the minute. The library may hand the failure it just had to
		// a call that follows at once.
		back := func(after string) {
			t.Helper()
			var err error
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if _, err = s.Exchange(ctx, e.d, ExchangeInput{Token: token("1")}); err == nil || time.Now().After(deadline) {
					break
				}
			}
			if err != nil {
				t.Fatal("the provider is back after "+after+":", err)
			}
		}
		for _, broken := range []struct {
			what string
			set  *atomic.Bool
		}{
			// A page of status 200 in place of the keys is a failure too.
			{"a page", &net.page},
			{"no answer", &net.down},
		} {
			// New, so that no keys are remembered.
			s = NewIssuers(s.list, publicURL, net)
			broken.set.Store(true)
			for range 2 {
				if _, err := s.Exchange(ctx, e.d, ExchangeInput{Token: token("1")}); err == nil || errors.Is(err, ErrToken) || errors.Is(err, ErrDenied) {
					t.Fatal("the provider gives "+broken.what+":", err)
				}
			}
			broken.set.Store(false)
			back(broken.what)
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

// An agent that may use server_admin links no identity to its owner: it would
// sign in as the owner, which token_create refuses it.
func TestIdentitySetNotOfOwner(t *testing.T) {
	f := taltest.NewIssuer(t)
	eachDB(t, func(e *env) {
		s := signIn(t, f, false)
		e.account("person", "ana")
		bot := e.caller(e.create(e.root, TokenCreateInput{For: "operator.bot",
			Scope: []ScopeItem{item("*", "server_admin", "credentials")}}).Token)
		set := func(in IdentitySetInput) error {
			return e.do(func(tx *sql.Tx) error { _, err := s.IdentitySet(ctx, tx, bot, in); return err })
		}
		in := IdentitySetInput{Principal: "operator", Issuer: f.URL, Subject: "1"}
		if err := set(in); !errors.Is(err, ErrDenied) || e.count("identities") != 0 {
			t.Error("its owner:", err)
		}
		// Another person is as for token_create: server_admin is enough.
		in.Principal = "ana"
		if err := set(in); err != nil {
			t.Error("another person:", err)
		}
	})
}

// The limit of a subject is a limit of the key of identities: a CI job stores no
// identity, and its subject names a repository and a branch.
func TestJobWithALongSubject(t *testing.T) {
	f := taltest.NewIssuer(t)
	eachDB(t, func(e *env) {
		s := signIn(t, f, false)
		e.account("group", "acme")
		e.account("service", "acme.deploy")
		sub := strings.Repeat("a", 286)
		for n, claim := range []map[string]string{{"repository_id": "7"}, {"sub": sub}} {
			e.must(func(tx *sql.Tx) error {
				_, err := s.TrustSet(ctx, tx, e.root, TrustSetInput{Service: "acme.deploy", Issuer: f.URL,
					Claims: claim, Scope: []ScopeItem{item("*", "read")}})
				return err
			})
			got := e.exchange(s, ExchangeInput{As: "acme.deploy", Token: f.Token(map[string]any{
				"sub": sub, "aud": publicURL, "repository_id": "7"})})
			if got.Account != "acme.deploy" {
				t.Error(n, got.Account)
			}
		}
	})
}

// A write about a person that runs while the person is erased leaves nothing
// behind.
func TestNothingStaysOfAnErasedPerson(t *testing.T) {
	f := taltest.NewIssuer(t)
	eachDB(t, func(e *env) {
		s := signIn(t, f, false)
		during := func(name string, write func() error) error {
			done := make(chan error, 1)
			e.must(func(tx *sql.Tx) error {
				if _, err := PrincipalSet(ctx, e.d, tx, e.root, PrincipalSetInput{Name: name, Erase: true}); err != nil {
					return err
				}
				go func() { done <- write() }()
				time.Sleep(300 * time.Millisecond) // it reads before the erasure ends
				return nil
			})
			return <-done
		}
		link := func(name, subject string) error {
			return e.do(func(tx *sql.Tx) error {
				_, err := s.IdentitySet(ctx, tx, e.root, IdentitySetInput{Principal: name, Issuer: f.URL, Subject: subject})
				return err
			})
		}

		e.account("person", "ana")
		if err := during("ana", func() error { return link("ana", "1") }); !errors.Is(err, ErrNotFound) {
			t.Error("identity_set:", err)
		}
		if n := e.count("identities"); n != 0 {
			t.Error("identities:", n)
		}

		e.account("person", "carl")
		if err := during("carl", func() error {
			return e.do(func(tx *sql.Tx) error {
				_, err := EmailSet(ctx, tx, e.root, EmailSetInput{Principal: "carl", Email: "carl@example.com"})
				return err
			})
		}); !errors.Is(err, ErrNotFound) {
			t.Error("email_set:", err)
		}
		if n := e.count("emails"); n != 0 {
			t.Error("emails:", n)
		}

		e.account("person", "bob")
		if err := link("bob", "2"); err != nil {
			t.Fatal(err)
		}
		claims := map[string]any{"sub": "2", "aud": "tal"}
		e.exchange(s, ExchangeInput{Token: f.Token(claims)})
		claims["email"], claims["email_verified"] = "bob@example.com", true
		token := f.Token(claims)
		if err := during("bob", func() error {
			_, err := s.Exchange(ctx, e.d, ExchangeInput{Token: token})
			return err
		}); err == nil {
			t.Error("signed in while erased")
		}
		if n := e.count("emails"); n != 0 {
			t.Error("emails:", n)
		}
	})
}
