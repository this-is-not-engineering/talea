package main

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// secretText is made at run time: 46 bytes, so that it has a print that keeps it
// out.
func secretText() string {
	b := make([]byte, 20)
	rand.Read(b)
	return "leaked" + hex.EncodeToString(b)
}

const masked = "***REMOVED***"

// history gives every commit and tag that a clone reaches, the oldest first, as
// text: message, author and every file with its bytes.
func history(t *testing.T, dir string) (out []string, ids []string) {
	t.Helper()
	for _, id := range strings.Fields(taltest.Git(t, dir, "rev-list", "--topo-order", "--reverse", "--branches", "--remotes", "--tags")) {
		entry := taltest.Git(t, dir, "log", "-1", "--format=%an <%ae> %at%n%cn %ct%n%B", id)
		for _, line := range strings.Split(strings.TrimRight(taltest.Git(t, dir, "ls-tree", "-r", "--full-tree", id), "\n"), "\n") {
			_, path, ok := strings.Cut(line, "\t")
			if ok {
				entry += "== " + path + "\n" + taltest.Git(t, dir, "cat-file", "blob", id+":"+path)
			}
		}
		out, ids = append(out, entry), append(ids, id)
	}
	return out, ids
}

// holds lists where the text is: in an object of a git directory, in another
// file of the data directory, or in a row.
func holds(t *testing.T, f *forge, text string) (found []string) {
	t.Helper()
	must(t, filepath.WalkDir(f.in.dataDir, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && strings.HasSuffix(path, "r.git"):
			cmd := exec.Command("git", "--git-dir="+path, "cat-file", "--batch-all-objects", "--batch")
			out, err := cmd.Output()
			if err != nil {
				return fmt.Errorf("cat-file in %s: %w", path, err)
			}
			if bytes.Contains(out, []byte(text)) {
				found = append(found, "an object of "+path)
			}
			return nil
		case d.IsDir() || !d.Type().IsRegular():
			return nil
		}
		if strings.Contains(path, text) {
			found = append(found, "the name "+path)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(b, []byte(text)) {
			found = append(found, "the file "+path)
		}
		return nil
	}))
	driver, dsn, tables := "sqlite", filepath.Join(f.in.dataDir, "tal.db"), `SELECT name FROM sqlite_master WHERE type='table'`
	if f.dsn != "sqlite" {
		driver, dsn, tables = "pgx", f.dsn, `SELECT tablename FROM pg_tables WHERE schemaname='public'`
	}
	d, err := sql.Open(driver, dsn)
	must(t, err)
	defer d.Close()
	var names []string
	rows, err := d.Query(tables)
	must(t, err)
	for rows.Next() {
		var name string
		must(t, rows.Scan(&name))
		names = append(names, name)
	}
	must(t, rows.Err())
	for _, name := range names {
		rows, err := d.Query(`SELECT * FROM ` + name)
		must(t, err)
		columns, err := rows.Columns()
		must(t, err)
		for rows.Next() {
			values := make([]any, len(columns))
			for i := range values {
				values[i] = new(sql.RawBytes)
			}
			must(t, rows.Scan(values...))
			for i, v := range values {
				if bytes.Contains(*v.(*sql.RawBytes), []byte(text)) {
					found = append(found, name+"."+columns[i])
				}
			}
		}
		must(t, rows.Err())
	}
	return found
}

// cloned is clone, which waits for a copy that is being built.
func (f *forge) cloned(repo string) string {
	f.t.Helper()
	for until := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		dir := filepath.Join(f.t.TempDir(), "clone")
		out, err := f.git(f.t.TempDir(), "clone", "--quiet", f.url(f.admin, repo), dir)
		if err == nil {
			return dir
		}
		if time.Now().After(until) {
			f.t.Fatalf("clone %s: %v\n%s\n%s", repo, err, out, f.p.logged())
		}
	}
}

type removalState struct {
	State   string `json:"state"`
	Phase   string `json:"phase"`
	PlanID  string `json:"plan_id"`
	Problem string `json:"last_error"`
}

