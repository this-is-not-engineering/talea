package main

// A push by hand against a private fork of the same pool (git-side.md, step
// 4.4: what a push names must be brought or be readable, before anything else
// is said about it).

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/server"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// privateFork makes ana/secret beside ana/shop, pushes a commit there that only
// it reads, and puts its objects into the copy of ana/shop, as a pool with a
// shared object store has them. It gives a clone of the fork.
func (f *forge) privateFork() string {
	f.t.Helper()
	ctx := context.Background()
	cfg, err := server.Load(f.in.config)
	must(f.t, err)
	d, err := db.Open(ctx, cfg.DSN())
	must(f.t, err)
	defer d.Close()
	var shop, home []byte
	must(f.t, d.Read.QueryRowContext(ctx, `SELECT r.repo_id, h.server_id FROM repos r
		JOIN homes h ON h.repo_id=r.repo_id WHERE r.name='shop'`).Scan(&shop, &home))
	st := store.New(d, f.in.dataDir)
	must(f.t, d.Retry(ctx, func() error {
		return d.Tx(ctx, func(tx *sql.Tx) error {
			c, err := access.Resolve(ctx, tx, access.Credential{Token: f.admin}, "mcp")
			if err != nil {
				return err
			}
			_, err = st.ForkRepo(ctx, tx, c, format.RowID(shop), store.RepoRow{Owner: "ana", Name: "secret", Server: format.RowID(home)})
			return err
		})
	}))
	private := f.clone(f.admin, "ana/secret")
	f.commit(private, "secret", "secret.txt", "the private file\n", "hidden/plan.txt", "the private plan\n")
	f.push(private, "origin", "HEAD:main")
	copies, err := filepath.Glob(filepath.Join(f.in.dataDir, "git", format.RowID(shop).String(), "*", "r.git"))
	must(f.t, err)
	plant := exec.Command("git", "--git-dir="+copies[0], "fetch", "--quiet", private, "HEAD")
	if out, err := plant.CombinedOutput(); err != nil {
		f.t.Fatal(err, string(out))
	}
	return private
}

func TestPushNamesNothingPrivateEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		main := f.head(f.work, "HEAD")
		private := f.privateFork()
		theirs, blob := f.head(private, "HEAD"), f.head(private, "HEAD:secret.txt")
		must200(t, f.p.url, f.admin, "email_set", `{"principal":"ana","email":"test@tal.invalid","primary":true,"remove":false}`, nil)
		docs := f.agent("ana.docs", `{"in":["ana/shop"],"rights":["read","write","land"],"refs":["refs/heads/*"],"paths":["docs"]}`)

		raw := func(rev string) []byte {
			id, err := hex.DecodeString(f.head(private, rev))
			must(t, err)
			return id
		}
		commit := func(tree []byte, parent string) []byte {
			return []byte("tree " + hex.EncodeToString(tree) + "\nparent " + parent + "\nauthor a <test@tal.invalid> 1700000000 +0000\n" +
				"committer a <test@tal.invalid> 1700000000 +0000\n\nprobe\n")
		}
		refused := func(what, token, tip string, p pack, missing, secret string) {
			t.Helper()
			admin := f.admin
			f.admin = token
			answer := f.send(tip, p.bytes())
			f.admin = admin
			if !strings.Contains(answer, "missing object "+missing) || secret != "" && strings.Contains(answer, secret) {
				t.Errorf("%s: %q", what, answer)
			}
		}
		id := func(data []byte) string { return hex.EncodeToString(object("commit", data)) }

		// A commit on a private one: the paths of the token must not be asked
		// about what only the parent has.
		c := commit(raw(main+"^{tree}"), theirs)
		var onTheirs pack
		onTheirs.add(1, nil, c)
		refused("a private parent", docs, id(c), onTheirs, theirs, "secret.txt")

		// A tree that names a private directory.
		tree := append([]byte("40000 0\x00"), raw("HEAD:hidden")...)
		tree = append(append(tree, "100644 a.txt\x00"...), raw(main+":a.txt")...)
		tree = append(append(tree, "40000 src\x00"...), raw(main+":src")...)
		c = commit(object("tree", tree), main)
		var withDir pack
		withDir.add(1, nil, c)
		withDir.add(2, nil, tree)
		refused("a private directory", docs, id(c), withDir, f.head(private, "HEAD:hidden"), "plan.txt")

		// A ref to a private file: not even its type.
		var empty pack
		refused("a private file as a ref", f.admin, blob, empty, blob, "")

		f.is("refs/heads/steal", "")
		taltest.Git(t, f.clone(f.admin, "ana/shop"), "fsck", "--full", "--strict")
		verify(t, f.in.config)
	})
}

// A commit that the client only names may be of a private fork: the pointer
// rule must not say what is in it, also to a token without a scope.
func TestPushPointerNamesNothingPrivateEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		main := f.head(f.work, "HEAD")
		private := f.privateFork()
		const data = "the private large file"
		put, err := http.NewRequest("PUT", fmt.Sprintf("%s/ana/secret.git/info/lfs/objects/%x", f.p.url, sha256.Sum256([]byte(data))), strings.NewReader(data))
		must(t, err)
		put.SetBasicAuth("x", f.admin)
		res, err := http.DefaultClient.Do(put)
		must(t, err)
		res.Body.Close()
		theirs := f.commit(private, "large", "hidden/merger.psd", pointerOf(data))
		f.push(private, "origin", "HEAD:main")
		copies, err := filepath.Glob(filepath.Join(f.in.dataDir, "git", "*", "*", "r.git"))
		must(t, err)
		for _, dir := range copies {
			// Every copy of the pool that git reads may hold it.
			exec.Command("git", "--git-dir="+dir, "fetch", "--quiet", private, "HEAD").Run()
		}
		// bob may write ana/shop, not read ana/secret. His token has no scope:
		// the HTTP API makes none such.
		must200(t, f.p.url, f.admin, "principal_create", `{"kind":"person","name":"bob","display":"Bob"}`, nil)
		must200(t, f.p.url, f.admin, "grant_set", `{"principal":"bob","in":"ana/shop","right":"write"}`, nil)
		must200(t, f.p.url, f.admin, "email_set", `{"principal":"bob","email":"bob@example.com","primary":true,"remove":false}`, nil)
		cfg, err := server.Load(f.in.config)
		must(t, err)
		d, err := db.Open(context.Background(), cfg.DSN())
		must(t, err)
		defer d.Close()
		var bob access.NewToken
		must(t, d.Retry(context.Background(), func() error {
			return d.Tx(context.Background(), func(tx *sql.Tx) error {
				c, err := access.Resolve(context.Background(), tx, access.Credential{Token: f.admin}, "mcp")
				if err != nil {
					return err
				}
				c.Credentials = true
				bob, err = access.TokenCreate(context.Background(), tx, c, access.TokenCreateInput{For: "bob", Label: "git", Seconds: 3600})
				return err
			})
		}))

		tree, err := hex.DecodeString(f.head(private, main+"^{tree}"))
		must(t, err)
		commit := []byte("tree " + hex.EncodeToString(tree) + "\nparent " + theirs + "\nauthor b <bob@example.com> 1700000000 +0000\n" +
			"committer b <bob@example.com> 1700000000 +0000\n\nprobe\n")
		var p pack
		p.add(1, nil, commit)
		f.admin = bob.Token // send pushes with it
		if answer := f.send(hex.EncodeToString(object("commit", commit)), p.bytes()); !strings.Contains(answer, "missing object "+theirs) || strings.Contains(answer, "merger") {
			t.Errorf("%q", answer)
		}
		f.is("refs/heads/steal", "")
	})
}
