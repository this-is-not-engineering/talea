package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/read"
)

// The commands for SSH keys. The token in TAL_TOKEN must allow credentials.

func sshKeyAdd(ctx context.Context, args []string) error {
	f := newCommand("ssh-key add")
	label, days, asJSON := f.String("label", "", ""), f.Int64("days", 366, ""), f.Bool("json", false, "")
	if err := f.parse(args, 1, 1); err != nil {
		return err
	}
	b, err := os.ReadFile(f.arg(0))
	if err != nil {
		return err
	}
	// Checked here too, so that a private key named by mistake is never sent.
	line := strings.TrimRight(string(b), "\r\n")
	if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line)); err != nil || strings.ContainsAny(line, "\r\n") {
		return fmt.Errorf("%s is not a public key file (.pub)", f.arg(0))
	}
	if *days < 1 || *days > 366 {
		return fmt.Errorf("%w: --days is from 1 to 366", errUsage)
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	proof, err := c.proveKey(ctx, f.arg(0))
	if err != nil {
		return err
	}
	var out access.SSHKeyAdded
	body, err := c.call(ctx, "ssh_key_add", access.SSHKeyAddInput{PublicKey: line, Label: *label, Seconds: *days * 24 * 3600, Proof: proof}, &out)
	if err != nil {
		return err
	}
	if *asJSON {
		_, err = os.Stdout.Write(body)
		return err
	}
	_, err = fmt.Printf("%s  %s\n", out.ID, out.Fingerprint)
	return err
}

// proveKey signs, with ssh-keygen, the proof that whoever registers the key of
// file holds its private half: the file beside it, or the one in ssh-agent. The
// message names the account and this server, so that the signature serves only
// here.
func (c *client) proveKey(ctx context.Context, file string) (string, error) {
	var me access.Whoami
	if _, err := c.call(ctx, "whoami", access.WhoamiInput{}, &me); err != nil {
		return "", err
	}
	u, err := url.Parse(c.Server())
	if err != nil {
		return "", err
	}
	if private, ok := strings.CutSuffix(file, ".pub"); ok {
		if _, err := os.Stat(private); err == nil {
			file = private
		}
	}
	cmd := exec.CommandContext(ctx, "ssh-keygen", "-Y", "sign", "-n", access.KeyNamespace, "-f", file)
	cmd.Stdin = bytes.NewReader(access.KeyProofMessage(me.Account, u.Hostname()))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, os.Stderr // it asks for a passphrase on the terminal
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("ssh-keygen could not sign with %s: %w", file, err)
	}
	return out.String(), nil
}

func sshKeyList(ctx context.Context, args []string) error {
	f := newCommand("ssh-key list")
	asJSON := f.Bool("json", false, "")
	if err := f.parse(args, 0, 1); err != nil {
		return err
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	var out struct {
		Keys []struct {
			ID          format.RowID `json:"key_id"`
			Fingerprint string       `json:"fingerprint"`
			Label       string       `json:"label"`
			ExpiresAt   int64        `json:"expires_at"`
			RevokedAt   *int64       `json:"revoked_at"`
		} `json:"keys"`
	}
	body, err := c.call(ctx, "ssh_key_list", access.SSHKeyListInput{Principal: f.arg(0)}, &out)
	if err != nil {
		return err
	}
	if *asJSON {
		_, err = os.Stdout.Write(body)
		return err
	}
	for _, k := range out.Keys {
		state := "until " + time.UnixMicro(k.ExpiresAt).UTC().Format(time.DateOnly)
		switch {
		case k.RevokedAt != nil:
			state = "revoked"
		case k.ExpiresAt <= time.Now().UnixMicro():
			state = "expired"
		}
		fmt.Printf("%s  %s  %s  %s\n", k.ID, k.Fingerprint, state, read.Show(k.Label))
	}
	return nil
}

func sshKeyRevoke(ctx context.Context, args []string) error {
	f := newCommand("ssh-key revoke")
	if err := f.parse(args, 1, 1); err != nil {
		return err
	}
	var id format.RowID
	b, err := hex.DecodeString(f.arg(0))
	if err != nil || len(b) != len(id) {
		return fmt.Errorf("%w: a key id is %d hex digits, as ssh-key list shows it", errUsage, 2*len(id))
	}
	copy(id[:], b)
	c, err := newClient()
	if err != nil {
		return err
	}
	var out struct{}
	_, err = c.call(ctx, "ssh_key_revoke", access.SSHKeyRevokeInput{KeyID: id}, &out)
	return err
}
