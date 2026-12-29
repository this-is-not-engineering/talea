package merge

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

// env is one server with the repository ana/shop and its owner ana.
type env struct {
	t    testing.TB
	dsn  string
	dir  string
	d    *db.DB
	s    *store.Store
	m    *Merger
	ana  *access.Caller
	repo store.Repository
}

var testKey = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))

func each(t *testing.T, f func(t *testing.T, e *env)) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		e := &env{t: t, dsn: dsn, dir: t.TempDir()}
		e.d, e.s, e.m = e.server()
		var token string
		e.tx(func(tx *sql.Tx) (err error) {
			token, err = access.Init(ctx, tx, "ana", "Ana Example")
			return err
		})
		e.tx(func(tx *sql.Tx) (err error) {
			e.ana, err = access.Resolve(ctx, tx, access.Credential{Token: token}, "mcp")
			return err
		})
		e.ana.Label = "test run"
		e.tx(func(tx *sql.Tx) error {
			_, err := access.EmailSet(ctx, tx, e.ana, access.EmailSetInput{Principal: "ana", Email: "ana@example.com", Primary: true})
			return err
		})
		e.repo = e.newRepo("ana/shop")
		f(t, e)
		// Whatever the test made, the rows and files still agree.
		_, err := e.s.Verify(ctx, false, func(fault store.Fault) { t.Errorf("verify: %+v", fault) })
		e.must(err)
	})
}

// server opens the same database and data directory once more, as a second
// server does.
func (e *env) server() (*db.DB, *store.Store, *Merger) {
	d, err := db.Open(ctx, e.dsn)
	e.must(err)
	e.t.Cleanup(func() { d.Close() })
	s := store.New(d, e.dir)
	return d, s, New(d, s, access.NewLimiter(), testKey)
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

func (e *env) newRepo(name string) store.Repository {
	e.t.Helper()
	r, err := e.s.RepoCreate(ctx, e.ana, format.RowID{}, store.RepoCreateInput{Repo: name})
	e.must(err)
	return r
}

// account makes an account and gives a caller that acts as it, without the
// narrowing of a token.
func (e *env) account(kind, name string, owner *access.Caller) *access.Caller {
	e.t.Helper()
	var a access.Account
	e.tx(func(tx *sql.Tx) (err error) {
		a, err = access.PrincipalCreate(ctx, tx, e.ana, access.PrincipalCreateInput{Kind: kind, Name: name})
		return err
	})
	c := &access.Caller{Principal: a.ID, For: a.ID, Via: "http"}
	if owner != nil {
		c.For = owner.Principal
	}
	return c
}

// grant gives a right on ana/shop.
func (e *env) grant(principal, right string) {
	e.t.Helper()
	e.tx(func(tx *sql.Tx) error {
		_, err := access.GrantSet(ctx, e.d, tx, e.ana, access.GrantSetInput{Principal: principal, In: "ana/shop", Right: right})
		return err
	})
}

func ptr[T any](v T) *T { return &v }

func text(path, s string) Change { return Change{Path: path, Text: &s} }

func edit(path string, pairs ...string) Change {
	c := Change{Path: path, Edits: []Edit{}}
	for i := 0; i < len(pairs); i += 2 {
		c.Edits = append(c.Edits, Edit{pairs[i], pairs[i+1]})
	}
	return c
}

func from(path string, rev format.ID, source string) Change {
	return Change{Path: path, From: &From{rev.String(), source}}
}

func (c Change) base(data string) Change {
	id, _ := format.HashContent([]byte(data))
	c.BaseContentID = id.String()
	return c
}

func (c Change) as(mode string) Change { c.Mode = mode; return c }

// in is a call on ana/shop. A zero parent is null.
func in(parent format.ID, changes ...Change) ChangesetCreate {
	out := ChangesetCreate{Repo: "ana/shop", Message: "a change", Changes: changes}
	if parent != (format.ID{}) {
		out.ParentID = ptr(parent.String())
	}
	return out
}

var root format.ID

func (e *env) call(c *access.Caller, call ChangesetCreate) (ChangesetCreateOutput, error) {
	out, err := e.m.Create(ctx, c, call)
	out.Cleanup()
	return out, err
}

// create wants the call to succeed.
func (e *env) create(call ChangesetCreate) ChangesetCreateOutput {
	e.t.Helper()
	out, err := e.call(e.ana, call)
	if err != nil {
		var r *Error
		if errors.As(err, &r) {
			e.t.Fatalf("%v: %+v", err, r.Details)
		}
		e.t.Fatal(err)
	}
	return out
}

// refused wants the call to fail with this code, and to store nothing.
func (e *env) refused(c *access.Caller, call ChangesetCreate, code error) *Error {
	e.t.Helper()
	drafts, files := e.drafts(), e.files()
	_, err := e.call(c, call)
	var r *Error
	if !errors.As(err, &r) || !errors.Is(err, code) {
		e.t.Fatalf("got %v, want %v", err, code)
	}
	if e.drafts() != drafts || e.files() != files {
		e.t.Errorf("a refused call wrote: %v", err)
	}
	return r
}

func (e *env) drafts() int {
	e.t.Helper()
	repo, err := e.s.OpenRepo(ctx, e.ana, "ana/shop", "read")
	e.must(err)
	d, err := e.s.Drafts(ctx, repo, "", nil, 1000)
	e.must(err)
	return len(d)
}

// files counts the files below the data directory.
func (e *env) files() (n int) {
	e.must(filepath.WalkDir(e.dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return err
	}))
	return n
}

func (e *env) readable(repo string, id format.ID) *store.Readable {
	e.t.Helper()
	r, err := e.s.OpenRepo(ctx, e.ana, repo, "read")
	e.must(err)
	at, err := e.s.Resolve(ctx, r, id.String())
	e.must(err)
	return at
}

func (e *env) content(at *store.Readable, id format.ID) string {
	e.t.Helper()
	r, _, err := e.s.OpenContent(ctx, at.Repo(), at.Pool(), id)
	e.must(err)
	defer r.Close()
	b, err := io.ReadAll(r)
	e.must(err)
	return string(b)
}

// tree lists the files of a changeset as "mode content", one for each path.
func (e *env) tree(id format.ID) map[string]string {
	e.t.Helper()
	at := e.readable("ana/shop", id)
	out := map[string]string{}
	e.must(e.s.Walk(ctx, at, nil, nil, func([]byte) bool { return true }, func(p []byte, entry format.Entry) error {
		switch entry.Mode {
		case format.ModeFile:
			out[string(p)] = e.content(at, entry.ID)
		case format.ModeExecutable:
			out[string(p)] = "exec " + e.content(at, entry.ID)
		case format.ModeLink:
			out[string(p)] = "link " + e.content(at, entry.ID)
		case format.ModeSubmodule:
			out[string(p)] = "submodule " + entry.Git.String()
		}
		return nil
	}))
	return out
}

func (e *env) upload(data string) string {
	e.t.Helper()
	u, err := e.s.Upload(ctx, e.repo.ID, e.ana.Principal, strings.NewReader(data), int64(len(data)))
	e.must(err)
	u.Cleanup()
	return u.ID.String()
}

// reasonsOf is "path reason" for each entry of details.paths.
func reasonsOf(r *Error) (out []string) {
	for _, f := range r.Details["paths"].([]Fault) {
		out = append(out, f.Path+" "+f.Reason)
	}
	return out
}
