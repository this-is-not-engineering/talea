package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// openChannel is a channel whose client never closes its side: asks stays open
// until the connection ends.
type openChannel struct {
	ssh.Channel // the rest is not used
	rejected    atomic.Bool
	asks        chan *ssh.Request
}

func (c *openChannel) Accept() (ssh.Channel, <-chan *ssh.Request, error) { return c, c.asks, nil }
func (c *openChannel) Reject(ssh.RejectionReason, string) error          { c.rejected.Store(true); return nil }
func (c *openChannel) ChannelType() string                               { return "session" }
func (c *openChannel) ExtraData() []byte                                 { return nil }
func (c *openChannel) Close() error                                      { return nil }
func (c *openChannel) CloseWrite() error                                 { return nil }
func (c *openChannel) Stderr() io.ReadWriter                             { return &bytes.Buffer{} }
func (c *openChannel) SendRequest(string, bool, []byte) (bool, error)    { return true, nil }

func TestSSHChannelCountsUntilTheClientClosesIt(t *testing.T) {
	s := &sshServer{log: slog.New(slog.DiscardHandler), conns: map[net.Conn]*sshConn{}}
	c, other := net.Pipe()
	defer other.Close()
	s.conns[c] = &sshConn{idle: time.NewTimer(time.Hour)}
	incoming := make(chan ssh.NewChannel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.channels(context.Background(), c, netip.Addr{}, nil, incoming)
	}()
	var all []*openChannel
	for range openChannels + 1 {
		n := &openChannel{asks: make(chan *ssh.Request, 1)}
		n.asks <- &ssh.Request{Type: "exec", Payload: ssh.Marshal(struct{ V string }{"id"})}
		incoming <- n
		all = append(all, n)
		time.Sleep(20 * time.Millisecond) // the command has ended
	}
	for _, n := range all {
		close(n.asks)
	}
	close(incoming)
	<-done
	if !all[openChannels].rejected.Load() {
		t.Error("an eleventh channel is taken while ten are open")
	}
}

func TestSSHStopWaitsForWhatItCuts(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &sshServer{log: slog.New(slog.DiscardHandler), listener: l, conns: map[net.Conn]*sshConn{}}
	c, other := net.Pipe()
	defer other.Close()
	s.conns[c] = &sshConn{idle: time.NewTimer(time.Hour)}
	s.busy(c, 1)
	var ended atomic.Bool
	go func() {
		c.Read(make([]byte, 1)) // until the stop closes it
		time.Sleep(200 * time.Millisecond)
		ended.Store(true)
		s.busy(c, -1)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	s.close(ctx)
	if !ended.Load() {
		t.Error("the stop returned while a command still ran")
	}
}
