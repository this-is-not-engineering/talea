package access

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/pem"
	"strings"

	"golang.org/x/crypto/ssh"
)

// KeyNamespace is the namespace of the signature that proves that whoever
// registers a key holds it. It is not "git", so no signature of a commit is one.
const KeyNamespace = "talea-ssh-key"

// KeyProofMessage is what the key signs: the built-in address of the account,
// so that a signature made for one account or server registers it nowhere else.
// host is the host of public_url.
func KeyProofMessage(account, host string) []byte {
	return []byte("talea ssh key of " + account + "@users." + strings.ToLower(host) + "\n")
}

// checkProof takes the armored signature of `ssh-keygen -Y sign`, in the SSHSIG
// format. Without it, whoever registered the public key of somebody else first
// would get that person's SSH sessions in the own account.
func checkProof(key ssh.PublicKey, message []byte, proof string) error {
	refused := invalid("proof is the output of `ssh-keygen -Y sign -n %s` with this key over %q", KeyNamespace, message)
	if len(proof) > 16<<10 {
		return refused
	}
	block, _ := pem.Decode([]byte(proof))
	if block == nil || block.Type != "SSH SIGNATURE" {
		return refused
	}
	body, ok := bytes.CutPrefix(block.Bytes, []byte("SSHSIG\x00\x00\x00\x01")) // version 1
	if !ok {
		return refused
	}
	var sig struct {
		PublicKey                 []byte
		Namespace, Reserved, Hash string
		Signature                 []byte
	}
	var inner struct {
		Format string
		Blob   []byte
		Rest   []byte `ssh:"rest"` // of a security key
	}
	if ssh.Unmarshal(body, &sig) != nil || ssh.Unmarshal(sig.Signature, &inner) != nil {
		return refused
	}
	var digest []byte
	switch sig.Hash {
	case "sha256":
		sum := sha256.Sum256(message)
		digest = sum[:]
	case "sha512":
		sum := sha512.Sum512(message)
		digest = sum[:]
	}
	// "ssh-rsa" is the signature with SHA-1.
	if digest == nil || !bytes.Equal(sig.PublicKey, key.Marshal()) || sig.Namespace != KeyNamespace || inner.Format == ssh.KeyAlgoRSA {
		return refused
	}
	signed := append([]byte("SSHSIG"), ssh.Marshal(struct {
		Namespace, Reserved, Hash string
		Digest                    []byte
	}{sig.Namespace, sig.Reserved, sig.Hash, digest})...)
	if key.Verify(signed, &ssh.Signature{Format: inner.Format, Blob: inner.Blob, Rest: inner.Rest}) != nil {
		return refused
	}
	return nil
}
