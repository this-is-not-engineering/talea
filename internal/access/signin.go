package access

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// Sign-in: our server only checks what an outside identity provider signed
// (access.md, "Sign-in").

const (
	loginLife  = 7 * 24 * time.Hour
	jobLife    = time.Hour
	maxJobLife = 12 * time.Hour
	// Of an outside token.
	clockTolerance = time.Minute
	freshIDToken   = 10 * time.Minute
	maxOAuthLife   = 24 * time.Hour
	// A key of identities (schema.sql).
	maxSubject = 255
	// Of what is fetched from an issuer.
	fetchTime  = 10 * time.Second
	fetchBytes = 1 << 20
)

// A repeated fetch from an issuer is answered from memory for this long, if the
// answer was good. A variable only for the tests.
var fetchAgain = time.Minute

// Issuer is one entry of issuers in the configuration.
type Issuer struct {
	URL         string  `json:"url"`
	People      *People `json:"people,omitempty"`
	MCPAudience string  `json:"mcp_audience,omitempty"`
}

// People lets the persons of an issuer sign in.
type People struct {
	ClientID   string   `json:"client_id"`
	WebClients []string `json:"web_clients,omitempty"`
	SignUp     bool     `json:"sign_up,omitempty"`
}

// CheckIssuers refuses a configuration that would accept a token for another
// purpose. publicURL is the audience of a CI job.
func CheckIssuers(list []Issuer, publicURL string) error {
	seen := map[string]bool{}
	for _, i := range list {
		u, err := url.Parse(i.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("issuers: %q is not an https URL", i.URL)
		}
		if seen[i.URL] {
			return fmt.Errorf("issuers: %s is there twice", i.URL)
		}
		seen[i.URL] = true
		var clients []string
		if p := i.People; p != nil {
			clients = append([]string{p.ClientID}, p.WebClients...)
			if slices.Contains(clients, "") {
				return fmt.Errorf("issuers: %s: people has a client_id, and no client id is empty", i.URL)
			}
		}
		if a := i.MCPAudience; a != "" && (slices.Contains(clients, a) || a == publicURL) {
			return fmt.Errorf("issuers: %s: mcp_audience is no client id and not public_url", i.URL)
		}
	}
	return nil
}

// Issuers are the identity providers that the operator trusts. A nil *Issuers
// has none.
type Issuers struct {
	list      []Issuer
	publicURL string
	client    *http.Client

	mu        sync.Mutex
	providers map[string]*oidc.Provider
}

