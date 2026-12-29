package gitcopy

// The outgoing proxy (import.md): everything that this server opens to an
// address that a caller chose goes through Outgoing.Dial.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Outgoing opens the connections to addresses that callers choose. Hosts is
// outgoing_hosts: each "host:port" there may be anywhere, on any port.
type Outgoing struct{ Hosts []string }

// ErrAddress is the refusal of an address that is not public.
var ErrAddress = errors.New("the address is not allowed")

// Dial connects to a host that a caller named. A host that is not listed in
// Hosts needs port 443 and a public address, which is checked on the address
// that is connected to, after the name is resolved.
func (o Outgoing) Dial(ctx context.Context, host, port string) (net.Conn, error) {
	address := net.JoinHostPort(host, port)
	d := net.Dialer{Timeout: 30 * time.Second}
	if !slices.ContainsFunc(o.Hosts, func(h string) bool { return strings.EqualFold(h, address) }) {
		if port != "443" {
			return nil, fmt.Errorf("%w: %s: only port 443", ErrAddress, address)
		}
		d.Control = func(_, resolved string, _ syscall.RawConn) error {
			if ap, err := netip.ParseAddrPort(resolved); err != nil || !public(ap.Addr()) {
				return fmt.Errorf("%w: %s is not public", ErrAddress, resolved)
			}
			return nil
		}
	}
	return d.DialContext(ctx, "tcp", address)
}

func prefixes(list ...string) (out []netip.Prefix) {
	for _, p := range list {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}

var (
	// 168.63.129.16 is an internal service of Azure with a public number.
	privateV4 = prefixes("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "168.63.129.16/32", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4")
	globalV6  = netip.MustParsePrefix("2000::/3")
	privateV6 = prefixes("2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20")
)

func public(a netip.Addr) bool {
	a = a.Unmap()
	if a.Zone() != "" {
		return false
	}
	has := func(p netip.Prefix) bool { return p.Contains(a) }
	if a.Is4() {
		return !slices.ContainsFunc(privateV4, has)
	}
	return globalV6.Contains(a) && !slices.ContainsFunc(privateV6, has)
}

// proxy is the only way out for one git program: CONNECT with a password, on
// this machine only.
type proxy struct {
	url    string // for http.proxy, with the password
	out    Outgoing
	take   func(n int) bool // counts bytes from the source; false: the limit is reached
	server *http.Server
	auth   string

	mu      sync.Mutex
	closed  bool
	conns   []net.Conn
	refused error // of Dial, or errBytes
	bytes   int64
	open    sync.WaitGroup
}

var errBytes = errors.New("the limit upload_bytes_per_day is reached")

// startProxy listens until close. take counts what comes from the source.
func startProxy(ctx context.Context, out Outgoing, take func(int) bool) (*proxy, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, unavailable(err)
	}
	var b [24]byte
	rand.Read(b[:])
	password := hex.EncodeToString(b[:])
	p := &proxy{out: out, take: take, url: "http://tal:" + password + "@" + listener.Addr().String(),
		auth: "Basic " + base64.StdEncoding.EncodeToString([]byte("tal:"+password))}
	p.server = &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context { return ctx }}
	go p.server.Serve(listener)
	return p, nil
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Proxy-Authorization")), []byte(p.auth)) != 1 {
		w.Header().Set("Proxy-Authenticate", `Basic realm="tal"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	upstream, err := p.out.Dial(r.Context(), host, port)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, ErrAddress) {
			status = http.StatusForbidden
			p.refuse(err)
		}
		w.WriteHeader(status)
		return
	}
	conn, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	if !p.keep(conn, upstream) {
		return
	}
	defer p.open.Done()
	defer conn.Close()
	defer upstream.Close()
	conn.SetDeadline(time.Time{}) // those of the server, for the CONNECT
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		io.Copy(upstream, buffered)
		upstream.(*net.TCPConn).CloseWrite()
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := upstream.Read(buf)
		if n > 0 {
			p.mu.Lock()
			p.bytes += int64(n)
			p.mu.Unlock()
			if !p.take(n) {
				p.refuse(errBytes)
				break
			}
			if _, err := conn.Write(buf[:n]); err != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
	conn.Close()
	<-done
}

func (p *proxy) keep(conns ...net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		for _, c := range conns {
			c.Close()
		}
		return false
	}
	p.conns = append(p.conns, conns...)
	p.open.Add(1)
	return true
}

func (p *proxy) refuse(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refused = errors.Join(p.refused, err)
}

// close ends every connection and gives the bytes that came from the source, and
// why the proxy refused something.
func (p *proxy) close() (bytes int64, refused error) {
	p.server.Close()
	p.mu.Lock()
	p.closed = true
	for _, c := range p.conns {
		c.Close()
	}
	p.mu.Unlock()
	p.open.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bytes, p.refused
}
