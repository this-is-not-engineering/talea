package server

// Read copies with several servers (servers.md, "Read copies" and test 13).

import (
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// unlimited lifts the limits of calls of ana, who is every caller of a test.
func unlimited(t *testing.T, w world) {
	t.Helper()
	d, err := db.Open(ctx, w.cfg.DSN())
	must(t, err)
	defer d.Close()
	must(t, d.Tx(ctx, func(tx *sql.Tx) error {
		ana, err := access.Resolve(ctx, tx, access.Credential{Token: w.token}, "http")
		if err != nil {
			return err
		}
		for _, name := range []string{"calls_per_minute", "calls_at_once", "git_at_once"} {
			many := int64(1_000_000)
			if err := access.LimitSet(ctx, tx, ana, access.LimitSetInput{Principal: "ana", Name: name, Value: &many}); err != nil {
				return err
			}
		}
		return nil
	}))
}

// paths numbers the files, so that each commit of a test adds one.
var paths atomic.Int64

// landed makes a commit on parent and lands it on main.
func (c *cluster) landed(create, land int, parent, message string) (id, git string) {
	c.t.Helper()
	var made struct {
		ID  string `json:"changeset_id"`
		Git string `json:"git_id"`
	}
	from := "null"
	if parent != "" {
		from = `"` + parent + `"`
	}
	must(c.t, json.Unmarshal([]byte(c.must200(create, "changeset_create", `{"repo":"ana/shop","parent_id":`+from+
		`,"message":"`+message+`","changes":[{"path":"f/`+strconv.FormatInt(paths.Add(1), 10)+`","text":"`+message+`\n"}]}`)), &made))
	c.must200(land, "land", `{"repo":"ana/shop","ref":"main","source":"`+made.ID+`"}`)
	return made.ID, made.Git
}

// readDirs are the git directories of the read copies of server i.
func (c *cluster) readDirs(i int) []string {
	c.t.Helper()
	got, err := filepath.Glob(filepath.Join(c.nodes[i].dir, "git", "*", "read", "r.git"))
	must(c.t, err)
	return got
}

// copied sets read_copies of ana/shop and waits for that many.
func (c *cluster) copied(n string, repo string, want int) {
	c.t.Helper()
	c.must200(0, "repo_place", `{"repo":"`+repo+`","read_copies":`+n+`}`)
	c.until(30*time.Second, "the read copies are ready", func() bool {
		return c.count(`SELECT count(*) FROM copies c JOIN repos r ON r.repo_id = c.repo_id
			WHERE c.ready = 1 AND r.name = $1`, strings.TrimPrefix(repo, "ana/")) == want
	})
}

// fromCopy says whether the server at url answers from its own read copy: a ref
// that only that copy has shows it.
func (c *cluster) fromCopy(i int, url, key string) bool {
	c.t.Helper()
	ls := func() string {
		out, err := gitAs(c.t, key, c.t.TempDir(), "ls-remote", url)
		if err != nil {
			c.t.Fatal(err, out)
		}
		return out
	}
	ls() // brings the copy up to the home
	for _, dir := range c.readDirs(i) {
		taltest.Git(c.t, dir, "update-ref", "refs/heads/mark", "refs/heads/main")
	}
	return strings.Contains(ls(), "refs/heads/mark")
}

// Test 13: a land, then a fetch from each server at once shows the new commit,
// 1,000 times; a draft is fetched with each request to another server. Pushes,
// HTTPS and SSH work through a server with a read copy.
func TestReadCopy(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 3, "", "")
		overSSH := make([]string, 3)
		for i, n := range c.nodes {
			overSSH[i] = freePorts(t)
			b, err := os.ReadFile(n.config)
			must(t, err)
			must(t, os.WriteFile(n.config, []byte(`{"ssh_addr":"`+overSSH[i]+`",`+string(b[1:])), 0o600))
		}
		c.start(0)
		c.must200(0, "repo_create", `{"repo":"ana/shop"}`)
		c.start(1)
		c.start(2)
		unlimited(t, w)
		key := keyOfAna(t, w)
		tip, git := c.landed(0, 0, "", "first")
		c.copied("2", "ana/shop", 2)
		if len(c.readDirs(0)) != 0 || len(c.readDirs(1)) != 1 || len(c.readDirs(2)) != 1 {
			t.Fatal("read copies:", len(c.readDirs(0)), len(c.readDirs(1)), len(c.readDirs(2)))
		}
		var place struct {
			Copies []string `json:"copies"`
		}
		must(t, json.Unmarshal([]byte(c.must200(1, "repo_place", `{"repo":"ana/shop"}`)), &place))
		if len(place.Copies) != 2 {
			t.Error("repo_place shows", place.Copies)
		}
		if got := c.must200(2, "server_list", `{}`); strings.Count(got, `"copies":1`) != 2 {
			t.Error("server_list:", got)
		}

		var into [3]string
		for i := range into {
			into[i] = t.TempDir()
			taltest.Git(t, into[i], "init", "--quiet", "--bare", ".")
		}
		began := time.Now()
		for n := range 1000 {
			tip, git = c.landed(n%3, (n+1)%3, tip, "land "+strconv.Itoa(n))
			var all sync.WaitGroup
			for i := range into {
				all.Go(func() {
					out, err := gitAs(t, key, into[i], "fetch", "--quiet", c.gitURL(i, w.token, "ana/shop"), "main")
					if err == nil {
						out, err = gitAs(t, key, into[i], "rev-parse", "FETCH_HEAD")
					}
					if err != nil || strings.TrimSpace(out) != git {
						t.Errorf("land %d, server %d: %v %s, not %s", n, i, err, out, git)
					}
				})
			}
			all.Wait()
			if t.Failed() {
				t.FailNow()
			}
		}
		t.Log("1,000 lands, each fetched from 3 servers:", time.Since(began).Round(time.Second))

		// A draft, with each request of the fetch to another server.
		var draft struct {
			Git string `json:"git_id"`
		}
		must(t, json.Unmarshal([]byte(c.must200(1, "changeset_create", `{"repo":"ana/shop","parent_id":"`+tip+
			`","message":"draft","changes":[{"path":"d","text":"d\n"}]}`)), &draft))
		var changes struct {
			Changes []struct {
				ID string `json:"change_id"`
			} `json:"changes"`
		}
		must(t, json.Unmarshal([]byte(c.must200(0, "change_list", `{"repo":"ana/shop"}`)), &changes))
		if len(changes.Changes) != 1 {
			t.Fatal("changes:", changes.Changes)
		}
		var next atomic.Int64
		var asked [3]atomic.Int64
		rotate := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
			i := next.Add(1) % 3
			asked[i].Add(1)
			u, _ := url.Parse(c.nodes[i].url)
			r.SetURL(u)
		}})
		defer rotate.Close()
		through := strings.Replace(rotate.URL, "://", "://git:"+w.token+"@", 1) + "/ana/shop.git"
		for range 3 {
			dir := t.TempDir()
			taltest.Git(t, dir, "init", "--quiet", "--bare", ".")
			taltest.Git(t, dir, "fetch", "--quiet", through, "refs/changes/"+changes.Changes[0].ID+"/1")
			if got := strings.TrimSpace(taltest.Git(t, dir, "rev-parse", "FETCH_HEAD")); got != draft.Git {
				t.Error("the draft:", got)
			}
			next.Add(1) // the next fetch begins at another server
		}
		if asked[0].Load() == 0 || asked[1].Load() == 0 || asked[2].Load() == 0 {
			t.Error("not every server was asked")
		}

		// Both transports are served from the copy; a session of protocol 0 is one
		// process, which the home makes.
		if !c.fromCopy(1, c.gitURL(1, w.token, "ana/shop"), key) {
			t.Error("HTTPS: not from the read copy")
		}
		over := "ssh://git@" + overSSH[2] + "/ana/shop.git"
		if !c.fromCopy(2, over, key) {
			t.Error("SSH: not from the read copy")
		}
		if out, err := gitAs(t, key, t.TempDir(), "-c", "protocol.version=0", "ls-remote", over); err != nil || strings.Contains(out, "refs/heads/mark") {
			t.Error("protocol 0 over SSH:", err, out)
		}
		work := filepath.Join(t.TempDir(), "w")
		for _, from := range []string{c.gitURL(1, w.token, "ana/shop"), over} {
			os.RemoveAll(work)
			if out, err := gitAs(t, key, t.TempDir(), "clone", "--quiet", from, work); err != nil {
				t.Fatal(err, out)
			}
			for _, args := range [][]string{{"commit", "--quiet", "--allow-empty", "-m", "pushed"}, {"push", "--quiet", "origin", "HEAD:refs/heads/b"}} {
				if out, err := gitAs(t, key, work, args...); err != nil {
					t.Fatal(err, out)
				}
			}
			if out, err := gitAs(t, key, work, "push", "--quiet", "origin", ":refs/heads/b"); err != nil {
				t.Fatal(err, out)
			}
		}

		// The follow is for servers: a client reaches it on neither port.
		id := filepath.Base(filepath.Dir(filepath.Dir(c.readDirs(1)[0])))
		res, err := c.send("POST", c.nodes[0].url+"/git/"+id+"/follow", strings.NewReader(""))
		must(t, err)
		res.Body.Close()
		if res.StatusCode == 200 {
			t.Error("the public port answers", res.Status)
		}
		to, err := gitAddr(c.nodes[0].internal)
		must(t, err)
		without := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		if res, err := without.Post("https://"+to+"/git/"+id+"/follow", "", strings.NewReader("")); err == nil {
			t.Error("a client without the certificate of a server is answered:", res.Status)
		}
	})
}

