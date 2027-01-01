package server

// Calls between servers (servers.md, "Certificates"). Each makes its key pair at
// each start, and the hash of the certificate in the row of a server is all that
// makes a server one of them.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	"github.com/this-is-not-engineering/talea/internal/db"
)

const (
	maxMessage = 16<<20 + 64<<10 // in both directions
	// How long after its lease a server may still call.
	peerGrace = 5 * time.Minute
)

// certKept is how long the answer about a certificate is kept. A variable only
// for the tests.
var certKept = 5 * time.Second

type peers struct {
	db   *db.DB
	cert tls.Certificate

	mu    sync.Mutex
	known map[[32]byte]knownCert
	conns map[string]peerConn // by address
	webs  map[string]peerWeb  // for git, by address
}

type knownCert struct {
	ok    bool
	until time.Time
}

type peerConn struct {
	hash [32]byte
	*grpc.ClientConn
}

// newPeers makes the key pair of this start. The private key stays in memory.
func newPeers(d *db.DB) (*peers, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "talea"},
		NotBefore: time.Now().Add(-clockSkew), NotAfter: time.Now().AddDate(10, 0, 0)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return &peers{db: d, cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		known: map[[32]byte]knownCert{}, conns: map[string]peerConn{}, webs: map[string]peerWeb{}}, nil
}

// close closes the connections to other servers.
func (p *peers) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
	for _, w := range p.webs {
		w.CloseIdleConnections()
	}
}

// hash is servers.cert_sha256.
func (p *peers) hash() [32]byte { return sha256.Sum256(p.cert.Certificate[0]) }

// config is one side of a connection. VerifyConnection is the whole check: it
// takes the place of the one against public authorities, and also runs when a
// session is resumed.
func (p *peers) config(protos []string, check func([32]byte) error) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{p.cert},
		NextProtos:   protos,
		VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) == 0 {
				return errors.New("the peer has no certificate")
			}
			return check(sha256.Sum256(s.PeerCertificates[0].Raw))
		},
	}
}

// serverTLS takes the certificate of any server that has, or just had, a lease.
func (p *peers) serverTLS(protos ...string) *tls.Config {
	c := p.config(protos, p.member)
	c.ClientAuth = tls.RequireAnyClientCert
	return c
}

// clientTLS takes exactly the certificate with the hash want, that of the row of
// the server that is called.
func (p *peers) clientTLS(want [32]byte, protos ...string) *tls.Config {
	c := p.config(protos, func(got [32]byte) error {
		if got != want {
			return errors.New("the server has another certificate than its row says")
		}
		return nil
	})
	c.InsecureSkipVerify = true // VerifyConnection checks
	return c
}

// member says whether the certificate is in a row of servers.
func (p *peers) member(hash [32]byte) error {
	no := errors.New("no server has this certificate")
	p.mu.Lock()
	k, found := p.known[hash]
	p.mu.Unlock()
	if !found || !time.Now().Before(k.until) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		now, err := (&instance{db: p.db}).clock(ctx, p.db.Read)
		if err != nil {
			return err
		}
		var one int
		err = p.db.Read.QueryRowContext(ctx, `SELECT 1 FROM servers WHERE cert_sha256 = $1 AND lease_until > $2`,
			hash[:], now-peerGrace.Microseconds()).Scan(&one)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("look for the certificate: %w", err)
		}
		k = knownCert{ok: err == nil, until: time.Now().Add(certKept)}
		p.mu.Lock()
		// A stranger can show any number of certificates.
		if len(p.known) >= 1000 {
			clear(p.known)
		}
		p.known[hash] = k
		p.mu.Unlock()
	}
	if !k.ok {
		return no
	}
	return nil
}

