package access

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

var ctx = context.Background()

func TestMain(m *testing.M) {
	Host = "tal.example"
	code := m.Run()
	taltest.StopPostgres()
	os.Exit(code)
}

// env is one database with a server administrator, root.
type env struct {
	t         *testing.T
	d         *db.DB
	rootToken string
	root      *Caller
}

func eachDB(t *testing.T, f func(e *env)) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d, err := db.Open(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		e := &env{t: t, d: d}
		e.rootToken = get(e, func(tx *sql.Tx) (string, error) { return Init(ctx, tx, "operator", "") })
		e.root = e.caller(e.rootToken)
		f(e)
	})
}

func (e *env) do(fn func(tx *sql.Tx) error) error {
	return e.d.Retry(ctx, func() error { return e.d.Tx(ctx, fn) })
}

func (e *env) must(fn func(tx *sql.Tx) error) {
	e.t.Helper()
	if err := e.do(fn); err != nil {
		e.t.Fatal(err)
	}
}

func get[T any](e *env, fn func(tx *sql.Tx) (T, error)) (out T) {
	e.t.Helper()
	e.must(func(tx *sql.Tx) (err error) { out, err = fn(tx); return })
	return
}

// refused runs fn and wants an error of this kind.
func (e *env) refused(what string, kind error, fn func(tx *sql.Tx) error) string {
	e.t.Helper()
	err := e.do(fn)
	if !errors.Is(err, kind) {
		e.t.Errorf("%s: got %v, want %v", what, err, kind)
		return ""
	}
	return err.Error()
}

func (e *env) exec(stmt string, args ...any) {
	e.t.Helper()
	e.must(func(tx *sql.Tx) error { return exec(ctx, tx, stmt, args...) })
}

func (e *env) resolve(token string) (c *Caller, err error) {
	err = e.do(func(tx *sql.Tx) error {
		c, err = Resolve(ctx, tx, Credential{Token: token}, "http")
		return err
	})
	return
}

func (e *env) caller(token string) *Caller {
	e.t.Helper()
	c, err := e.resolve(token)
	if err != nil {
		var r *Refused
		if errors.As(err, &r) {
			e.t.Fatalf("resolve: %v: %s", err, r.Reason)
		}
		e.t.Fatal(err)
	}
	return c
}

func (e *env) dead(what, token string) {
	e.t.Helper()
	if _, err := e.resolve(token); !errors.Is(err, ErrToken) || err.Error() != "token is not valid" {
		e.t.Errorf("%s: got %v, want token is not valid", what, err)
	}
}

func (e *env) account(kind, name string) format.RowID {
	e.t.Helper()
	return get(e, func(tx *sql.Tx) (Account, error) {
		return PrincipalCreate(ctx, tx, e.root, PrincipalCreateInput{Kind: kind, Name: name})
	}).ID
}

func (e *env) member(group, name string) {
	e.t.Helper()
	e.exec(`INSERT INTO group_members (group_id, principal_id, created_by, created_at)
		SELECT g.principal_id, p.principal_id, g.principal_id, 1 FROM principals g, principals p WHERE g.name = $1 AND p.name = $2`, group, name)
}

func (e *env) leave(group, name string) {
	e.t.Helper()
	e.exec(`DELETE FROM group_members WHERE group_id = (SELECT principal_id FROM principals WHERE name = $1)
		AND principal_id = (SELECT principal_id FROM principals WHERE name = $2)`, group, name)
}

func (e *env) grant(principal, in, right, pattern string) {
	e.t.Helper()
	get(e, func(tx *sql.Tx) (Grant, error) {
		return GrantSet(ctx, e.d, tx, e.root, GrantSetInput{Principal: principal, In: in, Right: right, Pattern: pattern})
	})
}

func (e *env) create(c *Caller, in TokenCreateInput) NewToken {
	e.t.Helper()
	return get(e, func(tx *sql.Tx) (NewToken, error) { return TokenCreate(ctx, tx, c, in) })
}

// login is a token of a person as sign-in gives it: 7 days, no scope.
func (e *env) login(name string) string {
	e.t.Helper()
	return e.create(e.root, TokenCreateInput{For: name, Seconds: 7 * 24 * 3600}).Token
}

// repo inserts the rows that repo_create of the store writes.
func (e *env) repo(owner, name, visibility string, forkedFrom *Repo) *Repo {
	e.t.Helper()
	pool, id := newID(), newID()
	e.exec(`INSERT INTO pools (pool_id, salt_key, created_at) VALUES ($1, $2, 1)`, pool[:], make([]byte, 32))
	var source []byte
	if forkedFrom != nil {
		source = forkedFrom.ID[:]
	}
	e.exec(`INSERT INTO repos (repo_id, pool_id, owner, name, visibility, default_branch, forked_from, mode, move_no, event_no, event_shown, created_at)
		VALUES ($1, $2, $3, $4, $5, 'refs/heads/main', $6, 'normal', 0, 0, 0, 1)`, id[:], pool[:], owner, name, visibility, source)
	return get(e, func(tx *sql.Tx) (*Repo, error) { return repoByID(ctx, tx, id) })
}

func (e *env) may(c *Caller, right, arg, path string, r *Repo) Answer {
	e.t.Helper()
	a := Ask{Right: right, Arg: arg}
	if path != "" {
		p := []byte(path)
		a.Path = &p
	}
	return get(e, func(tx *sql.Tx) (Answer, error) { return May(ctx, tx, c, a, r) })
}

func item(in string, rights ...string) ScopeItem {
	return ScopeItem{In: []string{in}, Rights: rights}
}
