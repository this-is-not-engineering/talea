package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/pem"
	"log/slog"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func sshPair(t *testing.T) ssh.Signer {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	signer, err := ssh.NewSignerFromSigner(private)
	must(t, err)
	return signer
}

// sshKey makes the person name with one registered key.
func sshKey(t *testing.T, d *db.DB, name string) (ssh.Signer, access.SSHKeyAdded) {
	t.Helper()
	signer := sshPair(t)
	var added access.SSHKeyAdded
	must(t, d.Tx(ctx, func(tx *sql.Tx) error {
		token, err := access.Init(ctx, tx, name, name)
		if err != nil {
			return err
		}
		c, err := access.Resolve(ctx, tx, access.Credential{Token: token}, "http")
		if err != nil {
			return err
		}
		// The token of Init names credentials.
		added, err = access.SSHKeyAdd(ctx, tx, c, access.SSHKeyAddInput{
			PublicKey: string(ssh.MarshalAuthorizedKey(signer.PublicKey())), Label: "k", Seconds: 3600,
			Proof: taltest.SSHSign(t, signer, access.KeyNamespace, access.KeyProofMessage(name, access.Host))})
		return err
	}))
	return signer, added
}

// ends tells whether the server closes the connection within d.
func ends(c *ssh.Client, d time.Duration) bool {
	done := make(chan struct{})
	go func() { c.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// Connections that have logged in have a limit for each account and in total, an
// idle time, and end with their key.
func TestSSHConnectionLimits(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		wasEach, wasAll, wasIdle, wasAlive, wasHost := connectionsEach, connections, idleTime, aliveTime, access.Host
		t.Cleanup(func() {
			connectionsEach, connections, idleTime, aliveTime, access.Host = wasEach, wasAll, wasIdle, wasAlive, wasHost
		})
		connectionsEach, connections, idleTime, aliveTime, access.Host = 2, 3, time.Hour, 50*time.Millisecond, "tal.example"

		d, err := db.Open(ctx, dsn)
		must(t, err)
		t.Cleanup(func() { d.Close() })
		must(t, d.Migrate(ctx))
		ana, anaKey := sshKey(t, d, "ana")
		bob, _ := sshKey(t, d, "bob")
		host, err := ssh.MarshalPrivateKey(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), "")
		must(t, err)
		s, err := listenSSH("127.0.0.1:0", pem.EncodeToMemory(host), d, nil, slog.New(slog.DiscardHandler))
		must(t, err)
		served := make(chan error, 1)
		go func() { served <- s.serve() }()
		t.Cleanup(func() {
			s.close(ctx)
			must(t, <-served)
			// The variables are set back only when no connection reads them.
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				s.mu.Lock()
				open := len(s.conns)
				s.mu.Unlock()
				if open == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("connections stay open:", open)
				}
			}
		})

		dial := func(signer ssh.Signer) *ssh.Client {
			t.Helper()
			c, err := ssh.Dial("tcp", s.listener.Addr().String(), &ssh.ClientConfig{User: "git",
				Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.InsecureIgnoreHostKey()})
			must(t, err)
			t.Cleanup(func() { c.Close() })
			return c
		}
		open := func(what string, c *ssh.Client) {
			t.Helper()
			if ends(c, 300*time.Millisecond) {
				t.Errorf("%s: closed", what)
			}
		}
		refused := func(what string, c *ssh.Client) {
			t.Helper()
			if !ends(c, 10*time.Second) {
				t.Errorf("%s: still open", what)
			}
		}

		one, two := dial(ana), dial(ana)
		open("the first", one)
		open("the second", two)
		refused("a third of the account", dial(ana))
		three := dial(bob)
		open("another account", three)
		refused("a fourth in total", dial(bob))
		three.Close()
		// The place is free once the server has seen the end.
		time.Sleep(200 * time.Millisecond)
		three = dial(bob)
		open("after one ended", three)

		must(t, d.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE ssh_keys SET revoked_at = 1 WHERE key_id = $1`, anaKey.ID[:])
			return err
		}))
		refused("the key is revoked", one)
		refused("the key is revoked, the other connection", two)
		open("the key of another", three)

		// No command runs: the idle time ends it.
		idleTime = 200 * time.Millisecond
		three.Close()
		time.Sleep(200 * time.Millisecond)
		refused("idle", dial(bob))
	})
}

// sshAgent registers a key for a new agent of the person name.
func sshAgent(t *testing.T, d *db.DB, name, agent string) ssh.Signer {
	t.Helper()
	signer := sshPair(t)
	must(t, d.Tx(ctx, func(tx *sql.Tx) error {
		token, err := access.Init(ctx, tx, name, name)
		if err != nil {
			return err
		}
		owner, err := access.Resolve(ctx, tx, access.Credential{Token: token}, "http")
		if err != nil {
			return err
		}
		full := name + "." + agent
		if _, err := access.PrincipalCreate(ctx, tx, owner, access.PrincipalCreateInput{Kind: "agent", Name: full}); err != nil {
			return err
		}
		made, err := access.TokenCreate(ctx, tx, owner, access.TokenCreateInput{For: full, Seconds: 3600,
			Scope: []access.ScopeItem{{In: []string{"*"}, Rights: []string{"read", "credentials"}}}})
		if err != nil {
			return err
		}
		c, err := access.Resolve(ctx, tx, access.Credential{Token: made.Token}, "http")
		if err != nil {
			return err
		}
		_, err = access.SSHKeyAdd(ctx, tx, c, access.SSHKeyAddInput{
			PublicKey: string(ssh.MarshalAuthorizedKey(signer.PublicKey())), Label: "k", Seconds: 3600,
			Proof: taltest.SSHSign(t, signer, access.KeyNamespace, access.KeyProofMessage(full, access.Host))})
		return err
	}))
	return signer
}

// A command that runs goes on when its key expires, and not when it is revoked.
// One agent cannot take all connections of its owner.
func TestSSHExpiryAndAgents(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		wasEach, wasAgent, wasAlive, wasHost := connectionsEach, connectionsAgent, aliveTime, access.Host
		t.Cleanup(func() {
			connectionsEach, connectionsAgent, aliveTime, access.Host = wasEach, wasAgent, wasAlive, wasHost
		})
		connectionsEach, connectionsAgent, aliveTime, access.Host = 2, 1, 50*time.Millisecond, "tal.example"

		d, err := db.Open(ctx, dsn)
		must(t, err)
		t.Cleanup(func() { d.Close() })
		must(t, d.Migrate(ctx))
		ana, anaKey := sshKey(t, d, "ana")
		agent := sshAgent(t, d, "ana", "bot")
		host, err := ssh.MarshalPrivateKey(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), "")
		must(t, err)
		s, err := listenSSH("127.0.0.1:0", pem.EncodeToMemory(host), d, nil, slog.New(slog.DiscardHandler))
		must(t, err)
		served := make(chan error, 1)
		go func() { served <- s.serve() }()
		open := func() (n int) {
			s.mu.Lock()
			defer s.mu.Unlock()
			return len(s.conns)
		}
		none := func() {
			t.Helper()
			for deadline := time.Now().Add(10 * time.Second); open() > 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("connections stay open:", open())
				}
			}
		}
		t.Cleanup(func() {
			// A test that failed may have left a command that never ends.
			limit, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			s.close(limit)
			must(t, <-served)
			none() // the variables are set back only when no connection reads them
		})
		dial := func(signer ssh.Signer) *ssh.Client {
			t.Helper()
			c, err := ssh.Dial("tcp", s.listener.Addr().String(), &ssh.ClientConfig{User: "git",
				Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.InsecureIgnoreHostKey()})
			must(t, err)
			t.Cleanup(func() { c.Close() })
			return c
		}

		first := dial(agent)
		if ends(first, 300*time.Millisecond) {
			t.Error("the agent: closed")
		}
		if !ends(dial(agent), 10*time.Second) {
			t.Error("a second connection of the agent: still open")
		}
		mine := dial(ana)
		if ends(mine, 300*time.Millisecond) {
			t.Error("the owner: closed")
		}
		first.Close()
		mine.Close()
		none()

		set := func(column string, at int64) {
			t.Helper()
			must(t, d.Tx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE ssh_keys SET `+column+` = $1 WHERE key_id = $2`, at, anaKey.ID[:])
				return err
			}))
		}
		// command makes the server see a command that runs on its one connection.
		command := func(n int) {
			t.Helper()
			var conns []net.Conn
			s.mu.Lock()
			for c, conn := range s.conns {
				if conn.idle != nil {
					conns = append(conns, c)
				}
			}
			s.mu.Unlock()
			if len(conns) != 1 || !s.busy(conns[0], n) {
				t.Fatal("connections:", len(conns))
			}
		}
		for _, revoke := range []bool{false, true} {
			set("expires_at", time.Now().Add(time.Hour).UnixMicro())
			c := dial(ana)
			if ends(c, 300*time.Millisecond) {
				t.Fatal("closed")
			}
			command(1)
			set("expires_at", 1)
			if ends(c, 300*time.Millisecond) {
				t.Error("the key expired while a command ran: closed")
			}
			if revoke {
				set("revoked_at", 1)
			} else {
				command(-1)
			}
			if !ends(c, 10*time.Second) {
				t.Error("still open; revoked:", revoke)
			}
			none()
			if revoke {
				s.sessions.Done() // the connection is gone, and its command with it
			}
		}
	})
}
