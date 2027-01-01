package api

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/merge"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// inputs has one good input for each operation of the table. $R is a repository.
var inputs = map[string]string{
	"repo_list":          `{}`,
	"file_read":          `{"repo":"$R","files":[{"path":"a.txt"}]}`,
	"dir_list":           `{"repo":"$R"}`,
	"changeset_get":      `{"repo":"$R","rev":"main"}`,
	"changeset_create":   `{"repo":"$R","parent_id":null,"message":"m","changes":[{"path":"a","text":"a"}]}`,
	"draft_list":         `{"repo":"$R"}`,
	"draft_keep":         `{"repo":"$R","changeset_id":"0000000000000000000000000000000000000000000000000000000000000000","days":1}`,
	"repo_create":        `{"repo":"$R"}`,
	"repo_get":           `{"repo":"$R"}`,
	"repo_fork":          `{"repo":"$R","to":"ana/forked"}`,
	"repo_rename":        `{"repo":"$R","to":"ana/moved"}`,
	"repo_set":           `{"repo":"$R","archived":true}`,
	"repo_delete":        `{"repo":"$R"}`,
	"repo_restore":       `{"repo":"$R"}`,
	"import_start":       `{"repo":"$R","url":"https://example.com/a.git"}`,
	"import_get":         `{"repo":"$R"}`,
	"import_stop":        `{"repo":"$R"}`,
	"follow_start":       `{"repo":"$R","direction":"in","url":"https://example.com/a.git"}`,
	"follow_get":         `{"repo":"$R"}`,
	"follow_run":         `{"repo":"$R"}`,
	"follow_switch":      `{"repo":"$R","direction":"out"}`,
	"follow_stop":        `{"repo":"$R"}`,
	"check_set":          `{"repo":"$R","changeset_id":"0000000000000000000000000000000000000000000000000000000000000000","name":"test","state":"requested"}`,
	"check_list":         `{"repo":"$R","rev":"main"}`,
	"claim":              `{"name":"test","minutes":10}`,
	"whoami":             `{"repo":"$R"}`,
	"token_create":       `{"scope":[{"in":["$R"],"rights":["read"]}],"label":"l","seconds":60}`,
	"token_list":         `{"principal":"ana"}`,
	"token_revoke":       `{"token_id":"00000000000000000000000000000001","only_this":false}`,
	"principal_create":   `{"kind":"person","name":"eve","display":"Eve"}`,
	"principal_set":      `{"name":"ana","display":"x"}`,
	"member_set":         `{"group":"acme","principal":"ana"}`,
	"grant_set":          `{"principal":"ana","in":"$R","right":"read"}`,
	"grant_list":         `{"in":"$R"}`,
	"limit_set":          `{"principal":"ana","name":"calls_per_minute","value":1}`,
	"access_change_list": `{"repo":"$R"}`,
	"server_list":        `{}`,
	"repo_place":         `{"repo":"$R"}`,
	"email_set":          `{"principal":"ana","email":"eve@example.com","primary":false,"remove":false}`,
	"search":             `{"repo":"$R","pattern":"one"}`,
	"history":            `{"repo":"$R"}`,
	"diff":               `{"repo":"$R","rev":"main"}`,
	"blame":              `{"repo":"$R","path":"a.txt"}`,
	"land":               `{"repo":"$R","ref":"main","source":"0000000000000000000000000000000000000000000000000000000000000000"}`,
	"changeset_combine":  `{"repo":"$R","how":"rebase","source":"0000000000000000000000000000000000000000000000000000000000000000","onto":"main"}`,
	"ref_list":           `{"repo":"$R"}`,
	"ref_set":            `{"repo":"$R","ref":"topic","expect":null,"to":"main"}`,
	"ancestry":           `{"repo":"$R","a":"main","b":"main"}`,
	"ref_log":            `{"repo":"$R"}`,
	"change_get":         `{"repo":"$R","change_id":"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"}`,
	"change_list":        `{"repo":"$R"}`,
	"rule_set":           `{"repo":"$R","ref":"refs/heads/main","protect":true}`,
	"rule_list":          `{"repo":"$R"}`,
	"events":             `{"repo":"$R"}`,
	"token_exchange":     `{"token":"a.b.c"}`,
	"trust_set":          `{"service":"ana.none","issuer":"https://idp.example","claims":{"sub":"s"},"scope":[]}`,
	"trust_list":         `{"service":"ana.none"}`,
	"identity_set":       `{"principal":"ana","issuer":"https://idp.example","subject":"s"}`,
	"ssh_key_add":        `{"public_key":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEB","label":"l","seconds":60,"proof":""}`,
	"lfs_missing":        `{"repo":"$R"}`,
	"ssh_key_list":       `{}`,
	"ssh_key_revoke":     `{"key_id":"00000000000000000000000000000001"}`,
	"removal_create":     `{"repo":"$R","literals":[{"find":"not-a-real-text"}]}`,
	"removal_get":        `{"removal_id":"00000000000000000000000000000001"}`,
	"removal_list":       `{"repo":"$R"}`,
	"removal_start":      `{"removal_id":"00000000000000000000000000000001","plan_id":"0000000000000000000000000000000000000000000000000000000000000000"}`,
	"removal_cancel":     `{"removal_id":"00000000000000000000000000000001"}`,
	"git_id_lookup":      `{"repo":"$R","ids":[]}`,
}