// NewIssuers takes a checked list. publicURL has no slash at its end. base makes
// the requests; nil: http.DefaultTransport.
func NewIssuers(list []Issuer, publicURL string, base http.RoundTripper) *Issuers {
	if base == nil {
		base = http.DefaultTransport
	}
	return &Issuers{list: list, publicURL: publicURL, providers: map[string]*oidc.Provider{},
		client: &http.Client{Timeout: fetchTime, Transport: &fetched{base: base, m: map[string]*fetch{}},
			// The server fetches from what the issuer names and nowhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// SignInIssuer is what `tal login` needs of one issuer.
type SignInIssuer struct {
	URL      string `json:"url"`
	ClientID string `json:"client_id"`
}

// SignIn lists the issuers at which persons sign in.
func (s *Issuers) SignIn() []SignInIssuer {
	out := []SignInIssuer{}
	if s != nil {
		for _, i := range s.list {
			if i.People != nil {
				out = append(out, SignInIssuer{i.URL, i.People.ClientID})
			}
		}
	}
	return out
}

// MCPServers lists the issuers whose access tokens /mcp takes.
func (s *Issuers) MCPServers() []string {
	var out []string
	if s != nil {
		for _, i := range s.list {
			if i.MCPAudience != "" {
				out = append(out, i.URL)
			}
		}
	}
	return out
}

func (s *Issuers) find(issuer string) *Issuer {
	if s != nil {
		for i := range s.list {
			if s.list[i].URL == issuer {
				return &s.list[i]
			}
		}
	}
	return nil
}

// fetched answers a repeated fetch from memory: the library fetches the keys of
// an issuer again for every token that it cannot verify. It holds only what
// configured issuers name.
type fetched struct {
	base http.RoundTripper
	mu   sync.Mutex
	m    map[string]*fetch
}

type fetch struct {
	mu     sync.Mutex
	at     time.Time
	status int
	header http.Header
	body   []byte
	err    error
}

func (f *fetched) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" || r.Method != http.MethodGet {
		return nil, errors.New("access: an issuer is fetched with GET over https")
	}
	f.mu.Lock()
	a := f.m[r.URL.String()]
	if a == nil {
		a = &fetch{}
		f.m[r.URL.String()] = a
	}
	f.mu.Unlock()
	start := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	// A failure is not remembered: it answers only those who waited for it.
	failed := a.err != nil || a.status != http.StatusOK
	if time.Since(a.at) >= fetchAgain || failed && a.at.Before(start) {
		a.status, a.header, a.body, a.err = f.get(r)
		a.at = time.Now()
	}
	if a.err != nil {
		return nil, a.err
	}
	return &http.Response{StatusCode: a.status, Status: fmt.Sprintf("%d %s", a.status, http.StatusText(a.status)),
		Header: a.header.Clone(), Body: io.NopCloser(bytes.NewReader(a.body)), Request: r}, nil
}

func (f *fetched) get(r *http.Request) (int, http.Header, []byte, error) {
	res, err := f.base.RoundTrip(r)
	if err != nil {
		return 0, nil, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, fetchBytes+1))
	switch {
	case err != nil:
	case len(body) > fetchBytes:
		err = errors.New("access: an issuer sent more than 1 MiB")
	// A maintenance page of status 200 is a failure too, and not remembered.
	case res.StatusCode == http.StatusOK && !json.Valid(body):
		err = errors.New("access: an issuer sent no JSON")
	}
	return res.StatusCode, res.Header, body, err
}

