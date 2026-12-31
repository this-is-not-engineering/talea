package main

// Three servers over one database and one bucket (servers.md, "Tests that prove
// it", 1 and 2): every call goes to a random one while they are stopped, killed
// and started again, with the real times of the lease. With TAL_TEST_FULL=1 it
// goes on for an hour.

import (
	"context"
	"encoding/json"
	"fmt"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

const takeoverWithin = 40 * time.Second

// node is one server of the cluster: its directory and internal ports stay, its
// process and public port change with each start.
type node struct {
	in       installation
	internal string
	p        *process
	url      atomic.Pointer[string]
}

func (n *node) start(t *testing.T) {
	n.p = serve(t, n.in.config)
	n.url.Store(&n.p.url)
}

// internalAddr gives an address whose port and the next one are free, below the
// ports of outgoing connections: a server binds them again after a kill.
func internalAddr(t *testing.T) string {
	t.Helper()
	for range 100 {
		port := 10000 + mrand.IntN(20000)
		first, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			continue
		}
		second, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port+1))
		first.Close()
		if err != nil {
			continue
		}
		second.Close()
		return "127.0.0.1:" + strconv.Itoa(port)
	}
	t.Fatal("no free ports")
	return ""
}

// acks are what was acknowledged, and how many calls were not.
type acks struct {
	mu      sync.Mutex
	done    []string
	refused int
}

func (a *acks) add(what string, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ok {
		a.done = append(a.done, what)
	} else {
		a.refused++
	}
}

func (a *acks) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.done)
}

func TestClusterEndToEnd(t *testing.T) {
	full := os.Getenv("TAL_TEST_FULL") == "1"
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		if !strings.HasPrefix(dsn, "postgres") {
			return // SQLite has one server
		}
		cluster(t, dsn, full)
	})
}

