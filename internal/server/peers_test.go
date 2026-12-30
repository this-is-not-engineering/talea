package server

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/internalpb"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func openPeers(t *testing.T, dsn string) (*db.DB, *peers) {
	t.Helper()
	d, err := db.Open(ctx, dsn)
	must(t, err)
	t.Cleanup(func() { d.Close() })
	must(t, d.Migrate(ctx))
	p, err := newPeers(d)
	must(t, err)
	return d, p
}

// row makes p a server whose lease ends at now + left.
func row(t *testing.T, d *db.DB, p *peers, left time.Duration) []byte {
	t.Helper()
	now, err := (&instance{db: d}).clock(ctx, d.Read)
	must(t, err)
	id := make([]byte, 16)
	rand.Read(id)
	hash := p.hash()
	_, err = d.Write.ExecContext(ctx, `INSERT INTO servers (server_id, name, addr, cert_sha256, release, disk_free, started_at, lease_until)
		VALUES ($1,'a','',$2,1,0,0,$3)`, id, hash[:], now+left.Microseconds())
	must(t, err)
	return id
}

// listen serves WriteService without any method: a call that is let in gets
// UNIMPLEMENTED.
func listen(t *testing.T, p *peers) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	s := p.grpcServer()
	internalpb.RegisterWriteServiceServer(s, internalpb.UnimplementedWriteServiceServer{})
	go s.Serve(l)
	t.Cleanup(s.Stop)
	return l.Addr().String()
}

func call(conn *grpc.ClientConn, message int) codes.Code {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err := internalpb.NewWriteServiceClient(conn).Land(ctx, &internalpb.LandRequest{Message: strings.Repeat("m", message)})
	return status.Code(err)
}

func TestPeerCertificates(t *testing.T) {
	kept := certKept
	certKept = 0
	t.Cleanup(func() { certKept = kept })
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d, home := openPeers(t, dsn)
		addr := listen(t, home)
		// Each case on a connection of its own.
		try := func(p *peers, want [32]byte) codes.Code {
			conn, err := p.dial(addr, want)
			must(t, err)
			code := call(conn, 0)
			conn.Close()
			delete(p.conns, addr)
			return code
		}
		other := func(left time.Duration) (*peers, []byte) {
			p, err := newPeers(d)
			must(t, err)
			return p, row(t, d, p, left)
		}

		stranger, err := newPeers(d)
		must(t, err)
		if code := try(stranger, home.hash()); code != codes.Unavailable {
			t.Error("unknown client:", code)
		}
		member, id := other(time.Minute)
		if code := try(member, home.hash()); code != codes.Unimplemented {
			t.Fatal("a server:", code)
		}
		if code := try(member, stranger.hash()); code != codes.Unavailable {
			t.Error("wrong hash:", code)
		}
		if late, _ := other(-4 * time.Minute); try(late, home.hash()) != codes.Unimplemented {
			t.Error("a lease that ended 4 minutes ago is refused")
		}
		if gone, _ := other(-6 * time.Minute); try(gone, home.hash()) != codes.Unavailable {
			t.Error("a lease that ended 6 minutes ago is taken")
		}
		_, err = d.Write.ExecContext(ctx, `DELETE FROM servers WHERE server_id = $1`, id)
		must(t, err)
		if code := try(member, home.hash()); code != codes.Unavailable {
			t.Error("removed server:", code)
		}

		member, _ = other(time.Minute)
		old := member.clientTLS(home.hash(), "h2")
		old.MinVersion, old.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
		if c, err := tls.Dial("tcp", addr, old); err == nil {
			c.Close()
			t.Error("TLS 1.2 is taken")
		}
		// In TLS 1.3 the client is done before the server has judged it.
		none := member.clientTLS(home.hash(), "h2")
		none.Certificates = nil
		c, err := tls.Dial("tcp", addr, none)
		if err == nil {
			c.SetReadDeadline(time.Now().Add(10 * time.Second))
			_, err = io.ReadAll(c)
			c.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "certificate required") {
			t.Error("a client without a certificate:", err)
		}
	})
}

