package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// Sign-in: access.md, "Sign-in". None of these is an MCP tool.

func signInCalls() []*operation {
	exchange := op("token_exchange", nil, tokenExchange)
	exchange.open = true
	return []*operation{
		exchange,
		op("trust_set", nil, trustSet),
		op("trust_list", nil, reading(trustList)),
		op("identity_set", nil, identitySet),
	}
}

func tokenExchange(ctx context.Context, a *api, c *access.Caller, in access.ExchangeInput) (newToken, error) {
	t, err := a.Issuers.Exchange(ctx, a.DB, in)
	if errors.Is(err, access.ErrToken) || errors.Is(err, access.ErrDenied) {
		db.AuthFailures.Add(1, "http") // the operation is no MCP tool
	}
	if err != nil {
		return newToken{}, err
	}
	// For the line of the request log, which has the account and the token id.
	c.Anonymous, c.Principal, c.TokenID = false, t.Principal, t.ID
	return newToken{t.Token, t.ID, t.Account, micro(t.Expires)}, nil
}

type trustRow struct {
	ID        format.RowID    `json:"trust_id"`
	Service   string          `json:"service"`
	Issuer    string          `json:"issuer"`
	Claims    json.RawMessage `json:"claims"`
	Scope     json.RawMessage `json:"scope"`
	CreatedBy string          `json:"created_by"`
	CreatedAt int64           `json:"created_at"`
}

func trustOf(t access.Trust) trustRow {
	return trustRow{t.ID, t.Service, t.Issuer, t.Claims, t.Scope, t.CreatedBy, micro(t.Created)}
}

func trustRows(in []access.Trust) []trustRow {
	out := make([]trustRow, len(in))
	for i, t := range in {
		out[i] = trustOf(t)
	}
	return out
}

func trustSet(ctx context.Context, a *api, c *access.Caller, in access.TrustSetInput) (out trustRow, err error) {
	err = a.write(ctx, func(tx *sql.Tx) error {
		t, err := a.Issuers.TrustSet(ctx, tx, c, in)
		out = trustOf(t)
		return err
	})
	return out, err
}

type trustPage struct {
	Trusts []trustRow `json:"trusts"`
}

func trustList(ctx context.Context, tx *sql.Tx, c *access.Caller, in access.TrustListInput) (trustPage, error) {
	rows, err := access.TrustList(ctx, tx, c, in)
	return trustPage{trustRows(rows)}, err
}

func identitySet(ctx context.Context, a *api, c *access.Caller, in access.IdentitySetInput) (out access.IdentitySetInput, err error) {
	err = a.write(ctx, func(tx *sql.Tx) error {
		out, err = a.Issuers.IdentitySet(ctx, tx, c, in)
		return err
	})
	return out, err
}
