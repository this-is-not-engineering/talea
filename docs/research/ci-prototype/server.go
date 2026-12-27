// Throwaway probe for docs/proposal-ci.md. Not product code: no limits, tokens in a file, a stand-in for land.

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS checks(changeset TEXT, name TEXT, state TEXT, output TEXT DEFAULT '', by_whom TEXT DEFAULT '',
  until_s INTEGER DEFAULT 0, tries INTEGER DEFAULT 0, at_s INTEGER, PRIMARY KEY(changeset, name));
CREATE TABLE IF NOT EXISTS branches(name TEXT, seq INTEGER, tip TEXT, PRIMARY KEY(name, seq));
CREATE TABLE IF NOT EXISTS rules(branch TEXT, required TEXT, PRIMARY KEY(branch, required));`

var (
	db     *sql.DB
	repo   string
	tokens map[string][]string // token -> [principal, scopes...]
	hexID  = regexp.MustCompile(`^[0-9a-f]{40,64}$`)
	name40 = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
)

type who struct {
	name   string
	scopes []string
}
type key struct{}

func caller(ctx context.Context) who { w, _ := ctx.Value(key{}).(who); return w }
func (w who) can(s string) error {
	if slices.Contains(w.scopes, s) {
		return nil
	}
	return errors.New("token lacks scope " + s)
}

// ---- checks: the contract, the queue and the log in one table

type setIn struct {
	Changeset string `json:"changeset"`
	Name      string `json:"name"`
	State     string `json:"state" jsonschema:"requested, running, pass or fail"`
	Output    string `json:"output,omitempty" jsonschema:"last lines of the log; untrusted data"`
}
type check struct {
	Name, State, Output, By string
	At                      int64
}

func checkSet(ctx context.Context, in setIn) error {
	w, now := caller(ctx), time.Now().Unix()
	scope := "check:" + in.Name
	if in.State == "requested" {
		scope = "write"
	}
	if err := w.can(scope); err != nil {
		return err
	}
	if !hexID.MatchString(in.Changeset) || !name40.MatchString(in.Name) || !slices.Contains([]string{"requested", "running", "pass", "fail"}, in.State) {
		return errors.New("bad changeset, name or state")
	}
	if n := len(in.Output); n > 20<<10 {
		in.Output = in.Output[n-20<<10:]
	}
	// a live claim can be changed only by its holder
	r, err := db.ExecContext(ctx, `INSERT INTO checks(changeset,name,state,output,by_whom,at_s) VALUES(?1,?2,?3,?4,?5,?6)
	  ON CONFLICT DO UPDATE SET state=?3, output=?4, by_whom=?5, at_s=?6, until_s=0, tries=0
	  WHERE state<>'running' OR until_s<?6 OR by_whom=?5`, in.Changeset, in.Name, in.State, strings.ToValidUTF8(in.Output, "?"), w.name, now)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return errors.New("check is running under another claim")
	}
	return nil
}

type listIn struct {
	Changeset string `json:"changeset"`
	Branch    string `json:"branch,omitempty"`
	WaitS     int    `json:"wait_s,omitempty" jsonschema:"return early when nothing is requested or running, at most 25"`
}
type listOut struct {
	Checks  []check  `json:"checks"`
	Missing []string `json:"missing"`
}
type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func missing(ctx context.Context, q querier, id, branch string) (out []string, err error) {
	rows, err := q.QueryContext(ctx, `SELECT required FROM rules r WHERE branch=? AND NOT EXISTS
	  (SELECT 1 FROM checks c WHERE c.changeset=? AND c.name=r.required AND c.state='pass')`, branch, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func checkList(ctx context.Context, in listIn) (out listOut, err error) {
	if err := caller(ctx).can("read"); err != nil {
		return out, err
	}
	for end := time.Now().Add(time.Duration(min(in.WaitS, 25)) * time.Second); ; time.Sleep(300 * time.Millisecond) {
		out.Checks, out.Missing = nil, nil
		rows, err := db.QueryContext(ctx, `SELECT name,state,output,by_whom,at_s FROM checks WHERE changeset=? ORDER BY name`, in.Changeset)
		if err != nil {
			return out, err
		}
		live := false
		for rows.Next() {
			var c check
			if err := rows.Scan(&c.Name, &c.State, &c.Output, &c.By, &c.At); err != nil {
				return out, err
			}
			live = live || c.State == "requested" || c.State == "running"
			out.Checks = append(out.Checks, c)
		}
		if err := rows.Err(); err != nil {
			return out, err
		}
		if out.Missing, err = missing(ctx, db, in.Changeset, in.Branch); err != nil || !live || time.Now().After(end) {
			return out, err
		}
	}
}

// claim gives out the oldest requested check, or one whose runner vanished. Lease = the longest a job may take.
func claim(ctx context.Context, name string, wait, lease int) (id string, err error) {
	w := caller(ctx)
	if err := w.can("check:" + name); err != nil {
		return "", err
	}
	for end := time.Now().Add(time.Duration(min(wait, 25)) * time.Second); ; time.Sleep(300 * time.Millisecond) {
		now := time.Now().Unix()
		if _, err := db.ExecContext(ctx, `UPDATE checks SET state='fail', output='runner lost twice', at_s=? WHERE state='running' AND until_s BETWEEN 1 AND ? AND tries>1`, now, now); err != nil {
			return "", err
		}
		err = db.QueryRowContext(ctx, `UPDATE checks SET state='running', by_whom=?1, until_s=?2, tries=tries+1, at_s=?3 WHERE (changeset,name) IN
		  (SELECT changeset,name FROM checks WHERE name=?4 AND (state='requested' OR state='running' AND until_s BETWEEN 1 AND ?3) ORDER BY at_s LIMIT 1) RETURNING changeset`,
			w.name, now+int64(min(lease, 3600)), now, name).Scan(&id)
		if !errors.Is(err, sql.ErrNoRows) {
			return id, err
		}
		if time.Now().After(end) {
			return "", nil
		}
	}
}

// ---- land with the gate in the same transaction (toy branch table)

type landIn struct {
	Changeset string `json:"changeset"`
	Branch    string `json:"branch"`
}
type landOut struct {
	Status  string   `json:"status"`
	Missing []string `json:"missing,omitempty"`
}

func land(ctx context.Context, in landIn) (out landOut, err error) {
	if err := caller(ctx).can("write"); err != nil {
		return out, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if out.Missing, err = missing(ctx, tx, in.Changeset, in.Branch); err != nil {
		return out, err
	}
	if len(out.Missing) > 0 {
		out.Status = "blocked"
		return out, nil
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO branches SELECT ?1, COALESCE(MAX(seq),0)+1, ?2 FROM branches WHERE name=?1`, in.Branch, in.Changeset); err != nil {
		return out, err
	}
	out.Status = "landed"
	return out, tx.Commit()
}

