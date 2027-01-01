package server

// A removal with two servers: each home does the part on its repository
// (removal.md, "Step 4"). Afterwards the text is on no server and in no version
// in the bucket.

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

const leaked = "leaked-0123456789-abcdefgh"

// gitAt pushes what work has to a repository at server i.
func (c *cluster) gitAt(i int, work, repo string) {
	c.t.Helper()
	url := strings.Replace(c.nodes[i].url, "://", "://git:"+c.w.token+"@", 1) + "/" + repo + ".git"
	taltest.Git(c.t, work, "push", "--quiet", url, "main")
}

// shared makes ana/shop and its fork at server home, so that it is their home:
// the shop gets the leaked text, the fork does not. Each has a git copy there.
func (c *cluster) shared(home int) {
	c.t.Helper()
	work := c.t.TempDir()
	commit := func(name, text string) {
		must(c.t, os.WriteFile(filepath.Join(work, name), []byte(text), 0o600))
		taltest.Git(c.t, work, "add", name)
		taltest.Git(c.t, work, "commit", "--quiet", "-m", name)
	}
	taltest.Git(c.t, work, "init", "--quiet", "-b", "main")
	c.must200(home, "repo_create", `{"repo":"ana/shop"}`)
	commit("a", "clean\n")
	c.gitAt(home, work, "ana/shop")
	c.must200(home, "repo_fork", `{"repo":"ana/shop","to":"ana/fork"}`)
	c.until(30*time.Second, "the fork has its copy", func() bool { return len(c.copiesOn(home)) >= 2 })
	commit("s.env", "S="+leaked+"\n")
	c.gitAt(home, work, "ana/shop")
}

// removal blocks the leaked text at server i, waits for the plan and starts.
func (c *cluster) removal(i int) (id string) {
	c.t.Helper()
	var made struct {
		ID string `json:"removal_id"`
	}
	must(c.t, json.Unmarshal([]byte(c.must200(i, "removal_create",
		`{"repo":"ana/shop","literals":[{"find":"`+leaked+`"}]}`)), &made))
	return made.ID
}

func (c *cluster) removalGet(i int, id string) (got struct {
	State, Phase string
	PlanID       string `json:"plan_id"`
	LastError    string `json:"last_error"`
}) {
	c.t.Helper()
	must(c.t, json.Unmarshal([]byte(c.must200(i, "removal_get", `{"removal_id":"`+id+`"}`)), &got))
	return got
}

func (c *cluster) startRemoval(i int, id string) {
	c.t.Helper()
	c.until(60*time.Second, "there is a plan", func() bool { return c.removalGet(i, id).Phase == "ready" })
	c.must200(i, "removal_start", `{"removal_id":"`+id+`","plan_id":"`+c.removalGet(i, id).PlanID+`"}`)
}

func (c *cluster) done(i int, id string, within time.Duration) {
	c.t.Helper()
	var last string
	for deadline := time.Now().Add(within); ; time.Sleep(200 * time.Millisecond) {
		got := c.removalGet(i, id)
		if got.State == "done" {
			return
		}
		if last = got.Phase + ": " + got.LastError; time.Now().After(deadline) {
			c.t.Fatal("the removal is not done: ", last)
		}
	}
}

// found lists the places of server i that hold the leaked text: objects of git
// directories and all other files.
func (c *cluster) found(i int) (at []string) {
	c.t.Helper()
	must(c.t, filepath.WalkDir(c.nodes[i].dir, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			if os.IsNotExist(err) { // a server deletes while we look
				return nil
			}
			return err
		case d.IsDir() && strings.HasSuffix(path, "r.git"):
			out, err := exec.Command("git", "--git-dir="+path, "cat-file", "--batch-all-objects", "--batch").Output()
			if err != nil {
				at = append(at, "a broken git directory "+path)
			} else if bytes.Contains(out, []byte(leaked)) {
				at = append(at, "an object of "+path)
			}
			return filepath.SkipDir
		case !d.Type().IsRegular():
			return nil
		}
		b, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return nil
		}
		if z, e := gzip.NewReader(bytes.NewReader(b)); e == nil {
			if raw, e := io.ReadAll(z); e == nil {
				b = raw
			}
		}
		if bytes.Contains(b, []byte(leaked)) {
			at = append(at, path)
		}
		return err
	}))
	return at
}

