package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func (f *forge) refIDs() string {
	f.t.Helper()
	return taltest.Git(f.t, f.t.TempDir(), "ls-remote", "--refs", f.url(f.admin, "ana/shop"))
}

// operate calls an operation and gives the status and the answer.
func (f *forge) operate(token, op, body string) (int, string) {
	f.t.Helper()
	var out any
	status, answer, err := post(f.p.url, token, op, body, &out)
	must(f.t, err)
	return status, answer
}

// stopped ends the server, and checks the data it leaves.
func (f *forge) stopped() {
	f.t.Helper()
	f.p.cmd.Process.Signal(syscall.SIGTERM)
	f.p.wait(f.t)
	verify(f.t, f.in.config)
}

// A block by a repo_admin, taken over by the server_admin, and a second removal
// of the same pool (removal.md, test 10). Then a block that is cancelled.
func TestRemovalBlocksEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		first, second := secretText(), secretText()
		f.commit(f.work, "one", "one.env", "A="+first+"\n", "stays.txt", "stays\n")
		f.commit(f.work, "two", "two.env", "B="+second+"\n")
		f.push(f.work, "origin", "HEAD:main")
		must200(t, f.p.url, f.admin, "repo_fork", `{"repo":"ana/shop","to":"ana/copy"}`, nil)
		before, _ := history(t, f.cloned("ana/shop"))

		must200(t, f.p.url, f.admin, "principal_create", `{"kind":"person","name":"bob","display":"Bob"}`, nil)
		must200(t, f.p.url, f.admin, "grant_set", `{"principal":"bob","in":"ana/shop","right":"repo_admin"}`, nil)
		var token struct{ Token string }
		must200(t, f.p.url, f.admin, "token_create", `{"for":"bob","label":"t","seconds":3600,"scope":null}`, &token)
		bob := token.Token

		var own struct {
			ID   string `json:"removal_id"`
			Note string `json:"note"`
		}
		literal := fmt.Sprintf(`{"repo":"ana/shop","literals":[{"find":%q}],"reason":"r"}`, first)
		must200(t, f.p.url, bob, "removal_create", literal, &own)
		if own.Note == "" {
			t.Error("no note that the fork stays open")
		}
		f.cloned("ana/copy") // the fork is not closed by a repo_admin
		if status, answer := f.operate(bob, "removal_create", literal); status != 409 || !strings.Contains(answer, "use from") {
			t.Errorf("a second block: %d %s", status, answer)
		}
		if status, answer := f.operate(bob, "removal_start", fmt.Sprintf(`{"removal_id":%q,"plan_id":%q}`, own.ID, strings.Repeat("0", 64))); status != 403 {
			t.Errorf("removal_start by a repo_admin: %d %s", status, answer)
		}

		var whole struct {
			ID string `json:"removal_id"`
		}
		must200(t, f.p.url, f.admin, "removal_create", fmt.Sprintf(`{"from":%q,"reason":"r"}`, own.ID), &whole)
		if got := f.removal(own.ID, "cancelled", ""); got.State != "cancelled" {
			t.Error(got)
		}
		if out, err := f.git(t.TempDir(), "clone", f.url(f.admin, "ana/copy"), "x"); err == nil {
			t.Errorf("the fork is open after from:\n%s", out)
		}
		// No repository joins the pool while it is removed from.
		if status, answer := f.operate(f.admin, "repo_fork", `{"repo":"ana/shop","to":"ana/late"}`); status != 503 {
			t.Errorf("repo_fork during a removal: %d %s", status, answer)
		}
		// A second block of the same repository, by another account.
		var more struct {
			ID string `json:"removal_id"`
		}
		must200(t, f.p.url, bob, "removal_create", fmt.Sprintf(`{"repo":"ana/shop","literals":[{"find":%q}],"reason":"r"}`, second), &more)
		f.startRemoval(whole.ID)
		f.removal(whole.ID, "done", "")
		// The second block holds the repository still.
		if status, answer := f.operate(f.admin, "file_read", `{"repo":"ana/shop","files":[{"path":"two.env"}]}`); status != 200 || !strings.Contains(answer, `"omitted":"blocked"`) {
			t.Errorf("the second block after the first removal: %d %s", status, answer)
		}
		var other struct {
			ID string `json:"removal_id"`
		}
		must200(t, f.p.url, f.admin, "removal_create", fmt.Sprintf(`{"from":%q,"reason":"r"}`, more.ID), &other)
		f.startRemoval(other.ID)
		f.removal(other.ID, "done", "")

		for _, secret := range []string{first, second} {
			if found := holds(t, f, secret); len(found) > 0 {
				t.Errorf("the text is still in: %s", strings.Join(found, ", "))
			}
		}
		is, _ := history(t, f.cloned("ana/shop"))
		for i := range before {
			want := strings.ReplaceAll(strings.ReplaceAll(before[i], first, masked), second, masked)
			if i >= len(is) || is[i] != want {
				t.Errorf("commit %d differs from %q", i, want)
			}
		}

		// Cancelled: all is as it was.
		refs := f.refIDs()
		third := f.block("stays-and-is-not-removed")
		f.removal(third, "blocked", "ready")
		if status, answer := f.operate(bob, "removal_cancel", fmt.Sprintf(`{"removal_id":%q}`, third)); status != 403 {
			t.Errorf("cancel by another: %d %s", status, answer)
		}
		must200(t, f.p.url, f.admin, "removal_cancel", fmt.Sprintf(`{"removal_id":%q}`, third), nil)
		f.cloned("ana/shop")
		if f.refIDs() != refs {
			t.Error("a cancelled block changed refs")
		}
		// Unknown ids are limited; known ones are not.
		ids := make([]string, 1000)
		for i := range ids {
			b := make([]byte, 20)
			rand.Read(b)
			ids[i] = `"` + hex.EncodeToString(b) + `"`
		}
		lookup := fmt.Sprintf(`{"repo":"ana/shop","ids":[%s]}`, strings.Join(ids, ","))
		if status, answer := f.operate(bob, "git_id_lookup", lookup); status != 200 {
			t.Errorf("git_id_lookup: %d %s", status, answer)
		}
		if status, answer := f.operate(bob, "git_id_lookup", lookup); status != 429 {
			t.Errorf("git_id_lookup over the limit: %d %s", status, answer)
		}
		f.stopped()
	})
}

