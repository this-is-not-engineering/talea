package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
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

// bucketed moves the installation of f from the disk into the bucket of fake,
// the way servers.md says.
func bucketed(t *testing.T, f *forge, fake *taltest.S3) {
	t.Helper()
	to := filepath.Join(t.TempDir(), "contents.json")
	must(t, os.WriteFile(to, []byte(fake.Contents("main")), 0o600))
	ok(t, nil, "contents", "copy", "--config", f.in.config, "--to", to)
	f.stop()
	ok(t, nil, "contents", "copy", "--config", f.in.config, "--to", to)
	b, err := os.ReadFile(f.in.config)
	must(t, err)
	must(t, os.WriteFile(f.in.config, []byte(strings.Replace(string(b), "{", `{"contents":`+fake.Contents("main")+`,`, 1)), 0o600))
	must(t, os.RemoveAll(filepath.Join(f.in.dataDir, "contents")))
}

func (f *forge) database() *sql.DB {
	f.t.Helper()
	driver, dsn := "sqlite", filepath.Join(f.in.dataDir, "tal.db")
	if f.dsn != "sqlite" {
		driver, dsn = "pgx", f.dsn
	}
	d, err := sql.Open(driver, dsn)
	must(f.t, err)
	f.t.Cleanup(func() { d.Close() })
	if driver == "sqlite" {
		_, err = d.Exec(`PRAGMA busy_timeout=10000`)
		must(f.t, err)
	}
	return d
}

// snapshotted makes the jobs snapshot due until there is a snapshot of so many
// repositories.
func (f *forge) snapshotted(repos int) {
	f.t.Helper()
	d := f.database()
	for until := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		var n int
		err := d.QueryRow(`SELECT count(DISTINCT repo_id) FROM snapshots WHERE kind='copy'`).Scan(&n)
		must(f.t, err)
		if n >= repos {
			return
		}
		if time.Now().After(until) {
			f.t.Fatalf("%d repositories have a snapshot, want %d\n%s", n, repos, f.p.logged())
		}
		_, err = d.Exec(`UPDATE jobs SET run_after=0 WHERE kind='snapshot' AND lease_until=0`)
		must(f.t, err)
	}
}

// basePack is the key of the pack of the base of a pool.
func (f *forge) basePack() string {
	f.t.Helper()
	var repo []byte
	var removalNo int64
	var list string
	must(f.t, f.database().QueryRow(`SELECT repo_id, removal_no, files FROM snapshots WHERE kind='base'`).
		Scan(&repo, &removalNo, &list))
	var files struct {
		Files []struct{ Name, SHA256 string }
	}
	must(f.t, json.Unmarshal([]byte(list), &files))
	for _, file := range files.Files {
		if strings.HasSuffix(file.Name, ".pack") {
			return fmt.Sprintf("main/git/%x/%d/%s", repo, removalNo, file.SHA256)
		}
	}
	f.t.Fatal("the base has no pack")
	return ""
}

// packsHold searches every version of every pack that the bucket keeps.
func packsHold(t *testing.T, fake *taltest.S3, text string) (packs int, found bool) {
	t.Helper()
	var all [][]byte
	fake.Each("main/git/", func(_ string, data []byte) {
		if bytes.HasPrefix(data, []byte("PACK")) {
			all = append(all, slices.Clone(data))
		}
	})
	for _, data := range all {
		dir := t.TempDir()
		taltest.Git(t, dir, "init", "--quiet", "--bare")
		unpack := exec.Command("git", "--git-dir="+dir, "unpack-objects", "-q")
		unpack.Stdin = bytes.NewReader(data)
		if out, err := unpack.CombinedOutput(); err != nil {
			t.Fatalf("a pack of the bucket: %v\n%s", err, out)
		}
		out, err := exec.Command("git", "--git-dir="+dir, "cat-file", "--batch-all-objects", "--batch").Output()
		must(t, err)
		found = found || bytes.Contains(out, []byte(text))
	}
	return len(all), found
}