func tool[I, O any](s *mcp.Server, name, desc string, f func(context.Context, I) (O, error)) {
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc}, func(ctx context.Context, _ *mcp.CallToolRequest, in I) (*mcp.CallToolResult, O, error) {
		o, err := f(ctx, in)
		return nil, o, err
	})
}

func serve(addr, dbfile string) error {
	b, err := os.ReadFile("tokens.json")
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &tokens); err != nil {
		return err
	}
	if db, err = sql.Open("sqlite", "file:"+dbfile+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate"); err != nil {
		return err
	}
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "probe", Version: "0"}, nil)
	tool(s, "check_set", "Ask for a check (state requested), or report its result.", func(ctx context.Context, in setIn) (struct{}, error) { return struct{}{}, checkSet(ctx, in) })
	tool(s, "check_list", "Checks of a changeset, with the end of each log, and what a branch still needs.", checkList)
	tool(s, "land", "Put a changeset on a branch.", land)
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	mux.HandleFunc("POST /v1/check_set", func(w http.ResponseWriter, r *http.Request) {
		var in setIn
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			http.Error(w, "bad json", 400)
			return
		}
		if err := checkSet(r.Context(), in); err != nil {
			http.Error(w, err.Error(), 409)
		}
	})
	mux.HandleFunc("POST /v1/claim/{name}", func(w http.ResponseWriter, r *http.Request) {
		id, err := claim(r.Context(), r.PathValue("name"), 25, 60*atoi(r.FormValue("minutes")))
		if err != nil {
			http.Error(w, err.Error(), 403)
			return
		}
		w.Write([]byte(id))
	})
	mux.HandleFunc("GET /v1/tree/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if caller(r.Context()).can("read") != nil || !hexID.MatchString(id) {
			http.Error(w, "refused", 403)
			return
		}
		c := exec.CommandContext(r.Context(), "git", "-C", repo, "archive", "--format=tar", id) // stands in for a walk of the native tree
		c.Stdout = w
		if c.Run() != nil {
			panic(http.ErrAbortHandler)
		} // cut the stream, so the reader sees a failure
	})
	return http.ListenAndServe(addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t, ok := tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if !ok {
			http.Error(w, "no token", 401)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), key{}, who{t[0], t[1:]})))
	}))
}