// A removed text in a path stands in no error and no archive.
func TestRemovalPathsEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		secret := secretText()
		name := "keys/" + secret + ".txt"
		f.commit(f.work, "one", name, "1\n", "stays.txt", "stays\n")
		f.push(f.work, "origin", "HEAD:main")
		var tip struct {
			ID string `json:"changeset_id"`
		}
		must200(t, f.p.url, f.admin, "changeset_get", `{"repo":"ana/shop","rev":"main"}`, &tip)
		draft := func(text string) string {
			var made struct {
				ID string `json:"changeset_id"`
			}
			must200(t, f.p.url, f.admin, "changeset_create", fmt.Sprintf(
				`{"repo":"ana/shop","parent_id":%q,"message":"m","changes":[{"path":%q,"text":%q}]}`, tip.ID, name+".new", text), &made)
			return made.ID
		}
		one, other := draft("2\n"), draft("3\n")
		must200(t, f.p.url, f.admin, "land", fmt.Sprintf(`{"repo":"ana/shop","ref":"main","source":%q}`, one), nil)
		archive := func() (int, []byte) {
			req, err := http.NewRequest("GET", f.p.url+"/v1/repos/ana/shop/archive/main.tar", nil)
			must(t, err)
			req.Header.Set("Authorization", "Bearer "+f.admin)
			res, err := http.DefaultClient.Do(req)
			must(t, err)
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			must(t, err)
			return res.StatusCode, body
		}
		id := f.block(secret)
		conflict := fmt.Sprintf(`{"repo":"ana/shop","ref":"main","source":%q}`, other)
		for _, when := range []string{"at once", "after the scan"} {
			if status, body := archive(); status != 503 || bytes.Contains(body, []byte(secret)) {
				t.Errorf("an archive %s: %d, %d bytes", when, status, len(body))
			}
			if status, answer := f.operate(f.admin, "land", conflict); status == 200 || strings.Contains(answer, secret) {
				t.Errorf("land %s: %d %s", when, status, answer)
			}
			f.removal(id, "blocked", "ready")
		}
		// A removal of a path name hides the whole repository until the switch.
		if status, answer := f.operate(f.admin, "file_read", `{"repo":"ana/shop","files":[{"path":"stays.txt"}]}`); status != 503 {
			t.Errorf("file_read of another file: %d %s", status, answer)
		}
		must200(t, f.p.url, f.admin, "removal_cancel", fmt.Sprintf(`{"removal_id":%q}`, id), nil)
		f.stopped()
	})
}