// The new home of a repository renames its read copy, after a move and after its
// home was lost; a server that restarts keeps its copy.
func TestReadCopyAndHomes(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 2, "", "")
		c.start(0)
		c.must200(0, "repo_create", `{"repo":"ana/shop"}`)
		c.start(1)
		unlimited(t, w)
		key := keyOfAna(t, w)
		_, git := c.landed(0, 0, "", "first")
		c.copied("1", "ana/shop", 1)
		mark := func(i int) {
			t.Helper()
			must(t, os.WriteFile(filepath.Join(c.readDirs(i)[0], "adopted"), nil, 0o600))
		}
		adopted := func(i int) bool {
			got, _ := filepath.Glob(filepath.Join(c.nodes[i].dir, "git", "*", "[0-9]*", "r.git", "adopted"))
			return len(got) == 1 && len(c.readDirs(i)) == 0
		}
		fetch := func(i int) {
			t.Helper()
			out, err := gitAs(t, key, t.TempDir(), "ls-remote", c.gitURL(i, w.token, "ana/shop"), "refs/heads/main")
			if err != nil || !strings.HasPrefix(out, git) {
				t.Error("server", i, ":", err, out)
			}
		}

		// A restart: the rows are those of the new process, and the copy serves.
		c.kill(1)
		c.start(1)
		c.until(30*time.Second, "ready again", func() bool { return c.count(`SELECT count(*) FROM copies WHERE ready = 1`) == 1 })
		if n := c.count(`SELECT count(*) FROM copies`); n != 1 {
			t.Error("rows after a restart:", n)
		}
		if !c.fromCopy(1, c.gitURL(1, w.token, "ana/shop"), key) {
			t.Error("the restarted server does not use its copy")
		}

		// A move: the new home renames its copy, and the old one gets one.
		mark(1)
		if code, out := c.place(0, 1); code != 200 {
			t.Fatal(out)
		}
		c.until(30*time.Second, "the old home has a read copy", func() bool { return len(c.readDirs(0)) == 1 })
		fetch(1)
		if !adopted(1) {
			t.Error("the move built a new copy")
		}
		fetch(0)

		// The home is lost: the reader serves on, becomes the home and renames.
		c.until(30*time.Second, "the read copy is ready", func() bool { return c.count(`SELECT count(*) FROM copies WHERE ready = 1`) == 1 })
		fetch(0)
		mark(0)
		c.kill(1)
		fetch(0)
		c.until(30*time.Second, "the other server takes over", func() bool { return c.homesOf(0) == 1 })
		fetch(0)
		if !adopted(0) {
			t.Error("the new home built a new copy")
		}
	})
}

