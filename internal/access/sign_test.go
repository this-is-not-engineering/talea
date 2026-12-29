package access

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// The signature as OpenSSH's PROTOCOL.sshsig reads it. The test of
// internal/merge lets git judge it where ssh-keygen is installed.
func TestSign(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	commit := []byte("tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\nauthor a <a@b> 1 +0000\ncommitter a <a@b> 1 +0000\n\nm\n")
	sig, err := Sign(key, commit)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := Sign(key, commit); !bytes.Equal(sig, again) {
		t.Error("two signatures of one commit differ")
	}
	// access.md: 306 bytes in the commit.
	if n := len(format.AppendHeader(commit, "gpgsig", sig)) - len(commit); n != 306 {
		t.Errorf("the header has %d bytes", n)
	}
	lines := strings.Split(strings.TrimSuffix(string(sig), "\n"), "\n")
	if lines[0] != "-----BEGIN SSH SIGNATURE-----" || lines[len(lines)-1] != "-----END SSH SIGNATURE-----" || len(lines[1]) != 70 {
		t.Fatalf("armor:\n%s", sig)
	}
	blob, err := base64.StdEncoding.DecodeString(strings.Join(lines[1:len(lines)-1], ""))
	if err != nil {
		t.Fatal(err)
	}
	rest, ok := bytes.CutPrefix(blob, []byte("SSHSIG\x00\x00\x00\x01"))
	next := func() []byte {
		n := binary.BigEndian.Uint32(rest)
		f := rest[4 : 4+n]
		rest = rest[4+n:]
		return f
	}
	public, namespace, reserved, hash, signature := next(), next(), next(), next(), next()
	if !ok || len(rest) != 0 || string(namespace) != "git" || len(reserved) != 0 || string(hash) != "sha512" {
		t.Fatalf("namespace %q, hash %q, %d bytes left", namespace, hash, len(rest))
	}
	rest = public
	if kind, raw := next(), next(); string(kind) != "ssh-ed25519" || !bytes.Equal(raw, key.Public().(ed25519.PublicKey)) {
		t.Error("public key")
	}
	rest = signature
	kind, raw := next(), next()
	sum := sha512.Sum512(commit)
	signed := []byte("SSHSIG")
	for _, f := range [][]byte{namespace, nil, hash, sum[:]} {
		signed = append(binary.BigEndian.AppendUint32(signed, uint32(len(f))), f...)
	}
	if string(kind) != "ssh-ed25519" || !ed25519.Verify(key.Public().(ed25519.PublicKey), signed, raw) {
		t.Error("the signature does not verify")
	}

	if _, err := Sign(nil, commit); err == nil {
		t.Error("no key was taken")
	}
}
