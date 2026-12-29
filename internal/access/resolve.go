package access

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"slices"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

const (
	tokenPrefix = "tal_"
	maxChain    = 4
	// freshLogin is how long a token without a scope allows credentials.
	freshLogin = 10 * time.Minute
)

var tokenEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

func newToken() (text string, hash []byte) {
	raw := make([]byte, 32, 36)
	rand.Read(raw)
	raw = binary.BigEndian.AppendUint32(raw, checksum(raw))
	text = tokenPrefix + tokenEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(text))
	return text, sum[:]
}

func checksum(random []byte) uint32 {
	return crc32.ChecksumIEEE(append([]byte(tokenPrefix), random...))
}

// wellFormed tells a token from noise without a database call.
func wellFormed(text string) bool {
	body, ok := strings.CutPrefix(text, tokenPrefix)
	if !ok || len(body) != 58 {
		return false
	}
	raw, err := tokenEncoding.DecodeString(body)
	return err == nil && len(raw) == 36 && checksum(raw[:32]) == binary.BigEndian.Uint32(raw[32:])
}

type tokenRow struct {
	id, principal, parent format.RowID
	sshKey                bool
	scope, label          string
	created, expires      int64
	revoked               bool
}

// readToken returns nil for a missing row.
func readToken(ctx context.Context, tx *sql.Tx, where string, key []byte) (*tokenRow, error) {
	var id, principal, parent, sshKey []byte
	var revoked sql.NullInt64
	t := &tokenRow{}
	err := tx.QueryRowContext(ctx, `SELECT token_id, principal_id, parent_id, ssh_key_id, scope, label,
		created_at, expires_at, revoked_at FROM tokens WHERE `+where+` = $1`, key).
		Scan(&id, &principal, &parent, &sshKey, &t.scope, &t.label, &t.created, &t.expires, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.id, t.principal, t.parent = rowID(id), rowID(principal), rowID(parent)
	t.sshKey, t.revoked = sshKey != nil, revoked.Valid
	return t, nil
}

// chainOf walks up the parents from t, at most maxChain tokens in all. A nil
// chain without an error has the reason in why.
func chainOf(ctx context.Context, tx *sql.Tx, t *tokenRow) (chain []*tokenRow, why string, err error) {
	for {
		if t == nil {
			return nil, "a token of the chain is missing", nil
		}
		if len(chain) == maxChain {
			return nil, "the chain is longer than 4", nil
		}
		if t.revoked {
			return nil, "a token of the chain is revoked", nil
		}
		// The rows of SSH keys come in a later step; until then such a token is refused.
		if t.sshKey {
			return nil, "the token belongs to an SSH key", nil
		}
		chain = append(chain, t)
		if t.parent == none {
			return chain, "", nil
		}
		if t, err = readToken(ctx, tx, "token_id", t.parent[:]); err != nil {
			return nil, "", err
		}
	}
}

// Resolve makes the caller. Its only error for the client is ErrToken.
func Resolve(ctx context.Context, tx *sql.Tx, cr Credential, via string) (*Caller, error) {
	refused := func(reason string) (*Caller, error) { return nil, &Refused{reason} }
	set := 0
	for _, b := range []bool{cr.Token != "", cr.Fingerprint != nil, cr.TokenID != none, cr.KeyID != none, cr.OAuth != nil, cr.Anonymous} {
		if b {
			set++
		}
	}
	var t *tokenRow
	var err error
	switch {
	case set != 1:
		return refused("not exactly one credential")
	case cr.Anonymous:
		return &Caller{Anonymous: true, Via: via}, nil
	case cr.Token != "":
		if !wellFormed(cr.Token) {
			return refused("not a token")
		}
		sum := sha256.Sum256([]byte(cr.Token))
		t, err = readToken(ctx, tx, "token_hash", sum[:])
	case cr.TokenID != none:
		t, err = readToken(ctx, tx, "token_id", cr.TokenID[:])
	default:
		return refused("SSH keys and the identity provider are not built yet")
	}
	if err != nil {
		return nil, err
	}
	if t == nil {
		return refused("unknown token")
	}
	at := now()
	if !cr.NoExpiry && t.expires <= at {
		return refused("expired")
	}
	chain, why, err := chainOf(ctx, tx, t)
	if err != nil {
		return nil, err
	}
	if why != "" {
		return refused(why)
	}

	c := &Caller{Principal: t.principal, TokenID: t.id, Label: t.label, Via: via, Credentials: true}
	for _, u := range chain {
		var layer []ScopeItem
		if u.scope != "null" {
			if err := json.Unmarshal([]byte(u.scope), &layer); err != nil {
				return refused("the scope cannot be read")
			}
			c.Layers = append(c.Layers, layer)
			c.Credentials = c.Credentials && namesCredentials(layer)
		} else {
			c.Credentials = c.Credentials && at-u.created <= freshLogin.Microseconds()
		}
	}

	account, why, err := active(ctx, tx, c.Principal)
	if err != nil {
		return nil, err
	}
	if why != "" {
		return refused(why)
	}
	c.For = account.actsFor()

	if account.kind != "service" {
		return c, nil
	}
	i := slices.IndexFunc(chain, func(u *tokenRow) bool { return u.principal != c.Principal })
	if i < 0 {
		return c, nil
	}
	starter, why, err := active(ctx, tx, chain[i].principal)
	if err != nil {
		return nil, err
	}
	if why != "" {
		return refused("the starter: " + why)
	}
	ok, err := assumes(ctx, tx, starter.actsFor(), c.Principal)
	if err != nil {
		return nil, err
	}
	if !ok {
		return refused("the starter has no assume on the service")
	}
	c.Launcher, c.Credentials = starter.id, false
	return c, nil
}

// active loads an account that may act. why says why it may not.
func active(ctx context.Context, tx *sql.Tx, id format.RowID) (a *account, why string, err error) {
	a, err = accountByID(ctx, tx, id)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, "no account", nil
	case err != nil:
		return nil, "", err
	case a.kind != "person" && a.kind != "agent" && a.kind != "service":
		return nil, "a " + a.kind + " has no tokens", nil
	case a.disabled:
		return nil, "the account is disabled", nil
	case a.kind == "agent":
		owner, err := accountByID(ctx, tx, a.owner)
		if errors.Is(err, ErrNotFound) {
			return nil, "no owner", nil
		}
		if err != nil {
			return nil, "", err
		}
		if owner.disabled {
			return nil, "the owner is disabled", nil
		}
	}
	return a, "", nil
}

// assumes tells whether a grant to the account or to one of its groups gives
// assume on the service. No other right implies it.
func assumes(ctx context.Context, tx *sql.Tx, account, service format.RowID) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM grants
		WHERE (principal_id = $1 OR principal_id IN `+groupsOf+`)
		AND (expires_at IS NULL OR expires_at > $2) AND scope = $3 AND right_name = 'assume'`,
		account[:], now(), "service:"+service.String()).Scan(&n)
	return n > 0, err
}

func namesCredentials(layer []ScopeItem) bool {
	return slices.ContainsFunc(layer, func(s ScopeItem) bool { return slices.Contains(s.Rights, "credentials") })
}

// Touch notes that a token was used, at most once an hour. It is apart from
// Resolve, which also runs in transactions that only read.
func Touch(ctx context.Context, tx *sql.Tx, token format.RowID) error {
	at := now()
	return exec(ctx, tx, `UPDATE tokens SET last_used_at = $1
		WHERE token_id = $2 AND (last_used_at IS NULL OR last_used_at < $3)`,
		at, token[:], at-time.Hour.Microseconds())
}