// dial gives the connection to the server at addr whose certificate has the hash
// want. There is one for each pair; another one to this address is of a process
// that is gone, and is closed.
func (p *peers) dial(addr string, want [32]byte) (*grpc.ClientConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	old, found := p.conns[addr]
	if found && old.hash == want {
		return old.ClientConn, nil
	}
	again := backoff.DefaultConfig
	again.MaxDelay = 2 * time.Second
	conn, err := grpc.NewClient("passthrough:///"+addr,
		grpc.WithTransportCredentials(credentials.NewTLS(p.clientTLS(want))),
		// A stopped peer is noticed without waiting for the deadline of a call.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 10 * time.Second, Timeout: 5 * time.Second}),
		// The addresses of servers are internal: no proxy of the environment.
		grpc.WithNoProxy(),
		// A peer that says nothing is a connection fault well within the deadline of
		// a call, and one that is back is found soon.
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: again, MinConnectTimeout: 5 * time.Second}),
		grpc.WithUnaryInterceptor(cutOff),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxMessage), grpc.MaxCallSendMsgSize(maxMessage)))
	if err != nil {
		return nil, err
	}
	if found {
		old.Close()
	}
	p.conns[addr] = peerConn{want, conn}
	return conn, nil
}

// cutOff answers UNAVAILABLE for a call that ended as cancelled while its caller
// still waits: the connection was closed under it, which is a fault of the
// connection.
func cutOff(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	err := invoke(ctx, method, req, reply, conn, opts...)
	if status.Code(err) == codes.Canceled && ctx.Err() == nil {
		return status.Error(codes.Unavailable, status.Convert(err).Message())
	}
	return err
}

// grpcServer is the server of the internal port; the caller registers on it.
func (p *peers) grpcServer(log *slog.Logger) *grpc.Server {
	return grpc.NewServer(
		grpc.Creds(credentials.NewTLS(p.serverTLS())),
		// gRPC catches no panic: without this one call would end the server.
		grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handle grpc.UnaryHandler) (res any, err error) {
			defer func() {
				if p := recover(); p != nil {
					log.Error("call of a server", "method", info.FullMethod, "cause", fmt.Sprintf("panic: %v\n%s", p, debug.Stack()))
					res, err = nil, status.Error(codes.Internal, "the call failed")
				}
			}()
			return handle(ctx, req)
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 5 * time.Second, PermitWithoutStream: true}),
		grpc.MaxConcurrentStreams(1000),
		grpc.MaxRecvMsgSize(maxMessage),
		grpc.MaxSendMsgSize(maxMessage))
}

type peerWeb struct {
	hash [32]byte
	*http.Transport
}

// web is dial for the git port: HTTP/2 with the same certificates.
func (p *peers) web(addr string, want [32]byte) *http.Transport {
	p.mu.Lock()
	defer p.mu.Unlock()
	old, found := p.webs[addr]
	if found && old.hash == want {
		return old.Transport
	}
	if found {
		old.CloseIdleConnections()
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	// No Proxy: the addresses of servers are internal.
	t := &http.Transport{TLSClientConfig: p.clientTLS(want, "h2"), Protocols: protocols, HTTP2: peerHTTP2(),
		DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, TLSHandshakeTimeout: 5 * time.Second}
	p.webs[addr] = peerWeb{want, t}
	return t
}

// peerHTTP2 finds a peer that is stopped, also within a long answer.
func peerHTTP2() *http.HTTP2Config {
	return &http.HTTP2Config{SendPingTimeout: 10 * time.Second, PingTimeout: 5 * time.Second, MaxConcurrentStreams: 1000}
}

// gitServer is the server of the port after the gRPC port.
func (p *peers) gitServer(h http.Handler, log *slog.Logger) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	// All calls of one server come over one connection, and a push that waits for a
	// slot is not read: it must take little of the window that all share.
	// shortcut: room for 63 waiting streams; more connections if that is too few.
	h2 := peerHTTP2()
	h2.MaxReceiveBufferPerStream, h2.MaxReceiveBufferPerConnection = 64<<10, 4<<20-1
	return &http.Server{Handler: h, TLSConfig: p.serverTLS("h2"), Protocols: protocols, HTTP2: h2,
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
}