func (s *Issuers) provider(ctx context.Context, issuer string) (*oidc.Provider, error) {
	s.mu.Lock()
	p := s.providers[issuer]
	s.mu.Unlock()
	if p != nil {
		return p, nil
	}
	// Not the context of the request: the provider keeps it for its keys, and
	// the end of one request must not be what is remembered for a minute.
	p, err := oidc.NewProvider(oidc.ClientContext(context.WithoutCancel(ctx), s.client), issuer)
	if err != nil {
		return nil, fmt.Errorf("access: the identity provider %s: %w", issuer, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if first := s.providers[issuer]; first != nil {
		return first, nil
	}
	s.providers[issuer] = p
	return p, nil
}

// outside is a verified token of an identity provider.
type outside struct {
	issuer  *Issuer
	subject string
	aud     []string
	issued  time.Time
	expires time.Time
	claims  map[string]any
}

func (o *outside) text(claim string) string {
	s, _ := o.claims[claim].(string)
	return s
}

// verify checks the issuer, the signature and the times. A *Refused has the
// reason, which is for the log.
func (s *Issuers) verify(ctx context.Context, raw string) (*outside, error) {
	refused := func(reason string) (*outside, error) { return nil, &Refused{reason} }
	// The issuer is read without trust, to choose whose keys to ask.
	var unverified struct{ Iss string }
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return refused("not a signed JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(payload, &unverified) != nil {
		return refused("not a signed JWT")
	}
	issuer := s.find(unverified.Iss)
	if issuer == nil {
		return refused("the issuer is not configured")
	}
	p, err := s.provider(ctx, issuer.URL)
	if err != nil {
		return nil, err
	}
	t, err := p.Verifier(&oidc.Config{SkipClientIDCheck: true, SupportedSigningAlgs: []string{oidc.RS256, oidc.ES256},
		Now: func() time.Time { return time.Now().Add(-clockTolerance) }}).Verify(ctx, raw)
	if err != nil {
		// Keys that cannot be fetched say nothing about the token. The library
		// has no error to test for, so this is its text; a test holds it.
		if strings.HasPrefix(err.Error(), "failed to verify signature: fetching keys ") {
			return nil, fmt.Errorf("access: the identity provider %s: %w", issuer.URL, err)
		}
		return refused(err.Error())
	}
	out := &outside{issuer: issuer, subject: t.Subject, aud: t.Audience, issued: t.IssuedAt, expires: t.Expiry}
	if err := t.Claims(&out.claims); err != nil || !subjectForm(out.subject) {
		return refused("the claims cannot be read or name no subject")
	}
	if time.Until(out.issued) > clockTolerance {
		return refused("iat is in the future")
	}
	return out, nil
}

func subjectForm(s string) bool {
	return s != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// person is the account that (iss, sub) selects, made here if the issuer lets
// its persons sign up. An email never selects an account.
func person(ctx context.Context, tx *sql.Tx, o *outside) (*account, error) {
	var id []byte
	err := tx.QueryRowContext(ctx, `SELECT principal_id FROM identities WHERE issuer = $1 AND subject = $2`,
		o.issuer.URL, o.subject).Scan(&id)
	var a *account
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if o.issuer.People == nil || !o.issuer.People.SignUp {
			return nil, denied("no account; ask the operator")
		}
		name, err := signUpName(ctx, tx, o)
		if err != nil {
			return nil, err
		}
		if a, err = insertAccount(ctx, tx, none, "person", name, displayOf(o.text("name")), none); err != nil {
			return nil, err
		}
		if err := exec(ctx, tx, `INSERT INTO identities (issuer, subject, principal_id, created_at) VALUES ($1, $2, $3, $4)`,
			o.issuer.URL, o.subject, a.id[:], now()); err != nil {
			return nil, err
		}
		return a, Record(ctx, tx, &Caller{Principal: a.id}, none, "principal_create",
			PrincipalCreateInput{Kind: "person", Name: name, Display: a.display})
	case err != nil:
		return nil, err
	}
	a, why, err := active(ctx, tx, rowID(id))
	if err != nil {
		return nil, err
	}
	if why != "" || a.kind != "person" {
		return nil, &Refused{"the identity: " + why}
	}
	return a, nil
}

// signUpName takes preferred_username, else the part of the email before @,
// else random letters, and adds a number if the name is not free.
func signUpName(ctx context.Context, tx *sql.Tx, o *outside) (string, error) {
	clean := func(s string) string {
		s = strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
				return r
			}
			return -1
		}, strings.ToLower(s))
		s = strings.TrimLeft(s, "-")
		return s[:min(len(s), 39)]
	}
	random := func() string {
		var b [6]byte
		rand.Read(b[:])
		for i := range b {
			b[i] = 'a' + b[i]%26
		}
		return "user-" + string(b[:])
	}
	base := clean(o.text("preferred_username"))
	if base == "" {
		before, _, _ := strings.Cut(o.text("email"), "@")
		base = clean(before)
	}
	if base == "" {
		base = random()
	}
	for n := 1; ; n++ {
		name := base
		if n > 1 {
			suffix := fmt.Sprintf("-%d", n)
			name = base[:min(len(base), 39-len(suffix))] + suffix
		}
		if n > 100 {
			name = random()
		}
		err := free(ctx, tx, name)
		if err == nil {
			return name, nil
		}
		if !errors.Is(err, ErrConflict) && !errors.Is(err, format.ErrInvalid) {
			return "", err
		}
	}
}

// displayOf is the claim name without the characters that are not allowed.
func displayOf(name string) string {
	name = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || r == '<' || r == '>' || unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	for len(name) > 255 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return strings.Trim(name, " ")
}

