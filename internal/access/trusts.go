package access

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// Trusts: which CI jobs may act as a service without a stored secret
// (access.md, "CI jobs without a stored secret").

// The claims that name a project. A public CI service signs for all its users,
// so a trust must pin one of them.
var projectClaims = []string{"sub", "repository_id", "repository", "project_id", "project_path"}

// TrustSetInput is the input of trust_set. A trust is named by its service,
// issuer and claims.
type TrustSetInput struct {
	Service string            `json:"service"`
	Issuer  string            `json:"issuer"`
	Claims  map[string]string `json:"claims"`
	Scope   []ScopeItem       `json:"scope,omitzero"`
	Remove  bool              `json:"remove,omitempty"`
}

// Trust is one row of trusts, with names.
type Trust struct {
	ID        format.RowID    `json:"trust_id"`
	Service   string          `json:"service"`
	Issuer    string          `json:"issuer"`
	Claims    json.RawMessage `json:"claims"`
	Scope     json.RawMessage `json:"scope"`
	CreatedBy string          `json:"created_by"`
	Created   time.Time       `json:"created"`
}

const trustColumns = `SELECT t.trust_id, a.name, t.issuer, t.claims, t.scope, b.name, t.created_at
	FROM trusts t JOIN principals a ON a.principal_id = t.principal_id
	JOIN principals b ON b.principal_id = t.created_by `

func scanTrust(r *sql.Rows) (t Trust, err error) {
	var id []byte
	var claims, scope string
	var created int64
	err = r.Scan(&id, &t.Service, &t.Issuer, &claims, &scope, &t.CreatedBy, &created)
	t.ID, t.Claims, t.Scope = rowID(id), json.RawMessage(claims), json.RawMessage(scope)
	t.Created = time.UnixMicro(created).UTC()
	return
}

// trusted is the service whose trusts the caller may change and see: with
// repo_admin on its owner, or server_admin if it has none.
func trusted(ctx context.Context, tx *sql.Tx, c *Caller, name string) (*account, error) {
	if err := notInRun(c); err != nil {
		return nil, err
	}
	a, err := accountByName(ctx, tx, name)
	if err != nil {
		return nil, err
	}
	if a.kind != "service" {
		return nil, invalid("%s is not a service", a.name)
	}
	if a.owner == none {
		return a, require(ctx, tx, c, "server_admin", serverPlaces(), "the server")
	}
	return a, require(ctx, tx, c, "repo_admin", ownerPlaces(a.owner), "the owner of "+a.name)
}

// TrustSet is the operation trust_set.
func (s *Issuers) TrustSet(ctx context.Context, tx *sql.Tx, c *Caller, in TrustSetInput) (Trust, error) {
	var out Trust
	a, err := trusted(ctx, tx, c, in.Service)
	if err != nil {
		return out, err
	}
	// A new trust is access that lasts, like a token that outlives its maker.
	if !in.Remove && !c.Credentials {
		return out, denied("a new trust needs a token that allows credentials")
	}
	if !utf8.ValidString(in.Issuer) || strings.ContainsRune(in.Issuer, 0) {
		return out, invalid("the issuer is not one of the configured ones")
	}
	if len(in.Claims) == 0 || len(in.Claims) > 20 {
		return out, invalid("a trust lists 1 to 20 claims")
	}
	for name, value := range in.Claims {
		if name == "" || len(name) > 100 || value == "" || len(value) > 1000 || !utf8.ValidString(name+value) {
			return out, invalid("a claim has a name of 1 to 100 bytes and a text of 1 to 1,000")
		}
	}
	claims, err := json.Marshal(in.Claims) // in the order of the names, so equal claims are equal text
	if err != nil {
		return out, err
	}
	// Equal calls at once must make one row.
	if err := lockAccount(ctx, tx, a.id); err != nil {
		return out, err
	}
	// Removing works also for an issuer that is no longer configured.
	const same = `principal_id = $1 AND issuer = $2 AND claims = $3`
	var id []byte
	rows, err := query(ctx, tx, func(r *sql.Rows) ([]byte, error) { err := r.Scan(&id); return id, err },
		`SELECT trust_id FROM trusts WHERE `+same, a.id[:], in.Issuer, string(claims))
	if err != nil {
		return out, err
	}
	record := func() error { return Record(ctx, tx, c, none, "trust_set", in) }
	if in.Remove {
		if len(rows) == 0 {
			return out, notFound("trust")
		}
		old, err := query(ctx, tx, scanTrust, trustColumns+`WHERE t.trust_id = $1`, rows[0])
		if err != nil || len(old) != 1 {
			return out, err
		}
		if err := exec(ctx, tx, `DELETE FROM trusts WHERE `+same, a.id[:], in.Issuer, string(claims)); err != nil {
			return out, err
		}
		return old[0], record()
	}
	if s.find(in.Issuer) == nil {
		return out, invalid("the issuer is not one of the configured ones")
	}
	if !slices.ContainsFunc(projectClaims, func(n string) bool { return in.Claims[n] != "" }) {
		return out, invalid("a trust lists a claim that names the project: sub, repository_id, repository, project_id or project_path")
	}
	if in.Scope == nil {
		return out, invalid("a trust has a list as its scope")
	}
	scope, err := storedScope(ctx, tx, c, a, false, in.Scope)
	if err != nil {
		return out, err
	}
	// A job stores no secret, and must not make one that lasts.
	if namesCredentials(scope) {
		return out, invalid("a trust cannot give credentials")
	}
	b, err := json.Marshal(scope)
	if err != nil {
		return out, err
	}
	key := newID()
	if len(rows) == 0 {
		err = exec(ctx, tx, `INSERT INTO trusts (trust_id, principal_id, issuer, claims, scope, created_by, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, key[:], a.id[:], in.Issuer, string(claims), string(b), c.Principal[:], now())
	} else {
		key = rowID(rows[0])
		err = exec(ctx, tx, `UPDATE trusts SET scope = $1, created_by = $2, created_at = $3 WHERE trust_id = $4`,
			string(b), c.Principal[:], now(), key[:])
	}
	if err != nil {
		return out, err
	}
	set, err := query(ctx, tx, scanTrust, trustColumns+`WHERE t.trust_id = $1`, key[:])
	if err != nil || len(set) != 1 {
		return out, err
	}
	return set[0], record()
}

// TrustListInput is the input of trust_list.
type TrustListInput struct {
	Service string `json:"service"`
}

// TrustList is the operation trust_list, oldest first.
func TrustList(ctx context.Context, tx *sql.Tx, c *Caller, in TrustListInput) ([]Trust, error) {
	a, err := trusted(ctx, tx, c, in.Service)
	if err != nil {
		return nil, err
	}
	return query(ctx, tx, scanTrust, trustColumns+`WHERE t.principal_id = $1 ORDER BY t.created_at, t.trust_id`, a.id[:])
}

// leftTrusts lists the trusts of services that a person, or an agent of theirs,
// set. They go on without them. With org, only the services of that owner.
func leftTrusts(ctx context.Context, tx *sql.Tx, person, org format.RowID) ([]Trust, error) {
	args, of := []any{person[:]}, ""
	if org != none {
		args, of = append(args, org[:]), " AND a.owner_id = $2"
	}
	return query(ctx, tx, scanTrust, trustColumns+`WHERE a.kind = 'service'
		AND (t.created_by = $1 OR b.owner_id = $1 AND b.kind = 'agent')`+of+`
		ORDER BY t.created_at, t.trust_id`, args...)
}
