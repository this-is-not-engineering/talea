package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/store"
)

func fuzzEnv(f *testing.F) *env {
	d, err := db.Open(ctx, filepath.Join(f.TempDir(), "tal.db"))
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { d.Close() })
	if err := d.Migrate(ctx); err != nil {
		f.Fatal(err)
	}
	return newEnv(f, d)
}

// serve calls the handler without a network: a fuzz function has no use of the
// helpers that report to f.
func serve(e *env, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+e.ana)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	e.a.Limiter = access.NewLimiter()
	e.a.ServeHTTP(w, r)
	return w
}

// Any JSON to any operation: an answer or an error of the fixed list, never a
// panic and never "unavailable", which a healthy server has no reason for.
func FuzzRequest(f *testing.F) {
	e := fuzzEnv(f)
	e.seed("private")
	e.a.Probe = func(_ context.Context, _ *access.Caller, url string, _ *store.ImportCredential) (string, error) {
		return url, nil
	}
	for _, o := range operations() {
		// The seeds do not lock ana out for the ones that follow.
		body := strings.ReplaceAll(strings.ReplaceAll(inputs[o.name], "$R", "ana/app"), `"name":"calls_per_minute"`, `"name":"open_drafts"`)
		f.Add(o.name, body, false)
		f.Add(o.name, body, true)
	}
	f.Fuzz(func(t *testing.T, name, body string, mcp bool) {
		o := e.a.ops[name]
		if o == nil {
			t.Skip()
		}
		path, message := "/v1/"+name, body
		if mcp {
			if o.text == "" {
				t.Skip()
			}
			path, message = "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+body+`}}`
		}
		if _, err := e.d.Write.ExecContext(ctx, `DELETE FROM limits`); err != nil {
			t.Fatal(err)
		}
		w := serve(e, path, message)
		var out struct {
			Error  json.RawMessage
			Result struct {
				Content []struct{ Text string }
			}
		}
		if w.Code == 500 || w.Code == 503 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if !mcp && w.Code != 200 {
			var failed struct{ Error struct{ Code string } }
			if err := json.Unmarshal(w.Body.Bytes(), &failed); err != nil || statuses[failed.Error.Code] == 0 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		}
		if mcp && json.Unmarshal(w.Body.Bytes(), &out) == nil && len(out.Result.Content) == 1 &&
			strings.HasPrefix(out.Result.Content[0].Text, "== unavailable") {
			t.Fatal(w.Body)
		}
	})
}

// A changed cursor is invalid, or its changeset is not found. Only a changed
// position may give a page: of data that the caller may read anyway
// (reading.md, "Size, time and cursors").
func FuzzCursor(f *testing.F) {
	const head = 2 + 32 + 8 // format, operation, changeset, hash of the inputs
	e := fuzzEnv(f)
	tip := e.seed("private")
	second := e.commit(e.ana, "ana/app", tip, "second", map[string]string{"b": "b", "c": "c"})
	type call struct {
		op, cursor string
		in         obj
	}
	cursors := []call{{op: "dir_list", in: obj{"repo": "ana/app", "rev": second, "limit": 1}}, {op: "draft_list", in: obj{"repo": "ana/app", "limit": 1}}}
	for i, c := range cursors {
		var out struct{ Cursor string }
		e.get(e.ana, c.op, c.in, &out)
		if out.Cursor == "" {
			f.Fatalf("%s gave no cursor", c.op)
		}
		cursors[i].cursor = out.Cursor
	}
	f.Add(uint16(0), byte(0xff), uint16(0), []byte(nil))
	f.Add(uint16(1), byte(1), uint16(0), []byte(nil))
	f.Add(uint16(40), byte(1), uint16(0), []byte(nil))
	f.Add(uint16(0), byte(0), uint16(1), []byte(nil))
	f.Add(uint16(0), byte(0), uint16(0), []byte("x"))
	f.Add(uint16(0), byte(0), uint16(999), []byte("not base64 !"))
	f.Fuzz(func(t *testing.T, at uint16, xor byte, cut uint16, tail []byte) {
		for _, c := range cursors {
			good, err := base64.RawURLEncoding.DecodeString(c.cursor)
			if err != nil {
				t.Fatal(err)
			}
			b := slices.Clone(good)
			b[int(at)%len(b)] ^= xor
			b = append(b[:len(b)-int(cut)%(len(b)+1)], tail...)
			if bytes.Equal(b, good) {
				continue
			}
			for _, cursor := range []string{base64.RawURLEncoding.EncodeToString(b), string(tail)} {
				if cursor == "" || cursor == c.cursor {
					continue
				}
				in := maps.Clone(c.in)
				in["cursor"] = cursor
				body, err := json.Marshal(in)
				if err != nil {
					t.Fatal(err)
				}
				w := serve(e, "/v1/"+c.op, string(body))
				samePlace := len(b) >= head && bytes.Equal(b[:head], good[:head])
				if w.Code != 400 && w.Code != 404 && !(w.Code == 200 && samePlace) {
					t.Fatalf("%s with %q: %d %s", c.op, cursor, w.Code, w.Body)
				}
			}
		}
	})
}
