package server

// Several servers on one PostgreSQL and one bucket. Each server is a process of
// its own, because Run has settings for the whole process.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// serveChild is the test program as one server of a cluster. It ends with the
// end of its input, so that none outlives the test.
func serveChild(config string) {
	go func() { io.Copy(io.Discard, os.Stdin); os.Exit(3) }()
	drainTime, searchEvery = 100*time.Millisecond, 200*time.Millisecond
	lookEvery, readEvery = 200*time.Millisecond, 200*time.Millisecond
	leaseLife, leaseEvery, leaseGood = 2*time.Second, 400*time.Millisecond, 1600*time.Millisecond
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	// The server stops itself at a point, once, when the test has made the flag.
	if point := os.Getenv("TAL_TEST_STOP_AT"); point != "" {
		fault.Hook = func(name string) {
			if name == point && os.Remove(os.Getenv("TAL_TEST_FLAG")) == nil {
				syscall.Kill(os.Getpid(), syscall.SIGSTOP)
				time.Sleep(time.Second) // the stop may come to another thread first
			}
		}
	}
	cfg, err := Load(config)
	if err == nil {
		err = Run(context.Background(), cfg, log, nil)
	}
	log.Error("the server ended", "cause", err)
	os.Exit(1)
}

type node struct {
	config, url, internal string
	dir                   string   // its data_dir
	env                   []string // further variables of its process
	log                   *os.File
	cmd                   *exec.Cmd
}

type cluster struct {
	t      *testing.T
	w      world
	nodes  []*node
	bucket *taltest.S3
}

// outgoingFrom is the first port that the system gives a connection that goes
// out.
func outgoingFrom() int {
	low := 32768 // the default of Linux, for a system that does not say
	b, _ := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	fmt.Sscan(string(b), &low)
	return low
}

// portsTried starts anywhere, so that two test programs hardly meet.
var portsTried = func() *atomic.Uint32 {
	n := new(atomic.Uint32)
	n.Store(mrand.Uint32N(1 << 30))
	return n
}()

// portsBelow is where freePorts looks, when outgoing connections take their
// ports from low on.
func portsBelow(low int) (from, to int) {
	if low < 4096 { // no room below, and the ports under 1024 are for root
		return 10000, 30000
	}
	return low / 2, low
}