// noteEmail keeps a verified address that no account has. One that belongs to
// somebody else is left alone.
func noteEmail(ctx context.Context, tx *sql.Tx, a *account, o *outside) error {
	email := o.text("email")
	lower := strings.ToLower(email)
	if verified, _ := o.claims["email_verified"].(bool); !verified || !isAddress(email) {
		return nil
	}
	var taken, primaries int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM emails WHERE email = $1`, lower).Scan(&taken); err != nil || taken > 0 {
		return err
	}
	// Two identities of the account may sign in at once: one address is primary.
	if err := lockAccount(ctx, tx, a.id); err != nil {
		return err
	}
	// The account may have been erased while we waited.
	var linked int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM identities WHERE issuer = $1 AND subject = $2
		AND principal_id = $3`, o.issuer.URL, o.subject, a.id[:]).Scan(&linked); err != nil {
		return err
	}
	if linked == 0 {
		return &Refused{"the identity was removed"}
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM emails WHERE principal_id = $1 AND is_primary = 1`,
		a.id[:]).Scan(&primaries); err != nil {
		return err
	}
	if err := exec(ctx, tx, `INSERT INTO emails (email, shown, principal_id, is_primary, proven_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, lower, email, a.id[:], 1-min(primaries, 1), o.issuer.URL, now()); err != nil {
		return err
	}
	return Record(ctx, tx, &Caller{Principal: a.id}, none, "email_set", EmailSetInput{Principal: a.name, Email: email})
}

// ExchangeInput is the input of token_exchange. Token is a token of the
// identity provider; with As it is that of a CI job.
type ExchangeInput struct {
	Token   string      `json:"token"`
	As      string      `json:"as,omitempty"`
	Scope   []ScopeItem `json:"scope,omitzero" jsonschema:"narrows the token of a person; without it the token has no limit of its own; a job has the scope of its trust, so leave it out with as"`
	Label   string      `json:"label,omitempty"`
	Seconds int64       `json:"seconds,omitempty"`
}

// Exchange is the operation token_exchange: a signed identity of an outside
// provider for our token. It takes d for its own transaction, because the
// verification asks the provider first.
func (s *Issuers) Exchange(ctx context.Context, d *db.DB, in ExchangeInput) (NewToken, error) {
	var out NewToken
	if err := checkLabel(in.Label); err != nil {
		return out, err
	}
	life, most := loginLife, loginLife
	if in.As != "" {
		life, most = jobLife, maxJobLife
		if in.Scope != nil {
			return out, invalid("the scope of a job is that of its trust")
		}
	}
	if in.Seconds < 0 || in.Seconds > int64(most/time.Second) {
		return out, invalid("seconds is at most %d here", int64(most/time.Second))
	}
	if in.Seconds > 0 {
		life = time.Duration(in.Seconds) * time.Second
	}
	o, err := s.verify(ctx, in.Token)
	if err != nil {
		return out, err
	}
	if in.As == "" {
		if err := s.checkPerson(o); err != nil {
			return out, err
		}
	} else if len(o.aud) != 1 || o.aud[0] != s.publicURL {
		return out, &Refused{"aud of a job is exactly public_url"}
	}
	err = d.Retry(ctx, func() error {
		return d.Tx(ctx, func(tx *sql.Tx) (err error) {
			if in.As != "" {
				out, err = jobToken(ctx, tx, o, in, time.Now().Add(life))
				return err
			}
			a, err := person(ctx, tx, o)
			if err != nil {
				return err
			}
			if err := noteEmail(ctx, tx, a, o); err != nil {
				return err
			}
			scope, err := storedScope(ctx, tx, &Caller{Principal: a.id, For: a.id}, a, false, in.Scope)
			if err != nil {
				return err
			}
			if out, err = insertToken(ctx, tx, a.id, none, scope, in.Label, a.id, time.Now().Add(life)); err != nil {
				return err
			}
			out.Account, out.Principal = a.name, a.id
			return recordExchange(ctx, tx, out, o, in)
		})
	})
	if err != nil {
		return NewToken{}, err
	}
	return out, nil
}

