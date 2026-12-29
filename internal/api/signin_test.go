package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// MCP authorization: access.md, test 9. The token comes from the identity
// provider; the person is the one whose (iss, sub) it names.
func TestMCPAccessToken(t *testing.T) {
	idp := taltest.NewIssuer(t)
	each(t, func(t *testing.T, e *env) {
		const public = "https://tal.example"
		const metadata = `resource_metadata="` + public + access.ResourceMetadataPath + `"`
		tip := e.seed("private")
		e.a.PublicURL = public
		e.get(e.ana, "principal_create", obj{"kind": "person", "name": "eve", "display": ""}, nil)
		e.a.Issuers = access.NewIssuers([]access.Issuer{{URL: idp.URL, MCPAudience: "tal-mcp",
			People: &access.People{ClientID: "tal", SignUp: true}}}, public, idp.Transport())
		// ana and eve signed in before.
		e.tx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO identities (issuer, subject, principal_id, created_at)
				SELECT $1, name, principal_id, 1 FROM principals WHERE name IN ('ana', 'eve')`, idp.URL)
			return err
		})
		token := func(subject, scope string) string {
			return idp.Token(obj{"sub": subject, "preferred_username": subject, "aud": "tal-mcp", "scope": scope, "client_id": "editor"})
		}
		call := func(token, name, arguments string, header ...string) answer {
			t.Helper()
			body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + arguments + `}}`
			return e.send("POST", "/mcp", token, strings.NewReader(body),
				append([]string{"Content-Type", "application/json", "Accept", "application/json, text/event-stream"}, header...)...)
		}
		read := `{"repo":"ana/app","files":[{"path":"a.txt"}]}`
		create := `{"repo":"ana/app","parent_id":"` + tip + `","message":"m","changes":[{"path":"b.txt","text":"b\n"}]}`
		land := `{"repo":"ana/app","ref":"main","source":"` + tip + `","request_key":"k"}`

		// Without a token the client learns where to get one.
		a := call("", "file_read", read)
		e.expect(a, 401, "denied")
		if got := a.header.Get("WWW-Authenticate"); got != `Bearer `+metadata+`, scope="read"` {
			t.Error(got)
		}
		// On /v1 there are only our own tokens.
		a = e.v1(token("ana", "read"), "repo_list", `{}`)
		e.expect(a, 401, "denied")
		if got := a.header.Get("WWW-Authenticate"); got != "Bearer" {
			t.Error(got)
		}
		for what, bad := range map[string]string{
			"another audience": idp.Token(obj{"sub": "ana", "aud": "other", "scope": "read"}),
			"an ID token":      idp.Token(obj{"sub": "ana", "aud": "tal"}),
			"not a JWT":        "opaque",
		} {
			if a := call(bad, "file_read", read); a.status != 401 || !strings.Contains(a.header.Get("WWW-Authenticate"), metadata) {
				t.Errorf("%s: %d %s", what, a.status, a.body)
			}
		}

		reader := token("ana", "read openid")
		if a := call(reader, "file_read", read); a.status != 200 || !strings.Contains(a.body, "two") || strings.Contains(a.body, `"isError":true`) {
			t.Error("read", a.status, a.body)
		}
		// A missing scope is asked for by the status, for each tool that changes.
		for name, right := range map[string]string{"changeset_create": "write", "changeset_combine": "write",
			"land": "land", "ref_set": "land", "check_set": "check_request"} {
			a := call(reader, name, `{}`)
			e.expect(a, 403, "denied")
			want := `Bearer error="insufficient_scope", scope="` + right + `", ` + metadata
			if got := a.header.Get("WWW-Authenticate"); got != want {
				t.Error(name, got)
			}
		}
		// The header of a newer client names the tool; the library refuses one
		// that is not the tool of the body.
		newer := []string{"Mcp-Protocol-Version", "2026-07-28", "Mcp-Method", "tools/call", "Mcp-Name", "file_read"}
		if a := call(reader, "land", land, newer...); a.status != 400 {
			t.Error("header and body differ:", a.status, a.body)
		}
		e.expect(call(reader, "land", land, "Mcp-Name", "land"), 403, "denied")

		// With the scopes the same calls work, as the person. A missing right is a
		// result of the tool, not a 403.
		writer := token("ana", "write land")
		if a := call(writer, "changeset_create", create); a.status != 200 || strings.Contains(a.body, `"isError":true`) {
			t.Error("create", a.status, a.body)
		}
		if a := call(token("eve", "read land"), "land", land); a.status != 200 || !strings.Contains(a.body, "not_found") {
			t.Error("eve:", a.status, a.body)
		}
		// No scope of the four: nothing, and no administration through /mcp.
		nothing := token("ana", "openid repo_admin")
		if a := call(nothing, "repo_list", `{}`); a.status != 403 {
			t.Error("no scope:", a.status, a.body)
		}

		// Our own tokens work on /mcp as before.
		if a := call(e.ana, "file_read", read); a.status != 200 {
			t.Error(a.status, a.body)
		}

		// Without mcp_audience: a plain Bearer, and an access token is unknown.
		e.a.Issuers = access.NewIssuers([]access.Issuer{{URL: idp.URL}}, public, idp.Transport())
		for _, sent := range []string{"", reader} {
			a := call(sent, "file_read", read)
			e.expect(a, 401, "denied")
			if got := a.header.Get("WWW-Authenticate"); got != "Bearer" {
				t.Error(got)
			}
		}
		if log := e.log.String(); strings.Contains(log, reader) || strings.Contains(log, writer) {
			t.Error("a log line holds an access token")
		}
	})
}

// Every tool says which scope of an access token it needs.
func TestToolScopes(t *testing.T) {
	for _, o := range operations() {
		if o.text != "" && !access.OAuthAllows([]string{o.scope}, o.scope) {
			t.Errorf("%s: scope %q", o.name, o.scope)
		}
	}
}

// token_exchange needs no credential, ignores one that is sent, takes 16 KiB
// and counts for the address (access.md).
func TestTokenExchangeLimits(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.expect(e.v1("", "token_exchange", `{"token":"`+strings.Repeat("a", 16<<10)+`"}`), 413, "too_large")
		e.a.Limiter = access.NewLimiter()
		for range 60 {
			e.expect(e.v1(e.ana, "token_exchange", `{"token":"a.b.c"}`), 401, "denied")
		}
		e.expect(e.v1(e.ana, "token_exchange", `{"token":"a.b.c"}`), 429, "rate_limited")
		// The token of the caller was not the one that is limited.
		e.expect(e.v1(e.ana, "repo_list", `{}`), 200, "")
	})
}

// deaf is a provider that cannot be reached.
type deaf struct{}

func (deaf) RoundTrip(*http.Request) (*http.Response, error) { return nil, errors.New("down") }

// Calls of /mcp while the provider is down count for their address.
func TestMCPProviderDownIsLimited(t *testing.T) {
	idp := taltest.NewIssuer(t)
	each(t, func(t *testing.T, e *env) {
		const public = "https://tal.example"
		e.a.PublicURL = public
		e.a.Issuers = access.NewIssuers([]access.Issuer{{URL: idp.URL, MCPAudience: "tal-mcp"}}, public, deaf{})
		token := idp.Token(obj{"sub": "ana", "aud": "tal-mcp", "scope": "read"})
		call := func() answer {
			return e.send("POST", "/mcp", token, strings.NewReader(`{}`), "Content-Type", "application/json")
		}
		for range 60 {
			e.expect(call(), 503, "unavailable")
		}
		e.expect(call(), 429, "rate_limited")
		e.expect(e.v1(e.ana, "repo_list", `{}`), 200, "")
	})
}

// A wait of an access token ends like that of our own token: the account is read
// again.
func TestOAuthWaitReadsAgain(t *testing.T) {
	idp := taltest.NewIssuer(t)
	each(t, func(t *testing.T, e *env) {
		const public = "https://tal.example"
		tip := e.seed("private")
		e.a.PublicURL = public
		e.a.Issuers = access.NewIssuers([]access.Issuer{{URL: idp.URL, MCPAudience: "tal-mcp"}}, public, idp.Transport())
		e.tx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO identities (issuer, subject, principal_id, created_at)
				SELECT $1, 'ana', principal_id, 1 FROM principals WHERE name = 'ana'`, idp.URL)
			return err
		})
		e.get(e.ana, "check_set", obj{"repo": "ana/app", "changeset_id": tip, "name": "test", "state": "requested"}, nil)
		token := idp.Token(obj{"sub": "ana", "aud": "tal-mcp", "scope": "read"})
		disabled := time.AfterFunc(300*time.Millisecond, func() {
			if err := e.d.Tx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE principals SET disabled_at = 1 WHERE name = 'ana'`)
				return err
			}); err != nil {
				t.Error(err)
			}
		})
		defer disabled.Stop()
		a := e.send("POST", "/mcp", token, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call",`+
			`"params":{"name":"check_list","arguments":{"repo":"ana/app","rev":"main","wait_s":2}}}`),
			"Content-Type", "application/json", "Accept", "application/json, text/event-stream")
		if !strings.Contains(a.body, "token is not valid") {
			t.Error(a.status, a.body)
		}
	})
}
