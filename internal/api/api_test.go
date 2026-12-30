package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

var ctx = context.Background()

func TestMain(m *testing.M) {
	access.Host = "tal.example"
	code := m.Run()
	taltest.StopPostgres()
	os.Exit(code)
}

// syncBuffer holds the request log of a test.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

var testServer = format.RowID{1}

// shownCopy stands for the git copies of a server: it shows the events of a
// move at once. The git side is tested in gitcopy and in cmd/tal.
type shownCopy struct{ s *store.Store }

func (shownCopy) Bring(context.Context, format.RowID, bool, ...format.ID) (func(), error) {
	return nil, nil
}

func (c shownCopy) Sync(ctx context.Context, repo format.RowID, _ int64) error {
	epoch, err := c.s.Epoch(ctx, repo, testServer)
	if err != nil {
		return err
	}
	last, _, _, err := c.s.Hidden(ctx, repo)
	if err != nil {
		return err
	}
	return c.s.ShowEvents(ctx, repo, epoch, last)
}

// env is one server with the account ana, who administers it.
type env struct {
	t   testing.TB
	d   *db.DB
	s   *store.Store
	a   *api
	url string
	dir string
	ana string // her token
	log *syncBuffer
}

func each(t *testing.T, f func(t *testing.T, e *env)) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d, err := db.Open(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		f(t, newEnv(t, d))
	})
}

func newEnv(t testing.TB, d *db.DB) *env {
	e := &env{t: t, d: d, dir: t.TempDir(), log: &syncBuffer{}}
	e.s = store.New(d, e.dir)
	e.a = newAPI(Config{DB: d, Store: e.s, Limiter: access.NewLimiter(), DataDir: e.dir, Server: testServer, Copies: shownCopy{e.s}, CredentialKey: make([]byte, 32),
		Key: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize)),
		Log: slog.New(slog.NewJSONHandler(e.log, nil))})
	server := httptest.NewServer(e.a)
	e.url = server.URL
	e.tx(func(tx *sql.Tx) (err error) {
		e.ana, err = access.Init(ctx, tx, "ana", "Ana Example")
		return err
	})
	t.Cleanup(func() {
		server.Close()
		// No line of the log holds a token (access.md, test 20).
		if found := tokenInText.FindString(e.log.String()); found != "" {
			t.Error("the log holds a token")
		}
	})
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) tx(f func(tx *sql.Tx) error) {
	e.t.Helper()
	e.must(e.d.Retry(ctx, func() error { return e.d.Tx(ctx, f) }))
}

type answer struct {
	status int
	header http.Header
	body   string
}

// send makes one request. An empty token sends no credential.
func (e *env) send(method, path, token string, body io.Reader, header ...string) answer {
	e.t.Helper()
	req, err := http.NewRequest(method, e.url+path, body)
	e.must(err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	e.must(err)
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	e.must(err)
	return answer{res.StatusCode, res.Header, string(data)}
}

func (e *env) v1(token, op, body string) answer {
	e.t.Helper()
	return e.send("POST", "/v1/"+op, token, strings.NewReader(body), "Content-Type", "application/json")
}

// get is v1 for a call that must succeed; out takes the answer.
func (e *env) get(token, op string, in any, out any) {
	e.t.Helper()
	data, err := json.Marshal(in)
	e.must(err)
	a := e.v1(token, op, string(data))
	if a.status != 200 {
		e.t.Fatalf("%s: %d %s", op, a.status, a.body)
	}
	if out != nil {
		e.must(json.Unmarshal([]byte(a.body), out))
	}
}

type obj = map[string]any

func (e *env) newRepo(name, visibility string) {
	e.t.Helper()
	e.get(e.ana, "repo_create", obj{"repo": name, "visibility": visibility}, nil)
}

// commit makes a draft of files and gives its id.
func (e *env) commit(token, repo, parent, message string, files map[string]string) string {
	e.t.Helper()
	var changes []obj
	for path, content := range files {
		changes = append(changes, obj{"path": path, "text": content})
	}
	in := obj{"repo": repo, "parent_id": nil, "message": message, "changes": changes}
	if parent != "" {
		in["parent_id"] = parent
	}
	var out struct {
		ID string `json:"changeset_id"`
	}
	e.get(token, "changeset_create", in, &out)
	return out.ID
}

// branch sets a ref. Step 1 has no operation that moves one.
func (e *env) branch(repo, name, changeset string) {
	e.t.Helper()
	var id format.ID
	e.must(id.UnmarshalText([]byte(changeset)))
	e.tx(func(tx *sql.Tx) error {
		found, err := store.FindRepo(ctx, tx, repo)
		if err != nil {
			return err
		}
		for _, q := range []string{
			`INSERT INTO refs (repo_id, name, pool_id, changeset_id, move_no) VALUES ($1,$2,$3,$4,1)`,
		} {
			if _, err := tx.ExecContext(ctx, q, found.Access.ID[:], name, found.Pool[:], id[:]); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO reached (repo_id, chain_id, depth)
			SELECT $1, chain_id, depth FROM changesets WHERE changeset_id=$2`, found.Access.ID[:], id[:])
		return err
	})
}

type toolAnswer struct {
	answer
	text    string
	isError bool
}

// rpc is one MCP message.
func (e *env) rpc(token, message string) answer {
	e.t.Helper()
	return e.send("POST", "/mcp", token, strings.NewReader(message),
		"Content-Type", "application/json", "Accept", "application/json, text/event-stream")
}

func (e *env) tool(token, name, arguments string) toolAnswer {
	e.t.Helper()
	a := toolAnswer{answer: e.rpc(token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+arguments+`}}`)}
	var res struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError    bool            `json:"isError"`
			Structured json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	if a.status == 200 && !strings.Contains(a.body, `"error":{"code":-`) {
		if err := json.Unmarshal([]byte(a.body), &res); err != nil || len(res.Result.Content) != 1 || res.Result.Structured != nil {
			e.t.Fatalf("%s: %s", name, a.body)
		}
		a.text, a.isError = res.Result.Content[0].Text, res.Result.IsError
	}
	return a
}

// syncLog notes which copies are asked to follow.
type syncLog struct {
	shownCopy
	got []format.RowID
}

func (c *syncLog) Sync(_ context.Context, repo format.RowID, _ int64) error {
	c.got = append(c.got, repo)
	return nil
}

// A new default branch reaches HEAD of the git copy at once: tal verify
// compares the two.
func TestRepoSetMovesHead(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		e.newRepo("ana/app", "private")
		asked := &syncLog{shownCopy: shownCopy{e.s}}
		e.a.Copies = asked
		e.get(e.ana, "repo_set", obj{"repo": "ana/app", "archived": false}, nil)
		var out struct {
			ID format.RowID `json:"repo_id"`
		}
		e.get(e.ana, "repo_set", obj{"repo": "ana/app", "default_branch": "refs/heads/trunk"}, &out)
		if len(asked.got) != 1 || asked.got[0] != out.ID {
			t.Error("the copies that were asked to follow:", asked.got)
		}
	})
}
