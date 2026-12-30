package access

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/this-is-not-engineering/talea/internal/format"
)

const (
	lfsLife    = time.Hour
	minRSABits = 3072
	// An RSA key of 16,384 bits, the largest that OpenSSH makes, is below 4 KiB.
	maxKeyText = 8 << 10
)

var keyTypes = []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoSKED25519, ssh.KeyAlgoSKECDSA256, ssh.KeyAlgoRSA}

// Fingerprint is what Credential.Fingerprint holds for a key.
func Fingerprint(key ssh.PublicKey) []byte {
	sum := sha256.Sum256(key.Marshal())
	return sum[:]
}

// parsePublicKey reads one line of the form of a .pub file, without options.
func parsePublicKey(text string) (ssh.PublicKey, error) {
	line := strings.TrimRight(text, "\r\n")
	// The parser skips lines that it cannot read, so there must be only one.
	if len(line) > maxKeyText || strings.ContainsAny(line, "\r\n") {
		return nil, invalid("a public key is one line of at most %d bytes", maxKeyText)
	}
	key, _, options, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return nil, invalid("not a public key in the form of a .pub file")
	}
	if len(options) > 0 {
		return nil, invalid("authorized_keys options are refused")
	}
	if !slices.Contains(keyTypes, key.Type()) {
		return nil, invalid("the key type is one of %s", strings.Join(keyTypes, ", "))
	}
	if key.Type() == ssh.KeyAlgoRSA {
		c, ok := key.(ssh.CryptoPublicKey)
		if !ok {
			return nil, invalid("the RSA key cannot be read")
		}
		if pub, ok := c.CryptoPublicKey().(*rsa.PublicKey); !ok || pub.N.BitLen() < minRSABits {
			return nil, invalid("an RSA key has at least %d bits", minRSABits)
		}
	}
	return key, nil
}

type keyRow struct {
	id, principal, token format.RowID
	scope, label         string
	expires              int64
	revoked              bool
}