func (f *forge) removal(id, state, phase string) removalState {
	f.t.Helper()
	var got removalState
	for until := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		must200(f.t, f.p.url, f.admin, "removal_get", fmt.Sprintf(`{"removal_id":%q}`, id), &got)
		if got.State == state && (phase == "" || got.Phase == phase) {
			return got
		}
		if time.Now().After(until) {
			var log []string
			for line := range strings.Lines(f.p.logged()) {
				if !strings.Contains(line, `"msg":"request"`) {
					log = append(log, line)
				}
			}
			f.t.Fatalf("the removal is %+v, want %s %s\n%s", got, state, phase, strings.Join(log[max(0, len(log)-20):], ""))
		}
	}
}

func (f *forge) block(literal string) string {
	f.t.Helper()
	var made struct {
		ID string `json:"removal_id"`
	}
	must200(f.t, f.p.url, f.admin, "removal_create",
		fmt.Sprintf(`{"repo":"ana/shop","literals":[{"find":%q}],"reason":"ticket 812"}`, literal), &made)
	return made.ID
}

func (f *forge) startRemoval(id string) {
	f.t.Helper()
	plan := f.removal(id, "blocked", "ready").PlanID
	must200(f.t, f.p.url, f.admin, "removal_start", fmt.Sprintf(`{"removal_id":%q,"plan_id":%q}`, id, plan), nil)
}

// planted puts the secret into a content, a message, an author line, a tag and a
// path, beside data that has to stay.
func planted(f *forge, secret string) {
	t, work := f.t, f.work
	f.commit(work, "before", "keep/first.txt", "stays\n")
	f.commit(work, "config", "config.env", "A=1\nKEY="+secret+"\nB=2\n", "keep/data.bin", "\x00\x01\x02 stays")
	f.commit(work, "rotate "+secret+" soon", "keep/second.txt", "stays too\n")
	taltest.Git(t, work, "tag", "-a", "-m", "release with "+secret, "v1")
	must(t, os.WriteFile(filepath.Join(work, "keep/third.txt"), []byte("third\n"), 0o644))
	taltest.Git(t, work, "add", "-A")
	taltest.Git(t, work, "commit", "--quiet", "--author="+secret+" <eve@example.com>", "-m", "by a script")
	f.commit(work, "a name", "keys/"+secret+".txt", "nothing here\n")
	f.commit(work, "clean the tip", "config.env", "A=1\nB=2\n")
	f.push(work, "origin", "HEAD:main", "v1")
}

