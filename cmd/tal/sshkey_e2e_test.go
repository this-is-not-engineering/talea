package main

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/this-is-not-engineering/talea/internal/taltest"
)

// publicHere makes public_url the loopback address that the commands call.
func publicHere(t *testing.T, in installation) {
	t.Helper()
	b, err := os.ReadFile(in.config)
	must(t, err)
	must(t, os.WriteFile(in.config, bytes.Replace(b, []byte(`"https://tal.example"`), []byte(`"http://127.0.0.1"`), 1), 0o600))
}

// Key files in the form that ssh-keygen writes, through the real program.
func TestSSHKeyEndToEnd(t *testing.T) {
	taltest.EachDB(t, func(t *testing.T, dsn string) {
		database := "sqlite"
		if strings.HasPrefix(dsn, "postgres") {
			database = dsn
		}
		in := install(t, database)
		// The proof names the host of public_url: here the address of the server.
		publicHere(t, in)
		admin := strings.TrimSpace(ok(t, nil, "admin", "init", "--config", in.config, "--name", "ana"))
		server := serve(t, in.config)
		env := []string{"TAL_SERVER=" + server.url, "TAL_TOKEN=" + admin}

		dir := t.TempDir()
		// write makes the two files that ssh-keygen would make, and returns the
		// name of the private one and the fingerprint.
		write := func(name string, private crypto.Signer) (string, string) {
			t.Helper()
			public, err := ssh.NewPublicKey(private.Public())
			must(t, err)
			block, err := ssh.MarshalPrivateKey(private, "ana@laptop")
			must(t, err)
			path := filepath.Join(dir, name)
			must(t, os.WriteFile(path, pem.EncodeToMemory(block), 0o600))
			line := strings.TrimSuffix(string(ssh.MarshalAuthorizedKey(public)), "\n") + " ana@laptop\n"
			must(t, os.WriteFile(path+".pub", []byte(line), 0o644))
			return path, ssh.FingerprintSHA256(public)
		}
		_, ed, err := ed25519.GenerateKey(rand.Reader)
		must(t, err)
		ec := func(curve elliptic.Curve) crypto.Signer {
			k, err := ecdsa.GenerateKey(curve, rand.Reader)
			must(t, err)
			return k
		}
		rsaKey := func(bits int) crypto.Signer {
			k, err := rsa.GenerateKey(rand.Reader, bits)
			must(t, err)
			return k
		}
		var good []string
		var first string
		for i, private := range []crypto.Signer{ed, ec(elliptic.P256()), rsaKey(3072)} {
			path, fingerprint := write(fmt.Sprint("good", i), private)
			good = append(good, path)
			out := strings.Fields(ok(t, env, "ssh-key", "add", path+".pub", "--label", "laptop"))
			if len(out) != 2 || out[1] != fingerprint {
				t.Fatalf("add %s: %v, want %s", path, out, fingerprint)
			}
			if first == "" {
				first = out[0]
			}
		}
		short, _ := write("short", rsaKey(2048))
		big, _ := write("big", ec(elliptic.P384()))

		refused := func(want string, args ...string) {
			t.Helper()
			stdout, stderr, code := tal(t, env, "", "", args...)
			if code == 0 || !strings.Contains(stderr, want) {
				t.Errorf("%v: %d %q %q, want %q", args, code, stdout, stderr, want)
			}
		}
		refused("conflict", "ssh-key", "add", good[0]+".pub")
		refused("at least 3072 bits", "ssh-key", "add", short+".pub")
		refused("the key type is one of", "ssh-key", "add", big+".pub")
		refused("not a public key file", "ssh-key", "add", good[0]) // the private key

		if out := ok(t, env, "ssh-key", "list"); strings.Count(out, "\n") != 3 || !strings.Contains(out, "until ") {
			t.Fatal(out)
		}
		ok(t, env, "ssh-key", "revoke", first)
		if out := ok(t, env, "ssh-key", "list", "ana"); strings.Count(out, "revoked") != 1 {
			t.Fatal(out)
		}
		verify(t, in.config)
	})
}
