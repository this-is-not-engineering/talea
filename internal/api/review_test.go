package api

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
)

// A client that takes no byte of an answer does not keep its place for ever.
func TestSlowReader(t *testing.T) {
	sendIdle = 300 * time.Millisecond
	defer func() { sendIdle = time.Minute }()
	each(t, func(t *testing.T, e *env) {
		e.seed("private")
		a := e.send("PUT", "/v1/repos/ana/app/blobs", e.ana, strings.NewReader(strings.Repeat("x", 32<<20)))
		e.expect(a, 200, "")
		id := strings.Split(a.body, `"`)[3]
		var out struct {
			ID string `json:"changeset_id"`
		}
		e.get(e.ana, "changeset_create", obj{"repo": "ana/app", "parent_id": nil, "message": "large",
			"changes": []obj{{"path": "big", "content_id": id}}}, &out)

		conn := e.dial("GET", "/v1/repos/ana/app/raw/"+out.ID+"/big", e.ana, "", "")
		e.must(conn.SetReadBuffer(4 << 10))
		// The line of the request is written when the handler has ended.
		for end := time.Now().Add(10 * time.Second); !strings.Contains(e.log.String(), `"operation":"raw"`); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the answer to a silent reader did not end")
			}
		}
	})
}

// JSON-RPC batches would give many answers, none of them counted, for one request.
func TestBatch(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		var b []string
		for i := range 100 {
			b = append(b, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/list"}`, i))
		}
		for _, body := range []string{"[" + strings.Join(b, ",") + "]", " \n[" + b[0] + "]"} {
			e.expect(e.rpc(e.ana, body), 400, "invalid")
		}
	})
}

// A name that was rebound to the server gives a page an Origin and a Host that
// agree. Without a token nothing else stops it.
func TestRebinding(t *testing.T) {
	defer func() { access.AnonymousRead = false }()
	each(t, func(t *testing.T, e *env) {
		access.AnonymousRead = true
		e.seed("public")
		post := func(token, path, origin, host string) int {
			t.Helper()
			body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"repo_list","arguments":{}}}`
			if path != "/mcp" {
				body = `{}`
			}
			r, err := http.NewRequest("POST", e.url+path, strings.NewReader(body))
			e.must(err)
			r.Host = host
			r.Header.Set("Origin", origin)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			res, err := http.DefaultClient.Do(r)
			e.must(err)
			defer res.Body.Close()
			io.Copy(io.Discard, res.Body)
			return res.StatusCode
		}
		for _, path := range []string{"/mcp", "/v1/repo_list"} {
			if got := post("", path, "http://evil.test:8080", "evil.test:8080"); got != 403 {
				t.Error(path, "rebound name", got)
			}
			for _, host := range []string{"tal.example", "localhost:8080", "127.0.0.1:8080", "[::1]:8080"} {
				if got := post("", path, "http://"+host, host); got != 200 {
					t.Error(path, host, got)
				}
			}
		}
	})
}

// A token is redacted before the line is cut, so that no part of it stays.
func TestLongNamesInTheLog(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.tool(e.ana, strings.Repeat("x", 50)+e.ana, `{}`)
		long := strings.Repeat("r", 1<<20)
		e.v1(e.ana, "repo_get", `{"repo":"`+long+`"}`)
		log := e.log.String()
		if strings.Contains(log, e.ana[4:30]) {
			t.Error("a part of a token is in the log")
		}
		if len(log) > 10_000 {
			t.Error("bytes of log", len(log))
		}
	})
}

// A tool call that the SDK refuses for its arguments counts, as over /v1.
func TestRefusedArgumentsCount(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.get(e.ana, "limit_set", obj{"principal": "ana", "name": "calls_per_minute", "value": 3}, nil)
		var last toolAnswer
		for range 5 {
			last = e.tool(e.ana, "file_read", `{"nonsense":1}`)
		}
		if !strings.Contains(last.body, "rate_limited") {
			t.Error(last.body)
		}
	})
}
