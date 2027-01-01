package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// setting changes one setting of the configuration.
func (f *forge) setting(name string, value any) {
	f.t.Helper()
	b, err := os.ReadFile(f.in.config)
	must(f.t, err)
	var all map[string]any
	must(f.t, json.Unmarshal(b, &all))
	all[name] = value
	b, err = json.Marshal(all)
	must(f.t, err)
	must(f.t, os.WriteFile(f.in.config, b, 0o600))
}

// servers.md, test 19: fill shape A, move to B, then to C, then back. tal verify
// passes each time, and all ids are the same.
func TestShapesEndToEnd(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		if !strings.HasPrefix(dsn, "postgres") {
			return // one run goes through both databases
		}
		f := newForge(t, "")
		fake := taltest.NewS3(t)
		f.commit(f.work, "more", "c.txt", "c\n")
		taltest.Git(t, f.work, "tag", "-a", "-m", "one", "v1")
		f.push(f.work, "origin", "HEAD:main", "HEAD:side", "v1")
		must200(t, f.p.url, f.admin, "repo_fork", `{"repo":"ana/shop","to":"ana/copy"}`, nil)
		refs := f.refs()
		ids := func() []string {
			t.Helper()
			_, ids := history(t, f.cloned("ana/shop"))
			return ids
		}
		before := ids()
		moved := func(shape string) {
			t.Helper()
			verify(t, f.in.config)
			f.start()
			if got := f.refs(); len(got) != len(refs) {
				t.Errorf("%s: refs %v, were %v", shape, got, refs)
			}
			for name, id := range refs {
				f.is(name, id)
			}
			if got := ids(); !slices.Equal(got, before) {
				t.Errorf("%s: ids %v, were %v", shape, got, before)
			}
			f.cloned("ana/copy")
			verify(t, f.in.config)
		}
		refused := func(want string, args ...string) {
			t.Helper()
			_, errs, code := tal(t, nil, "", "", args...)
			if code == 0 || !strings.Contains(errs, want) {
				t.Errorf("tal %s: exit %d, %s", strings.Join(args, " "), code, errs)
			}
		}

		// copied runs a copy, which says what to do with the database left behind.
		copied := func(old string, args ...string) {
			t.Helper()
			_, errs, code := tal(t, nil, "", "", args...)
			if code != 0 || !strings.Contains(errs, old) {
				t.Fatalf("tal %s: exit %d, %s", strings.Join(args, " "), code, errs)
			}
		}

		// A to B.
		database := emptyDatabase(t, dsn)
		toB := []string{"db", "copy", "--config", f.in.config, "--to", database}
		refused("lock", toB...) // the server runs
		f.stop()
		refused("--to", "db", "copy", "--config", f.in.config, "--to", "mysql://x")
		if _, _, code := tal(t, []string{"TAL_TEST_KILL=dbcopy.table:15"}, "", "", toB...); code != -1 { // by the signal
			t.Fatal("the copy was not killed: exit", code)
		}
		copied("delete tal.db, tal.db-wal and tal.db-shm", toB...) // nothing of the killed one is in the way
		refused("the target has rows", toB...)
		f.dsn = database
		f.setting("database", database)
		moved("B")

		// B to C.
		bucketed(t, f, fake)
		moved("C")

		// Back to B.
		to := filepath.Join(t.TempDir(), "contents.json")
		must(t, os.WriteFile(to, []byte(`"disk"`), 0o600))
		f.stop()
		ok(t, nil, "contents", "copy", "--config", f.in.config, "--to", to)
		f.setting("contents", "disk")
		moved("B again")

		// And to A, over the database that was left there.
		f.stop()
		toA := []string{"db", "copy", "--config", f.in.config, "--to", "sqlite"}
		refused("the target has rows", toA...)
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := os.Remove(filepath.Join(f.in.dataDir, "tal.db"+suffix)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		copied("drop the old PostgreSQL database", toA...)
		f.dsn = "sqlite"
		f.setting("database", "sqlite")
		moved("A again")
	})
}
