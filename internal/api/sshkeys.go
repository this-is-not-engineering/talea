package api

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The operations for SSH keys (access.md, "Operations"). None is a tool.

func keyCalls() []*operation {
	return []*operation{
		op("ssh_key_add", nil, writing(access.SSHKeyAdd)),
		op("ssh_key_list", nil, reading(sshKeyList)),
		op("ssh_key_revoke", nil, writing(sshKeyRevoke)),
	}
}

type sshKey struct {
	ID          format.RowID    `json:"key_id"`
	Account     string          `json:"account"`
	Fingerprint string          `json:"fingerprint"`
	TokenID     format.RowID    `json:"token_id"`
	Scope       json.RawMessage `json:"scope"`
	Label       string          `json:"label"`
	CreatedAt   int64           `json:"created_at"`
	ExpiresAt   int64           `json:"expires_at"`
	RevokedAt   *int64          `json:"revoked_at,omitempty"`
	LastUsedAt  *int64          `json:"last_used_at,omitempty"`
}

func sshKeyOf(k access.SSHKey) sshKey {
	return sshKey{k.ID, k.Account, k.Fingerprint, k.TokenID, k.Scope, k.Label, micro(k.Created), micro(k.Expires),
		microAt(k.Revoked), microAt(k.LastUsed)}
}

type sshKeys struct {
	Keys []sshKey `json:"keys"`
}

func sshKeyList(ctx context.Context, tx *sql.Tx, c *access.Caller, in access.SSHKeyListInput) (sshKeys, error) {
	rows, err := access.SSHKeyList(ctx, tx, c, in)
	out := sshKeys{make([]sshKey, len(rows))}
	for i, k := range rows {
		out.Keys[i] = sshKeyOf(k)
	}
	return out, err
}

func sshKeyRevoke(ctx context.Context, tx *sql.Tx, c *access.Caller, in access.SSHKeyRevokeInput) (sshKey, error) {
	k, err := access.SSHKeyRevoke(ctx, tx, c, in)
	if err != nil {
		return sshKey{}, err
	}
	return sshKeyOf(k), nil
}