// An answer about a certificate is kept, so that a connection costs no query.
func TestPeerCertificateKept(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		d, p := openPeers(t, dsn)
		row(t, d, p, time.Minute)
		must(t, p.member(p.hash()))
		_, err := d.Write.ExecContext(ctx, `DELETE FROM servers`)
		must(t, err)
		must(t, p.member(p.hash()))
		p.known[p.hash()] = knownCert{ok: true} // its time is over
		if p.member(p.hash()) == nil {
			t.Error("a removed server stays")
		}
	})
}

func TestPeerConnections(t *testing.T) {
	d, p := openPeers(t, filepath.Join(t.TempDir(), "tal.db"))
	row(t, d, p, time.Minute)
	addr := listen(t, p)
	first, err := p.dial(addr, p.hash())
	must(t, err)
	if again, err := p.dial(addr, p.hash()); err != nil || again != first {
		t.Error("a second connection for one server", err)
	}
	// Far above the 4 MiB that gRPC takes by itself, and above our limit.
	if code := call(first, 16<<20); code != codes.Unimplemented {
		t.Error("16 MiB:", code)
	}
	if code := call(first, maxMessage); code != codes.ResourceExhausted {
		t.Error("too large:", code)
	}
	// A new process at the address: the connection to the old one goes.
	if _, err := p.dial(addr, [32]byte{1}); err != nil || first.GetState() != connectivity.Shutdown {
		t.Error("the old connection stays", err, first.GetState())
	}
}

// child runs TestPeerProcess in a process of its own.
func child(t *testing.T, env ...string) (*exec.Cmd, *bufio.Reader) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestPeerProcess$")
	cmd.Env = append(os.Environ(), env...)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	must(t, err)
	out, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	t.Cleanup(func() {
		cmd.Process.Kill()
		in.Close()
		cmd.Wait()
	})
	return cmd, bufio.NewReader(out)
}

// TestPeerProcess is not a test: it is the other process of those below.
func TestPeerProcess(t *testing.T) {
	switch {
	case os.Getenv("TAL_PEER_SERVE") != "": // serves until its input ends
		_, p := openPeers(t, os.Getenv("TAL_PEER_SERVE"))
		addr, hash := listen(t, p), p.hash()
		fmt.Printf("%s %x\n", addr, hash)
		io.Copy(io.Discard, os.Stdin)
	case os.Getenv("TAL_PEER_DIAL") != "": // calls a server that no name leads to
		p, err := newPeers(nil)
		must(t, err)
		conn, err := p.dial("peer.invalid:7443", [32]byte{})
		must(t, err)
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_, err = internalpb.NewWriteServiceClient(conn).Land(ctx, &internalpb.LandRequest{})
		fmt.Println(status.Code(err))
	}
}

func TestPeersUseNoProxy(t *testing.T) {
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer proxy.Close()
	var calls atomic.Int32
	go func() {
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			calls.Add(1)
			c.Close()
		}
	}()
	// Go reads the proxy of the environment once in a process.
	_, out := child(t, "TAL_PEER_DIAL=1", "HTTPS_PROXY=http://"+proxy.Addr().String(), "NO_PROXY=", "no_proxy=")
	line, err := out.ReadString('\n')
	must(t, err)
	if calls.Load() != 0 {
		t.Error("the call went to the proxy:", calls.Load(), line)
	}
}

func TestStoppedPeer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tal.db")
	d, p := openPeers(t, path)
	row(t, d, p, time.Hour)
	cmd, out := child(t, "TAL_PEER_SERVE="+path)
	line, err := out.ReadString('\n')
	must(t, err)
	addr, text, _ := strings.Cut(strings.TrimSpace(line), " ")
	var hash [32]byte
	_, err = hex.Decode(hash[:], []byte(text))
	must(t, err)
	conn, err := p.dial(addr, hash)
	must(t, err)
	if code := call(conn, 0); code != codes.Unimplemented {
		t.Fatal("before the stop:", code)
	}
	must(t, cmd.Process.Signal(syscall.SIGSTOP))
	start := time.Now()
	if code := call(conn, 0); code != codes.Unavailable || time.Since(start) > 20*time.Second {
		t.Error("a stopped peer:", code, "after", time.Since(start).Round(time.Second))
	}
}
