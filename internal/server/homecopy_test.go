package server

// What the git copy does when its home moves, with several servers.

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// send makes one request with the token and gives the answer unread.
func (c *cluster) send(method, url string, body io.Reader, header ...string) (*http.Response, error) {
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth("git", c.w.token)
	if strings.Contains(url, "/v1/") {
		req.Header.Set("Authorization", "Bearer "+c.w.token)
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return http.DefaultClient.Do(req)
}

// slow gives an answer of status 200 whose body the caller has not read.
func (c *cluster) slow(method, url string, body string, header ...string) *http.Response {
	c.t.Helper()
	res, err := c.send(method, url, strings.NewReader(body), header...)
	must(c.t, err)
	c.t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != 200 {
		c.t.Fatal(url, res.Status)
	}
	return res
}

func pktLine(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

// stalledPush begins a push to server i and sends no more than the header of the
// pack. ended gets the answer when the server gives up.
// The request is written by hand: a client of net/http that waits for more of a
// body does not see the connection close.
func (c *cluster) stalledPush(i int, repo string) (ended chan string) {
	c.t.Helper()
	address := strings.TrimPrefix(c.nodes[i].url, "http://")
	conn, err := net.Dial("tcp", address)
	must(c.t, err)
	c.t.Cleanup(func() { conn.Close() })
	command := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/x\x00report-status\n"
	sent := pktLine(command) + "0000PACK\x00\x00\x00\x02\x00\x00\x00\x01"
	_, err = fmt.Fprintf(conn, "POST /%s.git/git-receive-pack HTTP/1.1\r\nHost: %s\r\nAuthorization: Basic %s\r\n"+
		"Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", repo, address,
		base64.StdEncoding.EncodeToString([]byte("git:"+c.w.token)), len(sent), sent)
	must(c.t, err)
	ended = make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(conn) // until the server closes
		ended <- string(b)
	}()
	time.Sleep(500 * time.Millisecond) // git-receive-pack runs
	return ended
}

// pushed makes ana/shop at server i with one commit of 24 MiB that no
// compression makes small, and gives the id of its commit.
func (c *cluster) pushed(i int) string {
	c.t.Helper()
	c.must200(i, "repo_create", `{"repo":"ana/shop"}`)
	work := c.t.TempDir()
	data := make([]byte, 24<<20)
	rand.Read(data)
	taltest.Git(c.t, work, "init", "--quiet", "-b", "main")
	must(c.t, os.WriteFile(filepath.Join(work, "big"), data, 0o600))
	taltest.Git(c.t, work, "add", "big")
	taltest.Git(c.t, work, "commit", "--quiet", "-m", "big")
	url := strings.Replace(c.nodes[i].url, "://", "://git:"+c.w.token+"@", 1) + "/ana/shop.git"
	taltest.Git(c.t, work, "push", "--quiet", url, "main")
	return strings.TrimSpace(taltest.Git(c.t, work, "rev-parse", "HEAD"))
}

// processes counts those whose command line names dir.
func processes(t *testing.T, dir string) (n int) {
	t.Helper()
	lines, err := filepath.Glob("/proc/[0-9]*/cmdline")
	must(t, err)
	for _, path := range lines {
		if b, err := os.ReadFile(path); err == nil && bytes.Contains(b, []byte(dir)) {
			n++
		}
	}
	return n
}

func absent(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// copiesOn gives the directories of git copies of server i.
func (c *cluster) copiesOn(i int) []string {
	c.t.Helper()
	got, err := filepath.Glob(filepath.Join(c.nodes[i].dir, "git", "*", "*", "r.git"))
	must(c.t, err)
	return got
}

// A server that was away beyond its lease ends what runs on the homes that
// others have taken: no git process of them is left after 6 s. An archive, which
// needs no git copy, goes on.
func TestGitOfALostHome(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 2, "", "")
		c.start(0)
		head := c.pushed(0)
		c.start(1)
		repo := filepath.Dir(filepath.Dir(c.copiesOn(0)[0]))

		push := c.stalledPush(0, "ana/shop")
		body := pktLine("command=fetch\n") + pktLine("object-format=sha1\n") + "0001" +
			pktLine("want "+head+"\n") + pktLine("done\n") + "0000"
		clone := c.slow("POST", c.nodes[0].url+"/ana/shop.git/git-upload-pack", body, "Git-Protocol", "version=2")
		archive := c.slow("GET", c.nodes[0].url+"/v1/repos/ana/shop/archive/main.tar", "")
		if processes(t, repo) == 0 {
			t.Fatal("no git runs")
		}

		c.pause(0)
		c.until(30*time.Second, "the other server takes over", func() bool { return c.homesOf(1) == 1 })
		c.resume(0)
		c.until(6*time.Second, "no git process of the lost home is left, nor its directory", func() bool {
			return processes(t, repo) == 0 && absent(repo)
		})
		select {
		case got := <-push:
			if strings.Contains(got, "ok refs/") {
				t.Error("the push went through:", got)
			}
		case <-time.After(10 * time.Second):
			t.Error("the push goes on")
		}
		if _, err := io.ReadAll(clone.Body); err == nil {
			t.Error("the clone was answered completely")
		}
		files := tar.NewReader(archive.Body)
		var size int64
		for {
			_, err := files.Next()
			if err == io.EOF {
				break
			}
			must(t, err)
			n, err := io.Copy(sha256.New(), files)
			must(t, err)
			size += n
		}
		if size < 24<<20 {
			t.Error("the archive has", size, "bytes")
		}
		if got := c.must200(0, "repo_get", `{"repo":"ana/shop"}`); got == "" {
			t.Error("the server is not there")
		}
	})
}

