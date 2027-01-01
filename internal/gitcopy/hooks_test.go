package gitcopy

import (
	"bytes"
	"context"
	"crypto/sha1"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/internalpb"
	"github.com/this-is-not-engineering/talea/internal/store"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// The answer about the refs of a push can be far above what gRPC takes by itself,
// and a ref name of a push need not be UTF-8.
func TestHookCallsTakeLargePushes(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		e.must(e.c.Hooks())
		repo := &store.Repo{Name: "ana/shop", Access: access.Repo{ID: e.repo("ana/shop")}}
		zero, one := strings.Repeat("0", 40), strings.Repeat("1", 40)
		name := func(i int) string {
			return fmt.Sprintf("refs/heads/%d/%s\xff", i, strings.Repeat("n", 1100))
		}
		start := func(state string) *pushRun {
			run := &pushRun{ctx: bg, repo: repo, dir: t.TempDir(), state: state}
			e.c.startRun(run)
			t.Cleanup(func() { e.c.endRun(run, false) })
			t.Setenv("TAL_RUN", run.id)
			t.Setenv("TAL_SOCK", e.c.push.sock)
			return run
		}

		run := start("accepted")
		var commands strings.Builder
		commands.WriteString(pkt("version=1\x00\n") + "0000")
		for i := range maxCommands {
			cmd := pushCommand{Ref: name(i), Old: zero, New: one}
			run.kept = append(run.kept, pushedKept{pushCommand: cmd, fault: "no \xff"})
			commands.WriteString(pkt(cmd.Old + " " + cmd.New + " " + cmd.Ref + "\n"))
		}
		var out, msg strings.Builder
		if status := RunHook("proc-receive", strings.NewReader(commands.String()+"0000"), &out, &msg); status != 0 {
			t.Fatal("proc-receive:", status, msg.String())
		}
		// The ref comes back byte for byte.
		if out.Len() < 10<<20 || !strings.Contains(out.String(), "ng "+name(maxCommands-1)+" no \uFFFD\n") {
			t.Error("proc-receive answered", out.Len(), "bytes")
		}
	})
}

// There is no pack cache yet, and a hook without a run gets nothing.
func TestHookService(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		e.must(e.c.Hooks())
		conn, err := grpc.NewClient("unix:"+e.c.push.sock, grpc.WithTransportCredentials(insecure.NewCredentials()))
		e.must(err)
		defer conn.Close()
		server := internalpb.NewGitHookServiceClient(conn)
		stream, err := server.PackObjects(context.Background(), &internalpb.PackObjectsRequest{})
		e.must(err)
		if _, err := stream.Recv(); status.Code(err) != codes.Unimplemented {
			t.Error("PackObjects:", err)
		}
		if _, err := server.PreReceive(bg, &internalpb.PreReceiveRequest{RunId: "x"}); status.Code(err) != codes.NotFound {
			t.Error("PreReceive of no run:", err)
		}
		if _, err := server.ProcReceive(bg, &internalpb.ProcReceiveRequest{RunId: "x"}); status.Code(err) != codes.NotFound {
			t.Error("ProcReceive of no run:", err)
		}
	})
}

// The address of a unix socket is short: a data directory may not be.
func TestPushWithALongDataDirectory(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		e.data = filepath.Join(e.data, strings.Repeat("d", 120))
		e.must(os.MkdirAll(e.data, 0o700))
		e.connect()
		e.must(e.c.Hooks())
		e.repo("ana/shop")
		work := t.TempDir()
		taltest.Git(t, work, "init", "--quiet")
		taltest.Git(t, work, "commit", "--quiet", "--allow-empty", "-m", "start")
		taltest.Git(t, work, "push", "--quiet", e.url("ana/shop"), "HEAD:refs/heads/main")
	})
}