// readKey returns nil for a missing row.
func readKey(ctx context.Context, tx *sql.Tx, where string, value []byte) (*keyRow, error) {
	var id, principal, token []byte
	var revoked sql.NullInt64
	k := &keyRow{}
	err := tx.QueryRowContext(ctx, `SELECT key_id, principal_id, token_id, scope, label, expires_at, revoked_at
		FROM ssh_keys WHERE `+where+` = $1`, value).
		Scan(&id, &principal, &token, &k.scope, &k.label, &k.expires, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	k.id, k.principal, k.token, k.revoked = rowID(id), rowID(principal), rowID(token), revoked.Valid
	return k, nil
}

// behind is what a key stands on: the key is not revoked, and the chain of the
// token that registered it holds. The expiry of that token does not matter.
func behind(ctx context.Context, tx *sql.Tx, k *keyRow) (chain []*tokenRow, why string, err error) {
	if k.revoked {
		return nil, "the SSH key is revoked", nil
	}
	t, err := readToken(ctx, tx, "token_id", k.token[:])
	if err != nil {
		return nil, "", err
	}
	chain, why, err = chainOf(ctx, tx, t)
	// A token of a key cannot register a key: it has no credentials.
	if err == nil && why == "" && chain[len(chain)-1].sshKey != none {
		return nil, "a token of an SSH key registered the SSH key", nil
	}
	return chain, why, err
}

// TouchKey notes that a key was used, at most once an hour.
func TouchKey(ctx context.Context, tx *sql.Tx, key format.RowID) error {
	at := now()
	return exec(ctx, tx, `UPDATE ssh_keys SET last_used_at = $1
		WHERE key_id = $2 AND (last_used_at IS NULL OR last_used_at < $3)`,
		at, key[:], at-time.Hour.Microseconds())
}

// SSHKeyAddInput is the input of ssh_key_add. A nil Scope is `null`, no
// narrowing; an empty list allows nothing, so only a nil one is left out.
type SSHKeyAddInput struct {
	PublicKey string      `json:"public_key"`
	Scope     []ScopeItem `json:"scope,omitzero" jsonschema:"narrows the key; without it the key may do all that the token which adds it may"`
	Label     string      `json:"label"`
	Seconds   int64       `json:"seconds"`
	Proof     string      `json:"proof"` // by the private key, over KeyProofMessage
}

// SSHKeyAdded is the answer of ssh_key_add.
type SSHKeyAdded struct {
	ID          format.RowID `json:"key_id"`
	Fingerprint string       `json:"fingerprint"` // SHA256:…, as ssh-keygen -l shows it
}

// SSHKeyAdd is the operation ssh_key_add: a key for the account of the caller,
// bound to the token that was sent.
func SSHKeyAdd(ctx context.Context, tx *sql.Tx, c *Caller, in SSHKeyAddInput) (SSHKeyAdded, error) {
	var out SSHKeyAdded
	if err := notInRun(c); err != nil {
		return out, err
	}
	// The key is bound to a token, so another credential cannot register one.
	if !c.Credentials || c.TokenID == none {
		return out, denied("a new SSH key needs a token that allows credentials")
	}
	key, err := parsePublicKey(in.PublicKey)
	if err != nil {
		return out, err
	}
	if err := checkLabel(in.Label); err != nil {
		return out, err
	}
	if in.Seconds < 1 || in.Seconds > int64(maxLife/time.Second) {
		return out, invalid("seconds is from 1 to %d", int64(maxLife/time.Second))
	}
	self, err := accountByID(ctx, tx, c.Principal)
	if err != nil {
		return out, err
	}
	if err := checkProof(key, KeyProofMessage(self.name, Host), in.Proof); err != nil {
		return out, err
	}
	in.Proof = "" // not for the record
	scope, err := storedScope(ctx, tx, c, self, false, in.Scope)
	if err != nil {
		return out, err
	}
	b, err := json.Marshal(scope)
	if err != nil {
		return out, err
	}
	id, at := newID(), time.Now()
	r, err := tx.ExecContext(ctx, `INSERT INTO ssh_keys (fingerprint, key_id, principal_id, token_id, public_key, scope, label, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT (fingerprint) DO NOTHING`,
		Fingerprint(key), id[:], c.Principal[:], c.TokenID[:], key.Marshal(), string(b), in.Label,
		at.UnixMicro(), at.Add(time.Duration(in.Seconds)*time.Second).UnixMicro())
	if err != nil {
		return out, err
	}
	if n, err := r.RowsAffected(); err != nil {
		return out, err
	} else if n == 0 {
		return out, fmt.Errorf("%w: the key is already registered", ErrConflict)
	}
	out = SSHKeyAdded{id, ssh.FingerprintSHA256(key)}
	return out, Record(ctx, tx, c, none, "ssh_key_add", in)
}

// SSHKey is one registered key.
type SSHKey struct {
	ID          format.RowID    `json:"key_id"`
	Account     string          `json:"account"`
	Fingerprint string          `json:"fingerprint"`
	TokenID     format.RowID    `json:"token_id"` // the token that registered it
	Scope       json.RawMessage `json:"scope"`
	Label       string          `json:"label"`
	Created     time.Time       `json:"created"`
	Expires     time.Time       `json:"expires"`
	Revoked     *time.Time      `json:"revoked,omitempty"`
	LastUsed    *time.Time      `json:"last_used,omitempty"`
}

const keyColumns = `SELECT k.key_id, a.name, k.public_key, k.token_id, k.scope, k.label,
	k.created_at, k.expires_at, k.revoked_at, k.last_used_at
	FROM ssh_keys k JOIN principals a ON a.principal_id = k.principal_id `

func scanKey(r *sql.Rows) (k SSHKey, err error) {
	var id, public, token []byte
	var scope string
	var created, expires int64
	var revoked, used sql.NullInt64
	if err = r.Scan(&id, &k.Account, &public, &token, &scope, &k.Label, &created, &expires, &revoked, &used); err != nil {
		return
	}
	key, err := ssh.ParsePublicKey(public)
	if err != nil {
		return k, fmt.Errorf("access: the public key of SSH key %x: %w", id, err)
	}
	k.ID, k.TokenID, k.Fingerprint = rowID(id), rowID(token), ssh.FingerprintSHA256(key)
	k.Scope = json.RawMessage(scope)
	k.Created, k.Expires = time.UnixMicro(created).UTC(), time.UnixMicro(expires).UTC()
	k.Revoked, k.LastUsed = timeOf(revoked), timeOf(used)
	return
}

// mayKeys tells whether the caller sees and revokes the keys of an account: its
// own, or with principal_admin.
func mayKeys(ctx context.Context, tx *sql.Tx, c *Caller, account format.RowID) (bool, error) {
	if account == c.Principal {
		return true, nil
	}
	answer, err := has(ctx, tx, c, "principal_admin", serverPlaces())
	return answer == Yes, err
}

// SSHKeyListInput is the input of ssh_key_list. Without a principal it lists
// one's own keys.
type SSHKeyListInput struct {
	Principal string `json:"principal,omitempty"`
}

// SSHKeyList is the operation ssh_key_list, newest first, the revoked and the
// expired ones too.
func SSHKeyList(ctx context.Context, tx *sql.Tx, c *Caller, in SSHKeyListInput) ([]SSHKey, error) {
	if err := notInRun(c); err != nil {
		return nil, err
	}
	id := c.Principal
	if in.Principal != "" {
		a, err := accountByName(ctx, tx, in.Principal)
		if err != nil {
			return nil, err
		}
		ok, err := mayKeys(ctx, tx, c, a.id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, denied("the SSH keys of %s are not yours", a.name)
		}
		id = a.id
	}
	return query(ctx, tx, scanKey, keyColumns+`WHERE k.principal_id = $1 ORDER BY k.created_at DESC, k.key_id DESC`, id[:])
}

// SSHKeyRevokeInput is the input of ssh_key_revoke.
type SSHKeyRevokeInput struct {
	KeyID format.RowID `json:"key_id"`
}

// SSHKeyRevoke is the operation ssh_key_revoke. It returns the row of the key.
// The tokens for git-lfs of the key stop with it, because Resolve reads the key.
func SSHKeyRevoke(ctx context.Context, tx *sql.Tx, c *Caller, in SSHKeyRevokeInput) (SSHKey, error) {
	var out SSHKey
	if err := notInRun(c); err != nil {
		return out, err
	}
	k, err := readKey(ctx, tx, "key_id", in.KeyID[:])
	if err != nil {
		return out, err
	}
	if k == nil {
		return out, notFound("SSH key")
	}
	ok, err := mayKeys(ctx, tx, c, k.principal)
	if err != nil {
		return out, err
	}
	if !ok {
		return out, notFound("SSH key")
	}
	if err := exec(ctx, tx, `UPDATE ssh_keys SET revoked_at = $1 WHERE key_id = $2 AND revoked_at IS NULL`, now(), k.id[:]); err != nil {
		return out, err
	}
	if err := Record(ctx, tx, c, none, "ssh_key_revoke", in); err != nil {
		return out, err
	}
	rows, err := query(ctx, tx, scanKey, keyColumns+`WHERE k.key_id = $1`, k.id[:])
	if err != nil || len(rows) != 1 {
		return out, errors.Join(err, notFound("SSH key"))
	}
	return rows[0], nil
}

// KeyToken makes the token for git-lfs of a caller that connected with an SSH
// key: for one repository, read, or with write read and write, for one hour.
// repo is owner/name. It checks the right itself.
func KeyToken(ctx context.Context, tx *sql.Tx, c *Caller, repo string, write bool) (NewToken, error) {
	var out NewToken
	if err := notInRun(c); err != nil {
		return out, err
	}
	if c.KeyID == none {
		return out, denied("only an SSH connection gets a token for git-lfs")
	}
	r, err := repoByName(ctx, tx, repo)
	if err != nil {
		return out, err
	}
	rights := []string{"read"}
	if write {
		rights = append(rights, "write")
	}
	if err := Require(ctx, tx, c, Ask{Right: rights[len(rights)-1]}, r, repo); err != nil {
		return out, err
	}
	scope := []ScopeItem{{In: []string{"repo:" + r.ID.String()}, Rights: rights}}
	if out, err = insertToken(ctx, tx, c.Principal, none, scope, c.Label, c.Principal, time.Now().Add(lfsLife)); err != nil {
		return out, err
	}
	self, err := accountByID(ctx, tx, c.Principal)
	if err != nil {
		return out, err
	}
	out.Account = self.name
	return out, exec(ctx, tx, `UPDATE tokens SET ssh_key_id = $1 WHERE token_id = $2`, c.KeyID[:], out.ID[:])
}