// freePorts gives an address whose port and the next one are free: the two
// internal ports of a server. A server that is killed and started again binds
// them a second time, so they are below the range of outgoing connections,
// where no connection can have taken one meanwhile.
func freePorts(t *testing.T) string {
	t.Helper()
	from, to := portsBelow(outgoingFrom())
	for range 100 {
		port := from + int(portsTried.Add(1))*2%(to-from-1)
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

func TestFreePortsBelowOutgoing(t *testing.T) {
	for _, low := range []int{1024, 2048, 32768} {
		if from, to := portsBelow(low); from < 1024 || to-from < 2 {
			t.Error("a range from", low, "gives the ports", from, to)
		}
	}
	for range 20 {
		_, port, err := net.SplitHostPort(freePorts(t))
		must(t, err)
		if n, err := strconv.Atoi(port); err != nil || n+1 >= outgoingFrom() {
			t.Error("a connection that goes out can take the port", port, err)
		}
	}
}

// newCluster makes the configuration of n servers: one database, one bucket, the
// same keys. database and more may be empty.
func newCluster(t *testing.T, w world, n int, database, more string) *cluster {
	t.Helper()
	if database == "" {
		database = w.cfg.Database
	}
	fake := taltest.NewS3(t)
	bucket := fake.Contents("cluster")
	c := &cluster{t: t, w: w, bucket: fake}
	for i := range n {
		dir := w.cfg.DataDir
		if i > 0 {
			dir = t.TempDir()
			must(t, os.Mkdir(filepath.Join(dir, "keys"), 0o700))
			must(t, fs.WalkDir(os.DirFS(w.cfg.DataDir), "keys", func(path string, e fs.DirEntry, err error) error {
				if err != nil || e.IsDir() {
					return err
				}
				b, err := os.ReadFile(filepath.Join(w.cfg.DataDir, path))
				if err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(dir, path), b, 0o600)
			}))
		}
		internal := freePorts(t)
		public := freePorts(t)
		b, err := json.Marshal(map[string]any{"data_dir": dir, "public_url": "https://tal.example", "http_addr": public,
			"metrics_addr": "", "database": database, "internal_addr": internal, "contents": json.RawMessage(bucket)})
		must(t, err)
		if more != "" {
			b = []byte("{" + more + "," + string(b[1:]))
		}
		config := filepath.Join(t.TempDir(), "tal.json")
		must(t, os.WriteFile(config, b, 0o600))
		log, err := os.Create(filepath.Join(t.TempDir(), "server.log"))
		must(t, err)
		c.nodes = append(c.nodes, &node{config: config, url: "http://" + public, internal: internal, dir: dir, log: log})
	}
	t.Cleanup(func() {
		for i, n := range c.nodes {
			c.kill(i)
			if t.Failed() {
				b, _ := os.ReadFile(n.log.Name())
				t.Logf("server %d:\n%s", i, b[max(0, len(b)-4000):])
			}
			n.log.Close()
		}
		// A killed server leaves its git programs; a repack may still write into a
		// copy, and t.TempDir cannot be removed under it.
		for _, n := range c.nodes {
			c.until(10*time.Second, "the last git ends", func() bool { return os.RemoveAll(filepath.Join(n.dir, "git")) == nil })
		}
	})
	return c
}

func (c *cluster) start(i int) {
	c.t.Helper()
	n := c.nodes[i]
	n.cmd = exec.Command(os.Args[0])
	n.cmd.Env = append(append(os.Environ(), "TAL_TEST_SERVE="+n.config), n.env...)
	n.cmd.Stdout, n.cmd.Stderr = n.log, n.log
	_, err := n.cmd.StdinPipe()
	must(c.t, err)
	must(c.t, n.cmd.Start())
	c.until(30*time.Second, "server "+strconv.Itoa(i)+" is ready", func() bool { return c.ready(i) })
}

func (c *cluster) ready(i int) bool {
	res, err := quick.Get(c.nodes[i].url + "/readyz")
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == 200
}

func (c *cluster) kill(i int) {
	if n := c.nodes[i]; n.cmd != nil {
		n.cmd.Process.Kill()
		n.cmd.Wait()
		n.cmd = nil
	}
}

func (c *cluster) pause(i int)  { must(c.t, c.nodes[i].cmd.Process.Signal(syscall.SIGSTOP)) }
func (c *cluster) resume(i int) { must(c.t, c.nodes[i].cmd.Process.Signal(syscall.SIGCONT)) }

func (c *cluster) until(within time.Duration, what string, f func() bool) {
	c.t.Helper()
	for deadline := time.Now().Add(within); !f(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			c.t.Fatal("not in time: ", what)
		}
	}
}

// A paused server must not hold a caller.
var quick = &http.Client{Timeout: 5 * time.Second}

// post calls an operation at server i; status 0: no answer.
func (c *cluster) post(i int, op, body string) (int, string) {
	req, err := http.NewRequest("POST", c.nodes[i].url+"/v1/"+op, strings.NewReader(body))
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+c.w.token)
	res, err := quick.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, err.Error()
	}
	return res.StatusCode, string(b)
}

func (c *cluster) must200(i int, op, body string) string {
	c.t.Helper()
	status, answer := c.post(i, op, body)
	if status != 200 {
		c.t.Fatal(op, status, answer)
	}
	return answer
}

func (c *cluster) count(stmt string, args ...any) (n int) {
	c.t.Helper()
	d, err := db.Open(ctx, c.w.cfg.DSN())
	must(c.t, err)
	defer d.Close()
	must(c.t, d.Read.QueryRowContext(ctx, stmt, args...).Scan(&n))
	return n
}

