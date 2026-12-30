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
	"unicode"
	"unicode/utf8"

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
	sshKey                format.RowID // the key of a token for git-lfs, else none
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
	t.sshKey, t.revoked = rowID(sshKey), revoked.Valid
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
		// Only the server makes a token for a key, and without a parent.
		if t.sshKey != none && t.parent != none {
			return nil, "a token for an SSH key has a parent", nil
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
	var key *keyRow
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
	case cr.Fingerprint != nil:
		key, err = readKey(ctx, tx, "fingerprint", cr.Fingerprint)
	case cr.KeyID != none:
		key, err = readKey(ctx, tx, "key_id", cr.KeyID[:])
	default: // an access token of the identity provider has no row
		return oauthCaller(ctx, tx, cr.OAuth, via)
	}
	if err != nil {
		return nil, err
	}
	if t == nil && key == nil {
		return refused("unknown token or SSH key")
	}
	at := now()
	var chain []*tokenRow
	var why string
	c := &Caller{Via: via}
	if t != nil {
		if !cr.NoExpiry && t.expires <= at {
			return refused("expired")
		}
		if chain, why, err = chainOf(ctx, tx, t); err != nil {
			return nil, err
		}
		if why != "" {
			return refused(why)
		}
		c.Principal, c.TokenID, c.Label = t.principal, t.id, t.label
		// A token for git-lfs, or one made from it, goes on with its key.
		if root := chain[len(chain)-1]; root.sshKey != none {
			if key, err = readKey(ctx, tx, "key_id", root.sshKey[:]); err != nil {
				return nil, err
			}
			if key == nil || key.principal != root.principal {
				return refused("the SSH key of the token is missing")
			}
		}
	} else {
		if !cr.NoExpiry && key.expires <= at {
			return refused("the SSH key is expired")
		}
		c.Principal, c.KeyID, c.Label = key.principal, key.id, key.label
	}
	var scopes []string
	if key != nil {
		of, why, err := behind(ctx, tx, key)
		if err != nil {
			return nil, err
		}
		if why != "" {
			return refused(why)
		}
		chain = append(chain, of...)
		scopes = append(scopes, key.scope)
	}

	// An SSH key is only for git, so nothing that comes from one has credentials.
	c.Credentials = key == nil
	for _, u := range chain {
		scopes = append(scopes, u.scope)
		if u.scope == "null" {
			c.Credentials = c.Credentials && at-u.created <= freshLogin.Microseconds()
		}
	}
	for _, scope := range scopes {
		if scope == "null" {
			continue
		}
		var layer []ScopeItem
		if err := json.Unmarshal([]byte(scope), &layer); err != nil {
			return refused("the scope cannot be read")
		}
		c.Layers = append(c.Layers, layer)
		c.Credentials = c.Credentials && namesCredentials(layer)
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

// oauthCaller has one layer: the scopes of the access token, on everything that
// the person may do. So nothing that it can do is administration.
func oauthCaller(ctx context.Context, tx *sql.Tx, t *OAuthToken, via string) (*Caller, error) {
	a, why, err := active(ctx, tx, t.Principal)
	if err != nil {
		return nil, err
	}
	if why != "" || a.kind != "person" {
		return nil, &Refused{"the identity: " + why}
	}
	rights := slices.DeleteFunc(slices.Clone(t.Scopes), func(s string) bool { return !slices.Contains(oauthRights, s) })
	layer := []ScopeItem{} // allows nothing
	if len(rights) > 0 {
		layer = []ScopeItem{{In: []string{"server"}, Rights: rights, Refs: []string{"*"}}}
	}
	// A claim of the provider, so it follows the rule of a label.
	label := "oauth client " + strings.ToValidUTF8(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, t.Client), "")
	for len(label) > 200 {
		_, size := utf8.DecodeLastRuneInString(label)
		label = label[:len(label)-size]
	}
	return &Caller{Principal: a.id, For: a.id, Layers: [][]ScopeItem{layer}, Label: label, OAuth: t, Via: via}, nil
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