// A push waits for its client while the database is away: it stops when the
// lease was not renewed in time.
func TestPushStopsWithoutLease(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		through, cut := throughProxy(t, w.cfg.Database)
		c := newCluster(t, w, 1, through, "")
		c.start(0)
		c.pushed(0)
		push := c.stalledPush(0, "ana/shop")
		select {
		case got := <-push:
			t.Fatal("the push ended with a good lease:", got)
		case <-time.After(3 * leaseOfTest):
		}
		cut(true)
		select {
		case <-push:
		case <-time.After(10 * time.Second):
			t.Error("the push goes on")
		}
		if len(c.copiesOn(0)) != 1 {
			t.Error("the copy went with the push")
		}
	})
}

// changeset makes a commit without parents at server i.
func (c *cluster) changeset(i int) string {
	c.t.Helper()
	var made struct {
		ID string `json:"changeset_id"`
	}
	must(c.t, json.Unmarshal([]byte(c.must200(i, "changeset_create",
		`{"repo":"ana/shop","parent_id":null,"message":"m","changes":[{"path":"a","text":"a"}]}`)), &made))
	return made.ID
}

// stoppingAt starts two servers, of which the first is the home of ana/shop and
// stops itself at point. arm arms it.
func stoppingAt(t *testing.T, w world, point string) (c *cluster, commit string, arm func() (flag string)) {
	t.Helper()
	c = newCluster(t, w, 2, "", "")
	flag := filepath.Join(t.TempDir(), "flag")
	c.nodes[0].env = []string{"TAL_TEST_STOP_AT=" + point, "TAL_TEST_FLAG=" + flag}
	c.start(0)
	c.must200(0, "repo_create", `{"repo":"ana/shop"}`)
	commit = c.changeset(0)
	c.must200(0, "ref_set", `{"repo":"ana/shop","ref":"refs/heads/main","expect":null,"to":"`+commit+`"}`)
	c.start(1)
	return c, commit, func() string {
		must(t, os.WriteFile(flag, nil, 0o600))
		return flag
	}
}

