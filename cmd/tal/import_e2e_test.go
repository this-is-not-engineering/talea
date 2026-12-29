package main

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// madeRepo is a repository as a person has one: two branches, a merge, names
// beyond ASCII, a symbolic link, an executable and two kinds of tags.
func madeRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) { t.Helper(); taltest.Git(t, dir, args...) }
	write := func(name, text string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(dir, name)
		must(t, os.MkdirAll(filepath.Dir(path), 0o755))
		must(t, os.WriteFile(path, []byte(text), mode))
	}
	commit := func(message string) {
		t.Helper()
		git("add", "-A")
		git("commit", "-q", "-m", message)
	}
	git("init", "-q", "-b", "trunk")
	write("README.md", "one\n", 0o644)
	write("src/deep/er/main.go", "package main\n", 0o644)
	write("run.sh", "#!/bin/sh\n", 0o755)
	must(t, os.Symlink("README.md", filepath.Join(dir, "link")))
	commit("one")
	git("checkout", "-q", "-b", "feature/x")
	write("ünïcode.txt", "side\n", 0o644)
	commit("side\n\nwith a body\n")
	git("checkout", "-q", "trunk")
	must(t, os.Remove(filepath.Join(dir, "src/deep/er/main.go")))
	write("README.md", "two\n", 0o644)
	commit("two")
	git("merge", "-q", "--no-ff", "-m", "merge", "feature/x")
	for i := range 30 {
		write("log.txt", strings.Repeat("line\n", i+1), 0o644)
		commit("line")
	}
	git("tag", "light", "HEAD~3")
	git("tag", "-a", "-m", "release 1", "v1.0")
	return dir
}

func TestImportEndToEnd(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		database := "sqlite"
		if strings.HasPrefix(dsn, "postgres") {
			database = dsn
		}
		in := install(t, database)
		admin := strings.TrimSpace(ok(t, nil, "admin", "init", "--config", in.config, "--name", "ana"))
		server := serve(t, in.config)
		env := []string{"TAL_SERVER=" + server.url, "TAL_TOKEN=" + admin}
		source := madeRepo(t)

		// compare clones the repository and holds every ref against the source.
		compare := func() {
			t.Helper()
			u, err := url.Parse(server.url + "/ana/app.git")
			must(t, err)
			u.User = url.UserPassword("x", admin)
			clone := filepath.Join(t.TempDir(), "clone")
			taltest.Git(t, ".", "clone", "-q", "--mirror", u.String(), clone)
			taltest.Git(t, clone, "fsck", "--full", "--strict")
			refs := func(dir string) string { return taltest.Git(t, dir, "for-each-ref", "--format=%(refname)") }
			if a, b := refs(source), refs(clone); a != b {
				t.Fatalf("refs of the clone:\n%s\nwant:\n%s", b, a)
			}
			for _, ref := range strings.Fields(refs(source)) {
				for _, args := range [][]string{{"rev-parse", ref}, {"log", "--format=raw", ref, "--"}} {
					if a, b := taltest.Git(t, source, args...), taltest.Git(t, clone, args...); a != b {
						t.Errorf("git %v:\n%s\nwant:\n%s", args, b, a)
					}
				}
			}
			if head := taltest.Git(t, clone, "symbolic-ref", "HEAD"); head != "refs/heads/trunk\n" {
				t.Error("HEAD:", head)
			}
		}

		// The repository does not exist yet: tal makes it.
		out, progress, code := tal(t, env, "", filepath.Dir(source), "import", "./"+filepath.Base(source), "ana/app")
		if code != 0 || !strings.HasPrefix(out, "done: 4 refs created, 0 moved, 0 unchanged\nnew: 34 commits, 1 tags, ") {
			t.Fatalf("tal import: %d\n%s%s", code, out, progress)
		}
		compare()

		// Again with a bundle file: only what is new.
		taltest.Git(t, source, "commit", "-q", "--allow-empty", "-m", "more")
		bundle := filepath.Join(t.TempDir(), "app.bundle")
		taltest.Git(t, source, "bundle", "create", "-q", bundle, "HEAD", "--branches", "--tags")
		out, progress, code = tal(t, env, "", "", "import", bundle, "ana/app")
		if code != 0 || !strings.HasPrefix(out, "done: 0 refs created, 1 moved, 3 unchanged\nnew: 1 commits, 0 tags, 0 contents\n") {
			t.Fatalf("tal import again: %d\n%s%s", code, out, progress)
		}
		compare()

		// A bad source fails, and the exit code tells it.
		empty := filepath.Join(t.TempDir(), "not-a-bundle")
		must(t, os.WriteFile(empty, []byte("no bundle\n"), 0o600))
		out, progress, code = tal(t, env, "", "", "import", empty, "ana/app")
		if code != 1 || !strings.Contains(out, "failed: ") || !strings.Contains(out, "not_git: ") {
			t.Fatalf("tal import of no bundle: %d\n%s%s", code, out, progress)
		}
		if _, progress, code = tal(t, env, "", "", "import", "http://example.invalid/a.git", "ana/app"); code != 1 || !strings.Contains(progress, "invalid") {
			t.Fatalf("tal import of an http address: %d %s", code, progress)
		}
		if out := ok(t, env, "import", "--stop", "ana/app"); !strings.HasPrefix(out, "the import is failed") {
			t.Fatal("tal import --stop:", out)
		}
		verify(t, in.config)
	})
}

// tal asks the person's own git for the credential of an address.
func TestImportCredential(t *testing.T) {
	for name, value := range map[string]string{"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_TERMINAL_PROMPT": "0",
		"GIT_ASKPASS": "", "SSH_ASKPASS": "", "GIT_CONFIG_COUNT": "0"} {
		t.Setenv(name, value)
	}
	if c := credential(t.Context(), "https://example.com/a.git"); c != nil {
		t.Error("with nothing to ask:", c)
	}
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "credential.helper")
	t.Setenv("GIT_CONFIG_VALUE_0", `!f() { echo username=ana; echo password=s3cret; }; f`)
	if c := credential(t.Context(), "https://example.com/a.git"); c == nil || c.User != "ana" || c.Password != "s3cret" {
		t.Error("credential:", c)
	}
}