// checkPerson is step 3: an ID token that one of our clients was given just now.
func (s *Issuers) checkPerson(o *outside) error {
	p := o.issuer.People
	if p == nil {
		return &Refused{"no person signs in at this issuer"}
	}
	ours := func(client string) bool { return client == p.ClientID || slices.Contains(p.WebClients, client) }
	if !slices.ContainsFunc(o.aud, ours) {
		return &Refused{"aud names no client of this server"}
	}
	if azp, there := o.claims["azp"]; there {
		if client, _ := azp.(string); !ours(client) {
			return &Refused{"azp names no client of this server"}
		}
	}
	// An access token for /mcp has less than a login: it must not become one.
	if o.issuer.MCPAudience != "" && slices.Contains(o.aud, o.issuer.MCPAudience) {
		return &Refused{"an access token for /mcp is no ID token"}
	}
	// The limit of the key of identities. A job is not stored there.
	if len(o.subject) > maxSubject {
		return &Refused{"sub is too long to be the identity of a person"}
	}
	if time.Since(o.issued) > freshIDToken+clockTolerance {
		return &Refused{"iat is more than 10 minutes old or missing"}
	}
	return nil
}

// jobToken is step 6: the service of as, if one of its trusts matches.
func jobToken(ctx context.Context, tx *sql.Tx, o *outside, in ExchangeInput, expires time.Time) (NewToken, error) {
	var out NewToken
	// The same for an unknown service as for one without a matching trust.
	refused := denied("no trust lets this job act as %s", in.As)
	a, err := accountByName(ctx, tx, in.As)
	if errors.Is(err, ErrNotFound) {
		return out, refused
	}
	if err != nil {
		return out, err
	}
	if a.kind != "service" || a.disabled {
		return out, refused
	}
	type trust struct{ claims, scope string }
	rows, err := query(ctx, tx, func(r *sql.Rows) (t trust, err error) {
		err = r.Scan(&t.claims, &t.scope)
		return
	}, `SELECT claims, scope FROM trusts WHERE principal_id = $1 AND issuer = $2 ORDER BY created_at, trust_id`,
		a.id[:], o.issuer.URL)
	if err != nil {
		return out, err
	}
	for _, t := range rows {
		var claims map[string]string
		var scope []ScopeItem
		if json.Unmarshal([]byte(t.claims), &claims) != nil || json.Unmarshal([]byte(t.scope), &scope) != nil || scope == nil {
			return out, fmt.Errorf("access: a trust of %s cannot be read", a.name)
		}
		match := len(claims) > 0
		for name, want := range claims {
			// Compared as whole text; a number or a list is not text.
			got, ok := o.claims[name].(string)
			match = match && ok && got == want
		}
		if !match {
			continue
		}
		if out, err = insertToken(ctx, tx, a.id, none, scope, in.Label, a.id, expires); err != nil {
			return out, err
		}
		out.Account, out.Principal = a.name, a.id
		return out, recordExchange(ctx, tx, out, o, in)
	}
	return out, refused
}

// recordExchange writes the change of access, without the token of either side.
func recordExchange(ctx context.Context, tx *sql.Tx, t NewToken, o *outside, in ExchangeInput) error {
	in.Token = ""
	return Record(ctx, tx, &Caller{Principal: t.Principal, TokenID: t.ID}, none, "token_exchange", struct {
		ExchangeInput
		Issuer  string `json:"issuer"`
		Subject string `json:"subject"`
	}{in, o.issuer.URL, o.subject})
}

// IdentitySetInput is the input of identity_set: which outside identity signs
// in as which person.
type IdentitySetInput struct {
	Principal string `json:"principal"`
	Issuer    string `json:"issuer"`
	Subject   string `json:"subject"`
	Remove    bool   `json:"remove,omitempty"`
}