func input(t testing.TB, o *operation, repo string) string {
	t.Helper()
	body, ok := inputs[o.name]
	if !ok {
		t.Fatalf("no input for %s", o.name)
	}
	return strings.ReplaceAll(body, "$R", repo)
}

// seed makes ana/app with a.txt on main and gives the changeset.
func (e *env) seed(visibility string) string {
	e.t.Helper()
	e.newRepo("ana/app", visibility)
	tip := e.commit(e.ana, "ana/app", "", "first", map[string]string{"a.txt": "one\ntwo\n"})
	e.branch("ana/app", "refs/heads/main", tip)
	return tip
}

// agent gives a token of ana's agent name with scope.
func (e *env) agent(name string, scope ...obj) string {
	e.t.Helper()
	var out struct{ Token string }
	if scope == nil {
		scope = []obj{}
	}
	e.get(e.ana, "token_create", obj{"for": "ana." + name, "scope": scope, "label": name, "seconds": 600}, &out)
	return out.Token
}

func on(repo string, rights ...string) obj { return obj{"in": []string{repo}, "rights": rights} }

func code(a answer) string {
	var out struct{ Error struct{ Code string } }
	json.Unmarshal([]byte(a.body), &out)
	return out.Error.Code
}

func (e *env) expect(a answer, status int, want string) {
	e.t.Helper()
	if a.status != status || code(a) != want {
		e.t.Errorf("got %d %s, want %d %s", a.status, a.body, status, want)
	}
}

// access.md, test 1: a nil caller is refused for every operation.
func TestNilCaller(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.seed("public")
		for _, o := range operations() {
			in, err := o.decode([]byte(input(t, o, "ana/app")))
			e.must(err)
			_, err = o.run(ctx, e.a, nil, in)
			if err == nil {
				t.Errorf("%s: answered a nil caller", o.name)
			} else if c := e.a.toError(&request{}, err).Code; c != "denied" && c != "not_found" {
				t.Errorf("%s: %v", o.name, err)
			}
		}
	})
}

// access.md, test 2: a private repository answers like a missing one, byte for
// byte, on both doors, for a token with no rights.
func TestHiddenIsMissing(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.newRepo("ana/secret", "private")
		nobody := e.agent("nothing")
		for _, o := range operations() {
			// token_create is left out: a narrow token learns from it which private
			// repositories its account can read (docs/research/build-notes.md).
			if !strings.Contains(inputs[o.name], "$R") || o.name == "token_create" {
				continue
			}
			hidden, missing := e.v1(nobody, o.name, input(t, o, "ana/secret")), e.v1(nobody, o.name, input(t, o, "ana/none"))
			if hidden.status < 400 || hidden.status != missing.status || hidden.body != missing.body {
				t.Errorf("%s: %d %s but %d %s", o.name, hidden.status, hidden.body, missing.status, missing.body)
			}
			if o.text != "" {
				h, m := e.tool(nobody, o.name, input(t, o, "ana/secret")), e.tool(nobody, o.name, input(t, o, "ana/none"))
				if !h.isError || h.text != m.text {
					t.Errorf("%s over MCP: %q but %q", o.name, h.text, m.text)
				}
			}
		}
		for _, path := range []string{"/raw/main/a.txt", "/blobs"} {
			method := "GET"
			if path == "/blobs" {
				method = "PUT"
			}
			hidden := e.send(method, "/v1/repos/ana/secret"+path, nobody, strings.NewReader("x"))
			missing := e.send(method, "/v1/repos/ana/none"+path, nobody, strings.NewReader("x"))
			if hidden.status != 404 || missing.status != 404 || hidden.body != missing.body {
				t.Errorf("%s: %d %s but %d %s", path, hidden.status, hidden.body, missing.status, missing.body)
			}
		}
	})
}

