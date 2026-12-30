package server

// The listener for git over SSH (git-side.md, "SSH details"). The library does
// the protocol; here is who may log in, the only commands, and the limits.

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
)

const (
	unfinishedLogins = 100
	unfinishedEach   = 10               // from one address
	openChannels     = 10               // of one connection
	cutTime          = 10 * time.Second // for git to end once its client is cut
)

// Variables only for the tests.
var (
	loginTime = 30 * time.Second
	aliveTime = 30 * time.Second // between two questions: is the client there, and may its key still be used
	idleTime  = 10 * time.Minute // of a connection on which no command runs
	// Connections that have logged in. The first counts for an account and, so
	// that agents do not multiply it, for those of its agents. Guesses.
	connectionsEach = 20
	// Of one agent, so that it leaves some for its owner.
	connectionsAgent = 10
	connections      = 500
)

// gitCommand is the whole of what a client may run; nothing goes to a shell.
var gitCommand = regexp.MustCompile(`^(git-upload-pack|git-receive-pack) '?/?([A-Za-z0-9._-]+/[A-Za-z0-9._-]+)/?'?$`)

var lfsCommand = regexp.MustCompile(`^(git-lfs-authenticate) '?/?([A-Za-z0-9._-]+/[A-Za-z0-9._-]+)/?'? (upload|download)$`)

type sshServer struct {
	db     *db.DB
	copies *gitcopy.Copies
	log    *slog.Logger
	config ssh.ServerConfig

	listener net.Listener
	sessions sync.WaitGroup // the commands that run

	mu       sync.Mutex
	closing  bool
	conns    map[net.Conn]*sshConn
	waiting  map[netip.Addr]int
	unlogged int
	logged   int
	accounts map[format.RowID]int // connections that have logged in
}

type sshConn struct {
	running int         // commands
	idle    *time.Timer // nil before the login
}

// listenSSH starts to take connections on addr, with the host key in PEM.
func listenSSH(addr string, hostPEM []byte, d *db.DB, copies *gitcopy.Copies, log *slog.Logger) (*sshServer, error) {
	key, err := ssh.ParsePrivateKey(hostPEM)
	if err != nil || key.PublicKey().Type() != ssh.KeyAlgoED25519 {
		return nil, errors.New("keys/" + hostKey + " is not an Ed25519 key in the form of OpenSSH")
	}
	s := &sshServer{db: d, copies: copies, log: log, conns: map[net.Conn]*sshConn{},
		waiting: map[netip.Addr]int{}, accounts: map[format.RowID]int{}}
	// The default lists of the library still take a SHA-1 key exchange.
	algorithms := ssh.SupportedAlgorithms()
	s.config = ssh.ServerConfig{
		Config:                  ssh.Config{KeyExchanges: algorithms.KeyExchanges, Ciphers: algorithms.Ciphers, MACs: algorithms.MACs},
		PublicKeyAuthAlgorithms: algorithms.PublicKeyAuths,
		PublicKeyCallback:       s.login,
		ServerVersion:           "SSH-2.0-talea",
	}
	s.config.AddHostKey(key)
	if s.listener, err = net.Listen("tcp", addr); err != nil {
		return nil, err
	}
	log.Info("listening for SSH", "addr", s.listener.Addr().String(), "host_key", ssh.FingerprintSHA256(key.PublicKey()))
	return s, nil
}

// login is asked about every key that a client offers. Only the permissions of
// the key that then signs count.
func (s *sshServer) login(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	if meta.User() != "git" {
		return nil, &ssh.BannerError{Err: errors.New("the user name is not git"),
			Message: fmt.Sprintf("Use the user name git, as in git@%s:<owner>/<name>.git\n", access.Host)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), loginTime)
	defer cancel()
	print := access.Fingerprint(key)
	if _, err := s.resolve(ctx, print, false); err != nil {
		if !errors.Is(err, access.ErrToken) {
			s.log.Error("ssh login", "cause", err.Error())
		}
		return nil, err
	}
	return &ssh.Permissions{Extensions: map[string]string{"key": hex.EncodeToString(print)}}, nil
}

// resolve reads the key again. expired takes one that has expired, but not one
// that is revoked.
func (s *sshServer) resolve(ctx context.Context, print []byte, expired bool) (caller *access.Caller, err error) {
	err = s.db.Retry(ctx, func() error {
		tx, err := s.db.Read.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		caller, err = access.Resolve(ctx, tx, access.Credential{Fingerprint: print, NoExpiry: expired}, "git_ssh")
		return err
	})
	return caller, err
}