// A removal is done only after the read copies dropped what it took.
func TestRemovalWithReadCopies(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 2, "", "")
		c.start(0)
		c.start(1)
		c.shared(1)
		c.copied("1", "ana/shop", 1)
		c.copied("1", "ana/fork", 1)
		if len(c.found(0)) == 0 {
			t.Fatal("the read copy does not have the text")
		}
		before := c.bucket.Versions("cluster/git/")
		id := c.removal(0)
		c.until(30*time.Second, "the clean fork opens at its home", func() bool {
			return c.count(`SELECT count(*) FROM removal_repos x JOIN repos r ON r.repo_id=x.repo_id
				WHERE r.name='fork' AND x.state='open'`) == 1
		})
		c.startRemoval(0, id)
		c.done(0, id, 60*time.Second)
		c.gone(before, 0, 1)
		c.until(30*time.Second, "new read copies", func() bool { return c.count(`SELECT count(*) FROM copies WHERE ready = 1`) == 2 })
		if found := c.found(0); len(found) > 0 {
			t.Error("the new read copy has the text in", found)
		}
	})
}

// A server without a copy passes a fetch to a read copy, and what that cannot
// answer goes on to the home. A read copy that is gone leaves it to the home.
func TestFetchThroughAReadCopy(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 3, "", "")
		overSSH := make([]string, 3)
		for i, n := range c.nodes {
			overSSH[i] = freePorts(t)
			b, err := os.ReadFile(n.config)
			must(t, err)
			must(t, os.WriteFile(n.config, []byte(`{"ssh_addr":"`+overSSH[i]+`",`+string(b[1:])), 0o600))
		}
		c.start(0)
		c.must200(0, "repo_create", `{"repo":"ana/shop"}`)
		c.start(1)
		c.start(2)
		unlimited(t, w)
		key := keyOfAna(t, w)
		tip, _ := c.landed(0, 0, "", "first")
		c.copied("1", "ana/shop", 1)
		reader, other := 1, 2
		if len(c.readDirs(2)) == 1 {
			reader, other = 2, 1
		}
		// fromReader says whether a fetch at the third server shows what only the
		// copy of the reader has.
		fromReader := func(url string) bool {
			t.Helper()
			if !c.fromCopy(reader, c.gitURL(reader, w.token, "ana/shop"), key) {
				t.Fatal("the reader does not use its copy")
			}
			out, err := gitAs(t, key, t.TempDir(), "ls-remote", url)
			must(t, err)
			return strings.Contains(out, "refs/heads/mark")
		}
		if !fromReader(c.gitURL(other, w.token, "ana/shop")) {
			t.Error("HTTPS: not from the read copy")
		}
		if !fromReader("ssh://git@" + overSSH[other] + "/ana/shop.git") {
			t.Error("SSH: not from the read copy")
		}
		// A draft goes from there to the home.
		var draft struct {
			Git string `json:"git_id"`
		}
		must(t, json.Unmarshal([]byte(c.must200(0, "changeset_create", `{"repo":"ana/shop","parent_id":"`+tip+
			`","message":"draft","changes":[{"path":"d","text":"d\n"}]}`)), &draft))
		dir := t.TempDir()
		for _, args := range [][]string{{"init", "--quiet", "--bare", "."},
			{"fetch", "--quiet", c.gitURL(other, w.token, "ana/shop"), draft.Git}} {
			if out, err := gitAs(t, key, dir, args...); err != nil {
				t.Fatal(err, out)
			}
		}
		// The row of the killed server is live for a moment more.
		c.kill(reader)
		if out, err := gitAs(t, key, t.TempDir(), "ls-remote", c.gitURL(other, w.token, "ana/shop")); err != nil || !strings.Contains(out, "refs/heads/main") {
			t.Error("with the read copy gone:", err, out)
		}
	})
}
