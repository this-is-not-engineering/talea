package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// ana/shop and its fork each have a password in .env. After a split each masks
// its own, and then ana/shop takes .env whole. tal restore brings the database
// of before the split back over the same data directory, which still has git/:
// the removals end (removal.md, test 14).
func TestRemovalRestoreOverDataDirectoryEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		must200(t, f.p.url, f.admin, "repo_set", `{"repo":"ana/shop","visibility":"public"}`, nil)
		must200(t, f.p.url, f.admin, "repo_fork", `{"repo":"ana/shop","to":"ana/copy"}`, nil)
		other := f.cloned("ana/copy")
		f.commit(other, "own", ".env", "PASSWORD=hunter2\n")
		f.push(other, "origin", "HEAD:main")
		f.commit(f.work, "app", ".env", "PASSWORD=swordfish\n")
		f.push(f.work, "origin", "HEAD:main")
		backup := strings.TrimSpace(ok(t, nil, "backup", "--config", f.in.config, t.TempDir()))

		var fork struct {
			ID string `json:"repo_id"`
		}
		must200(t, f.p.url, f.admin, "repo_get", `{"repo":"ana/copy"}`, &fork)
		must200(t, f.p.url, f.admin, "repo_set",
			fmt.Sprintf(`{"repo":"ana/shop","visibility":"private","confirm_forks":[%q]}`, fork.ID), nil)
		// The job of the server ends the split: the fork gets a pool of its own.
		driver, dsn := "sqlite", filepath.Join(f.in.dataDir, "tal.db")
		if f.dsn != "sqlite" {
			driver, dsn = "pgx", f.dsn
		}
		d, err := sql.Open(driver, dsn)
		must(t, err)
		for until, pools := time.Now().Add(30*time.Second), 0; pools != 2; time.Sleep(100 * time.Millisecond) {
			must(t, d.QueryRow(`SELECT count(DISTINCT pool_id) FROM repos`).Scan(&pools))
			if time.Now().After(until) {
				t.Fatal("the split did not end")
			}
		}
		must(t, d.Close())
		// Each removal runs in the pool of repo only.
		only := func(repo, what string) {
			t.Helper()
			var made struct {
				Blocked []struct {
					ID    string   `json:"removal_id"`
					Repos []string `json:"repositories"`
				} `json:"blocked"`
			}
			must200(t, f.p.url, f.admin, "removal_create", fmt.Sprintf(`{"repo":%q,%s}`, repo, what), &made)
			for _, b := range made.Blocked {
				if !slices.Contains(b.Repos, repo) {
					must200(t, f.p.url, f.admin, "removal_cancel", fmt.Sprintf(`{"removal_id":%q}`, b.ID), nil)
					continue
				}
				f.startRemoval(b.ID)
				f.removal(b.ID, "done", "")
			}
		}
		only("ana/shop", `"literals":[{"find":"swordfish"}]`)
		only("ana/copy", `"literals":[{"find":"hunter2"}]`)
		only("ana/shop", `"files":[{"path":".env"}]`)
		shows := func(repo, want string) {
			t.Helper()
			if got := taltest.Git(t, f.cloned(repo), "show", "origin/main:.env"); !strings.HasPrefix(got, want) {
				t.Errorf(".env of %s is %q, want %s", repo, got, want)
			}
		}
		shows("ana/copy", "PASSWORD="+masked)
		shows("ana/shop", "erased ")
		f.stop()

		if f.dsn == "sqlite" {
			for _, end := range []string{"", "-wal", "-shm"} {
				os.Remove(filepath.Join(f.in.dataDir, "tal.db"+end))
			}
		} else { // an empty database in place of the old one
			b, err := os.ReadFile(f.in.config)
			must(t, err)
			var config map[string]any
			must(t, json.Unmarshal(b, &config))
			f.dsn = emptyDatabase(t, f.dsn)
			config["database"] = f.dsn
			b, err = json.Marshal(config)
			must(t, err)
			must(t, os.WriteFile(f.in.config, b, 0o600))
		}
		ok(t, nil, "restore", "--config", f.in.config, backup)
		f.start()
		var list struct {
			Removals []struct {
				ID string `json:"removal_id"`
				removalState
			} `json:"removals"`
		}
		must200(t, f.p.url, f.admin, "removal_list", `{}`, &list)
		if len(list.Removals) != 3 {
			t.Fatalf("%+v", list)
		}
		for _, r := range list.Removals {
			f.removal(r.ID, "done", "")
		}
		// In one pool the masked bytes are erased too.
		shows("ana/shop", "erased ")
		shows("ana/copy", "erased ")
		f.stopped()
	})
}