// The same with git itself: what git says to pre-receive arrives whole. The
// request is written here, as the client of git takes minutes for so many refs.
func TestPushWithManyCommandBytes(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		e.must(e.c.Hooks())
		e.repo("ana/shop")
		work := t.TempDir()
		taltest.Git(t, work, "init", "--quiet")
		taltest.Git(t, work, "commit", "--quiet", "--allow-empty", "-m", "start")
		taltest.Git(t, work, "push", "--quiet", e.url("ana/shop"), "HEAD:refs/heads/main")
		id, zero := trimmed(t, work, "rev-parse", "HEAD"), strings.Repeat("0", 40)

		var body bytes.Buffer
		for i := range maxCommands + 1 {
			line := fmt.Sprintf("%s %s refs/heads/%d-%s", zero, id, i, strings.Repeat("n", 1100))
			if i == 0 {
				line += "\x00report-status side-band-64k"
			}
			body.WriteString(pkt(line + "\n"))
		}
		body.WriteString("0000")
		if body.Len() < 10<<20 {
			t.Fatal("too small to prove anything:", body.Len())
		}
		pack := []byte("PACK\x00\x00\x00\x02\x00\x00\x00\x00") // no object is new
		sum := sha1.Sum(pack)
		body.Write(pack)
		body.Write(sum[:])

		req, err := http.NewRequest(http.MethodPost, e.url("ana/shop")+"/git-receive-pack", &body)
		e.must(err)
		req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
		res, err := http.DefaultClient.Do(req)
		e.must(err)
		defer res.Body.Close()
		out, err := io.ReadAll(res.Body)
		e.must(err)
		if res.StatusCode != http.StatusOK || !bytes.Contains(out, []byte("a push takes at most")) {
			t.Error(res.Status, string(out[:min(len(out), 2000)]))
		}
	})
}

// A panic in the code of a push fails that push, not the server.
func TestPanicInAHookCall(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		e.must(e.c.Hooks())
		e.repo("ana/shop")
		work := t.TempDir()
		taltest.Git(t, work, "init", "--quiet")
		taltest.Git(t, work, "commit", "--quiet", "--allow-empty", "-m", "start")
		var done atomic.Bool
		fault.Hook = func(point string) {
			if point == "push.accepted" && !done.Swap(true) {
				panic("a fault of the test")
			}
		}
		t.Cleanup(func() { fault.Hook = nil })
		push := exec.Command("git", "push", "--quiet", e.url("ana/shop"), "HEAD:refs/heads/main")
		push.Dir = work
		push.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
		if out, err := push.CombinedOutput(); err == nil || !done.Load() {
			t.Error("the push did not fail:", done.Load(), string(out))
		}
		taltest.Git(t, work, "push", "--quiet", e.url("ana/shop"), "HEAD:refs/heads/main")
	})
}

// again sends each push twice and answers with the second, as libcurl does when
// the first connection ends before an answer.
type again struct{}

func (again) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
		return http.DefaultTransport.RoundTrip(r)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	for i := 0; ; i++ {
		send := r.Clone(r.Context())
		send.Body = io.NopCloser(bytes.NewReader(body))
		res, err := http.DefaultTransport.RoundTrip(send)
		if err != nil || i == 1 {
			return res, err
		}
		_, err = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if err != nil {
			return nil, err
		}
	}
}

func TestPushSentAgain(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		e.must(e.c.Hooks())
		e.repo("ana/shop")
		web, err := url.Parse(e.web.URL)
		e.must(err)
		proxy := httputil.NewSingleHostReverseProxy(web)
		proxy.Transport = again{}
		twice := httptest.NewServer(proxy)
		defer twice.Close()
		to := strings.Replace(e.url("ana/shop"), web.Host, strings.TrimPrefix(twice.URL, "http://"), 1)
		work := t.TempDir()
		taltest.Git(t, work, "init", "--quiet", "-b", "main")
		taltest.Git(t, work, "commit", "--quiet", "--allow-empty", "-m", "one")
		taltest.Git(t, work, "push", "--quiet", to, "main", "main:refs/heads/side")
		taltest.Git(t, work, "commit", "--quiet", "--allow-empty", "-m", "two")
		taltest.Git(t, work, "push", "--quiet", "--atomic", to, "main", ":refs/heads/side")
		var moves int
		e.must(e.d.Read.QueryRowContext(bg, `SELECT count(*) FROM ref_moves`).Scan(&moves))
		if moves != 4 {
			t.Error("moves", moves)
		}
	})
}