// access.md, "Where each credential is accepted".
func TestCredentials(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.seed("public")
		e.newRepo("ana/secret", "private")
		const read = `{"repo":"ana/app","files":[{"path":"a.txt"}]}`
		bad := "tal_" + strings.Repeat("a", 58)

		for _, path := range []string{"/v1/repo_list?access_token=" + e.ana, "/v1/repos/ana/app/raw/main/" + e.ana} {
			a := e.send("GET", path, e.ana, nil)
			e.expect(a, 401, "denied")
			if !strings.Contains(a.body, "in a URL") {
				t.Errorf("a token in a URL: %s", a.body)
			}
		}
		for _, header := range []string{"Basic " + e.ana, e.ana, "Bearer", "Bearer " + bad} {
			e.expect(e.send("POST", "/v1/repo_list", "", strings.NewReader(`{}`), "Authorization", header), 401, "denied")
		}
		req, err := http.NewRequest("POST", e.url+"/v1/repo_list", strings.NewReader(`{}`))
		e.must(err)
		req.Header["Authorization"] = []string{"Bearer " + e.ana, "Bearer " + e.ana}
		res, err := http.DefaultClient.Do(req)
		e.must(err)
		res.Body.Close()
		if res.StatusCode != 401 {
			t.Errorf("two credentials: %d", res.StatusCode)
		}
		e.expect(e.send("POST", "/v1/repo_list", e.ana, strings.NewReader(`{}`), "Origin", "https://elsewhere.example"), 403, "denied")
		e.expect(e.send("GET", "/v1/repo_list", e.ana, nil), 400, "invalid")
		e.expect(e.send("GET", "/v2", e.ana, nil), 404, "not_found")

		// Without a credential nothing is read, a public repository included.
		// Such calls count for the address, 60 in a minute. That is TestLimits.
		fresh := func() { e.a.Limiter = access.NewLimiter() }
		for _, o := range operations() {
			fresh()
			for _, repo := range []string{"ana/app", "ana/secret", "ana/none"} {
				e.expect(e.v1("", o.name, input(t, o, repo)), 401, "denied")
			}
		}
		e.expect(e.rpc("", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), 401, "denied")

		access.AnonymousRead = true
		defer func() { access.AnonymousRead = false }()
		for _, o := range operations() {
			fresh()
			want := 401
			if o.reads && o.name != "whoami" {
				want = 200
			}
			if o.name == "change_get" {
				want = 404 // no input can name a change: its id is random
			}
			if a := e.v1("", o.name, input(t, o, "ana/app")); a.status != want {
				t.Errorf("%s without a credential: %d %s", o.name, a.status, a.body)
			}
			if strings.Contains(inputs[o.name], "$R") {
				e.expect(e.v1("", o.name, input(t, o, "ana/secret")), 401, "denied")
				e.expect(e.v1("", o.name, input(t, o, "ana/none")), 401, "denied")
			}
		}
		fresh()
		if a := e.tool("", "file_read", read); a.status != 200 || a.isError {
			t.Errorf("anonymous file_read: %d %q", a.status, a.body)
		}
		if a := e.tool("", "repo_list", `{}`); a.text != "== ana/app  public  refs/heads/main\n" {
			t.Errorf("anonymous repo_list: %q", a.text)
		}
		for _, c := range [][2]string{{"changeset_create", `{"repo":"ana/app"}`}, {"file_read", `{"repo":"ana/secret"}`}} {
			e.expect(e.tool("", c[0], c[1]).answer, 401, "denied")
		}
		e.expect(e.rpc("", `[{"jsonrpc":"2.0","id":1,"method":"tools/list"}]`), 401, "denied")
		e.expect(e.send("GET", "/v1/repos/ana/app/raw/main/a.txt", "", nil), 200, "")
		e.expect(e.send("GET", "/v1/repos/ana/secret/raw/main/a.txt", "", nil), 401, "denied")
		e.expect(e.send("PUT", "/v1/repos/ana/app/blobs", "", strings.NewReader("x")), 401, "denied")
		// A bad credential is 401 also where none is needed.
		e.expect(e.v1(bad, "file_read", read), 401, "denied")
	})
}

