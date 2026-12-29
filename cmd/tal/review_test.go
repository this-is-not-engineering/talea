package main

import (
	"bufio"
	"io"
	"syscall"
	"testing"
	"time"
)

// A client that stops tal mcp sends one SIGTERM while stdin is still open.
func TestMCPStops(t *testing.T) {
	p := program([]string{"TAL_SERVER=http://127.0.0.1:1", "TAL_TOKEN=x"}, "mcp")
	in, err := p.StdinPipe()
	must(t, err)
	out, err := p.StdoutPipe()
	must(t, err)
	must(t, p.Start())
	defer p.Process.Kill()
	// An answer shows that it runs and has set up its signals.
	_, err = io.WriteString(in, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n")
	must(t, err)
	_, err = bufio.NewReader(out).ReadString('\n')
	must(t, err)
	must(t, p.Process.Signal(syscall.SIGTERM))
	done := make(chan struct{})
	go func() { p.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("tal mcp goes on after SIGTERM")
	}
}