// A land that would merge the file with the text is refused during the block,
// one that leaves the file alone succeeds (removal.md, test 7).
func TestRemovalMergeDuringBlockEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		secret := secretText()
		f.commit(f.work, "base", "app.env", "A=1\nKEY="+secret+"\nB=2\nC=3\nD=4\nE=5\n", "other.txt", "o\n")
		f.push(f.work, "origin", "HEAD:main")
		var tip struct {
			ID string `json:"changeset_id"`
		}
		must200(t, f.p.url, f.admin, "changeset_get", `{"repo":"ana/shop","rev":"main"}`, &tip)
		draft := func(path, old, to string) string {
			var made struct {
				ID string `json:"changeset_id"`
			}
			must200(t, f.p.url, f.admin, "changeset_create", fmt.Sprintf(
				`{"repo":"ana/shop","parent_id":%q,"message":"m","changes":[{"path":%q,"edits":[{"old":%q,"new":%q}]}]}`,
				tip.ID, path, old, to), &made)
			return made.ID
		}
		first, second, apart := draft("app.env", "A=1", "A=10"), draft("app.env", "E=5", "E=50"), draft("other.txt", "o", "p")
		land := func(source string) (int, string) {
			return f.operate(f.admin, "land", fmt.Sprintf(`{"repo":"ana/shop","ref":"main","source":%q}`, source))
		}
		must200(t, f.p.url, f.admin, "land", fmt.Sprintf(`{"repo":"ana/shop","ref":"main","source":%q}`, first), nil)
		id := f.block(secret)
		status, answer := land(second)
		// The merge may not read the file, which is what the answer says.
		if status != 503 || !strings.Contains(answer, "a removal blocks this") || strings.Contains(answer, secret) {
			t.Errorf("a land that merges the text: %d %s", status, answer)
		}
		if status, answer := land(apart); status != 200 {
			t.Errorf("a land that leaves the file alone: %d %s", status, answer)
		}
		must200(t, f.p.url, f.admin, "removal_cancel", fmt.Sprintf(`{"removal_id":%q}`, id), nil)
		f.stopped()
	})
}

// Files by path, a whole tail, and a tag: named, not searched for.
func TestRemovalNamedEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		one, two := secretText(), secretText()
		f.commit(f.work, "env", ".env", "K="+one+"\n", "stays.txt", "stays\n")
		f.commit(f.work, "env again", ".env", "K="+two+"\n")
		f.commit(f.work, "written by "+one+two, "more.txt", "more\n")
		f.push(f.work, "origin", "HEAD:main")
		before, _ := history(t, f.cloned("ana/shop"))
		var head struct {
			ID string `json:"changeset_id"`
		}
		must200(t, f.p.url, f.admin, "changeset_get", `{"repo":"ana/shop","rev":"main"}`, &head)

		must200(t, f.p.url, f.admin, "repo_set", `{"repo":"ana/shop","archived":true}`, nil)
		var made struct {
			ID string `json:"removal_id"`
		}
		must200(t, f.p.url, f.admin, "removal_create",
			fmt.Sprintf(`{"repo":"ana/shop","files":[{"path":".env"}],"changesets":[%q],"reason":"r"}`, head.ID), &made)
		f.startRemoval(made.ID)
		f.removal(made.ID, "done", "")
		for _, secret := range []string{one, two} {
			if found := holds(t, f, secret); len(found) > 0 {
				t.Errorf("the text is still in: %s", strings.Join(found, ", "))
			}
		}
		is, _ := history(t, f.cloned("ana/shop"))
		if len(is) != len(before) || is[0] != before[0] {
			t.Fatalf("%q", is)
		}
		for i := 1; i < 3; i++ {
			_, was, _ := strings.Cut(before[i], "== .env\n")
			_, now, _ := strings.Cut(is[i], "== .env\n")
			content, rest, _ := strings.Cut(now, "== ")
			if _, old, _ := strings.Cut(was, "== "); !strings.HasPrefix(content, "erased ") || rest != old {
				t.Errorf("commit %d: %q", i, is[i])
			}
		}
		if !strings.Contains(is[3], "erased") || strings.Contains(is[3], "written by") ||
			!strings.Contains(is[3], "== more.txt\nmore\n") || !strings.Contains(is[3], "== stays.txt\nstays\n") {
			t.Errorf("the erased changeset: %q", is[3])
		}
		// The mode from before the block is back.
		f.commit(f.work, "later", "later.txt", "x\n")
		if out, err := f.git(f.work, "push", "origin", "HEAD:refs/heads/later"); err == nil || !strings.Contains(out, "archived") {
			t.Errorf("a push to the archived repository: %v\n%s", err, out)
		}
		f.stopped()
	})
}

