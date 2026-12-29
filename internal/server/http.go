package server

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// onlyTrusted is the listener of a server without TLS: a proxy in front ends
// TLS, so a token never comes in clear from elsewhere (servers.md).
type onlyTrusted struct {
	net.Listener
	cfg *Config
}

func (l onlyTrusted) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if a, ok := c.RemoteAddr().(*net.TCPAddr); ok && l.cfg.trusted(a.AddrPort().Addr().Unmap()) {
			return c, nil
		}
		c.Close()
	}
}

// callerAddr is the address of the caller. X-Forwarded-For counts only from a
// trusted proxy: the last address there that is not itself one.
func (c *Config) callerAddr(r *http.Request) netip.Addr {
	peer, _ := netip.ParseAddrPort(r.RemoteAddr)
	addr := peer.Addr().Unmap()
	if !c.trusted(addr) {
		return addr
	}
	list := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(list) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(list[i]))
		if err != nil {
			break
		}
		if a = a.Unmap(); !c.trusted(a) {
			return a
		}
	}
	return addr
}

// withCallerAddr puts the address of the caller in r.RemoteAddr, where the
// handlers read it.
func (c *Config) withCallerAddr(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = netip.AddrPortFrom(c.callerAddr(r), 0).String()
		next.ServeHTTP(w, r)
	})
}
