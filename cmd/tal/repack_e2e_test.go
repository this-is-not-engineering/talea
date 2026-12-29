package main

import (
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// The server repacks a copy after an import, and a stock git clones from it.
func TestRepackAfterImportEndToEnd(t *testing.T) {
	in := install(t, "sqlite")
	admin := strings.TrimSpace(ok(t, nil, "admin", "init", "--config", in.config, "--name", "ana"))
	server := serve(t, in.config)
	env := []string{"TAL_SERVER=" + server.url, "TAL_TOKEN=" + admin}
	source := madeRepo(t)
	ok(t, env, "import", source, "ana/app")

	// The full repack is the one that leaves a commit graph.
	graph := filepath.Join(in.dataDir, "git", "*", "*", "r.git", "objects", "info", "commit-graph*")
	until := time.Now().Add(time.Minute)
	for {
		if found, err := filepath.Glob(graph); err != nil {
			t.Fatal(err)
		} else if len(found) > 0 {
			break
		}
		if time.Now().After(until) {
			t.Fatal("no repack after the import:\n" + server.logged())
		}
		time.Sleep(100 * time.Millisecond)
	}
	u, err := url.Parse(server.url + "/ana/app.git")
	must(t, err)
	u.User = url.UserPassword("x", admin)
	clone := filepath.Join(t.TempDir(), "clone")
	taltest.Git(t, ".", "clone", "-q", "--mirror", u.String(), clone)
	taltest.Git(t, clone, "fsck", "--full", "--strict")
	if a, b := taltest.Git(t, source, "rev-parse", "--all"), taltest.Git(t, clone, "rev-parse", "--all"); a != b {
		t.Errorf("refs of the clone:\n%s\nwant:\n%s", b, a)
	}
	verify(t, in.config)
}