// gone waits until no server and no version in the bucket holds the text. The
// git files of before are compressed, so they are asked for by name.
func (c *cluster) gone(before []string, servers ...int) {
	c.t.Helper()
	var at []string
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(2 * time.Second) {
		at = nil
		for _, i := range servers {
			at = append(at, c.found(i)...)
		}
		if len(at) == 0 {
			break
		}
		if time.Now().After(deadline) {
			c.t.Fatal("the text is still there: ", at)
		}
	}
	if c.bucket.Contains(leaked) {
		c.t.Error("a version in the bucket holds the text")
	}
	kept := c.bucket.Versions("cluster/git/")
	for _, key := range before {
		if slices.Contains(kept, key) {
			c.t.Error("a git file from before is kept: ", key)
		}
	}
}

// Both servers run; the home of the repositories is the second one, which has
// the text in its copy. A clean fork opens there while the shop stays blocked.
func TestRemovalAcrossServers(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 2, "", "")
		c.start(0)
		c.start(1)
		c.shared(1)
		if len(c.found(1)) == 0 {
			t.Fatal("the home does not have the text")
		}
		// The first server reads it too: its cache holds it.
		c.must200(0, "file_read", `{"repo":"ana/shop","files":[{"path":"s.env"}]}`)
		before := c.bucket.Versions("cluster/git/")
		id := c.removal(0)
		c.until(30*time.Second, "the clean fork opens at its home", func() bool {
			return c.count(`SELECT count(*) FROM removal_repos x JOIN repos r ON r.repo_id=x.repo_id
				WHERE r.name='fork' AND x.state='open'`) == 1
		})
		if got := c.removalGet(0, id); got.State != "blocked" {
			t.Error("state", got.State)
		}
		c.startRemoval(0, id)
		c.done(0, id, 60*time.Second)
		if n := c.count(`SELECT count(*) FROM jobs WHERE kind='removal_repo'`); n != 0 {
			t.Error(n, "steps are left")
		}
		c.gone(before, 0, 1)
	})
}

// The home dies within a step: the other server takes its repositories and the
// removal ends, within 40 s of a death in the step "copy". The dead server drops
// what it has when it starts again.
func TestRemovalHomeDiesInStep(t *testing.T) {
	for step, point := range map[string]string{"clean": "removal.step", "copy": "removal.copies", "open": "removal.open_repaired"} {
		t.Run(step, func(t *testing.T) {
			onCluster(t, func(t *testing.T, w world) {
				c := newCluster(t, w, 2, "", "")
				flag := filepath.Join(t.TempDir(), "stop")
				c.nodes[1].env = []string{"TAL_TEST_STOP_AT=" + point, "TAL_TEST_FLAG=" + flag}
				c.start(0)
				c.start(1)
				c.shared(1)
				before := c.bucket.Versions("cluster/git/")
				// Before the scan adds the first step; a later one is stopped
				// only by its own point.
				must(t, os.WriteFile(flag, nil, 0o600))
				id := c.removal(0)
				if step != "clean" {
					c.startRemoval(0, id)
				}
				c.until(30*time.Second, "the home stands in the step", func() bool { _, err := os.Stat(flag); return err != nil })
				c.kill(1)
				if step == "clean" {
					c.startRemoval(0, id)
				}
				c.done(0, id, 40*time.Second)
				c.nodes[1].env = nil
				c.start(1)
				c.gone(before, 0, 1)
			})
		})
	}
}

// The home is down from before the removal until after it.
func TestRemovalHomeDown(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 2, "", "")
		c.start(0)
		c.start(1)
		c.shared(1)
		before := c.bucket.Versions("cluster/git/")
		c.kill(1)
		id := c.removal(0)
		c.startRemoval(0, id)
		c.done(0, id, 60*time.Second)
		c.start(1)
		c.gone(before, 0, 1)
	})
}