// An LFS object that holds the text is deleted; the history stays (removal.md,
// "LFS objects").
func TestRemovalLFSEndToEnd(t *testing.T) {
	needLFS(t)
	databases(t, func(t *testing.T, f *forge) {
		f.reachable()
		secret := secretText()
		run := func(dir string, args ...string) string {
			t.Helper()
			out, err := f.git(dir, args...)
			if err != nil {
				t.Fatalf("git %s: %v\n%s\nserver:\n%s", strings.Join(args, " "), err, out, f.p.logged())
			}
			return out
		}
		dir := f.cloned("ana/shop")
		run(dir, "lfs", "install", "--local")
		run(dir, "lfs", "track", "*.bin")
		kept := strings.Repeat("\x00kept ", 50_000)
		f.commit(dir, "large", "big.bin", strings.Repeat("\x00data ", 50_000)+secret, "kept.bin", kept)
		f.push(dir, "origin", "HEAD:main")
		refs := f.refIDs()

		id := f.block(secret)
		f.startRemoval(id)
		f.removal(id, "done", "")
		if found := holds(t, f, secret); len(found) > 0 {
			t.Errorf("the text is still in: %s", strings.Join(found, ", "))
		}
		if f.refIDs() != refs {
			t.Error("a removal of an LFS object changed commits")
		}
		after := f.cloned("ana/shop")
		run(after, "lfs", "install", "--local")
		if out, err := f.git(after, "lfs", "pull"); err == nil || !strings.Contains(out, "removed by the operator (removal "+id) {
			t.Errorf("lfs pull: %v\n%s", err, out)
		}
		run(after, "lfs", "pull", "--include=kept.bin")
		sameFiles(t, after, map[string]string{"kept.bin": kept})
		// The old clone has the object still and cannot send it back.
		if out, err := f.git(dir, "lfs", "push", "--all", "origin"); err == nil || !strings.Contains(out, "removed by the operator") {
			t.Errorf("lfs push of the removed object: %v\n%s", err, out)
		}
		f.stopped()
	})
}