// homesOf counts the homes whose server is the process of server i that runs.
func (c *cluster) homesOf(i int) int {
	c.t.Helper()
	return c.count(`SELECT count(*) FROM homes h JOIN servers s ON s.server_id = h.server_id
		WHERE s.addr = $1 AND s.started_at = (SELECT max(started_at) FROM servers WHERE addr = $1)`, c.nodes[i].internal)
}

// onCluster runs f where there can be several servers.
func onCluster(t *testing.T, f func(t *testing.T, w world)) {
	each(t, func(t *testing.T, w world) {
		if onPostgres(w.cfg) {
			f(t, w)
		}
	})
}

// Several servers share the homes of one that is gone, and take none while it
// renews its lease.
func TestTakeover(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 3, "", "")
		c.start(0)
		for i := range 10 {
			c.must200(0, "repo_create", `{"repo":"ana/r`+strconv.Itoa(i)+`"}`)
		}
		c.start(1)
		c.start(2)
		time.Sleep(3 * time.Second) // longer than a lease: the others could claim now
		if n := c.count(`SELECT count(*) FROM homes WHERE epoch <> 1`); n != 0 {
			t.Fatal(n, "homes were taken from a server that lives")
		}
		c.kill(0)
		c.until(30*time.Second, "the homes are taken", func() bool { return c.homesOf(1)+c.homesOf(2) == 10 })
		if one, two := c.homesOf(1), c.homesOf(2); one == 0 || two == 0 {
			t.Error("not shared:", one, two)
		}
		if n := c.count(`SELECT count(*) FROM homes WHERE epoch <> 2`); n != 0 {
			t.Error(n, "homes changed more than once")
		}
	})
}

func TestJobsStayAtHome(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 2, "", "")
		c.start(0)
		const repos = 8
		for i := range repos {
			c.must200(0, "repo_create", `{"repo":"ana/r`+strconv.Itoa(i)+`"}`)
		}
		c.start(1)
		// Jobs that make git copies, due while the home stands still: only the
		// other server looks for jobs then. Its lease is made long, so that it
		// stays the home.
		c.pause(0)
		c.count(`WITH long AS (UPDATE servers SET lease_until = lease_until + 3600000000 WHERE addr = $1 RETURNING 1)
			SELECT count(*) FROM long`, c.nodes[0].internal)
		c.count(`WITH added AS (INSERT INTO jobs (job_key, kind, repo_id, payload, run_after, lease_until, attempts)
			SELECT 'test ' || name, 'git_copy', repo_id, '{}', 0, 0, 0 FROM repos RETURNING 1) SELECT count(*) FROM added`)
		time.Sleep(2500 * time.Millisecond)
		if n := c.count(`SELECT count(*) FROM jobs WHERE kind = 'git_copy' AND attempts = 0`); n != repos {
			t.Error("another server took", repos-n, "jobs of a home")
		}
		c.resume(0)
		c.until(30*time.Second, "the jobs ran", func() bool {
			return c.count(`SELECT count(*) FROM jobs WHERE kind = 'git_copy'`) == 0
		})
		for i, want := range []int{repos, 0} {
			b, err := os.ReadFile(c.nodes[i].config)
			must(t, err)
			var cfg Config
			must(t, json.Unmarshal(b, &cfg))
			got, err := filepath.Glob(filepath.Join(cfg.DataDir, "git", "*", "1"))
			must(t, err)
			if len(got) != want {
				t.Error("server", i, "has", len(got), "git copies, want", want)
			}
		}
	})
}

// source is a git server that never answers: an import of it runs until its
// server is gone.
func source(t *testing.T) (addr string, asked func() int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	return l.Addr().String(), func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(conns)
	}
}