// The rehearsal of removal.md, and tests 1, 3, 4, 5 and 7 of its list.
func TestRemovalEndToEnd(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		if strings.HasPrefix(dsn, "postgres") {
			dsn = emptyDatabase(t, dsn)
		}
		f := newForge(t, dsn)
		secret := secretText()
		planted(f, secret)
		must200(t, f.p.url, f.admin, "repo_fork", `{"repo":"ana/shop","to":"ana/copy"}`, nil)
		fork := f.cloned("ana/copy")
		f.commit(fork, "own work of the fork", "fork.txt", "fork\n")
		f.push(fork, "origin", "HEAD:main")
		stale := f.cloned("ana/shop")
		before, beforeIDs := history(t, stale)
		beforeFork, _ := history(t, f.cloned("ana/copy"))
		if len(holds(t, f, secret)) == 0 {
			t.Fatal("the test does not find the text where it is")
		}

		id := f.block(secret)
		// Git is closed, and the tools show a gap.
		if out, err := f.git(t.TempDir(), "clone", f.url(f.admin, "ana/shop"), "x"); err == nil {
			t.Errorf("a clone while blocked:\n%s", out)
		}
		var read any
		status, answer, err := post(f.p.url, f.admin, "file_read", `{"repo":"ana/shop","rev":"v1","files":[{"path":"config.env"},{"path":"a.txt"}]}`, &read)
		must(t, err)
		if strings.Contains(answer, secret) || !strings.Contains(answer, `"omitted":"blocked"`) {
			t.Errorf("file_read while blocked: %d %s", status, answer)
		}
		for _, op := range []string{"history", "changeset_get"} {
			status, answer, err := post(f.p.url, f.admin, op, `{"repo":"ana/shop","rev":"v1"}`, &read)
			must(t, err)
			if strings.Contains(answer, secret) {
				t.Errorf("%s while blocked: %d %s", op, status, answer)
			}
		}

		f.startRemoval(id)
		f.removal(id, "done", "")

		if found := holds(t, f, secret); len(found) > 0 {
			t.Errorf("the text is still in: %s", strings.Join(found, ", "))
		}
		// Everything else stays, byte for byte.
		for repo, was := range map[string][]string{"ana/shop": before, "ana/copy": beforeFork} {
			clone := f.cloned(repo)
			is, _ := history(t, clone)
			if len(is) != len(was) {
				t.Fatalf("%s has %d commits, had %d", repo, len(is), len(was))
			}
			for i := range was {
				want := strings.ReplaceAll(was[i], secret, masked)
				got := is[i]
				// The path has a random name now.
				if at := strings.Index(got, "== keys/erased-"); at >= 0 {
					name, _, _ := strings.Cut(got[at+3:], "\n")
					got = strings.ReplaceAll(got, name, "keys/"+masked+".txt")
					want, got = sortedFiles(want), sortedFiles(got)
				}
				if got != want {
					t.Errorf("%s, commit %d is\n%q\nwant\n%q", repo, i, got, want)
				}
			}
			taltest.Git(t, clone, "fsck", "--full", "--strict")
		}

		// Old ids are answered.
		fresh := f.cloned("ana/shop")
		_, afterIDs := history(t, fresh)
		env := []string{"TAL_SERVER=" + f.p.url, "TAL_TOKEN=" + f.admin}
		lookup := ok(t, env, append([]string{"git-id-lookup", "ana/shop"}, beforeIDs...)...)
		changed := 0
		for i, old := range beforeIDs {
			if old != afterIDs[i] {
				changed++
				if !strings.Contains(lookup, old+" "+afterIDs[i]+"\n") {
					t.Errorf("git-id-lookup does not give %s for %s:\n%s", afterIDs[i], old, lookup)
				}
			}
		}
		// The first two commits name nothing that was removed.
		if changed != len(beforeIDs)-2 || strings.Count(lookup, "\n") != changed {
			t.Errorf("%d of %d ids changed:\n%s", changed, len(beforeIDs), lookup)
		}

		// An old clone is refused, and told how to go on; so is the old text.
		f.commit(stale, "work on the old history", "mine.txt", "mine\n")
		// A plain push stops in the client, which does not have the new tip.
		out, err := f.git(stale, "push", "origin", "HEAD:refs/heads/mine")
		if err == nil || !strings.Contains(out, "was replaced when data was removed") {
			t.Fatalf("the push of an old clone: %v\n%s", err, out)
		}
		var onto []string
		for line := range strings.Lines(out) {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(strings.TrimPrefix(line, "remote:")), "git rebase --onto "); ok {
				onto = strings.Fields(rest)[:2]
			}
		}
		if onto == nil {
			t.Fatalf("no advice:\n%s", out)
		}
		taltest.Git(t, stale, "fetch", "--quiet", "--force", "--tags", "origin")
		taltest.Git(t, stale, "rebase", "--quiet", "--onto", onto[0], onto[1], "main")
		f.push(stale, "origin", "HEAD:main")
		f.commit(stale, "the key again", "other.env", "X="+secret+"\n")
		f.refused(stale, []string{"removed"}, "origin", "HEAD:main")
		taltest.Git(t, stale, "reset", "--quiet", "--hard", "origin/main")
		f.commit(stale, "the old file again", "old.env", "A=1\nKEY="+secret+"\nB=2\n")
		f.refused(stale, []string{"removed"}, "origin", "HEAD:main")
		status, answer, err = post(f.p.url, f.admin, "changeset_create",
			fmt.Sprintf(`{"repo":"ana/shop","parent_id":null,"message":"m","changes":[{"path":"k","text":"k=%s"}]}`, secret), &read)
		must(t, err)
		if status != 403 || !strings.Contains(answer, `"reason":"removed"`) {
			t.Errorf("changeset_create with the text: %d %s", status, answer)
		}

		f.p.cmd.Process.Signal(syscall.SIGTERM)
		f.p.wait(t)
		verify(t, f.in.config)
		if found := holds(t, f, secret); len(found) > 0 {
			t.Errorf("after the refused writes the text is in: %s", strings.Join(found, ", "))
		}
	})
}

// sortedFiles orders the files of an entry of history: a renamed path sorts
// elsewhere.
func sortedFiles(entry string) string {
	parts := strings.Split(entry, "== ")
	slices.Sort(parts[1:])
	return strings.Join(parts, "== ")
}