// serve takes connections until close.
func (s *sshServer) serve() error {
	for {
		c, err := s.listener.Accept()
		if err != nil {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.closing {
				return nil
			}
			return err
		}
		var from netip.Addr
		if a, ok := c.RemoteAddr().(*net.TCPAddr); ok {
			from = a.AddrPort().Addr().Unmap()
		}
		s.mu.Lock()
		full := s.unlogged >= unfinishedLogins || s.waiting[from] >= unfinishedEach
		if !full {
			s.unlogged++
			s.waiting[from]++
			s.conns[c] = &sshConn{}
		}
		s.mu.Unlock()
		if full {
			c.Close()
			continue
		}
		go s.handle(c, from)
	}
}

func (s *sshServer) handle(c net.Conn, from netip.Addr) {
	defer func() {
		c.Close()
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()
	// The library has no time limit for a login.
	c.SetDeadline(time.Now().Add(loginTime))
	conn, channels, requests, err := ssh.NewServerConn(c, &s.config)
	s.mu.Lock()
	s.unlogged--
	if s.waiting[from]--; s.waiting[from] == 0 {
		delete(s.waiting, from)
	}
	s.mu.Unlock()
	if err != nil {
		s.log.Debug("ssh", "address", from.String(), "cause", err.Error())
		return
	}
	c.SetDeadline(time.Time{})
	print, err := hex.DecodeString(conn.Permissions.Extensions["key"])
	if err != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Again: the key may have ended since it was offered.
	caller, err := s.resolve(ctx, print, false)
	if err != nil {
		return
	}
	done, ok := s.admit(c, caller.For, caller.Principal)
	if !ok {
		s.log.Warn("ssh: too many connections", "account", caller.For.String(), "address", from.String())
		return
	}
	defer done()
	s.touch(ctx, print)
	go ssh.DiscardRequests(requests) // no port forwarding
	go s.watch(ctx, c, conn, print, aliveTime)
	s.channels(ctx, c, from, print, channels)
}

// admit counts a connection that has logged in and starts its idle time. done
// ends both. account is whose grants count; an agent also counts for itself, as
// principal.
func (s *sshServer) admit(c net.Conn, account, principal format.RowID) (done func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	agent := principal != account
	if s.logged >= connections || s.accounts[account] >= connectionsEach ||
		agent && s.accounts[principal] >= connectionsAgent {
		return nil, false
	}
	counted := []format.RowID{account}
	if agent {
		counted = append(counted, principal)
	}
	s.logged++
	for _, id := range counted {
		s.accounts[id]++
	}
	idle := time.AfterFunc(idleTime, func() { c.Close() })
	s.conns[c].idle = idle
	return func() {
		idle.Stop()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.logged--
		for _, id := range counted {
			if s.accounts[id]--; s.accounts[id] == 0 {
				delete(s.accounts, id)
			}
		}
	}, true
}

// channels runs the sessions of one connection until the client is gone.
func (s *sshServer) channels(ctx context.Context, c net.Conn, from netip.Addr, print []byte, channels <-chan ssh.NewChannel) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var open sync.WaitGroup
	slots := make(chan struct{}, openChannels)
	for n := range channels {
		if n.ChannelType() != "session" {
			n.Reject(ssh.UnknownChannelType, "only sessions")
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			n.Reject(ssh.ResourceShortage, "too many channels")
			continue
		}
		channel, asks, err := n.Accept()
		if err != nil {
			<-slots
			continue
		}
		open.Add(1)
		go func() {
			defer open.Done()
			defer func() { <-slots }()
			s.session(ctx, c, from, print, channel, asks)
			channel.Close()
			// It is open, and holds memory, until the client closes it too.
			ssh.DiscardRequests(asks)
		}()
	}
	cancel() // the client is gone: what runs for it stops
	open.Wait()
}

// watch cuts a client that misses three questions, and one whose key is no
// longer valid: revoked, of a disabled account, or expired while no command
// runs. A command was checked at its start and goes on (access.md, "When things
// fail").
func (s *sshServer) watch(ctx context.Context, c net.Conn, conn *ssh.ServerConn, print []byte, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		// A database that cannot answer ends nothing.
		s.mu.Lock()
		held := s.conns[c] // gone once the connection has ended
		running := held != nil && held.running > 0
		s.mu.Unlock()
		if _, err := s.resolve(ctx, print, running); errors.Is(err, access.ErrToken) {
			c.Close()
			return
		}
		cut := time.AfterFunc(3*every, func() { conn.Close() })
		_, _, err := conn.SendRequest("keepalive@openssh.com", true, nil)
		cut.Stop()
		if err != nil {
			return
		}
	}
}