func TestImportGoesOnElsewhere(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		addr, asked := source(t)
		c := newCluster(t, w, 2, "", `"outgoing_hosts":["`+addr+`"]`)
		c.start(0)
		c.must200(0, "repo_create", `{"repo":"ana/shop"}`)
		c.must200(0, "import_start", `{"repo":"ana/shop","url":"https://`+addr+`/a.git"}`)
		c.until(20*time.Second, "the import asks the source", func() bool { return asked() == 1 })
		c.start(1)
		time.Sleep(3 * time.Second)
		if asked() != 1 {
			t.Fatal("a second server ran the import beside the first")
		}
		c.kill(0)
		// Far sooner than the 5 minutes of the job lease.
		c.until(20*time.Second, "the other server asks the source", func() bool { return asked() == 2 })
		if c.homesOf(1) != 1 {
			t.Error("the home did not move")
		}
	})
}

// throughProxy gives the database behind a TCP port that the test can cut, as a
// network or a restart of PostgreSQL would.
func throughProxy(t *testing.T, dsn string) (through string, cut func(bool)) {
	t.Helper()
	u, err := url.Parse(dsn)
	must(t, err)
	q := u.Query()
	socket := filepath.Join(q.Get("host"), ".s.PGSQL."+q.Get("port"))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	var mu sync.Mutex
	var down bool
	var conns []net.Conn
	drop := func() {
		for _, c := range conns {
			c.Close()
		}
		conns = nil
	}
	t.Cleanup(func() {
		l.Close()
		mu.Lock()
		defer mu.Unlock()
		drop()
	})
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("unix", socket)
			mu.Lock()
			if down || err != nil {
				mu.Unlock()
				in.Close()
				continue
			}
			conns = append(conns, in, out)
			mu.Unlock()
			go func() { io.Copy(out, in); out.Close() }()
			go func() { io.Copy(in, out); in.Close() }()
		}
	}()
	u.Host = l.Addr().String()
	q.Del("host")
	q.Del("port")
	u.RawQuery = q.Encode()
	return u.String(), func(now bool) {
		mu.Lock()
		defer mu.Unlock()
		if down = now; down {
			drop()
		}
	}
}

// servers.md, test 4: while the database is away no home changes, and none
// after it.
func TestDatabaseOutage(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		through, cut := throughProxy(t, w.cfg.Database)
		c := newCluster(t, w, 2, through, "")
		for i := range c.nodes {
			c.start(i)
		}
		for i := range 6 {
			c.must200(i%2, "repo_create", `{"repo":"ana/r`+strconv.Itoa(i)+`"}`)
		}
		cut(true)
		c.until(10*time.Second, "no server is ready", func() bool { return !c.ready(0) && !c.ready(1) })
		time.Sleep(3 * leaseOfTest)
		cut(false)
		c.until(20*time.Second, "both are ready again", func() bool { return c.ready(0) && c.ready(1) })
		time.Sleep(2 * leaseOfTest)
		if n := c.count(`SELECT count(*) FROM homes WHERE epoch <> 1`); n != 0 {
			t.Error(n, "homes changed")
		}
		if a, b := c.homesOf(0), c.homesOf(1); a != 3 || b != 3 {
			t.Error("homes", a, b)
		}
	})
}

const leaseOfTest = 2 * time.Second // as serveChild sets it