// refSet sets a new branch at server 0 and gives the status when the answer
// comes, however late.
func (c *cluster) refSet(ref, commit string) chan int {
	status := make(chan int, 1)
	go func() {
		res, err := c.send("POST", c.nodes[0].url+"/v1/ref_set",
			strings.NewReader(`{"repo":"ana/shop","ref":"`+ref+`","expect":null,"to":"`+commit+`"}`))
		if err != nil {
			status <- 0
			return
		}
		res.Body.Close()
		status <- res.StatusCode
	}()
	return status
}

const hidden = `SELECT count(*) FROM repos WHERE event_shown < event_no`

// The home is killed between the commit of a move and its event: the next home
// shows the event without a request.
func TestEventAfterAKilledHome(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c, commit, arm := stoppingAt(t, w, "move.committed")
		flag := arm()
		c.refSet("refs/heads/b", commit)
		c.until(10*time.Second, "server 0 stops after the commit", func() bool { return absent(flag) })
		if c.count(hidden) != 1 {
			t.Fatal("no event waits")
		}
		c.kill(0)
		c.until(leaseOfTest+5*time.Second, "the event is shown", func() bool { return c.count(hidden) == 0 })
		if c.homesOf(1) != 1 || len(c.copiesOn(1)) != 1 {
			t.Error("not by the new home:", c.homesOf(1), c.copiesOn(1))
		}
	})
}

// The home stops inside the transaction of a move, and another server claims the
// repository: the old write is refused, also after the pause.
func TestHomeStoppedInAMove(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c, commit, arm := stoppingAt(t, w, "move.in_tx")
		flag := arm()
		status := c.refSet("refs/heads/late", commit)
		c.until(10*time.Second, "server 0 stops inside the move", func() bool { return absent(flag) })
		// PostgreSQL ends the idle transaction, and then the claim gets the row.
		c.until(30*time.Second, "the other server takes over", func() bool { return c.homesOf(1) == 1 })
		c.must200(1, "ref_set", `{"repo":"ana/shop","ref":"refs/heads/next","expect":null,"to":"`+commit+`"}`)
		c.resume(0)
		select {
		case got := <-status:
			if got == 200 {
				t.Error("the old write was acknowledged")
			}
		case <-time.After(30 * time.Second):
			t.Fatal("no answer")
		}
		time.Sleep(2 * time.Second) // what the old home does after the pause
		if n := c.count(`SELECT count(*) FROM ref_moves WHERE ref = 'refs/heads/late'`); n != 0 {
			t.Error("the old write is in the rows", n)
		}
		if got := c.copiesOn(0); len(got) != 0 {
			t.Error("the old home keeps", got)
		}
		refs := taltest.Git(t, c.copiesOn(1)[0], "for-each-ref", "--format=%(refname)")
		if refs != "refs/heads/main\nrefs/heads/next\n" {
			t.Errorf("the refs of the new home: %q", refs)
		}
	})
}

// servers.md, test 5: a restart keeps the copy.
func TestRestartKeepsTheCopy(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 1, "", "")
		c.start(0)
		c.must200(0, "repo_create", `{"repo":"ana/shop"}`)
		commit := c.changeset(0)
		c.must200(0, "ref_set", `{"repo":"ana/shop","ref":"refs/heads/main","expect":null,"to":"`+commit+`"}`)
		old := c.copiesOn(0)
		if len(old) != 1 {
			t.Fatal("copies", old)
		}
		must(t, os.WriteFile(filepath.Join(old[0], "marker"), nil, 0o600))
		c.kill(0)
		c.start(0)
		c.until(5*time.Second, "the copy has the epoch of this start", func() bool {
			got := c.copiesOn(0)
			return len(got) == 1 && got[0] != old[0]
		})
		c.must200(0, "ref_set", `{"repo":"ana/shop","ref":"refs/heads/b","expect":null,"to":"`+commit+`"}`)
		if absent(filepath.Join(c.copiesOn(0)[0], "marker")) {
			t.Error("the copy was built again")
		}
	})
}