// IdentitySet is the operation identity_set: how an account that exists gets a
// sign-in, for an email never selects one. Who holds the identity is the
// account, so only server_admin can, and adding needs credentials.
func (s *Issuers) IdentitySet(ctx context.Context, tx *sql.Tx, c *Caller, in IdentitySetInput) (IdentitySetInput, error) {
	var out IdentitySetInput
	if err := notInRun(c); err != nil {
		return out, err
	}
	if err := require(ctx, tx, c, "server_admin", serverPlaces(), "the server"); err != nil {
		return out, err
	}
	if !in.Remove && !c.Credentials {
		return out, denied("a new identity needs a token that allows credentials")
	}
	if !utf8.ValidString(in.Issuer) || strings.ContainsRune(in.Issuer, 0) || !subjectForm(in.Subject) || len(in.Subject) > maxSubject {
		return out, invalid("an identity is a configured issuer and a subject of 1 to %d bytes", maxSubject)
	}
	a, err := accountByName(ctx, tx, in.Principal)
	if err != nil {
		return out, err
	}
	// An erasure that runs now ends first: nothing must stay behind it. The name
	// no longer finds the account then.
	if err := lockAccount(ctx, tx, a.id); err != nil {
		return out, err
	}
	if a, err = accountByName(ctx, tx, in.Principal); err != nil {
		return out, err
	}
	if a.kind != "person" {
		return out, invalid("%s is not a person", a.name)
	}
	// As for a token in the owner's name: with an identity the agent would sign
	// in as its owner. To remove one only takes access away.
	if !in.Remove && c.Principal != a.id && c.For == a.id {
		return out, denied("an agent cannot link an identity to its owner")
	}
	var id []byte
	err = tx.QueryRowContext(ctx, `SELECT principal_id FROM identities WHERE issuer = $1 AND subject = $2`,
		in.Issuer, in.Subject).Scan(&id)
	there := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	switch {
	case in.Remove && (!there || rowID(id) != a.id):
		return out, notFound("identity")
	case in.Remove:
		err = exec(ctx, tx, `DELETE FROM identities WHERE issuer = $1 AND subject = $2`, in.Issuer, in.Subject)
	case s.find(in.Issuer) == nil:
		return out, invalid("the issuer is not one of the configured ones")
	case there && rowID(id) != a.id:
		return out, fmt.Errorf("%w: the identity is that of another account", ErrConflict)
	case there:
		return in, nil
	default:
		err = exec(ctx, tx, `INSERT INTO identities (issuer, subject, principal_id, created_at) VALUES ($1, $2, $3, $4)`,
			in.Issuer, in.Subject, a.id[:], now())
	}
	if err != nil {
		return out, err
	}
	return in, Record(ctx, tx, c, none, "identity_set", in)
}

// ResourceMetadataPath is where a server that takes access tokens on /mcp
// publishes its protected resource metadata (RFC 9728).
const ResourceMetadataPath = "/.well-known/oauth-protected-resource/mcp"

// The rights that a scope of an access token can name.
var oauthRights = []string{"read", "write", "land", "check_request"}

// OAuthAllows tells whether the scopes of an access token reach a right.
func OAuthAllows(scopes []string, right string) bool {
	return slices.ContainsFunc(scopes, func(s string) bool { return slices.Contains(oauthRights, s) && implies(s, right) })
}

// AccessToken verifies an access token of an identity provider for /mcp. The
// result goes to Resolve. It selects an account and never makes one: else a
// client that still holds a token would undo an erasure.
func (s *Issuers) AccessToken(ctx context.Context, d *db.DB, raw string) (*OAuthToken, error) {
	o, err := s.verify(ctx, raw)
	if err != nil {
		return nil, err
	}
	if o.issuer.MCPAudience == "" || !slices.Contains(o.aud, o.issuer.MCPAudience) {
		return nil, &Refused{"aud is not mcp_audience"}
	}
	if time.Until(o.expires) > maxOAuthLife+clockTolerance {
		return nil, &Refused{"exp is more than 24 hours ahead"}
	}
	out := &OAuthToken{Scopes: strings.Fields(o.text("scope")), Client: o.text("client_id")}
	if out.Client == "" {
		out.Client = o.text("azp")
	}
	err = d.Retry(ctx, func() error {
		var id []byte
		err := d.Read.QueryRowContext(ctx, `SELECT principal_id FROM identities WHERE issuer = $1 AND subject = $2`,
			o.issuer.URL, o.subject).Scan(&id)
		out.Principal = rowID(id)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &Refused{"no account: sign in first, or the operator adds the identity"}
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}
