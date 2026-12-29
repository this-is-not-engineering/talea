package gitcopy

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// A git that is killed, or a machine that loses power, leaves its lock files.
// The copy must still follow the rows.
func TestStaleRefLocks(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		one := e.commit(repo, "one", map[string]string{"f": "1\n"})
		two := e.commit(repo, "two", map[string]string{"f": "2\n"}, one)
		e.set(repo, "refs/heads/main", format.ID{}, one)
		e.set(repo, "refs/tags/t", format.ID{}, one)
		dir := e.copyDir(repo)
		trimmed(t, dir, "pack-refs", "--all")
		lock := func() {
			e.must(os.MkdirAll(filepath.Join(dir, "refs", "heads"), 0o700))
			for _, name := range []string{"refs/heads/main.lock", "packed-refs.lock", "HEAD.lock"} {
				e.must(os.WriteFile(filepath.Join(dir, name), nil, 0o600))
			}
		}
		lock()
		e.bring(repo, two)
		// A deletion needs packed-refs.lock, a move the lock of the ref.
		last := e.refs(repo, nil, move("refs/heads/main", one, two), move("refs/tags/t", one, format.ID{}))
		e.must(e.c.Sync(bg, repo, last))
		if got := trimmed(t, dir, "for-each-ref", "--format=%(objectname) %(refname)"); got != e.git(two, repo)+" refs/heads/main" {
			t.Fatalf("the copy:\n%s", got)
		}
		lock()
		e.exec(`UPDATE repos SET default_branch = 'refs/heads/other'`)
		if out, err := stock(t, t.TempDir(), "clone", "--quiet", e.url("ana/r"), "c"); err != nil {
			t.Fatal(out)
		}
	})
}

// What a request costs is bounded before the rows are asked about its ids.
func TestGitRequestCost(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		a := e.commit(repo, "a", map[string]string{"f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, a)
		tip, unknown := e.git(a, repo), strings.Repeat("ab", 20)

		// A list of refs takes no id: git refuses them, and it needs no slot.
		lsRefs := []byte(pkt("command=ls-refs\n") + "0001" + pkt("have "+tip+"\n") + "0000")
		if got := string(e.post("ana/r", "version=2", lsRefs, false)); got != pkt("ERR this is not a fetch request\n") {
			t.Errorf("ids in ls-refs: %q", got)
		}

		// Without a slot no id is looked up.
		defer func(d time.Duration) { slotWait = d }(slotWait)
		slotWait = 50 * time.Millisecond
		for range cap(e.c.slots.all) {
			e.c.slots.all <- struct{}{}
		}
		if got := string(e.post("ana/r", "version=2", fetchV2("want "+unknown, "done"), false)); got != pkt("ERR "+busyText+"\n") {
			t.Errorf("without a slot: %q", got)
		}
		for range cap(e.c.slots.all) {
			<-e.c.slots.all
		}

		// One account holds at most git_at_once large requests in memory.
		e.tx(func(tx *sql.Tx) error {
			one := int64(1)
			return access.LimitSet(bg, tx, e.ana, access.LimitSetInput{Principal: "ana", Name: "git_at_once", Value: &one})
		})
		lines := []string{"want " + tip}
		for range 3000 {
			lines = append(lines, "have "+unknown)
		}
		large := fetchV2(append(lines, "done")...)
		// It stays open without its last bytes. If the other one below was faster, it
		// was refused, and a new one takes its place.
		hold := func() net.Conn {
			conn, err := net.Dial("tcp", e.web.Listener.Addr().String())
			e.must(err)
			fmt.Fprintf(conn, "POST /ana/r.git/git-upload-pack HTTP/1.1\r\nHost: x\r\nAuthorization: Basic %s\r\nGit-Protocol: version=2\r\nContent-Length: %d\r\n\r\n%s",
				base64.StdEncoding.EncodeToString([]byte("x:"+e.token)), len(large), large[:len(large)-100])
			return conn
		}
		want := pkt("ERR too many git operations at once for this account\n")
		for start := time.Now(); ; {
			conn := hold()
			defer conn.Close()
			time.Sleep(20 * time.Millisecond)
			if got := string(e.post("ana/r", "version=2", large, false)); got == want {
				break
			} else if time.Since(start) > 10*time.Second {
				t.Fatalf("a second large request is read: %.200q", got)
			}
		}
		// A small one is not held back by it.
		if got := e.post("ana/r", "version=2", fetchV2("want "+tip, "done"), false); !bytes.Contains(got, []byte("PACK")) {
			t.Errorf("a small request beside it: %.200q", got)
		}
	})
}

// A request that a copy behind the rows refuses is counted (events.md, "Metrics").
func TestGitRefusedBehind(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		e.copyDir(repo)
		behind := func() int {
			var out strings.Builder
			db.WriteMetrics(&out)
			n := 0
			for line := range strings.Lines(out.String()) {
				fmt.Sscanf(line, `tal_git_refused_total{reason="behind"} %d`, &n)
			}
			return n
		}
		before := behind()
		e.c.Server = format.RowID{8} // not the home: no copy can be served
		e.post("ana/r", "version=2", []byte(pkt("command=ls-refs\n")+"00010000"), false)
		if got := behind(); got != before+1 {
			t.Fatalf("counted %d times", got-before)
		}
	})
}

// Nothing that names an object or a hidden ref beside the checked lines gets
// past git (servers.md, "Settings and environment").
func TestGitNamesNothingElse(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		a := e.commit(repo, "a", map[string]string{"f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, a)
		tip, other := e.git(a, repo), strings.Repeat("ab", 20)
		// git may die within its answer, and then the server cuts the connection.
		send := func(body []byte) []byte {
			r, err := http.NewRequest("POST", e.web.URL+"/ana/r.git/git-upload-pack", bytes.NewReader(body))
			e.must(err)
			r.SetBasicAuth("git", e.token)
			r.Header.Set("Git-Protocol", "version=2")
			res, err := http.DefaultClient.Do(r)
			if err != nil {
				return nil
			}
			defer res.Body.Close()
			out, _ := io.ReadAll(res.Body)
			return out
		}
		if got := send(fetchV2("want "+tip, "done")); !bytes.Contains(got, []byte("PACK")) {
			t.Fatalf("a plain fetch: %q", got)
		}
		for _, line := range []string{"filter sparse:oid=" + other, "filter combine:blob:none+sparse:oid=" + other,
			"want-ref refs/heads/main", "deepen-not refs/changes/1/1"} {
			if got := send(fetchV2("want "+tip, line, "done")); bytes.Contains(got, []byte("PACK")) {
				t.Errorf("%s: a pack was made", line)
			}
		}
		info := send([]byte(pkt("command=object-info\n") + "0001" + pkt("oid "+tip+"\n") + "0000"))
		if !bytes.Contains(info, []byte("ERR ")) {
			t.Errorf("object-info: %q", info)
		}
	})
}