func (s *sshServer) touch(ctx context.Context, print []byte) {
	caller, err := s.resolve(ctx, print, false)
	if err == nil {
		err = s.db.Retry(ctx, func() error {
			return s.db.Tx(ctx, func(tx *sql.Tx) error { return access.TouchKey(ctx, tx, caller.KeyID) })
		})
	}
	if err != nil {
		s.log.Warn("note the use of an SSH key", "cause", err.Error())
	}
}

// session takes the requests of one channel up to its one command.
func (s *sshServer) session(ctx context.Context, c net.Conn, from netip.Addr, print []byte, channel ssh.Channel, asks <-chan *ssh.Request) {
	protocol := ""
	quiet := time.AfterFunc(loginTime, func() { channel.Close() }) // no command comes
	defer quiet.Stop()
	for ask := range asks {
		var text struct{ Value string }
		var env struct{ Name, Value string }
		switch {
		case ask.Type == "env" && ssh.Unmarshal(ask.Payload, &env) == nil && env.Name == "GIT_PROTOCOL" &&
			(env.Value == "version=1" || env.Value == "version=2"):
			protocol = env.Value
			ask.Reply(true, nil)
		case ask.Type == "shell" || ask.Type == "exec" && ssh.Unmarshal(ask.Payload, &text) == nil:
			quiet.Stop()
			if !s.busy(c, 1) {
				ask.Reply(false, nil)
				return
			}
			defer s.busy(c, -1)
			ask.Reply(true, nil)
			go func() { // whatever else it asks for is refused
				for late := range asks {
					late.Reply(false, nil)
				}
			}()
			status := s.command(ctx, c, from, print, channel, ask.Type, text.Value, protocol)
			channel.CloseWrite()
			channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(status)}))
			return
		default: // a terminal, a subsystem, forwarding of an agent or of X11
			ask.Reply(false, nil)
		}
	}
}

// busy counts a command in or out. None starts while the server stops.
func (s *sshServer) busy(c net.Conn, n int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n > 0 && s.closing {
		return false
	}
	conn := s.conns[c]
	switch conn.running += n; {
	case conn.running == 0:
		conn.idle.Reset(idleTime)
	case n > 0:
		conn.idle.Stop()
	}
	s.sessions.Add(n)
	return true
}

func (s *sshServer) command(ctx context.Context, c net.Conn, from netip.Addr, print []byte, channel ssh.Channel,
	kind, line, protocol string) int {
	if kind == "shell" {
		name, err := s.name(ctx, print)
		if err != nil {
			fmt.Fprint(channel.Stderr(), "the server is busy; try again in a moment\n")
			return 1
		}
		fmt.Fprintf(channel.Stderr(), "Hello %s. This server has no shell. Use it with git.\n", name)
		return 1
	}
	m, upload := gitCommand.FindStringSubmatch(line), false
	if m == nil {
		if m = lfsCommand.FindStringSubmatch(line); m != nil {
			upload = m[3] == "upload"
		}
	}
	if m == nil {
		text := "this server runs only git"
		// git-lfs tries this first, and then asks for git-lfs-authenticate.
		if strings.HasPrefix(line, "git-lfs-") {
			text = "the bytes of Git LFS do not go over SSH"
		}
		fmt.Fprintln(channel.Stderr(), text)
		return 127
	}
	return s.copies.ServeSSH(ctx, gitcopy.SSHSession{
		Service: m[1], Repo: strings.TrimSuffix(strings.ToLower(m[2]), ".git"), Fingerprint: print, Addr: from,
		Protocol: protocol, In: channel, Out: channel, Errors: channel.Stderr(), Upload: upload, Cut: func() { c.Close() },
	})
}

func (s *sshServer) name(ctx context.Context, print []byte) (name string, err error) {
	caller, err := s.resolve(ctx, print, false)
	if err != nil {
		return "", err
	}
	err = s.db.Read.QueryRowContext(ctx, `SELECT name FROM principals WHERE principal_id = $1`, caller.Principal[:]).Scan(&name)
	return name, err
}

// close takes no new connection and no new command, waits for the commands that
// run, and then ends every connection.
func (s *sshServer) close(ctx context.Context) {
	s.mu.Lock()
	s.closing = true
	s.listener.Close()
	for c, conn := range s.conns {
		if conn.running == 0 {
			c.Close()
		}
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.sessions.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		s.log.Warn("SSH sessions did not end")
	}
	s.mu.Lock()
	for c := range s.conns {
		c.Close()
	}
	s.mu.Unlock()
	// A command whose connection is closed still has its git to end.
	select {
	case <-done:
	case <-time.After(cutTime):
		s.log.Warn("SSH sessions did not end after the cut")
	}
}