// A download that runs when the block comes ends within seconds, and no old
// ETag is confirmed afterwards (removal.md, test 6).
func TestRemovalCutsDownloadsEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		secret := secretText()
		large := make([]byte, 40<<20)
		rand.Read(large)
		copy(large, secret)
		f.commit(f.work, "large", "large.bin", string(large))
		f.push(f.work, "origin", "HEAD:main")
		tip := f.head(f.work, "HEAD")

		get := func(etag string) *http.Response {
			t.Helper()
			req, err := http.NewRequest("GET", f.p.url+"/v1/repos/ana/shop/raw/main/large.bin", nil)
			must(t, err)
			req.Header.Set("Authorization", "Bearer "+f.admin)
			if etag != "" {
				req.Header.Set("If-None-Match", etag)
			}
			res, err := http.DefaultClient.Do(req)
			must(t, err)
			return res
		}
		line := "want " + tip + " side-band-64k ofs-delta\n"
		req, err := http.NewRequest("POST", f.url(f.admin, "ana/shop")+"/git-upload-pack",
			strings.NewReader(fmt.Sprintf("%04x%s00000009done\n", len(line)+4, line)))
		must(t, err)
		req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
		clone, err := http.DefaultClient.Do(req)
		must(t, err)
		defer clone.Body.Close()
		raw := get("")
		defer raw.Body.Close()
		etag := raw.Header.Get("ETag")
		// Both are read slowly, so that they run when the block comes.
		for _, res := range []*http.Response{clone, raw} {
			if res.StatusCode != 200 {
				t.Fatal(res.Status)
			}
			_, err := io.ReadFull(res.Body, make([]byte, 100_000))
			must(t, err)
		}

		id := f.block(secret)
		time.Sleep(4 * time.Second)
		for name, res := range map[string]*http.Response{"the clone": clone, "raw": raw} {
			got, err := io.Copy(io.Discard, bufio.NewReader(res.Body))
			if err == nil || got > 30<<20 {
				t.Errorf("%s went on: %d bytes more, %v", name, got, err)
			}
		}
		again := get(etag)
		body, err := io.ReadAll(again.Body)
		must(t, err)
		again.Body.Close()
		if again.StatusCode != 503 || !bytes.Contains(body, []byte("removal")) {
			t.Errorf("raw with the old ETag: %d %s", again.StatusCode, body)
		}
		must200(t, f.p.url, f.admin, "removal_cancel", fmt.Sprintf(`{"removal_id":%q}`, id), nil)
		f.stopped()
	})
}

// Lands go on while the removal runs, and none is lost (removal.md, test 9).
func TestRemovalWhileLandingEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		secret := secretText()
		f.commit(f.work, "secret", "s.env", "S="+secret+"\n")
		f.push(f.work, "origin", "HEAD:main")
		stop, landed := make(chan struct{}), make(chan []string)
		go func() {
			var out []string
			defer func() { landed <- out }()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				case <-time.After(50 * time.Millisecond):
				}
				var tip struct {
					ID string `json:"changeset_id"`
				}
				var made struct {
					ID string `json:"changeset_id"`
				}
				// Errors are retried: the server may hold a create for a moment.
				if status, _, err := post(f.p.url, f.admin, "changeset_get", `{"repo":"ana/shop","rev":"main"}`, &tip); err != nil || status != 200 {
					continue
				}
				message := fmt.Sprintf("landed %d", i)
				if status, _, err := post(f.p.url, f.admin, "changeset_create", fmt.Sprintf(
					`{"repo":"ana/shop","parent_id":%q,"message":%q,"changes":[{"path":"l/%d","text":"x"}]}`, tip.ID, message, i), &made); err != nil || status != 200 {
					continue
				}
				var ignored any
				if status, _, err := post(f.p.url, f.admin, "land",
					fmt.Sprintf(`{"repo":"ana/shop","ref":"main","source":%q}`, made.ID), &ignored); err == nil && status == 200 {
					out = append(out, message)
				}
			}
		}()
		time.Sleep(time.Second)
		id := f.block(secret)
		f.startRemoval(id)
		f.removal(id, "done", "")
		time.Sleep(time.Second)
		close(stop)
		messages := <-landed
		if len(messages) < 3 {
			t.Fatal("too few lands to say anything:", messages)
		}
		log := taltest.Git(t, f.cloned("ana/shop"), "log", "--format=%s", "origin/main")
		for _, m := range messages {
			if !strings.Contains(log, m+"\n") {
				t.Errorf("%q is not in the new history", m)
			}
		}
		if found := holds(t, f, secret); len(found) > 0 {
			t.Errorf("the text is still in: %s", strings.Join(found, ", "))
		}
		f.stopped()
	})
}

// A database from before the removal brings the text back; the file under
// removals/ removes it again, with the same new ids (removal.md, test 14). Two
// removals, of which one file and one message hold both texts.
func TestRemovalRestoreEndToEnd(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		t.Run("disk", func(t *testing.T) { restoreRemovals(t, dsn, nil) })
		if strings.HasPrefix(dsn, "postgres") {
			dsn = emptyDatabase(t, dsn)
		}
		t.Run("bucket", func(t *testing.T) { restoreRemovals(t, dsn, taltest.NewS3(t)) })
	})
}