// servers.md, test 1, without pushes: writers at both servers while the home is
// stopped beyond its lease, or killed. Each acknowledged move is in the rows
// once, and move_no has no gap.
func TestWritersAtTheHome(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		c := newCluster(t, w, 2, "", "")
		c.start(0)
		c.must200(0, "repo_create", `{"repo":"ana/shop"}`)
		var made struct {
			ID string `json:"changeset_id"`
		}
		must(t, json.Unmarshal([]byte(c.must200(0, "changeset_create",
			`{"repo":"ana/shop","parent_id":null,"message":"m","changes":[{"path":"a","text":"a"}]}`)), &made))
		c.start(1)

		var mu sync.Mutex
		var done []string
		var next, refused atomic.Int64
		stop := make(chan struct{})
		var writers sync.WaitGroup
		for range 4 {
			writers.Go(func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(20 * time.Millisecond):
					}
					ref := "refs/heads/b" + strconv.FormatInt(next.Add(1), 10)
					status, _ := c.post(mrand.IntN(2), "ref_set", `{"repo":"ana/shop","ref":"`+ref+`","expect":null,"to":"`+made.ID+`"}`)
					if status == 200 {
						mu.Lock()
						done = append(done, ref)
						mu.Unlock()
					} else {
						refused.Add(1)
					}
				}
			})
		}
		acknowledged := func() int {
			mu.Lock()
			defer mu.Unlock()
			return len(done)
		}
		at := func() int { // the server that is the home
			for i := range c.nodes {
				if c.homesOf(i) == 1 {
					return i
				}
			}
			return -1
		}
		for round := range 6 {
			before := acknowledged()
			c.until(30*time.Second, "a home that writes", func() bool { return at() >= 0 && acknowledged() > before+3 })
			home := at()
			if round%2 == 0 {
				c.pause(home)
				c.until(30*time.Second, "the other server takes over", func() bool { return c.homesOf(1-home) == 1 })
				c.resume(home)
				continue
			}
			c.kill(home)
			c.until(30*time.Second, "the other server takes over", func() bool { return c.homesOf(1-home) == 1 })
			c.start(home)
		}
		close(stop)
		writers.Wait()

		d, err := db.Open(ctx, w.cfg.DSN())
		must(t, err)
		defer d.Close()
		rows, err := d.Read.QueryContext(ctx, `SELECT ref, move_no FROM ref_moves ORDER BY move_no`)
		must(t, err)
		defer rows.Close()
		moves := map[string]int{}
		no := 0
		for rows.Next() {
			var ref string
			var got int
			must(t, rows.Scan(&ref, &got))
			if no++; got != no {
				t.Fatal("move_no has a gap before", got)
			}
			moves[ref]++
		}
		must(t, rows.Err())
		for _, ref := range done {
			if moves[ref] != 1 {
				t.Error("acknowledged", ref, "is in the rows", moves[ref], "times")
			}
		}
		t.Log(len(done), "acknowledged,", refused.Load(), "refused,", no, "moves")
		if refused.Load() == 0 {
			t.Error("no write was refused")
		}
	})
}

// member is a server of its own data directory that has started, without ports
// and without loops.
func member(t *testing.T, cfg *Config, name string) *instance {
	t.Helper()
	d, err := db.Open(ctx, cfg.DSN())
	must(t, err)
	t.Cleanup(func() { d.Close() })
	c := *cfg
	c.InternalAddr = name + ".example.com:7443"
	s := &instance{cfg: &c, log: slog.New(slog.DiscardHandler), db: d}
	rand.Read(s.id[:])
	key, err := checkKeys(cfg.DataDir)
	must(t, err)
	s.renewed.Store(new(time.Time))
	must(t, s.enter(ctx, name, key))
	return s
}

// late makes the server one whose lease was good for a long time.
func late(s *instance) {
	s.since.Store(new(time.Time))
}

