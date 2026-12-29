package access

import (
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"errors"
)

// Sign returns the armored signature over the git bytes of a commit that has no
// gpgsig header yet. It ends with a line end. The caller inserts it as the header
// gpgsig (format.md).
//
// It is git's SSH signature (the SSHSIG format of OpenSSH) with namespace git,
// SHA-512 and Ed25519. Ed25519 has no random part, so equal input gives equal
// bytes and so an equal commit id.
func Sign(key ed25519.PrivateKey, commit []byte) ([]byte, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("access: the signing key is not an Ed25519 key")
	}
	// Each field of the SSH wire form has its length in front.
	wire := func(b []byte, fields ...[]byte) []byte {
		for _, f := range fields {
			b = append(binary.BigEndian.AppendUint32(b, uint32(len(f))), f...)
		}
		return b
	}
	kind, namespace, hash := []byte("ssh-ed25519"), []byte("git"), []byte("sha512")
	sum := sha512.Sum512(commit)
	signature := ed25519.Sign(key, wire([]byte("SSHSIG"), namespace, nil, hash, sum[:]))
	blob := wire([]byte("SSHSIG\x00\x00\x00\x01"), // version 1
		wire(nil, kind, key.Public().(ed25519.PublicKey)), namespace, nil, hash, wire(nil, kind, signature))

	// Lines of 70, as ssh-keygen writes them: another width gives another commit id.
	text := base64.StdEncoding.EncodeToString(blob)
	out := []byte("-----BEGIN SSH SIGNATURE-----\n")
	for len(text) > 0 {
		n := min(len(text), 70)
		out = append(append(out, text[:n]...), '\n')
		text = text[n:]
	}
	return append(out, "-----END SSH SIGNATURE-----\n"...), nil
}
