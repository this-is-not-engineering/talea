package api

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/read"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

var update = flag.Bool("update", false, "write the golden files in testdata/")

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", filepath.FromSlash(name))
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != got {
		t.Errorf("%s differs. Got:\n%s\nWant:\n%s", path, got, want)
	}
}

// scrub replaces what differs from run to run: ids by their order of first
// appearance, times and cursors by their kind.
func scrub(s string) string {
	for _, r := range []struct{ pattern, name string }{
		{`tal_[a-z2-7]{58}`, "token"}, {`\b[0-9a-f]{64}\b`, "id"}, {`\b[0-9a-f]{40}\b`, "git"}, {`\b[0-9a-f]{32}\b`, "row"},
		{`\b[k-z]{32}\b`, "change"},
	} {
		seen := map[string]string{}
		s = regexp.MustCompile(r.pattern).ReplaceAllStringFunc(s, func(v string) string {
			if seen[v] == "" {
				seen[v] = fmt.Sprintf("<%s%d>", r.name, len(seen)+1)
			}
			return seen[v]
		})
	}
	for _, r := range []struct{ pattern, with string }{
		{`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`, "<id token>"},
		{`(https://127\.0\.0\.1:)\d+`, "${1}<port>"},
		{`\b[0-9a-f]{16}  `, "<short>  "},
		{`\b\d{16}\b`, "<micros>"},
		{`(changeset )[0-9a-f]{12}\b`, "${1}<short>"},
		{`\b1[6-9]\d{8}\b`, "<seconds>"},
		{`\d{4}-\d{2}-\d{2}T[0-9:.]+(Z|[+-]\d\d:\d\d)`, "<time>"},
		{`\d{4}-\d{2}-\d{2} \d{2}:\d{2} UTC`, "<minute>"},
		{`\d{4}-\d{2}-\d{2}`, "<day>"},
		{`("cursor": ")[^"]+`, "${1}<cursor>"},
		{`(more: cursor )\S+`, "${1}<cursor>"},
		{`("retry_after_ms": ?)\d+`, "${1}<ms>"},
		{`(Retry-After: )\d+`, "${1}<s>"},
		{`(/hooks/follow/)[A-Za-z0-9_-]{43}`, "${1}<hook>"},
		{`a{100,}`, "<many a>"},
	} {
		s = regexp.MustCompile(r.pattern).ReplaceAllString(s, r.with)
	}
	return s
}

func pretty(s string) string {
	var b bytes.Buffer
	if json.Indent(&b, []byte(strings.TrimSpace(s)), "", "  ") != nil {
		return s
	}
	return b.String()
}

func record(a answer, names ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d\n", a.status)
	for _, name := range append([]string{"Content-Type", "Retry-After", "WWW-Authenticate"}, names...) {
		if v := a.header.Get(name); v != "" {
			fmt.Fprintf(&b, "%s: %s\n", name, v)
		}
	}
	return b.String() + pretty(a.body) + "\n"
}