func TestOwnLeaseBeforeClaim(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		s := member(t, w.cfg, "a")
		several := onPostgres(w.cfg)
		if s.claims() {
			t.Error("a new server claims at once")
		}
		late(s)
		if s.claims() != several {
			t.Error("claims", !several)
		}
		s.draining.Store(true)
		if s.claims() {
			t.Error("a server that stops claims")
		}
		s.draining.Store(false)

		// The lease ran out, and then a renewal worked.
		execute(t, w.cfg, `UPDATE servers SET lease_until = 0`)
		must(t, s.renew(ctx))
		if s.claims() {
			t.Error("claims after its lease had ended")
		}
		late(s)
		must(t, s.renew(ctx))
		if s.claims() != several {
			t.Error("a renewal in time is no break")
		}
		// A renewal that fails: the database may have been away.
		gone, cancel := context.WithCancel(ctx)
		cancel()
		if s.renew(gone) == nil {
			t.Fatal("renewed without a database")
		}
		if s.claims() {
			t.Error("claims after a renewal that failed")
		}

		old := s.renewed.Load()
		s.renewed.Store(new(time.Time))
		if s.leased() == several {
			t.Error("leased without a renewal:", several)
		}
		s.renewed.Store(old)
		execute(t, w.cfg, `DELETE FROM servers`)
		if err := s.renew(ctx); err != errNoRow {
			t.Error("without its row:", err)
		}
	})
}

// The database kept a renewal and its answer was lost. The next renewal finds a
// good lease, and still reads the homes.
func TestLostAnswerOfARenewal(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		cfg := *w.cfg
		var lose *atomic.Bool
		cfg.Database, lose = losing(t, cfg.Database)
		s := member(t, &cfg, "a")
		execute(t, w.cfg, `UPDATE servers SET lease_until = 0`)
		lose.Store(true)
		if s.renew(ctx) == nil {
			t.Fatal("the answer came")
		}
		var until int64
		must(t, s.db.Read.QueryRowContext(ctx, `SELECT lease_until FROM servers`).Scan(&until))
		if until == 0 {
			t.Fatal("the renewal was not kept")
		}
		must(t, s.renew(ctx))
		if !s.unread { // without copies nothing reads the homes and clears it
			t.Error("the homes are not read again")
		}
	})
}

// losing stands between a server and PostgreSQL. After lose is set, it passes
// the next commit on and closes the connection in place of the answer.
func losing(t *testing.T, database string) (through string, lose *atomic.Bool) {
	t.Helper()
	u, err := url.Parse(database)
	must(t, err)
	q := u.Query()
	socket := "/.s.PGSQL." + q.Get("port")
	postgres := q.Get("host") + socket
	dir, err := os.MkdirTemp("", "pg") // short: the path of a socket has a limit
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("unix", dir+socket)
	must(t, err)
	t.Cleanup(func() { l.Close() })
	lose = new(atomic.Bool)
	pass := func(to, from net.Conn, seen func([]byte) (stop bool)) {
		defer to.Close()
		defer from.Close()
		b := make([]byte, 1<<16)
		for {
			n, err := from.Read(b)
			if n > 0 {
				if seen(b[:n]) {
					return
				}
				to.Write(b[:n])
			}
			if err != nil {
				return
			}
		}
	}
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("unix", postgres)
			if err != nil {
				client.Close()
				continue
			}
			var cut atomic.Bool
			go pass(server, client, func(b []byte) bool {
				if strings.Contains(string(b), "commit") && lose.CompareAndSwap(true, false) {
					cut.Store(true)
				}
				return false
			})
			go pass(client, server, func([]byte) bool { return cut.Load() })
		}
	}()
	q.Set("host", dir)
	u.RawQuery = q.Encode()
	return u.String(), lose
}