func cluster(t *testing.T, dsn string, full bool) {
	fake := taltest.NewS3(t)
	var nodes [3]*node
	for i := range nodes {
		nodes[i] = &node{in: install(t, dsn), internal: internalAddr(t)}
		b, err := os.ReadFile(nodes[i].in.config)
		must(t, err)
		must(t, os.WriteFile(nodes[i].in.config, []byte(`{"contents":`+fake.Contents("main")+
			`,"internal_addr":"`+nodes[i].internal+`",`+string(b[1:])), 0o600))
	}
	admin := strings.TrimSpace(ok(t, nil, "admin", "init", "--config", nodes[0].in.config, "--name", "ana"))
	for _, n := range nodes[1:] {
		must(t, os.MkdirAll(n.in.dataDir, 0o700))
		must(t, os.CopyFS(filepath.Join(n.in.dataDir, "keys"), os.DirFS(filepath.Join(nodes[0].in.dataDir, "keys"))))
		files, err := filepath.Glob(filepath.Join(n.in.dataDir, "keys", "*"))
		must(t, err)
		for _, f := range files {
			must(t, os.Chmod(f, 0o600))
		}
	}
	for _, n := range nodes {
		n.start(t)
	}
	d := (&forge{t: t, dsn: dsn}).database()

	ctx := context.Background()
	client := &http.Client{Timeout: 5 * time.Second}
	// call is one operation at a random server. A status other than 200, or no
	// answer, is not an acknowledgement.
	call := func(op, body string, out any) bool {
		req, err := http.NewRequest("POST", *nodes[mrand.IntN(len(nodes))].url.Load()+"/v1/"+op, strings.NewReader(body))
		if err != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+admin)
		res, err := client.Do(req)
		if err != nil {
			return false
		}
		defer res.Body.Close()
		return res.StatusCode == 200 && (out == nil || json.NewDecoder(res.Body).Decode(out) == nil)
	}
	mustCall := func(op, body string, out any) {
		t.Helper()
		must200(t, *nodes[mrand.IntN(len(nodes))].url.Load(), admin, op, body, out)
	}
	// All callers are one account: its limits must not be what stops them.
	for _, limit := range []string{"calls_per_minute", "calls_at_once", "git_at_once"} {
		mustCall("limit_set", `{"principal":"ana","name":"`+limit+`","value":1000000}`, nil)
	}
	const repos = 3
	name := func(r int) string { return "ana/r" + strconv.Itoa(r) }
	var start [repos]string
	for r := range repos {
		mustCall("repo_create", `{"repo":"`+name(r)+`"}`, nil)
		var made struct {
			ID string `json:"changeset_id"`
		}
		mustCall("changeset_create", `{"repo":"`+name(r)+`","parent_id":null,"message":"m","changes":[{"path":"a","text":"a"}]}`, &made)
		mustCall("ref_set", `{"repo":"`+name(r)+`","ref":"refs/heads/main","expect":null,"to":"`+made.ID+`"}`, nil)
		start[r] = made.ID
	}

	// git runs a stock git that gives up in the end: a paused server holds it.
	home := t.TempDir()
	git := func(dir string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "LC_ALL=C",
			"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=ana", "GIT_AUTHOR_EMAIL=ana@example.com",
			"GIT_COMMITTER_NAME=ana", "GIT_COMMITTER_EMAIL=ana@example.com"}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	mustGit := func(dir string, args ...string) string {
		t.Helper()
		out, err := git(dir, args...)
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	gitURL := func(n *node, r int) string {
		u, err := url.Parse(*n.url.Load())
		if err != nil {
			return ""
		}
		u.User = url.UserPassword("git", admin)
		u.Path = "/" + name(r) + ".git"
		return u.String()
	}

	var moves, pushes, lands [repos]acks
	var listed atomic.Int64
	stop := make(chan struct{})
	var work sync.WaitGroup
	// loop runs f with a pause until stop.
	loop := func(pause time.Duration, f func(n int)) {
		work.Go(func() {
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				case <-time.After(pause):
				}
				f(n)
			}
		})
	}
	for w := range repos {
		loop(200*time.Millisecond, func(n int) {
			r := mrand.IntN(repos)
			ref := fmt.Sprintf("refs/heads/w%d-%d", w, n)
			acked := call("ref_set", `{"repo":"`+name(r)+`","ref":"`+ref+`","expect":null,"to":"`+start[r]+`"}`, nil)
			moves[r].add(ref, acked)
			if !acked {
				return
			}
			// What is acknowledged is listed, by whichever server answers.
			if out, err := git(home, "ls-remote", gitURL(nodes[mrand.IntN(len(nodes))], r), ref); err == nil {
				listed.Add(1)
				if !strings.Contains(out, ref) {
					t.Errorf("%s of %s is acknowledged and not listed: %q", ref, name(r), out)
				}
			}
		})
		// Each land adds a file of its own, so none can conflict.
		loop(500*time.Millisecond, func(n int) {
			message := fmt.Sprintf("land %d-%d", w, n)
			var made struct {
				ID string `json:"changeset_id"`
			}
			if call("changeset_create", `{"repo":"`+name(w)+`","parent_id":"`+start[w]+`","message":"`+message+
				`","changes":[{"path":"l`+strconv.Itoa(n)+`","text":"x\n"}]}`, &made) {
				lands[w].add(message, call("land", `{"repo":"`+name(w)+`","ref":"main","source":"`+made.ID+`"}`, nil))
			}
		})
		dir := t.TempDir()
		mustGit(dir, "init", "--quiet", "-b", "pushed")
		loop(500*time.Millisecond, func(n int) {
			// A push that was not acknowledged may have moved the branch: its
			// commit stays in the history of the next one.
			if out, err := git(dir, "commit", "--quiet", "--allow-empty", "-m", strconv.Itoa(n)); err != nil {
				t.Error("commit", err, out)
				return
			}
			head, err := git(dir, "rev-parse", "HEAD")
			if err != nil {
				t.Error("rev-parse", err, head)
				return
			}
			_, err = git(dir, "push", "--quiet", gitURL(nodes[mrand.IntN(len(nodes))], w), "pushed")
			pushes[w].add(strings.TrimSpace(head), err == nil)
		})
	}
	defer func() { // also after a failed step: nothing calls after the test
		select {
		case <-stop:
		default:
			close(stop)
		}
		work.Wait()
	}()

	count := func(stmt string, args ...any) (n int) {
		t.Helper()
		must(t, d.QueryRowContext(ctx, stmt, args...).Scan(&n))
		return n
	}
	const live = `s.lease_until > (extract(epoch FROM clock_timestamp()) * 1000000)::bigint`
	homesOf := func(n *node) int {
		return count(`SELECT count(*) FROM homes h JOIN servers s ON s.server_id = h.server_id WHERE s.addr = $1`, n.internal)
	}
	homeless := func() int {
		return count(`SELECT count(*) FROM homes h LEFT JOIN servers s ON s.server_id = h.server_id AND ` + live + `
			WHERE s.server_id IS NULL`)
	}
	until := func(within time.Duration, what string, f func() bool) {
		t.Helper()
		for deadline := time.Now().Add(within); !f(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				for i, n := range nodes {
					logged := n.p.logged()
					t.Logf("server %d:\n%s", i, logged[max(0, len(logged)-4000):])
				}
				t.Fatal("not in time: ", what)
			}
		}
	}
	ready := func(n *node) bool {
		res, err := client.Get(*n.url.Load() + "/readyz")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == 200
	}
	acknowledged := func() (n int) {
		for r := range repos {
			n += moves[r].count() + pushes[r].count() + lands[r].count()
		}
		return n
	}

	var takeovers []time.Duration
	var kills, pauses, shortPauses, placed int
	began := time.Now()
	for round := 0; ; round++ {
		if full && time.Since(began) > time.Hour || !full && round == 2 {
			break
		}
		before := acknowledged()
		until(time.Minute, "all are ready and calls are acknowledged", func() bool {
			return ready(nodes[0]) && ready(nodes[1]) && ready(nodes[2]) && homeless() == 0 && acknowledged() > before+10
		})
		// The server with the most homes; in the long form also any other.
		victim := slices.MaxFunc(nodes[:], func(a, b *node) int { return homesOf(a) - homesOf(b) })
		kill, short := round == 0, false
		if full {
			if mrand.IntN(3) == 0 {
				victim = nodes[mrand.IntN(len(nodes))]
			}
			kill, short = mrand.IntN(5) < 2, mrand.IntN(5) == 0
			// A move on purpose beside it: to a live server, or nothing.
			var list struct {
				Servers []struct {
					Name string
					Live bool
				}
			}
			mustCall("server_list", `{}`, &list)
			to := list.Servers[mrand.IntN(len(list.Servers))]
			if to.Live && call("repo_place", `{"repo":"`+name(mrand.IntN(repos))+`","home":"`+to.Name+`"}`, nil) {
				placed++
				time.Sleep(3 * time.Second)
				until(takeoverWithin, "a live home after a move", func() bool { return homeless() == 0 })
			}
		}
		at := time.Now()
		taken := func() bool { return homesOf(victim) == 0 && homeless() == 0 }
		if kill {
			kills++
			held := homesOf(victim)
			must(t, victim.p.cmd.Process.Kill())
			victim.p.wait(t)
			until(takeoverWithin, "the homes of a killed server are taken", taken)
			if held > 0 {
				takeovers = append(takeovers, time.Since(at))
			}
			victim.start(t)
			continue
		}
		held := homesOf(victim)
		must(t, victim.p.cmd.Process.Signal(syscall.SIGSTOP))
		if short {
			shortPauses++
			time.Sleep(time.Duration(1+mrand.IntN(8)) * time.Second) // within the lease
		} else {
			until(takeoverWithin, "the homes of a paused server are taken", taken)
			if held > 0 {
				pauses++
				takeovers = append(takeovers, time.Since(at))
			} else {
				shortPauses++ // nothing to take: only the sleep below
			}
			// The others write before the paused one comes back.
			time.Sleep(time.Duration(1+mrand.IntN(5)) * time.Second)
		}
		must(t, victim.p.cmd.Process.Signal(syscall.SIGCONT))
	}
	until(time.Minute, "all are ready at the end", func() bool {
		return ready(nodes[0]) && ready(nodes[1]) && ready(nodes[2]) && homeless() == 0
	})
	last := acknowledged()
	until(time.Minute, "calls after the last round", func() bool { return acknowledged() > last+10 })
	close(stop)
	work.Wait()

	// The two commands of an operator.
	env := []string{"TAL_SERVER=" + *nodes[0].url.Load(), "TAL_TOKEN=" + admin}
	if out := ok(t, env, "server", "list"); strings.Count(out, " live release ") != len(nodes) {
		t.Error("tal server list:", out)
	}
	if out := ok(t, env, "repo", "place", name(0), "--read-copies", "0"); !strings.HasPrefix(out, "home ") {
		t.Error("tal repo place:", out)
	}
	if _, errs, code := tal(t, env, "", "", "repo", "place", name(0), "--read-copies", "-1"); code == 0 || !strings.Contains(errs, "0 to 5") {
		t.Error("tal repo place with -1:", code, errs)
	}

	// Every acknowledged move is in the rows once, and move_no has no gap.
	in := map[string]int{}
	next := map[string]int64{}
	rows, err := d.QueryContext(ctx, `SELECT repo_id, ref, move_no FROM ref_moves ORDER BY repo_id, move_no`)
	must(t, err)
	defer rows.Close()
	for rows.Next() {
		var repo []byte
		var ref string
		var no int64
		must(t, rows.Scan(&repo, &ref, &no))
		if next[string(repo)]++; no != next[string(repo)] {
			t.Fatal("move_no has a gap before", no)
		}
		in[string(repo)+ref]++
	}
	must(t, rows.Err())
	var calls, refused, pushed, rejected, landed, unlanded int
	for r := range repos {
		var repo []byte
		var epoch int64
		var internal string
		must(t, d.QueryRowContext(ctx, `SELECT r.repo_id, h.epoch, s.addr FROM repos r JOIN homes h ON h.repo_id = r.repo_id
			JOIN servers s ON s.server_id = h.server_id WHERE r.name = $1`, "r"+strconv.Itoa(r)).Scan(&repo, &epoch, &internal))
		calls, refused = calls+len(moves[r].done), refused+moves[r].refused
		pushed, rejected = pushed+len(pushes[r].done), rejected+pushes[r].refused
		landed, unlanded = landed+len(lands[r].done), unlanded+lands[r].refused
		for _, ref := range moves[r].done {
			if n := in[string(repo)+ref]; n != 1 {
				t.Error("acknowledged", ref, "of", name(r), "is in the rows", n, "times")
			}
		}
		// Every acknowledged push is in the history of the branch. The clone is
		// served by the home, which brings its copy up to date for it.
		clone := filepath.Join(t.TempDir(), "clone")
		mustGit(home, "clone", "--quiet", "--mirror", gitURL(nodes[mrand.IntN(len(nodes))], r), clone)
		have := map[string]bool{}
		for _, id := range strings.Fields(mustGit(clone, "rev-list", "refs/heads/pushed")) {
			have[id] = true
		}
		for _, id := range pushes[r].done {
			if !have[id] {
				t.Error("an acknowledged push of", name(r), "is lost:", id)
			}
		}
		// Every acknowledged land is in the history once, and no land twice.
		times := map[string]int{}
		for _, m := range strings.Split(mustGit(clone, "log", "--format=%s", "refs/heads/main"), "\n") {
			if times[m]++; times[m] == 2 && m != "" {
				t.Error(m, "of", name(r), "landed twice")
			}
		}
		for _, m := range lands[r].done {
			if times[m] == 0 {
				t.Error("an acknowledged land of", name(r), "is lost:", m)
			}
		}
		// The copy of the last home: git accepts it, and its refs are the rows.
		var want []string
		for cursor := ""; ; {
			var page struct {
				Refs []struct {
					Ref string `json:"ref"`
					Git string `json:"git_id"`
				} `json:"refs"`
				Cursor string `json:"cursor"`
			}
			mustCall("ref_list", `{"repo":"`+name(r)+`","cursor":"`+cursor+`"}`, &page)
			for _, ref := range page.Refs {
				want = append(want, ref.Git+" "+ref.Ref)
			}
			if cursor = page.Cursor; cursor == "" {
				break
			}
		}
		i := slices.IndexFunc(nodes[:], func(n *node) bool { return n.internal == internal })
		var id format.RowID
		copy(id[:], repo)
		dir := filepath.Join(nodes[i].in.dataDir, "git", id.String(), strconv.FormatInt(epoch, 10), "r.git")
		got := strings.Split(strings.TrimSpace(mustGit(dir, "for-each-ref", "--format=%(objectname) %(refname)",
			"refs/heads", "refs/tags")), "\n")
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s: the copy has %d refs, the rows %d, and they differ", name(r), len(got), len(want))
		}
		mustGit(dir, "fsck", "--full", "--strict")
	}
	for _, n := range nodes {
		must(t, n.p.cmd.Process.Signal(syscall.SIGTERM))
		n.p.wait(t)
	}
	for _, n := range nodes {
		verify(t, n.in.config)
	}

	var longest time.Duration
	for _, d := range takeovers {
		longest = max(longest, d)
	}
	t.Logf("%s: %d calls of ref_set acknowledged and %d not, %d pushes acknowledged and %d not, "+
		"%d lands acknowledged and %d not, %d refs listed, "+
		"%d kills, %d pauses beyond the lease and %d within it, %d moves on purpose, "+
		"%d takeovers, the longest %s; tal verify passed on each server, git fsck --full --strict on %d copies",
		time.Since(began).Round(time.Second), calls, refused, pushed, rejected, landed, unlanded, listed.Load(), kills, pauses, shortPauses, placed,
		len(takeovers), longest.Round(100*time.Millisecond), repos)
	if len(takeovers) == 0 || calls == 0 || pushed == 0 || landed == 0 || listed.Load() == 0 {
		t.Error("nothing was proven")
	}
}
