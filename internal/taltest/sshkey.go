package taltest

import (
	"crypto/rand"
	"crypto/sha512"
	"encoding/pem"
	"testing"

	"golang.org/x/crypto/ssh"
)

// SSHSign signs message as `ssh-keygen -Y sign -n <namespace>` does.
func SSHSign(t testing.TB, signer ssh.Signer, namespace string, message []byte) string {
	t.Helper()
	sum := sha512.Sum512(message)
	signed := append([]byte("SSHSIG"), ssh.Marshal(struct {
		Namespace, Reserved, Hash string
		Digest                    []byte
	}{namespace, "", "sha512", sum[:]})...)
	var sig *ssh.Signature
	var err error
	if rsa, ok := signer.(ssh.AlgorithmSigner); ok && signer.PublicKey().Type() == ssh.KeyAlgoRSA {
		sig, err = rsa.SignWithAlgorithm(rand.Reader, signed, ssh.KeyAlgoRSASHA512)
	} else {
		sig, err = signer.Sign(rand.Reader, signed)
	}
	if err != nil {
		t.Fatal(err)
	}
	blob := append([]byte("SSHSIG\x00\x00\x00\x01"), ssh.Marshal(struct {
		PublicKey                 []byte
		Namespace, Reserved, Hash string
		Signature                 []byte
	}{signer.PublicKey().Marshal(), namespace, "", "sha512", ssh.Marshal(sig)})...)
	return string(pem.EncodeToMemory(&pem.Block{Type: "SSH SIGNATURE", Bytes: blob}))
}