// access.md, test 19, as far as step 1 goes.
func TestLimits(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.seed("private")
		// Bad tokens use up the budget of the address, not that of a good token.
		refused := 0
		for range 100 {
			a := e.v1("tal_"+strings.Repeat("a", 58), "repo_list", `{}`)
			if a.status == 429 && a.header.Get("Retry-After") != "" {
				refused++
			}
		}
		if refused != 40 {
			t.Errorf("%d of 100 calls with a bad token limited, want 40", refused)
		}
		e.expect(e.v1(e.ana, "repo_list", `{}`), 200, "")

		// An upload does not count as a call.
		for range 1000 {
			if a := e.send("PUT", "/v1/repos/ana/app/blobs", e.ana, strings.NewReader("x")); a.status != 200 {
				t.Fatalf("upload: %d %s", a.status, a.body)
			}
		}
		// Two agents cannot pass the limit of their owner.
		one, two := e.agent("one", on("ana/app", "read")), e.agent("two", on("ana/app", "read"))
		e.get(e.ana, "limit_set", obj{"principal": "ana", "name": "calls_per_minute", "value": 30}, nil)
		ok := 0
		var last answer
		for i := range 60 {
			token := one
			if i%2 == 1 {
				token = two
			}
			if last = e.v1(token, "repo_get", `{"repo":"ana/app"}`); last.status == 200 {
				ok++
			}
		}
		e.expect(last, 429, "rate_limited")
		if ok == 0 || ok > 30 || last.header.Get("Retry-After") == "" {
			t.Errorf("%d calls of two agents under a limit of 30", ok)
		}
	})
}

// access.md, "Limits": a git id that was never here counts.
func TestUnknownIDs(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		tip := e.seed("private")
		var made struct {
			Git string `json:"git_id"`
		}
		e.get(e.ana, "changeset_get", obj{"repo": "ana/app", "rev": tip}, &made)
		e.get(e.ana, "limit_set", obj{"principal": "ana", "name": "unknown_ids_per_day", "value": 2}, nil)
		read := func(rev string) answer {
			return e.v1(e.ana, "file_read", `{"repo":"ana/app","rev":"`+rev+`","files":[{"path":"a.txt"}]}`)
		}
		unknown := func(n int) string { return fmt.Sprintf("%040x", n) }
		e.expect(read(made.Git), 200, "")
		e.expect(read(unknown(1)), 404, "not_found")
		e.expect(e.v1(e.ana, "changeset_create", `{"repo":"ana/app","parent_id":null,"message":"m","changes":[{"path":"a","from":{"rev":"`+
			unknown(2)+`","path":"a.txt"}}]}`), 404, "not_found")
		e.expect(read(unknown(3)), 429, "rate_limited")
		// Now no answer about any git id, so that a guess learns nothing.
		e.expect(read(made.Git), 429, "rate_limited")
		e.expect(e.send("GET", "/v1/repos/ana/app/raw/"+made.Git+"/a.txt", e.ana, nil), 429, "rate_limited")
		e.expect(read("main"), 200, "")
		e.expect(read(tip), 200, "")
	})
}

// writing.md, test 7: what Go's decoder would repair or drop is refused.
func TestJSON(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.seed("private")
		good := `{"repo":"ana/app","parent_id":null,"message":"m","changes":[{"path":"b","text":"x"}]}`
		for name, body := range map[string]string{
			"latin-1":        strings.Replace(good, `"x"`, "\"caf\xe9\"", 1),
			"half surrogate": strings.Replace(good, `"x"`, `"\udc00"`, 1),
			"twice":          strings.Replace(good, `"message":"m"`, `"message":"m","message":"n"`, 1),
			"unknown":        strings.Replace(good, `"message"`, `"Message":"n","message"`, 1),
			"unknown inside": strings.Replace(good, `"text"`, `"txt":"y","text"`, 1),
			"nesting":        strings.Replace(good, `"x"`, strings.Repeat("[", 20000)+strings.Repeat("]", 20000), 1),
			"two values":     good + good,
			"empty":          "",
		} {
			e.expect(e.v1(e.ana, "changeset_create", body), 400, "invalid")
			a := e.tool(e.ana, "changeset_create", body)
			if a.status != 400 && !a.isError {
				t.Errorf("%s over MCP: %d %s", name, a.status, a.body)
			}
		}
		var drafts struct{ Items []any }
		e.get(e.ana, "draft_list", obj{"repo": "ana/app"}, &drafts)
		if len(drafts.Items) != 1 {
			t.Errorf("%d drafts after refused calls", len(drafts.Items))
		}
		large := `{"repo":"` + strings.Repeat("a", maxBody) + `"}`
		e.expect(e.v1(e.ana, "repo_get", large), 413, "too_large")
	})
}