// repoOfTheDead makes a repository whose home is a server that is gone.
func repoOfTheDead(t *testing.T, s *instance) format.RowID {
	t.Helper()
	dead := serverRow(t, s.cfg, "dead", there, db.Release, -time.Second)
	var repo format.RowID
	must(t, s.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE homes SET server_id = $1`, dead[:])
		return err
	}))
	var b []byte
	must(t, s.db.Read.QueryRowContext(ctx, `SELECT repo_id FROM homes`).Scan(&b))
	copy(repo[:], b)
	return repo
}

// A request and a due job claim at once; a home that lives stays.
func TestFindAndClaim(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		withRepo(t, w)
		execute(t, w.cfg, `DELETE FROM jobs`)
		execute(t, w.cfg, `DELETE FROM servers`) // its lease would hold up the next start
		s := member(t, w.cfg, "a")
		h := homes{s}
		repo := repoOfTheDead(t, s)

		home, err := h.find(ctx, repo)
		must(t, err)
		if home.Live || home.Server == s.id {
			t.Fatal("claimed by a new server:", home)
		}
		late(s)
		home, err = h.find(ctx, repo)
		must(t, err)
		if !home.Live || home.Server != s.id || home.Name != "a" {
			t.Fatal("not claimed:", home)
		}
		again, err := h.find(ctx, repo)
		must(t, err)
		if again != home {
			t.Error("a second find changed the home:", again)
		}

		// next: the home it has is not news, another epoch or server is.
		old := nextWait
		nextWait = 100 * time.Millisecond
		defer func() { nextWait = old }()
		if _, err := h.next(ctx, repo, home, 0); err != store.ErrNotHome {
			t.Error("next without a change:", err)
		}
		// Unless the try did not reach it: then it answers again, after a pause.
		nextWait = 10 * time.Second
		const pause = 700 * time.Millisecond
		began := time.Now()
		same, err := h.next(ctx, repo, home, pause)
		if err != nil || same != home || time.Since(began) < pause {
			t.Error("next after a broken connection:", same, err, time.Since(began))
		}
		// Not once its lease has ended.
		execute(t, w.cfg, `UPDATE servers SET lease_until = 0 WHERE name = 'a'`)
		nextWait = 100 * time.Millisecond
		if _, err := h.next(ctx, repo, home, time.Nanosecond); err != store.ErrNotHome {
			t.Error("next with a home that is not live:", err)
		}
		must(t, s.renew(ctx))
		late(s) // the lapse was a break, after which nothing is claimed
		nextWait = 10 * time.Second
		b := serverRow(t, w.cfg, "b", "b.example.com:7443", db.Release, time.Hour)
		defer time.AfterFunc(300*time.Millisecond, func() {
			execute(t, w.cfg, `UPDATE homes SET server_id = $1, epoch = epoch + 1`, b[:])
		}).Stop()
		moved, err := h.next(ctx, repo, home, 0)
		if err != nil || moved.Server != b || moved.Epoch != home.Epoch+1 {
			t.Error("next:", moved, err)
		}

		// An error of the database does not end the wait; it may pass.
		execute(t, w.cfg, `ALTER TABLE homes RENAME TO homes_away`)
		defer time.AfterFunc(700*time.Millisecond, func() {
			execute(t, w.cfg, `ALTER TABLE homes_away RENAME TO homes`)
		}).Stop()
		if back, err := h.next(ctx, repo, home, 0); err != nil || back.Server != b {
			t.Error("next after an error:", back, err)
		}
		if _, err := h.next(ctx, format.RowID{9}, home, 0); !errors.Is(err, access.ErrNotFound) {
			t.Error("next of no repository:", err)
		}
		// Its own time ends during a query.
		nextWait = time.Nanosecond
		if _, err := h.next(ctx, repo, moved, 0); err != store.ErrNotHome {
			t.Error("next with no time:", err)
		}

		// The job loop: the claim first, the job in the next round.
		repo = repoOfTheDead(t, s)
		execute(t, w.cfg, `INSERT INTO jobs (job_key, kind, repo_id, payload, run_after, lease_until, attempts)
			VALUES ('x','git_copy',$1,'{}',0,0,0)`, repo[:])
		j, err := s.takeJob(ctx, []string{"git_copy"}, nil)
		if j != nil || err != nil {
			t.Fatal("first round:", j, err)
		}
		if j, err = s.takeJob(ctx, []string{"git_copy"}, nil); err != nil || j == nil || j.Key != "x" {
			t.Fatal("second round:", j, err)
		}
	})
}

// With little free disk the home goes to the server with the most.
func TestFullDisk(t *testing.T) {
	onCluster(t, func(t *testing.T, w world) {
		withRepo(t, w)
		execute(t, w.cfg, `DELETE FROM jobs`)
		execute(t, w.cfg, `DELETE FROM servers`) // its lease would hold up the next start
		s := member(t, w.cfg, "a")
		late(s)
		old := HomeShare
		HomeShare = 2 // no disk has that
		defer func() { HomeShare = old }()
		repo := repoOfTheDead(t, s)
		small := serverRow(t, w.cfg, "small", "small.example.com:7443", db.Release, time.Hour)
		if err := s.claim(ctx, repo); err != errNoSpace {
			t.Error("no server has space:", err)
		}
		execute(t, w.cfg, `INSERT INTO jobs (job_key, kind, repo_id, payload, run_after, lease_until, attempts)
			VALUES ('x','git_copy',$1,'{}',0,0,0)`, repo[:])
		if j, err := s.takeJob(ctx, []string{"git_copy"}, nil); j != nil || err != nil {
			t.Error("the job loop with a full disk:", j, err)
		}
		big := serverRow(t, w.cfg, "big", "big.example.com:7443", db.Release, time.Hour)
		execute(t, w.cfg, `UPDATE servers SET disk_free = $1 WHERE server_id = $2`, int64(1)<<62, big[:])
		must(t, s.claim(ctx, repo))
		home, err := s.store.HomeOf(ctx, repo)
		must(t, err)
		if home.Server != big || home.Server == small {
			t.Error("home", home)
		}
	})
}

// A restart does not wait for the job leases of the process before it.
func TestRestartFreesJobs(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		withRepo(t, w)
		execute(t, w.cfg, `INSERT INTO jobs (job_key, kind, repo_id, payload, run_after, lease_until, attempts)
			SELECT 'x', 'unborrow', repo_id, '{}', 0, $1, 1 FROM repos`, time.Now().Add(time.Hour).UnixMicro())
		r := start(t, w.cfg)
		defer func() { r.stop(); must(t, r.wait(t)) }()
		for deadline := time.Now().Add(10 * time.Second); query[int](t, w.cfg, `SELECT count(*) FROM jobs WHERE job_key = 'x'`) != 0; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the job of the old process was not taken")
			}
		}
	})
}

// A write that holds SQLite for long does not make the server unready; a lease
// that PostgreSQL does not renew does.
func TestReadyWhileTheWriteWaits(t *testing.T) {
	each(t, func(t *testing.T, w world) {
		oldEvery, oldGood := leaseEvery, leaseGood
		leaseEvery, leaseGood = 100*time.Millisecond, 500*time.Millisecond
		defer func() { leaseEvery, leaseGood = oldEvery, oldGood }()
		r := start(t, w.cfg)
		defer func() { r.stop(); must(t, r.wait(t)) }()
		d, err := db.Open(ctx, w.cfg.DSN())
		must(t, err)
		defer d.Close()
		tx, err := d.Write.BeginTx(ctx, nil) // on SQLite the one write lock
		must(t, err)
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, `UPDATE servers SET disk_free = 0`) // on PostgreSQL the row lock
		must(t, err)
		time.Sleep(3 * leaseGood)
		want := 200
		if onPostgres(w.cfg) {
			want = 503
		}
		if status, _ := get(t, r.url+"/readyz"); status != want {
			t.Error("readyz", status, "want", want)
		}
		must(t, tx.Rollback())
		time.Sleep(3 * leaseEvery)
		if status, _ := get(t, r.url+"/readyz"); status != 200 {
			t.Error("readyz afterwards", status)
		}
	})
}

func TestEveryMinute(t *testing.T) {
	run, stop := context.WithCancel(ctx)
	s := &instance{log: slog.New(slog.DiscardHandler)}
	ran := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.everyMinute(run, "test", func(context.Context) error { ran++; stop(); return nil })
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("it did not end")
	}
	if ran != 1 {
		t.Error("ran", ran, "times")
	}
}
