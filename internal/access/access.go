// Package access holds accounts, tokens, rights, limits and the checks of ref
// and path rules. docs/design/access.md is the specification. Every function
// works in the transaction of the caller, who commits it.
package access

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// The text of each error begins with the code of the API. An input that is
// refused has format.ErrInvalid.
var (
	ErrDenied      = errors.New("denied")
	ErrNotFound    = errors.New("not_found")
	ErrConflict    = errors.New("conflict")
	ErrRateLimited = errors.New("rate_limited")
	// ErrToken has the code "denied" and HTTP status 401.
	ErrToken = errors.New("token is not valid")
)

// Refused is why Resolve refused. The reason is for the log; the text that the
// client gets is that of ErrToken and says nothing.
type Refused struct{ Reason string }

func (r *Refused) Error() string        { return ErrToken.Error() }
func (r *Refused) Is(target error) bool { return target == ErrToken }

// Both are set once, before the first call.
var (
	// AnonymousRead is anonymous_read of the configuration.
	AnonymousRead bool
	// Host is the host of public_url in lower case and without the port.
	Host string
)

// Caller is who makes a request. A nil Caller is refused everywhere.
type Caller struct {
	Principal   format.RowID // who: recorded in every row
	For         format.RowID // whose grants count: the owner of an agent, else the same
	Launcher    format.RowID // who started a run under a shared identity, else none
	Anonymous   bool
	Layers      [][]ScopeItem // one for each token and key in the chain that has a scope
	Credentials bool          // every token of the chain allows `credentials` now
	TokenID     format.RowID  // the token that was sent
	KeyID       format.RowID  // or the SSH key that was used
	Label       string
	OAuth       *OAuthToken // the access token that was sent, to read it again after a wait
	Via         string      // the door: "mcp", "http", "git_https" or "git_ssh"; empty in a job
}

// Ask is one question to May.
type Ask struct {
	Right, Arg string // Arg: ref or check name
	Path       *[]byte
}

// Repo is what May must know about a repository, read in the same transaction.
type Repo struct {
	ID, Owner  format.RowID  // Owner: the account whose name is in repos.owner
	Visibility string        // "private" or "public"
	ForkedFrom *format.RowID // nil: not a fork. May reads the source itself
}

// Answer of May. The zero value refuses.
type Answer int

const (
	NoGrant Answer = iota
	NoScope
	Yes
)

// Credential is what a request brought. Exactly one of the first six fields is set.
type Credential struct {
	Token       string       // the text `tal_…`
	Fingerprint []byte       // the SSH key that signed the connection
	TokenID     format.RowID // on the home and in the job of an import: a token by its row
	KeyID       format.RowID // the same for an SSH key
	OAuth       *OAuthToken  // an access token of the identity provider, already verified
	Anonymous   bool
	NoExpiry    bool // in the job of an import and for a command that runs: do not test expires_at
}

// OAuthToken is an access token of the identity provider.
type OAuthToken struct {
	Principal format.RowID
	Scopes    []string
	Client    string
}

var none format.RowID

const pageSize = 100

func invalid(msg string, args ...any) error {
	return fmt.Errorf("%w: "+msg, append([]any{format.ErrInvalid}, args...)...)
}

func denied(msg string, args ...any) error {
	return fmt.Errorf("%w: "+msg, append([]any{ErrDenied}, args...)...)
}

func notFound(what string) error { return fmt.Errorf("%w: no such %s", ErrNotFound, what) }

func now() int64 { return time.Now().UnixMicro() }

func newID() (id format.RowID) {
	rand.Read(id[:])
	return
}

func rowID(b []byte) (id format.RowID) {
	copy(id[:], b)
	return
}

// orNull stores "none" as NULL.
func orNull(id format.RowID) []byte {
	if id == none {
		return nil
	}
	return id[:]
}

func timeOf(t sql.NullInt64) *time.Time {
	if !t.Valid {
		return nil
	}
	v := time.UnixMicro(t.Int64).UTC()
	return &v
}

// query reads all rows before it returns, because a transaction has one
// connection and the next statement needs it.
func query[T any](ctx context.Context, tx *sql.Tx, scan func(*sql.Rows) (T, error), stmt string, args ...any) ([]T, error) {
	rows, err := tx.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func exec(ctx context.Context, tx *sql.Tx, stmt string, args ...any) error {
	_, err := tx.ExecContext(ctx, stmt, args...)
	return err
}

// lockAccount makes others that lock the account wait until tx ends, so that
// what tx reads next about it still holds when it writes. An update of nothing
// locks the row on PostgreSQL; SQLite has one writer.
func lockAccount(ctx context.Context, tx *sql.Tx, id format.RowID) error {
	return exec(ctx, tx, `UPDATE principals SET created_at = created_at WHERE principal_id = $1`, id[:])
}

// signedIn refuses a nil and an anonymous caller.
func signedIn(c *Caller) error {
	if c == nil || c.Anonymous || c.Principal == none {
		return denied("sign in first")
	}
	return nil
}

// notInRun refuses also a run under a shared identity, which can call only
// whoami, rule_list, token_create, token_list and token_revoke.
func notInRun(c *Caller) error {
	if err := signedIn(c); err != nil {
		return err
	}
	if c.Launcher != none {
		return denied("a run under a shared identity cannot do this")
	}
	return nil
}

// Record writes a change of access, in the transaction of the change. input is
// the input of the operation without its secrets. repo is none if the change is
// not about one repository.
func Record(ctx context.Context, tx *sql.Tx, c *Caller, repo format.RowID, operation string, input any) error {
	b, err := json.Marshal(input)
	if err != nil {
		return err
	}
	id := newID()
	return exec(ctx, tx, `INSERT INTO access_changes (change_id, created_at, principal_id, token_id, repo_id, operation, input)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		id[:], now(), c.Principal[:], orNull(c.TokenID), orNull(repo), operation, string(b))
}

func makeCursor(v ...any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

func readCursor(s string, into ...any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		var parts []json.RawMessage
		if err = json.Unmarshal(b, &parts); err == nil && len(parts) == len(into) {
			for i := range parts {
				if err = json.Unmarshal(parts[i], into[i]); err != nil {
					break
				}
			}
		} else {
			err = errors.New("shape")
		}
	}
	if err != nil {
		return invalid("the cursor cannot be read")
	}
	return nil
}