// TestGolden keeps one request and one answer for each operation and each error,
// on /v1 and over MCP (quality.md).
func TestGolden(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		vars := map[string]string{}
		fill := func(s string) string {
			for k, v := range vars {
				s = strings.ReplaceAll(s, "$"+k, v)
			}
			return s
		}
		used := map[string]bool{}
		v1 := func(name, token, op, body string) obj {
			t.Helper()
			body = fill(body)
			a := e.v1(token, op, body)
			used["v1/"+name+".txt"] = true
			golden(t, "v1/"+name+".txt", scrub("POST /v1/"+op+"\n"+pretty(body)+"\n\n"+record(a)))
			var out obj
			json.Unmarshal([]byte(a.body), &out)
			return out
		}
		call := func(name, token, tool, arguments string) {
			t.Helper()
			arguments = fill(arguments)
			a := e.tool(token, tool, arguments)
			got := record(a.answer)
			if a.status == 200 && a.text != "" {
				got = fmt.Sprintf("200 isError=%t\n%s", a.isError, a.text)
			}
			used["mcp/"+name+".txt"] = true
			golden(t, "mcp/"+name+".txt", scrub("tools/call "+tool+"\n"+pretty(arguments)+"\n\n"+got))
		}
		text := func(out obj, key string) string {
			t.Helper()
			s, ok := out[key].(string)
			if !ok {
				t.Fatalf("no %s in %v", key, out)
			}
			return s
		}

		v1("repo_create", e.ana, "repo_create", `{"repo":"ana/app"}`)

		const path = "/v1/repos/ana/app/blobs"
		up := e.send("PUT", path, e.ana, strings.NewReader("hello\n"))
		used["v1/upload.txt"] = true
		golden(t, "v1/upload.txt", scrub("PUT "+path+"\nhello\n\n"+record(up)))
		var uploaded struct {
			ContentID string `json:"content_id"`
		}
		e.must(json.Unmarshal([]byte(up.body), &uploaded))
		vars["content"] = uploaded.ContentID

		out := v1("changeset_create", e.ana, "changeset_create", `{"repo":"ana/app","parent_id":null,"message":"Add files",
			"changes":[{"path":"a.txt","content_id":"$content"},{"path":"docs/b.txt","text":"one\r\ntwo\r\n"}]}`)
		vars["tip"] = text(out, "changeset_id")
		v1("land", e.ana, "land", `{"repo":"ana/app","ref":"main","source":"$tip","request_key":"first"}`)

		v1("whoami", e.ana, "whoami", `{}`)
		v1("repo_get", e.ana, "repo_get", `{"repo":"ana/app"}`)
		v1("repo_list", e.ana, "repo_list", `{}`)
		v1("file_read", e.ana, "file_read", `{"repo":"ana/app","files":[{"path":"a.txt"},{"path":"docs/b.txt"},{"path":"none"}]}`)
		v1("dir_list", e.ana, "dir_list", `{"repo":"ana/app","limit":1}`)
		v1("changeset_get", e.ana, "changeset_get", `{"repo":"ana/app","rev":"main"}`)
		v1("draft_list", e.ana, "draft_list", `{"repo":"ana/app"}`)

		raw := e.send("GET", "/v1/repos/ana/app/raw/main/docs/b.txt", e.ana, nil)
		used["v1/raw.txt"] = true
		golden(t, "v1/raw.txt", scrub("GET /v1/repos/ana/app/raw/main/docs/b.txt\n\n"+record(raw, "Cache-Control",
			"Content-Security-Policy", "ETag", "Talea-Changeset", "X-Content-Type-Options")))

		v1("principal_create", e.ana, "principal_create", `{"kind":"person","name":"bob","display":"Bob"}`)
		v1("principal_set", e.ana, "principal_set", `{"name":"bob","display":"Bob Example"}`)
		v1("email_set", e.ana, "email_set", `{"principal":"ana","email":"ana@example.com","primary":true,"remove":false}`)
		v1("grant_set", e.ana, "grant_set", `{"principal":"bob","in":"ana/app","right":"read","expires":4000000000000000}`)
		v1("grant_list", e.ana, "grant_list", `{"principal":"bob"}`)
		e.get(e.ana, "principal_create", obj{"kind": "group", "name": "team", "display": "Team"}, nil)
		v1("member_set", e.ana, "member_set", `{"group":"team","principal":"bob"}`)
		v1("member_set-remove", e.ana, "member_set", `{"group":"team","principal":"bob","remove":true}`)
		v1("limit_set", e.ana, "limit_set", `{"principal":"bob","name":"calls_per_minute","value":5}`)

		out = v1("token_create", e.ana, "token_create",
			`{"for":"ana.reader","scope":[{"in":["ana/app"],"rights":["read"]}],"label":"reader","seconds":3600}`)
		reader := text(out, "token")
		vars["reader"] = text(out, "id")
		v1("token_list", e.ana, "token_list", `{"principal":"ana.reader"}`)
		v1("access_change_list", e.ana, "access_change_list", `{"repo":"ana/app"}`)

		call("repo_list", e.ana, "repo_list", `{}`)
		call("file_read", e.ana, "file_read", `{"repo":"ana/app","files":[{"path":"a.txt"},{"path":"docs/b.txt"}]}`)
		call("dir_list", e.ana, "dir_list", `{"repo":"ana/app","glob":"**/*.txt"}`)
		call("changeset_get", e.ana, "changeset_get", `{"repo":"ana/app","rev":"$tip"}`)
		call("changeset_create", e.ana, "changeset_create", `{"repo":"ana/app","parent_id":"$tip","message":"Change a line",
			"changes":[{"path":"docs/b.txt","edits":[{"old":"two","new":"2"}]}]}`)

		// History and branches. left and right change the same line of a.txt.
		draft := func(text string) string {
			t.Helper()
			var out struct {
				ID string `json:"changeset_id"`
			}
			e.get(e.ana, "changeset_create", obj{"repo": "ana/app", "parent_id": vars["tip"], "message": text,
				"changes": []obj{{"path": "a.txt", "edits": []obj{{"old": "hello", "new": text}}}}}, &out)
			return out.ID
		}
		vars["left"], vars["right"], vars["base"] = draft("left"), draft("right"), vars["tip"]
		call("land", e.ana, "land", `{"repo":"ana/app","ref":"main","source":"$left","dry_run":true}`)
		e.get(e.ana, "land", obj{"repo": "ana/app", "ref": "main", "source": vars["left"]}, nil)
		for _, door := range []func(string, string, string, string){
			func(n, token, op, body string) { v1(n, token, op, body) }, call,
		} {
			door("history", e.ana, "history", `{"repo":"ana/app","path":"a.txt"}`)
			door("diff", e.ana, "diff", `{"repo":"ana/app","rev":"main"}`)
			door("blame", e.ana, "blame", `{"repo":"ana/app","path":"a.txt"}`)
			door("search", e.ana, "search", `{"repo":"ana/app","pattern":"o.e"}`)
			door("ref_list", e.ana, "ref_list", `{"repo":"ana/app","contains":"$base"}`)
			door("ref_set-absent", e.ana, "ref_set", `{"repo":"ana/app","ref":"topic","expect":null,"to":null}`)
			door("error-ref-moved", e.ana, "ref_set", `{"repo":"ana/app","ref":"main","expect":null,"to":"$left"}`)
			door("error-ref-default", e.ana, "ref_set", `{"repo":"ana/app","ref":"main","expect":"$left","to":null}`)
			door("error-ref-to", e.ana, "ref_set", `{"repo":"ana/app","ref":"topic","expect":null,"to":"nowhere"}`)
			door("changeset_combine", e.ana, "changeset_combine",
				`{"repo":"ana/app","how":"rebase","source":"$right","onto":"main","resolve":[{"path":"a.txt","take":"change"}]}`)
			door("error-land-conflict", e.ana, "land", `{"repo":"ana/app","ref":"main","source":"$right"}`)
			door("error-behind", e.ana, "land", `{"repo":"ana/app","ref":"main","source":"$right","how":"exact"}`)
		}
		v1("ancestry", e.ana, "ancestry", `{"repo":"ana/app","a":"$left","b":"$right"}`)
		v1("ref_log", e.ana, "ref_log", `{"repo":"ana/app","ref":"refs/heads/main"}`)
		v1("events", e.ana, "events", `{"repo":"ana/app","limit":3}`)
		// Landed changes only: how often the calls above made a version of an
		// open one depends on the clock.
		v1("change_get", e.ana, "change_get", `{"repo":"ana/app","changeset_id":"$left"}`)
		v1("change_list", e.ana, "change_list", `{"repo":"ana/app","state":"landed"}`)
		v1("ref_set", e.ana, "ref_set", `{"repo":"ana/app","ref":"topic","expect":null,"to":"$tip"}`)
		call("ref_set", e.ana, "ref_set", `{"repo":"ana/app","ref":"refs/heads/topic2","expect":null,"to":"$tip"}`)
		v1("ref_set-delete", e.ana, "ref_set", `{"repo":"ana/app","ref":"topic","expect":"$tip","to":null}`)
		call("ref_set-delete", e.ana, "ref_set", `{"repo":"ana/app","ref":"refs/heads/topic2","expect":"$tip","to":null}`)
		v1("rule_set", e.ana, "rule_set", `{"repo":"ana/app","ref":"refs/heads/main","check":"test"}`)
		v1("rule_list", e.ana, "rule_list", `{"repo":"ana/app"}`)
		var next struct {
			ID string `json:"changeset_id"`
		}
		e.get(e.ana, "changeset_create", obj{"repo": "ana/app", "parent_id": vars["tip"], "message": "next",
			"changes": []obj{{"path": "n.txt", "text": "next\n"}}}, &next)
		vars["next"] = next.ID
		v1("error-checks_missing", e.ana, "land", `{"repo":"ana/app","ref":"main","source":"$next"}`)
		call("error-checks_missing", e.ana, "land", `{"repo":"ana/app","ref":"main","source":"$next"}`)

		// Required checks. The refused land has asked for "test" already.
		v1("check_set", e.ana, "check_set", `{"repo":"ana/app","changeset_id":"$next","name":"test","state":"requested"}`)
		v1("draft_keep", e.ana, "draft_keep", `{"repo":"ana/app","changeset_id":"$next","days":30}`)
		call("check_set", e.ana, "check_set", `{"repo":"ana/app","changeset_id":"$next","name":"test","state":"requested"}`)
		report := `{"repo":"ana/app","changeset_id":"$next","name":"test","state":"pass"}`
		v1("error-check-denied", e.ana, "check_set", report)
		call("error-check-denied", e.ana, "check_set", report)
		// A runner is an account of its own: no token of an admin reports a check.
		e.get(e.ana, "principal_create", obj{"kind": "service", "name": "ci", "display": "CI"}, nil)
		e.get(e.ana, "grant_set", obj{"principal": "ci", "in": "ana/app", "right": "check_report", "pattern": "test"}, nil)
		var runner, second struct{ Token string }
		for _, out := range []*struct{ Token string }{&runner, &second} {
			e.get(e.ana, "token_create", obj{"for": "ci", "label": "runner", "seconds": 600,
				"scope": []obj{{"in": []string{"ana/app"}, "rights": []string{"check_report"}, "checks": []string{"test"}}}}, out)
		}
		v1("claim", runner.Token, "claim", `{"name":"test","minutes":10}`)
		v1("claim-none", runner.Token, "claim", `{"name":"test","minutes":10}`)
		v1("error-claim-invalid", runner.Token, "claim", `{"name":"test","minutes":361}`)
		v1("error-check-claimed", second.Token, "check_set", report)
		call("error-check-claimed", second.Token, "check_set", report)
		v1("check_list-running", e.ana, "check_list", `{"repo":"ana/app","rev":"$next","ref":"main"}`)
		call("check_list-running", e.ana, "check_list", `{"repo":"ana/app","rev":"$next","ref":"main"}`)
		v1("check_set-fail", runner.Token, "check_set", `{"repo":"ana/app","changeset_id":"$next","name":"test","state":"fail",
			"output":"--- FAIL: TestNext\n\u001b[31mnext_test.go:7: got 1, want 2\u001b[0m\n"}`)
		v1("check_list", e.ana, "check_list", `{"repo":"ana/app","rev":"$next","ref":"main"}`)
		call("check_list", e.ana, "check_list", `{"repo":"ana/app","rev":"$next","ref":"main"}`)

		archive := e.send("GET", "/v1/repos/ana/app/archive/main.tar", e.ana, nil)
		used["v1/archive.txt"] = true
		var names []string
		for r := tar.NewReader(strings.NewReader(archive.body)); ; {
			h, err := r.Next()
			if err == io.EOF {
				break
			}
			e.must(err)
			content, err := io.ReadAll(r)
			e.must(err)
			names = append(names, h.Name+" "+strconv.Quote(string(content)))
		}
		archive.body = strings.Join(names, "\n")
		golden(t, "v1/archive.txt", scrub("GET /v1/repos/ana/app/archive/main.tar\n\n"+record(archive, "Cache-Control", "ETag",
			"Talea-Changeset", "X-Content-Type-Options")))
		again := e.send("GET", "/v1/repos/ana/app/archive/main.tar", e.ana, nil, "If-None-Match", archive.header.Get("ETag"))
		if again.status != 304 || again.body != "" {
			t.Error("archive with its ETag:", again.status, again.body)
		}
		for path, want := range map[string]int{"archive/main.tar": 401, "archive/main": 404} {
			token := ""
			if want == 404 {
				token = e.ana
			}
			if a := e.send("GET", "/v1/repos/ana/app/"+path, token, nil); a.status != want {
				t.Error(path, a.status, a.body)
			}
		}

		// The errors. Both doors get the same input.
		both := func(name, token, op, body string) {
			t.Helper()
			v1("error-"+name, token, op, body)
			call("error-"+name, token, op, body)
		}
		v1("error-invalid-json", e.ana, "repo_get", "{\"repo\":\"ana/\xe9\"}")
		call("error-invalid-json", e.ana, "file_read", "{\"repo\":\"ana/app\",\"repo\":\"ana/app\",\"files\":[]}")
		both("invalid-schema", e.ana, "file_read", `{"repo":"ana/app","revv":"main","files":[{"path":"a.txt"}]}`)
		both("invalid", e.ana, "changeset_create", `{"repo":"ana/app","parent_id":"$tip","message":"","changes":[{"path":"c","text":"c"}]}`)
		both("denied-401", "", "file_read", `{"repo":"ana/app","files":[{"path":"a.txt"}]}`)
		both("denied-403", reader, "changeset_create", `{"repo":"ana/app","parent_id":"$tip","message":"m","changes":[{"path":"c","text":"c"}]}`)
		both("not_found", e.ana, "file_read", `{"repo":"ana/none","files":[{"path":"a.txt"}]}`)
		both("conflict", e.ana, "changeset_create", `{"repo":"ana/app","parent_id":"$tip","message":"m",
			"changes":[{"path":"a.txt","text":"new","base_content_id":"`+strings.Repeat("0", 64)+`"}]}`)
		both("too_large", e.ana, "changeset_create", `{"repo":"ana/app","parent_id":"$tip","message":"`+
			strings.Repeat("a", 1<<16+1)+`","changes":[{"path":"c","text":"c"}]}`)

		v1("token_revoke", e.ana, "token_revoke", `{"token_id":"$reader","only_this":false}`)

		var slow struct{ Token string }
		e.get(e.ana, "token_create", obj{"for": "ana.slow", "label": "slow", "seconds": 600,
			"scope": []obj{{"in": []string{"ana/app"}, "rights": []string{"read"}}}}, &slow)
		e.get(e.ana, "limit_set", obj{"principal": "ana.slow", "name": "calls_per_minute", "value": 1}, nil)
		e.get(slow.Token, "repo_get", obj{"repo": "ana/app"}, nil)
		both("rate_limited", slow.Token, "repo_list", `{}`)

		// A fixed key, so that the fingerprint and the proof do not change.
		signer, err := ssh.NewSignerFromSigner(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize)))
		e.must(err)
		body, err := json.Marshal(obj{"public_key": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))),
			"label": "laptop", "seconds": 3600,
			"proof": taltest.SSHSign(t, signer, access.KeyNamespace, access.KeyProofMessage("ana", access.Host))})
		e.must(err)
		out = v1("ssh_key_add", e.ana, "ssh_key_add", string(body))
		vars["key"] = text(out, "key_id")
		v1("ssh_key_list", e.ana, "ssh_key_list", `{}`)
		v1("ssh_key_revoke", e.ana, "ssh_key_revoke", `{"key_id":"$key"}`)

		// Sign-in, with a fake issuer.
		idp := taltest.NewIssuer(t)
		e.a.Issuers = access.NewIssuers([]access.Issuer{{URL: idp.URL, People: &access.People{ClientID: "tal", SignUp: true}}},
			"https://tal.example", idp.Transport())
		vars["idp"] = idp.URL
		vars["idtoken"] = idp.Token(obj{"sub": "1", "aud": "tal", "preferred_username": "eve"})
		v1("token_exchange", "", "token_exchange", `{"token":"$idtoken","label":"web"}`)
		v1("token_exchange-refused", "", "token_exchange", `{"token":"a.b.c"}`)
		v1("principal_create-service", e.ana, "principal_create", `{"kind":"service","name":"ana.deploy","display":""}`)
		v1("trust_set", e.ana, "trust_set", `{"service":"ana.deploy","issuer":"$idp","claims":{"repository_id":"7"},
			"scope":[{"in":["ana/app"],"rights":["read"]}]}`)
		v1("trust_list", e.ana, "trust_list", `{"service":"ana.deploy"}`)
		vars["jobtoken"] = idp.Token(obj{"sub": "job", "aud": "https://tal.example", "repository_id": "7"})
		v1("token_exchange-job", "", "token_exchange", `{"token":"$jobtoken","as":"ana.deploy"}`)

		v1("identity_set", e.ana, "identity_set", `{"principal":"ana","issuer":"$idp","subject":"2"}`)

		v1("lfs_missing", e.ana, "lfs_missing", `{"repo":"ana/app"}`)

		v1("repo_fork", e.ana, "repo_fork", `{"repo":"ana/app","to":"ana/app-fork"}`)
		v1("repo_set-forks", e.ana, "repo_set", `{"repo":"ana/app","visibility":"public"}`)
		v1("repo_create-rename", e.ana, "repo_create", `{"repo":"ana/old"}`)
		v1("repo_rename", e.ana, "repo_rename", `{"repo":"ana/old","to":"ana/new"}`)
		v1("repo_set", e.ana, "repo_set", `{"repo":"ana/new","default_branch":"refs/heads/trunk","archived":true}`)
		v1("repo_delete", e.ana, "repo_delete", `{"repo":"ana/new"}`)
		v1("repo_get-deleted", e.ana, "repo_get", `{"repo":"ana/new"}`)
		v1("repo_restore", e.ana, "repo_restore", `{"repo":"ana/new"}`)

		// The API runs without a server here, so its row is made by hand.
		name := strings.Repeat("a1", 16)
		e.must(e.d.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO servers (server_id, name, addr, cert_sha256, release, disk_free, started_at, lease_until)
				VALUES ($1,$2,'one.example.com:7443',$3,1,$4,$5,$6)`, e.a.Server[:], name, make([]byte, 32),
				int64(5e9), int64(1_700_000_000_000_000), int64(1)<<62)
			return err
		}))
		vars["server"] = name
		v1("server_list", e.ana, "server_list", `{}`)
		v1("repo_place", e.ana, "repo_place", `{"repo":"ana/new","home":"$server","read_copies":2}`)
		v1("repo_place-unavailable", e.ana, "repo_place", `{"repo":"ana/new","home":"b"}`)
		v1("repo_place-invalid", e.ana, "repo_place", `{"repo":"ana/new","read_copies":6}`)

		v1("repo_create-import", e.ana, "repo_create", `{"repo":"ana/imported"}`)
		v1("import_start", e.ana, "import_start", `{"repo":"ana/imported","url":"https://example.com/team/app.git",
			"credential":{"user":"ana","password":"not in any answer"}}`)
		v1("import_get", e.ana, "import_get", `{"repo":"ana/imported"}`)
		v1("import_stop", e.ana, "import_stop", `{"repo":"ana/imported"}`)

		// The source is not asked in this test.
		v1("repo_create-follow", e.ana, "repo_create", `{"repo":"ana/followed"}`)
		const followed = `{"repo":"ana/followed","direction":"in","url":"https://example.com/team/app",
			"credential":{"user":"ana","password":"not in any answer"}}`
		v1("follow_start-unavailable", e.ana, "follow_start", followed)
		e.a.PublicURL = "https://tal.example"
		e.a.Probe = func(_ context.Context, _ *access.Caller, url string, _ *store.ImportCredential) (string, error) {
			return url + ".git", nil
		}
		v1("follow_start", e.ana, "follow_start", followed)
		v1("follow_start-conflict", e.ana, "follow_start", followed)
		v1("follow_get", e.ana, "follow_get", `{"repo":"ana/followed"}`)
		v1("repo_get-follow", e.ana, "repo_get", `{"repo":"ana/followed"}`)
		v1("follow_run", e.ana, "follow_run", `{"repo":"ana/followed"}`)
		v1("follow_stop", e.ana, "follow_stop", `{"repo":"ana/followed"}`)
		v1("follow_get-not_found", e.ana, "follow_get", `{"repo":"ana/followed"}`)
		v1("follow_start-out", e.ana, "follow_start", strings.Replace(followed, `"in"`, `"out"`, 1))
		v1("follow_switch", e.ana, "follow_switch", `{"repo":"ana/followed","direction":"in"}`)
		v1("follow_switch-conflict", e.ana, "follow_switch", `{"repo":"ana/followed","direction":"in"}`)

		v1("repo_create-removal", e.ana, "repo_create", `{"repo":"ana/leaked"}`)
		leak := e.commit(e.ana, "ana/leaked", "", "keys", map[string]string{"key.txt": "key = not-a-real-text\n"})
		e.branch("ana/leaked", "refs/heads/main", leak)
		var old read.Changeset
		e.get(e.ana, "changeset_get", obj{"repo": "ana/leaked", "rev": "main"}, &old)
		vars["old"] = old.GitID.String()
		const literals = `{"repo":"ana/leaked","literals":[{"find":"not-a-real-text"}],"reason":"ticket 1"}`
		out = v1("removal_create", e.ana, "removal_create", literals)
		vars["removal"] = text(out, "removal_id")
		v1("removal_create-conflict", e.ana, "removal_create", literals)
		v1("file_read-blocked", e.ana, "file_read", `{"repo":"ana/leaked","files":[{"path":"key.txt"}]}`)
		var id format.RowID
		e.must(id.UnmarshalText([]byte(vars["removal"])))
		err = e.a.Store.RemovalScan(ctx, id)
		e.must(err)
		out = v1("removal_get", e.ana, "removal_get", `{"removal_id":"$removal"}`)
		vars["plan"] = text(out, "plan_id")
		v1("removal_list", e.ana, "removal_list", `{"repo":"ana/leaked"}`)
		v1("removal_start", e.ana, "removal_start", `{"removal_id":"$removal","plan_id":"$plan"}`)
		v1("removal_cancel", e.ana, "removal_cancel", `{"removal_id":"$removal"}`)
		v1("git_id_lookup", e.ana, "git_id_lookup", `{"repo":"ana/leaked","ids":["$old"]}`)

		// The bytes of every file go away: nothing about the disk reaches the caller.
		e.must(filepath.WalkDir(e.dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			return os.Remove(path)
		}))
		both("unavailable", e.ana, "changeset_create", `{"repo":"ana/app","parent_id":"$tip","message":"m",
			"changes":[{"path":"a.txt","edits":[{"old":"hello","new":"bye"}]}]}`)

		// Every operation of the table has its files, and no file is left over.
		for _, o := range operations() {
			if !used["v1/"+o.name+".txt"] {
				t.Errorf("no golden file for %s on /v1", o.name)
			}
			if o.text != "" && !used["mcp/"+o.name+".txt"] {
				t.Errorf("no golden file for %s over MCP", o.name)
			}
		}
		for _, door := range []string{"v1", "mcp"} {
			entries, err := os.ReadDir(filepath.Join("testdata", door))
			e.must(err)
			for _, f := range entries {
				if !used[door+"/"+f.Name()] {
					t.Errorf("testdata/%s/%s is of no case", door, f.Name())
				}
			}
		}
	})
}

// reading.md, test 13: the size of tools/list, and the name of every field and
// the text of every tool against a saved copy.
func TestToolList(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		var res struct {
			Result struct{ Tools []json.RawMessage }
		}
		e.must(json.Unmarshal([]byte(e.rpc(e.ana, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`).body), &res))
		size := 0
		kept := instructions + "\n\n"
		for _, tool := range res.Result.Tools {
			size += len(tool)
			kept += pretty(string(tool)) + "\n"
		}
		if size > 12_000 {
			t.Errorf("tools/list has %d bytes, above 12,000", size)
		}
		t.Logf("tools/list: %d bytes", size)
		golden(t, "tools.txt", kept)
	})
}

func TestOpenAPI(t *testing.T) {
	got := OpenAPI()
	if !json.Valid(got) {
		t.Fatal("not JSON")
	}
	golden(t, "openapi.json", string(got))
}