// restoreRemovals keeps the contents on disk, or with fake in its bucket.
func restoreRemovals(t *testing.T, dsn string, fake *taltest.S3) {
	f := newForge(t, dsn)
	// The new install has the same bucket.
	inFake := func() {
		b, err := os.ReadFile(f.in.config)
		must(t, err)
		must(t, os.WriteFile(f.in.config, []byte(strings.Replace(string(b), "{", `{"contents":`+fake.Contents("main")+`,`, 1)), 0o600))
	}
	one, two := secretText(), secretText()
	f.commit(f.work, "one "+one, "one.env", "A="+one+"\n", "stays.txt", "stays\n")
	f.commit(f.work, "two "+one+" and "+two, "two.env", "B="+two+"\n", "both.env", "keep\n"+one+"\nalso\n"+two+"\n")
	f.commit(f.work, "after", "after.txt", "after\n")
	f.push(f.work, "origin", "HEAD:main")
	if fake != nil {
		bucketed(t, f, fake) // leaves the server stopped
	} else {
		f.p.cmd.Process.Signal(syscall.SIGTERM)
		f.p.wait(t)
	}
	backup := strings.TrimSpace(ok(t, nil, "backup", "--config", f.in.config, t.TempDir()))
	f.start()
	// A commit that the backup does not have, as with a backup of last night.
	f.commit(f.work, "late "+one, "late.txt", "C="+two+"\n")
	f.push(f.work, f.url(f.admin, "ana/shop"), "HEAD:late") // another port now
	for _, secret := range []string{one, two} {
		id := f.block(secret)
		f.startRemoval(id)
		f.removal(id, "done", "")
	}
	// The restored server has no late branch.
	var refs strings.Builder
	for line := range strings.Lines(f.refIDs()) {
		if !strings.HasSuffix(line, "refs/heads/late\n") {
			refs.WriteString(line)
		}
	}
	old := f.in.dataDir
	f.p.cmd.Process.Signal(syscall.SIGTERM)
	f.p.wait(t)

	// The old database and contents, the keys, and the newest removals/.
	database := "sqlite"
	if strings.HasPrefix(dsn, "postgres") {
		database = emptyDatabase(t, dsn)
	}
	f.in, f.dsn = install(t, database), database
	parts := []string{"keys", "removals"}
	if fake != nil {
		inFake()
		parts = parts[:1] // the records are in the bucket
	}
	_, errs, code := tal(t, nil, "", "", "restore", "--config", f.in.config, backup)
	if code != 0 || fake != nil && !strings.Contains(errs, "not counted as faults") {
		t.Fatalf("restore: exit %d\n%s", code, errs)
	}
	for _, part := range parts {
		must(t, filepath.WalkDir(filepath.Join(old, part), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(old, path)
			if err != nil {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			to := filepath.Join(f.in.dataDir, rel)
			if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
				return err
			}
			return os.WriteFile(to, b, 0o600)
		}))
	}
	if fake == nil && len(holds(t, f, one)) == 0 {
		t.Fatal("the backup does not hold the text")
	}
	f.start()
	for until := time.Now().Add(90 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		var list struct {
			Removals []removalState `json:"removals"`
		}
		must200(t, f.p.url, f.admin, "removal_list", `{}`, &list)
		if len(list.Removals) == 2 && list.Removals[0].State == "done" && list.Removals[1].State == "done" {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("not run again: %+v\n%s", list, f.p.logged())
		}
	}
	for _, secret := range []string{one, two} {
		if found := holds(t, f, secret); len(found) > 0 {
			t.Errorf("the text is still in: %s", strings.Join(found, ", "))
		}
		if fake != nil && fake.Contains(secret) {
			t.Error("the bucket still has the text")
		}
	}
	if got := f.refIDs(); got != refs.String() {
		t.Errorf("the ids after the restore:\n%s\nbefore it:\n%s", got, refs.String())
	}
	if got, want := taltest.Git(t, f.cloned("ana/shop"), "show", "HEAD:both.env"), "keep\n"+masked+"\nalso\n"+masked+"\n"; got != want {
		t.Errorf("the file with both texts: %q", got)
	}
	f.stop()
	verify(t, f.in.config)
}
