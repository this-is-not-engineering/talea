package gitcopy

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"io"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// sshPeer is the client side of one ServeSSH, without SSH: it can stay silent,
// be slow, and never close its input.
type sshPeer struct {
	in     *io.PipeWriter
	status chan int
	cut    chan struct{}

	mu   sync.Mutex
	out  bytes.Buffer
	slow time.Duration // before the pack is taken
}

func (p *sshPeer) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("PACK")) {
		time.Sleep(p.slow)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.Write(b)
}

func (p *sshPeer) said() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.String()
}

func (p *sshPeer) until(t *testing.T, what string) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !strings.Contains(p.said(), what); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %q in %q", what, p.said())
		}
	}
}

func (p *sshPeer) end(t *testing.T) int {
	t.Helper()
	select {
	case s := <-p.status:
		return s
	case <-time.After(20 * time.Second):
		t.Fatalf("the command did not end: %q", p.said())
		return 0
	}
}

func (p *sshPeer) wasCut() bool {
	select {
	case <-p.cut:
		return true
	default:
		return false
	}
}

func (e *served) sshKey() (access.SSHKeyAdded, []byte) {
	e.t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	e.must(err)
	signer, err := ssh.NewSignerFromSigner(private)
	e.must(err)
	key := signer.PublicKey()
	proof := taltest.SSHSign(e.t, signer, access.KeyNamespace, access.KeyProofMessage("ana", access.Host))
	var added access.SSHKeyAdded
	e.tx(func(tx *sql.Tx) (err error) {
		added, err = access.SSHKeyAdd(bg, tx, e.ana, access.SSHKeyAddInput{
			PublicKey: string(ssh.MarshalAuthorizedKey(key)), Label: "k", Seconds: 3600, Proof: proof})
		return err
	})
	return added, access.Fingerprint(key)
}

func (e *served) sshRun(service string, fingerprint []byte, slow time.Duration) *sshPeer {
	r, w := io.Pipe()
	p := &sshPeer{in: w, status: make(chan int, 1), cut: make(chan struct{}), slow: slow}
	var once sync.Once
	cut := func() {
		once.Do(func() { close(p.cut); r.CloseWithError(io.ErrClosedPipe) })
	}
	e.t.Cleanup(func() { w.Close() })
	go func() {
		p.status <- e.c.ServeSSH(bg, SSHSession{Service: service, Repo: "ana/r", Fingerprint: fingerprint,
			Addr: netip.MustParseAddr("127.0.0.1"), In: r, Out: p, Cut: cut})
	}()
	return p
}

// A key that is revoked between two rounds of protocol 0 gets no pack.
func TestSSHRevokedWithinFetch(t *testing.T) {
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		a := e.commit(repo, "a", map[string]string{"f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, a)
		added, print := e.sshKey()

		p := e.sshRun("git-upload-pack", print, 0)
		p.until(t, "refs/heads/main")
		io.WriteString(p.in, pkt("want "+e.git(a, repo)+" multi_ack_detailed side-band-64k\n")+"0000")
		io.WriteString(p.in, pkt("have "+strings.Repeat("1", 40)+"\n")+"0000")
		p.until(t, "NAK")
		e.tx(func(tx *sql.Tx) error {
			_, err := access.SSHKeyRevoke(bg, tx, e.ana, access.SSHKeyRevokeInput{KeyID: added.ID})
			return err
		})
		io.WriteString(p.in, pkt("done\n"))
		if status := p.end(t); status != 1 || strings.Contains(p.said(), "PACK") {
			t.Errorf("status %d: %q", status, p.said())
		}
		if !strings.Contains(p.said(), "ERR the key is not valid") {
			t.Errorf("no refusal: %q", p.said())
		}
	})
}

// After "done" a client of protocol 0 says nothing and keeps its input open
// while the pack comes. That is not the silence that is cut.
func TestSSHSlowPackIsNotCut(t *testing.T) {
	was := firstByte
	firstByte = 2 * time.Second
	t.Cleanup(func() { firstByte = was })
	eachServed(t, func(t *testing.T, e *served) {
		repo := e.repo("ana/r")
		a := e.commit(repo, "a", map[string]string{"f": "1\n"})
		e.set(repo, "refs/heads/main", format.ID{}, a)
		_, print := e.sshKey()

		p := e.sshRun("git-upload-pack", print, firstByte+time.Second)
		p.until(t, "refs/heads/main")
		io.WriteString(p.in, pkt("want "+e.git(a, repo)+" side-band-64k\n")+"0000"+pkt("done\n"))
		if status := p.end(t); status != 0 || p.wasCut() {
			t.Errorf("status %d, cut %v: %q", status, p.wasCut(), p.said())
		}
	})
}

// Once a push has begun to speak, a byte now and then does not hold the run.
func TestSSHPushThatStopsIsCut(t *testing.T) {
	was := quiet
	quiet = 500 * time.Millisecond
	t.Cleanup(func() { quiet = was })
	eachServed(t, func(t *testing.T, e *served) {
		e.repo("ana/r")
		_, print := e.sshKey()
		e.must(e.c.Hooks())
		command := pkt(strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/x\x00report-status\n")
		for name, sent := range map[string]string{
			"within the commands":    command[:1],
			"within the pack header": command + "0000PACK",
		} {
			p := e.sshRun("git-receive-pack", print, 0)
			p.until(t, "0000")
			go io.WriteString(p.in, sent)
			select {
			case <-p.cut:
			case <-time.After(10 * time.Second):
				t.Error("not cut", name)
				p.in.Close()
			}
			p.end(t)
		}
	})
}