// dial sends a request by hand and leaves the connection to the test.
func (e *env) dial(method, path, token string, header string, body string) *net.TCPConn {
	e.t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(e.url, "http://"))
	e.must(err)
	e.t.Cleanup(func() { conn.Close() })
	e.must(conn.SetDeadline(time.Now().Add(20 * time.Second)))
	if token != "" {
		header += "Authorization: Bearer " + token + "\r\n"
	}
	_, err = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: tal\r\nConnection: close\r\n%s\r\n%s", method, path, header, body)
	e.must(err)
	return conn.(*net.TCPConn)
}

// reply reads the whole answer, an interim 100 included.
func (e *env) reply(conn *net.TCPConn) (status, rest string) {
	e.t.Helper()
	r := bufio.NewReader(conn)
	status, err := r.ReadString('\n')
	e.must(err)
	data, err := io.ReadAll(r)
	e.must(err)
	return strings.TrimSpace(status), string(data)
}

// writing.md, test 8.
func TestUpload(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.seed("private")
		const path = "/v1/repos/ana/app/blobs"
		put := func(token, body string) answer { return e.send("PUT", path, token, strings.NewReader(body)) }
		var out struct {
			ContentID string `json:"content_id"`
			Size      int64  `json:"size"`
		}
		for _, body := range []string{"data\n", ""} {
			a := put(e.ana, body)
			e.expect(a, 200, "")
			e.must(json.Unmarshal([]byte(a.body), &out))
			if again := put(e.ana, body); strings.Split(again.body, `"expires_at"`)[0] != strings.Split(a.body, `"expires_at"`)[0] || out.Size != int64(len(body)) {
				t.Errorf("twice: %s and %s", a.body, again.body)
			}
		}
		e.must(json.Unmarshal([]byte(put(e.ana, "data\n").body), &out))

		// Chunked: a reader whose length Go cannot know.
		e.expect(e.send("PUT", path, e.ana, io.MultiReader(strings.NewReader("x"))), 400, "invalid")
		e.expect(e.send("PUT", path, e.ana, strings.NewReader("x"), "Content-Encoding", "gzip"), 400, "invalid")

		// Every refusal comes before the body: the client that waits for 100
		// gets the answer instead.
		waits := func(token string, size int64) (string, string) {
			header := fmt.Sprintf("Content-Length: %d\r\nExpect: 100-continue\r\n", size)
			return e.reply(e.dial("PUT", path, token, header, ""))
		}
		for _, c := range []struct {
			token  string
			size   int64
			status string
		}{
			{e.ana, store.MaxObject + 1, "HTTP/1.1 413"},
			{"", 10, "HTTP/1.1 401"},
			{"tal_" + strings.Repeat("a", 58), 10, "HTTP/1.1 401"},
			{e.agent("reader", on("ana/app", "read")), 10, "HTTP/1.1 403"},
		} {
			if status, rest := waits(c.token, c.size); !strings.HasPrefix(status, c.status) {
				t.Errorf("want %s, got %s %s", c.status, status, rest)
			}
		}

		// Cut in the middle.
		conn := e.dial("PUT", path, e.ana, "Content-Length: 10\r\n", "12345")
		e.must(conn.CloseWrite())
		if status, rest := e.reply(conn); !strings.HasPrefix(status, "HTTP/1.1 400") {
			t.Errorf("cut: %s %s", status, rest)
		}
		// Silent. The answer ends the connection.
		uploadIdle = 200 * time.Millisecond
		defer func() { uploadIdle = 60 * time.Second }()
		start := time.Now()
		status, rest := e.reply(e.dial("PUT", path, e.ana, "Content-Length: 10\r\n", "12345"))
		if !strings.HasPrefix(status, "HTTP/1.1 400") || time.Since(start) > 10*time.Second {
			t.Errorf("silent: %s %s", status, rest)
		}
		uploadIdle = 60 * time.Second

		freeShare = func(string) (float64, error) { return 0.04, nil }
		a := put(e.ana, "x")
		freeShare = diskFree
		e.expect(a, 503, "unavailable")
		if a.header.Get("Retry-After") == "" {
			t.Error("a full disk without Retry-After")
		}

		// The bytes of another account, and bytes after their 24 hours.
		use := func(token string) answer {
			return e.v1(token, "changeset_create", `{"repo":"ana/app","parent_id":null,"message":"m","changes":[{"path":"u","content_id":"`+out.ContentID+`"}]}`)
		}
		if a := use(e.agent("writer", on("ana/app", "read", "write"))); a.status != 400 || !strings.Contains(a.body, "not_uploaded") {
			t.Errorf("another account: %d %s", a.status, a.body)
		}
		e.expect(use(e.ana), 200, "")
		e.tx(func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE uploads SET expires_at=1`)
			return err
		})
		a = e.v1(e.ana, "changeset_create", `{"repo":"ana/app","parent_id":null,"message":"later","changes":[{"path":"v","content_id":"`+out.ContentID+`"}]}`)
		if a.status != 400 || !strings.Contains(a.body, "not_uploaded") {
			t.Errorf("after 24 hours: %d %s", a.status, a.body)
		}

		e.get(e.ana, "limit_set", obj{"principal": "ana", "name": "upload_bytes_per_day", "value": 1}, nil)
		e.expect(put(e.ana, "x"), 429, "rate_limited")
	})
}

// latinName adds a file whose name is not UTF-8 to a changeset. git brings such
// names; changeset_create makes none.
func (e *env) latinName(parent string) string {
	e.t.Helper()
	var p format.ID
	e.must(p.UnmarshalText([]byte(parent)))
	var caller *access.Caller
	var repo *store.Repo
	e.tx(func(tx *sql.Tx) (err error) {
		if caller, err = access.Resolve(ctx, tx, access.Credential{Token: e.ana}, "http"); err != nil {
			return err
		}
		repo, err = store.FindRepo(ctx, tx, "ana/app")
		return err
	})
	const data = "latin name\n"
	content, err := e.s.WriteContent(ctx, repo.Access.ID, strings.NewReader(data), int64(len(data)), store.MaxContent)
	e.must(err)
	who := format.Ident{Name: "a", Email: "a@example.com", Time: 1_700_000_000}
	tail, err := format.NewTail(who, who, "latin")
	e.must(err)
	out, err := e.s.StoreChangeset(ctx, store.NewChangeset{Repo: repo.Access.ID, Caller: caller, Via: "http",
		Parents: []format.ID{p}, Tail: tail, Contents: []*store.Content{content},
		Changes: []format.Change{{Path: []byte("caf\xe9"), Mode: format.ModeFile, Blob: content.ID}}})
	e.must(err)
	out.Cleanup()
	return out.ID.String()
}

// reading.md, test 11.
func TestRaw(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.newRepo("ana/app", "private")
		var made struct {
			ID string `json:"changeset_id"`
		}
		e.get(e.ana, "changeset_create", obj{"repo": "ana/app", "parent_id": nil, "message": "m", "changes": []obj{
			{"path": "d/a.html", "text": "<script>alert(1)</script>\n"},
			{"path": "bin", "text": "a\x00b"},
			{"path": "link", "text": "d/a.html", "mode": "link"},
		}}, &made)
		e.branch("ana/app", "refs/heads/feature/x", e.latinName(made.ID))
		get := func(token, rest string, header ...string) answer {
			return e.send("GET", "/v1/repos/ana/app/raw/feature%2Fx/"+rest, token, nil, header...)
		}
		a := get(e.ana, "d/a.html")
		tip := a.header.Get("Talea-Changeset")
		if a.status != 200 || a.header.Get("Content-Type") != "text/plain; charset=utf-8" || len(tip) != 64 ||
			a.header.Get("Content-Security-Policy") != "sandbox; default-src 'none'" || a.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("html: %d %v", a.status, a.header)
		}
		tag := a.header.Get("ETag")
		if a = get(e.ana, "d/a.html", "If-None-Match", tag); a.status != 304 || a.body != "" {
			t.Errorf("not modified: %d", a.status)
		}
		// The right is asked before the tag.
		e.expect(get(e.agent("nothing"), "d/a.html", "If-None-Match", tag), 404, "not_found")
		if a = get(e.ana, "d/a.html", "Range", "bytes=1-6"); a.status != 206 || a.body != "script" {
			t.Errorf("range: %d %q", a.status, a.body)
		}
		if a = get(e.ana, "d/a.html", "Range", "bytes=0-1,3-4"); a.status != 200 || len(a.body) != 26 {
			t.Errorf("two ranges: %d %q", a.status, a.body)
		}
		if a = get(e.ana, "bin"); a.body != "a\x00b" || a.header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("binary: %q %v", a.body, a.header)
		}
		if a = get(e.ana, "caf%E9"); a.body != "latin name\n" {
			t.Errorf("a name that is not UTF-8: %d %q", a.status, a.body)
		}
		if a = get(e.ana, "link"); a.body != "d/a.html" || a.header.Get("Talea-Mode") != "link" {
			t.Errorf("link: %q %v", a.body, a.header)
		}
		head := e.send("HEAD", "/v1/repos/ana/app/raw/"+tip+"/d/a.html", e.ana, nil)
		if head.status != 200 || head.header.Get("ETag") != tag || head.body != "" {
			t.Errorf("HEAD: %d %v", head.status, head.header)
		}
		for _, rest := range []string{"d", "none", "d%2F..%2Fbin"} {
			if a = get(e.ana, rest); a.status != 404 && a.status != 400 || a.header.Get("ETag") != "" || code(a) == "" {
				t.Errorf("%s: %d %s", rest, a.status, a.body)
			}
		}
	})
}

// writing.md, test 9, without land, which is not in step 1: an agent with only
// the MCP tools and a standard client changes three files of a CRLF repository,
// one of them after a wrong first old.
func TestAgent(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.newRepo("ana/app", "private")
		tip := e.commit(e.ana, "ana/app", "", "first", map[string]string{
			".gitattributes": "*.go text eol=crlf\n", "a.go": "package a\nvar x = 1\n",
			"b.txt": "one\r\ntwo\r\n", "c.txt": "red\r\ngreen\r\n",
		})
		e.branch("ana/app", "refs/heads/main", tip)
		token := e.agent("coder", on("ana/app", "read", "write"))
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.url + "/mcp",
			HTTPClient: &http.Client{Transport: bearer(token)}, DisableStandaloneSSE: true}, nil)
		e.must(err)
		defer session.Close()
		if !strings.HasPrefix(session.InitializeResult().Instructions, "Source control server.") {
			t.Error("no instructions")
		}
		tools, err := session.ListTools(ctx, nil)
		e.must(err)
		if len(tools.Tools) != 15 {
			t.Errorf("%d tools", len(tools.Tools))
		}
		call := func(name string, arguments obj) (string, bool) {
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
			e.must(err)
			return res.Content[0].(*mcp.TextContent).Text, res.IsError
		}
		read, _ := call("file_read", obj{"repo": "ana/app", "files": []obj{{"path": "a.go"}, {"path": "b.txt"}, {"path": "c.txt"}}})
		if !strings.Contains(read, tip) || !strings.Contains(read, "2\ttwo\n") {
			t.Fatalf("read: %s", read)
		}
		edit := func(path, old, new string) obj { return obj{"path": path, "edits": []obj{{"old": old, "new": new}}} }
		create := func(third string) (string, bool) {
			return call("changeset_create", obj{"repo": "ana/app", "parent_id": tip, "message": "Three files", "changes": []obj{
				edit("a.go", "var x = 1", "var x = 2"), edit("b.txt", "one\ntwo", "1\n2"), edit("c.txt", third, "blue")}})
		}
		if text, failed := create("yellow"); !failed || !strings.Contains(text, "old_not_found") {
			t.Fatalf("wrong old: %s", text)
		}
		text, failed := create("green")
		if failed || !strings.HasPrefix(text, "== draft ") {
			t.Fatalf("create: %s", text)
		}
		draft := strings.TrimSuffix(strings.Fields(text)[2], ",")
		for path, want := range map[string]string{"a.go": "package a\nvar x = 2\n", "b.txt": "1\r\n2\r\n", "c.txt": "red\r\nblue\r\n"} {
			if a := e.send("GET", "/v1/repos/ana/app/raw/"+draft+"/"+path, e.ana, nil); a.body != want {
				t.Errorf("%s: %q, want %q", path, a.body, want)
			}
		}
	})
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

// access.md, "Records".
func TestLog(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.seed("private")
		e.v1(e.ana, "changeset_get", `{"repo":"ana/app","rev":"main"}`)
		e.v1(e.ana, "repo_get", `{"repo":"`+e.ana+`"}`)
		e.tool(e.ana, e.ana, `{}`)
		var lines []obj
		for _, l := range strings.Split(strings.TrimSpace(e.log.String()), "\n") {
			var m obj
			e.must(json.Unmarshal([]byte(l), &m))
			lines = append(lines, m)
		}
		got := lines[len(lines)-3]
		for _, key := range []string{"time", "account", "launched_by", "token_id", "operation", "repo", "revision", "result", "bytes", "duration_ms", "address"} {
			if _, ok := got[key]; !ok {
				t.Errorf("no %s in %v", key, got)
			}
		}
		if got["operation"] != "changeset_get" || got["repo"] != "ana/app" || got["revision"] != "main" || got["result"] != "ok" ||
			got["address"] != "127.0.0.1" || got["bytes"].(float64) == 0 || got["account"] == "" {
			t.Errorf("line: %v", got)
		}
	})
}

// What a package below says about its own failure never reaches a caller.
func TestInternalErrorsStayInside(t *testing.T) {
	a := &api{}
	secret := "/var/lib/tal/secret"
	for _, err := range []error{
		errors.New(secret),
		fmt.Errorf("%w: %s", db.ErrUnavailable, secret),
		fmt.Errorf("%w: %s", format.ErrDamaged, secret),
		&fs.PathError{Op: "open", Path: secret, Err: fs.ErrNotExist},
		fmt.Errorf("%w: %w", access.ErrNotFound, &fs.PathError{Op: "open", Path: secret, Err: fs.ErrNotExist}),
		&merge.Error{Code: errors.New("x"), Message: secret},
	} {
		e := a.toError(&request{}, err)
		if e.Code != "unavailable" || e.status != 503 || !e.Retry || strings.Contains(e.Message+fmt.Sprint(e.Details), "secret") || e.cause == "" {
			t.Errorf("%v: %+v", err, e)
		}
	}
	for err, want := range map[error]string{
		store.ErrBlocked:                           "unavailable",
		access.ErrToken:                            "denied",
		&store.LimitError{Limit: "l", Max: 2}:      "rate_limited",
		&store.RemovedError{}:                      "denied",
		&store.NotFullID{}:                         "invalid",
		fmt.Errorf("%w: x", format.ErrTooLarge):    "too_large",
		fmt.Errorf("%w: x", access.ErrConflict):    "conflict",
		fmt.Errorf("%w: x", access.ErrRateLimited): "rate_limited",
	} {
		if e := a.toError(&request{}, err); e.Code != want {
			t.Errorf("%v: %+v", err, e)
		}
	}
}

// A fault of the program is an answer without its text, on both doors, and the
// server goes on.
func TestPanic(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.a.ops["repo_list"].run = func(context.Context, *api, *access.Caller, any) (any, error) { panic("secret") }
		e.a.ops["dir_list"].run = func(context.Context, *api, *access.Caller, any) (any, error) { return panics{}, nil }
		a := e.v1(e.ana, "repo_list", `{}`)
		e.expect(a, 503, "unavailable")
		for _, text := range []string{a.body, e.tool(e.ana, "repo_list", `{}`).text,
			e.tool(e.ana, "dir_list", `{"repo":"ana/app"}`).text} {
			if !strings.Contains(text, "the server cannot answer now") || strings.Contains(text, "secret") {
				t.Errorf("answer: %s", text)
			}
		}
		if !strings.Contains(e.log.String(), "panic: secret") {
			t.Error("the log does not tell of the panic")
		}
	})
}

type panics struct{}

func (panics) Text() string { panic("secret") }

// Two fields of repo_list are for /v1 only, and no result of a tool is above
// 24 KiB (reading.md).
func TestToolLimits(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		tip := e.seed("private")
		e.expect(e.v1(e.ana, "repo_list", `{"limit":1,"deleted":false}`), 200, "")
		if a := e.tool(e.ana, "repo_list", `{"limit":1}`); !a.isError {
			t.Errorf("limit over MCP: %s", a.text)
		}
		var changes []obj
		for i := range 2000 {
			changes = append(changes, obj{"path": fmt.Sprintf("dir-%040d/file", i), "text": "x"})
		}
		data, err := json.Marshal(obj{"repo": "ana/app", "parent_id": tip, "message": strings.Repeat("m", 1<<16), "changes": changes})
		e.must(err)
		made := e.tool(e.ana, "changeset_create", string(data))
		if made.isError || len(made.text) > errorText {
			t.Fatalf("changeset_create: %d bytes, %.200s", len(made.text), made.text)
		}
		id := strings.TrimSuffix(strings.Fields(made.text)[2], ",")
		if a := e.tool(e.ana, "changeset_get", `{"repo":"ana/app","rev":"`+id+`"}`); a.isError || len(a.text) > errorText {
			t.Errorf("changeset_get: %d bytes", len(a.text))
		}
	})
}