// One server with a bucket: the change from disk, the git copy that comes back
// from a snapshot and a base after the directory is lost (servers.md, test 6),
// and a removal that reaches the snapshots (test 7).
func TestBucketEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		fake := taltest.NewS3(t)
		secret := secretText()
		f.commit(f.work, "secret", "one.env", "A="+secret+"\n")
		f.commit(f.work, "clean", "one.env", "A=\n")
		f.push(f.work, "origin", "HEAD:main")
		bucketed(t, f, fake)
		f.start()
		verify(t, f.in.config)
		must200(t, f.p.url, f.admin, "repo_fork", `{"repo":"ana/shop","to":"ana/copy"}`, nil)
		fork := f.cloned("ana/copy")
		f.commit(fork, "own work of the fork", "fork.txt", "fork\n")
		f.push(fork, "origin", "HEAD:main")
		before, _ := history(t, f.cloned("ana/shop"))
		beforeFork, _ := history(t, f.cloned("ana/copy"))
		f.snapshotted(2)
		if n, found := packsHold(t, fake, secret); n == 0 || !found {
			t.Fatalf("%d packs in the bucket, the text is in one: %v", n, found)
		}

		// The directory of the git copies is lost: they come from the bucket.
		// The pack of the base is damaged there: the snapshot of the fork cannot
		// be used without it, and the rows stand in (servers.md, test 6).
		basePack := f.basePack()
		f.stop()
		whole := slices.Clone(fake.Data(basePack))
		if len(whole) == 0 {
			t.Fatalf("no file %s", basePack)
		}
		data := slices.Clone(whole)
		data[len(data)-1] ^= 1
		fake.Set(basePack, data, 0)
		must(t, os.RemoveAll(filepath.Join(f.in.dataDir, "git")))
		must(t, os.RemoveAll(filepath.Join(f.in.dataDir, "cache")))
		f.start()
		asked := fake.Requests("GET", "main/git/")
		f.kept(secretText(), map[string][]string{"ana/shop": before, "ana/copy": beforeFork})
		if fake.Requests("GET", "main/git/") == asked || !strings.Contains(f.p.logged(), "a snapshot cannot be used") {
			t.Errorf("the snapshots were not tried\n%s", f.p.logged())
		}

		// The operator puts the file back: a removal needs the base. It leaves no
		// version with the text, neither a content nor a pack.
		fake.Set(basePack, whole, 0)
		id := f.block(secret)
		f.startRemoval(id)
		f.removal(id, "done", "")
		f.kept(secret, map[string][]string{"ana/shop": before, "ana/copy": beforeFork})
		f.snapshotted(2)
		if _, found := packsHold(t, fake, secret); found || fake.Contains(secret) {
			t.Errorf("the bucket still has the text\n%s", f.p.logged())
		}
		if strings.Contains(f.p.logged(), fake.Secret) || strings.Contains(f.p.logged(), fake.KeyID) {
			t.Error("a credential is in the log")
		}
		f.stop()
		verify(t, f.in.config)
	})
}

// kill -9 while a snapshot is sent: the job does it again (servers.md, test 8).
func TestSnapshotKillEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		fake := taltest.NewS3(t)
		bucketed(t, f, fake)
		f.start("TAL_TEST_KILL=snapshot.put:1")
		f.cloned("ana/shop")
		d := f.database()
		for {
			select {
			case <-f.p.ended:
			case <-time.After(200 * time.Millisecond):
				_, err := d.Exec(`UPDATE jobs SET run_after=0 WHERE kind='snapshot' AND lease_until=0`)
				must(t, err)
				continue
			}
			break
		}
		if status := f.p.wait(t); status.Signal() != syscall.SIGKILL {
			t.Fatal("the server ended with", status, f.p.logged())
		}
		_, err := d.Exec(`UPDATE jobs SET lease_until=0`)
		must(t, err)
		f.start()
		f.snapshotted(1)
		f.stop()
		verify(t, f.in.config)
	})
}

// The way back from a bucket to the data directory, with a removal between the
// two runs of the copy.
func TestContentsCopyToDiskEndToEnd(t *testing.T) {
	databases(t, func(t *testing.T, f *forge) {
		fake := taltest.NewS3(t)
		secret := secretText()
		f.commit(f.work, "secret", "one.env", "A="+secret+"\n", "stays.txt", "stays\n")
		f.commit(f.work, "clean", "one.env", "A=\n")
		f.push(f.work, "origin", "HEAD:main")
		bucketed(t, f, fake)
		f.start()
		before, _ := history(t, f.cloned("ana/shop"))

		to := filepath.Join(t.TempDir(), "contents.json")
		must(t, os.WriteFile(to, []byte(`"disk"`), 0o600))
		ok(t, nil, "contents", "copy", "--config", f.in.config, "--to", to)
		id := f.block(secret)
		f.startRemoval(id)
		f.removal(id, "done", "")
		f.stop()
		ok(t, nil, "contents", "copy", "--config", f.in.config, "--to", to)

		b, err := os.ReadFile(f.in.config)
		must(t, err)
		must(t, os.WriteFile(f.in.config, []byte(strings.Replace(string(b), `"contents":`+fake.Contents("main")+`,`, "", 1)), 0o600))
		// Nothing comes from the bucket any more, also not the git copies.
		fake.Fail(taltest.S3Fault{Status: 503, Times: -1})
		must(t, os.RemoveAll(filepath.Join(f.in.dataDir, "git")))
		must(t, os.RemoveAll(filepath.Join(f.in.dataDir, "cache")))
		verify(t, f.in.config)
		f.start()
		f.kept(secret, map[string][]string{"ana/shop": before})
		if found := holds(t, f, secret); len(found) > 0 {
			t.Errorf("the text is still in: %s", strings.Join(found, ", "))
		}
		f.stop()
		verify(t, f.in.config)
	})
}
