package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/this-is-not-engineering/talea/internal/server"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// The server of the example and of the program in another module.
var exampleServer, exampleToken string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tal-client-*")
	if err != nil {
		log.Fatal(err)
	}
	address, token, stop, err := serve(dir, "sqlite")
	if err != nil {
		log.Fatal(err)
	}
	exampleServer, exampleToken = address, token
	code := m.Run()
	if err := stop(); err != nil {
		log.Print(err)
		code = 1
	}
	os.RemoveAll(dir)
	taltest.StopPostgres()
	os.Exit(code)
}

// serve runs a real server in dir, as tal admin init and tal serve do, and gives
// its URL and the token of ana.
func serve(dir, database string) (address, token string, stop func() error, err error) {
	config, err := json.Marshal(map[string]any{"data_dir": filepath.Join(dir, "data"), "public_url": "http://127.0.0.1",
		"http_addr": "127.0.0.1:0", "metrics_addr": "", "database": database})
	if err != nil {
		return "", "", nil, err
	}
	path := filepath.Join(dir, "tal.json")
	if err := os.WriteFile(path, config, 0o600); err != nil {
		return "", "", nil, err
	}
	cfg, err := server.Load(path)
	if err != nil {
		return "", "", nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	if token, _, err = server.Init(ctx, cfg, "ana"); err != nil {
		cancel()
		return "", "", nil, err
	}
	listening, ended := make(chan net.Addr, 1), make(chan error, 1)
	go func() {
		ended <- server.Run(ctx, cfg, slog.New(slog.DiscardHandler), func(a net.Addr) { listening <- a })
	}()
	stop = func() error {
		cancel()
		return <-ended
	}
	select {
	case a := <-listening:
		return "http://" + a.String(), token, stop, nil
	case err := <-ended:
		cancel()
		return "", "", nil, err
	case <-time.After(30 * time.Second):
		cancel()
		return "", "", nil, errors.New("the server did not start")
	}
}
