package access

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/format"
)

const (
	runLife     = 2 * time.Hour
	maxRunLife  = 7 * 24 * time.Hour
	serviceLife = 90 * 24 * time.Hour
	maxLife     = 366 * 24 * time.Hour
)

// TokenCreateInput is the input of token_create. At most one of For and As is
// set. A nil Scope is `null`, no narrowing; an empty list allows nothing.
type TokenCreateInput struct {
	For     string      `json:"for,omitempty"`
	As      string      `json:"as,omitempty"`
	Scope   []ScopeItem `json:"scope"`
	Label   string      `json:"label"`
	Seconds int64       `json:"seconds"`
}

// NewToken is a token that was just made. The text is shown this once.
type NewToken struct {
	Token   string       `json:"token"`
	ID      format.RowID `json:"id"`
	Account string       `json:"account"`
	Expires time.Time    `json:"expires"`
	// Of token_exchange, for the request log: the call came without a token.
	Principal format.RowID `json:"-"`
}

func insertToken(ctx context.Context, tx *sql.Tx, principal, parent format.RowID, scope []ScopeItem, label string, by format.RowID, expires time.Time) (NewToken, error) {
	b, err := json.Marshal(scope)
	if err != nil {
		return NewToken{}, err
	}
	text, hash := newToken()
	id := newID()
	err = exec(ctx, tx, `INSERT INTO tokens (token_hash, token_id, principal_id, parent_id, scope, label, created_by, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		hash, id[:], principal[:], orNull(parent), string(b), label, by[:], now(), expires.UnixMicro())
	return NewToken{Token: text, ID: id, Expires: time.UnixMicro(expires.UnixMicro()).UTC()}, err
}

func checkLabel(label string) error {
	if len(label) > 200 || !utf8.ValidString(label) || strings.ContainsFunc(label, unicode.IsControl) {
		return invalid("a label is at most 200 bytes of UTF-8 without control characters")
	}
	return nil
}

// TokenCreate is the operation token_create.
func TokenCreate(ctx context.Context, tx *sql.Tx, c *Caller, in TokenCreateInput) (NewToken, error) {
	var out NewToken
	if err := signedIn(c); err != nil {
		return out, err
	}
	// The caller's token is the parent and bounds the lifetime, so it must have a row.
	mine, err := readToken(ctx, tx, "token_id", c.TokenID[:])
	if err != nil {
		return out, err
	}
	if mine == nil {
		return out, denied("this credential cannot make tokens")
	}
	if in.For != "" && in.As != "" {
		return out, invalid("for and as exclude each other")
	}
	if err := checkLabel(in.Label); err != nil {
		return out, err
	}

	self, err := accountByID(ctx, tx, c.Principal)
	if err != nil {
		return out, err
	}
	target, parent := self, c.TokenID
	switch {
	case in.As != "":
		if c.Launcher != none {
			return out, denied("a run under a shared identity cannot use as")
		}
		if target, err = assumable(ctx, tx, c, in.As); err != nil {
			return out, err
		}
	case in.For != "" && in.For != self.name:
		if c.Launcher != none {
			return out, denied("a run under a shared identity makes tokens only for its own account")
		}
		var orphan bool
		if target, orphan, err = tokenTarget(ctx, tx, c, self, in.For); err != nil {
			return out, err
		}
		if orphan {
			parent = none
		}
	}
	if target.disabled {
		return out, invalid("%s is disabled", target.name)
	}
	run := in.As != "" || c.Launcher != none
	if in.Scope == nil && (run || target.kind == "agent") {
		return out, invalid("a token for an agent or a run must have a list as its scope")
	}
	scope, err := storedScope(ctx, tx, c, target, run, in.Scope)
	if err != nil {
		return out, err
	}
	// A token without a parent has no chain that asks its maker for credentials.
	if parent == none && !c.Credentials && (in.Scope == nil || namesCredentials(scope)) {
		return out, denied("without credentials, a token for another account needs a list that does not name them")
	}

	life, most := serviceLife, maxLife
	if run || target.kind == "agent" {
		life, most = runLife, maxRunLife
	}
	if in.Seconds < 0 || in.Seconds > int64(most/time.Second) {
		return out, invalid("seconds is at most %d here", int64(most/time.Second))
	}
	if in.Seconds > 0 {
		life = time.Duration(in.Seconds) * time.Second
	}
	// None outlives the token that made it, unless that one allows credentials,
	// and one made with as never does.
	expires, end := time.Now().Add(life), time.UnixMicro(mine.expires)
	if expires.After(end) && (!c.Credentials || in.As != "") {
		if in.Seconds > 0 && in.As == "" {
			return out, denied("a token that outlives this one needs credentials")
		}
		expires = end
	}
	if parent != none {
		chain, why, err := chainOf(ctx, tx, mine)
		if err != nil {
			return out, err
		}
		if why != "" || len(chain) >= maxChain {
			return out, invalid("a chain of tokens has at most %d", maxChain)
		}
	}
	if out, err = insertToken(ctx, tx, target.id, parent, scope, in.Label, c.Principal, expires); err != nil {
		return out, err
	}
	out.Account = target.name
	// For an agent run the token row is the record.
	if in.As == "" && target.kind != "agent" {
		return out, Record(ctx, tx, c, none, "token_create", in)
	}
	return out, nil
}

// assumable is the service of `as`, if the caller may start runs under it. An
// unknown service gets the same answer.
func assumable(ctx context.Context, tx *sql.Tx, c *Caller, name string) (*account, error) {
	refused := denied("no right assume on service:%s", name)
	s, err := accountByName(ctx, tx, name)
	if errors.Is(err, ErrNotFound) {
		return nil, refused
	}
	if err != nil {
		return nil, err
	}
	if s.kind != "service" {
		return nil, refused
	}
	if s.id == c.Principal {
		return nil, invalid("as names another account")
	}
	ok, err := assumes(ctx, tx, c.For, s.id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, refused
	}
	if !layersAllow(c.Layers, []string{"service:" + s.id.String()}, Ask{Right: "assume"}) {
		return nil, denied("the token does not allow assume on service:%s", name)
	}
	return s, nil
}

// tokenTarget is the account of `for` other than the caller. orphan: the new
// token has no parent, because it must survive the token of whoever made it.
func tokenTarget(ctx context.Context, tx *sql.Tx, c *Caller, self *account, name string) (a *account, orphan bool, err error) {
	a, err = accountByName(ctx, tx, name)
	ownAgent := strings.HasPrefix(name, self.name+".") && nameForm.MatchString(name)
	if errors.Is(err, ErrNotFound) && ownAgent && self.kind != "agent" {
		// The agent account is made on first use.
		if err := free(ctx, tx, name); err != nil {
			return nil, false, err
		}
		if a, err = insertAccount(ctx, tx, c.Principal, "agent", name, "", self.id); err != nil {
			return nil, false, err
		}
		return a, false, Record(ctx, tx, c, none, "principal_create", PrincipalCreateInput{Kind: "agent", Name: name})
	}
	if err != nil {
		return nil, false, err
	}
	switch {
	case self.kind == "agent" && a.id == self.owner:
		return nil, false, denied("an agent cannot make a token in the name of its owner")
	case a.kind == "agent":
		if a.owner != c.Principal {
			return nil, false, denied("only %s or its owner makes its tokens", name)
		}
		return a, false, nil
	case a.kind == "service" && a.owner != none:
		return a, true, require(ctx, tx, c, "repo_admin", ownerPlaces(a.owner), "the owner of "+name)
	case a.kind == "service" || a.kind == "person":
		return a, true, require(ctx, tx, c, "server_admin", serverPlaces(), "the server")
	}
	return nil, false, invalid("a %s has no tokens", a.kind)
}

var scopeRights = []string{"read", "write", "land", "push_others", "check_request", "check_report",
	"import", "repo_admin", "repo_create", "principal_admin", "assume", "server_admin", "credentials"}

// checkPattern holds for a ref and for a check name: exact, or a prefix that
// ends in *.
func checkPattern(p string) error {
	bad := p == "" || len(p) > 512 || !utf8.ValidString(p) || strings.Contains(strings.TrimSuffix(p, "*"), "*") ||
		strings.ContainsFunc(p, func(r rune) bool { return r <= ' ' || r == 0x7f })
	if bad {
		return invalid("%q is not a name or a prefix that ends in *", p)
	}
	return nil
}

// storedScope checks the list of a caller and puts ids in place of names, so
// that a token never moves to a new repository with an old name.
func storedScope(ctx context.Context, tx *sql.Tx, c *Caller, target *account, run bool, items []ScopeItem) ([]ScopeItem, error) {
	if items == nil {
		return nil, nil
	}
	if len(items) > 100 {
		return nil, invalid("a scope has at most 100 items")
	}
	out := make([]ScopeItem, len(items))
	for i, s := range items {
		if len(s.In) == 0 || len(s.Rights) == 0 || len(s.In)+len(s.Refs)+len(s.Paths)+len(s.Checks) > 1000 {
			return nil, invalid("a scope item has in and rights, and at most 1,000 entries")
		}
		for _, r := range s.Rights {
			if !slices.Contains(scopeRights, r) {
				return nil, invalid("there is no right %q", r)
			}
		}
		assume := slices.Contains(s.Rights, "assume")
		switch {
		case assume && len(s.Rights) > 1:
			return nil, invalid("an item with assume has no other right")
		case slices.Contains(s.Rights, "land") && len(s.Refs) == 0:
			return nil, invalid("land needs refs")
		case slices.Contains(s.Rights, "check_report") && len(s.Checks) == 0:
			return nil, invalid("check_report needs checks")
		}
		for _, p := range slices.Concat(s.Refs, s.Checks) {
			if err := checkPattern(p); err != nil {
				return nil, err
			}
		}
		for _, p := range s.Paths {
			if err := format.CheckPath([]byte(p), format.ModeFile); err != nil {
				return nil, err
			}
		}
		out[i] = s
		out[i].In = make([]string, len(s.In))
		for j, word := range s.In {
			// By the word alone: after a lookup the answer would tell that a
			// repository exists.
			if assume != strings.HasPrefix(word, "service:") {
				return nil, invalid("assume is in service:<name>, and only assume is")
			}
			place, err := placeOf(ctx, tx, word)
			if err != nil {
				return nil, err
			}
			// A repository that neither the caller nor the new token's account
			// can read is as missing as any other.
			if place.repo != nil {
				ok := false
				// The caller without its scope, but a run keeps its starter.
				self := *c
				self.Layers = nil
				other := &Caller{Principal: target.id, For: target.actsFor()}
				if run { // no grants on the server in a run
					other.Launcher = c.Principal
				}
				for _, who := range []*Caller{&self, other} {
					answer, err := May(ctx, tx, who, Ask{Right: "read"}, place.repo)
					if err != nil {
						return nil, err
					}
					ok = ok || answer == Yes
				}
				if !ok {
					return nil, notFound("repository")
				}
			}
			out[i].In[j] = place.word
		}
	}
	return out, nil
}

// TokenInfo is a token without its hash.
type TokenInfo struct {
	ID        format.RowID    `json:"id"`
	Account   string          `json:"account"`
	Parent    *format.RowID   `json:"parent,omitempty"`
	Scope     json.RawMessage `json:"scope"`
	Label     string          `json:"label"`
	CreatedBy string          `json:"created_by"`
	Created   time.Time       `json:"created"`
	Expires   time.Time       `json:"expires"`
	Revoked   *time.Time      `json:"revoked,omitempty"`
	LastUsed  *time.Time      `json:"last_used,omitempty"`
}

const tokenColumns = `SELECT t.token_id, a.name, t.parent_id, t.scope, t.label, b.name,
	t.created_at, t.expires_at, t.revoked_at, t.last_used_at
	FROM tokens t JOIN principals a ON a.principal_id = t.principal_id
	JOIN principals b ON b.principal_id = t.created_by `

func scanToken(r *sql.Rows) (t TokenInfo, err error) {
	var id, parent []byte
	var scope string
	var created, expires int64
	var revoked, used sql.NullInt64
	err = r.Scan(&id, &t.Account, &parent, &scope, &t.Label, &t.CreatedBy, &created, &expires, &revoked, &used)
	t.ID, t.Scope = rowID(id), json.RawMessage(scope)
	if parent != nil {
		p := rowID(parent)
		t.Parent = &p
	}
	t.Created, t.Expires = time.UnixMicro(created).UTC(), time.UnixMicro(expires).UTC()
	t.Revoked, t.LastUsed = timeOf(revoked), timeOf(used)
	return
}

// below is a token with all that were made from it, at any depth.
const below = `WITH RECURSIVE sub(id) AS (
	SELECT token_id FROM tokens WHERE %s
	UNION SELECT c.token_id FROM tokens c JOIN sub s ON c.parent_id = s.id) `

// Every token that is one's own, of one's agent, or of a run that one of them
// started descends from a token of the account or of its agents.
var (
	belowMine = strings.Replace(below, "%s", `principal_id = $1
		OR principal_id IN (SELECT principal_id FROM principals WHERE owner_id = $1 AND kind = 'agent')`, 1)
	belowToken = strings.Replace(below, "%s", `token_id = $1`, 1)
)

// seen is what the caller sees without being an administrator.
func seen(c *Caller) (with string, key []byte) {
	if c.Launcher != none {
		return belowToken, c.TokenID[:]
	}
	return belowMine, c.Principal[:]
}

// administers tells whether the caller sees and ends all tokens of an account.
func administers(ctx context.Context, tx *sql.Tx, c *Caller, a *account) (bool, error) {
	if c.Launcher != none {
		return false, nil
	}
	if a.id == c.Principal || a.kind == "agent" && a.owner == c.Principal {
		return true, nil
	}
	places, right := serverPlaces(), "server_admin"
	if a.kind == "service" && a.owner != none {
		places, right = ownerPlaces(a.owner), "repo_admin"
	}
	answer, err := has(ctx, tx, c, right, places)
	return answer == Yes, err
}

// TokenListInput is the input of token_list. Without a principal it lists one's
// own tokens, those of one's agents and the runs that they started.
type TokenListInput struct {
	Principal string `json:"principal,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
}

// TokenList is the operation token_list, newest first.
func TokenList(ctx context.Context, tx *sql.Tx, c *Caller, in TokenListInput) (rows []TokenInfo, next string, err error) {
	if err := signedIn(c); err != nil {
		return nil, "", err
	}
	with, key := seen(c)
	before, last := int64(1<<63-1), format.RowID{}
	if in.Cursor != "" {
		if err := readCursor(in.Cursor, &before, &last); err != nil {
			return nil, "", err
		}
	}
	where, args := `t.token_id IN (SELECT id FROM sub)`, []any{key, before, last[:]}
	if in.Principal != "" {
		a, err := accountByName(ctx, tx, in.Principal)
		if err != nil {
			return nil, "", err
		}
		all, err := administers(ctx, tx, c, a)
		if err != nil {
			return nil, "", err
		}
		switch {
		case all:
			where = `t.principal_id = $4`
		case a.kind == "service" || c.Launcher != none:
			where += ` AND t.principal_id = $4`
		default:
			return nil, "", denied("the tokens of %s are not yours", a.name)
		}
		args = append(args, a.id[:])
	}
	rows, err = query(ctx, tx, scanToken, with+tokenColumns+`WHERE `+where+`
		AND (t.created_at, t.token_id) < ($2, $3) ORDER BY t.created_at DESC, t.token_id DESC LIMIT 101`, args...)
	if err != nil {
		return nil, "", err
	}
	if len(rows) > pageSize {
		rows = rows[:pageSize]
		t := rows[pageSize-1]
		next = makeCursor(t.Created.UnixMicro(), t.ID)
	}
	return rows, next, nil
}

// TokenRevokeInput is the input of token_revoke. OnlyThis ends the token itself,
// as `tal logout` does: what was made from it goes on.
type TokenRevokeInput struct {
	TokenID  format.RowID `json:"token_id"`
	OnlyThis bool         `json:"only_this"`
}

// TokenRevoke is the operation token_revoke. It returns the number of tokens
// that stopped.
func TokenRevoke(ctx context.Context, tx *sql.Tx, c *Caller, in TokenRevokeInput) (int64, error) {
	if err := signedIn(c); err != nil {
		return 0, err
	}
	t, err := readToken(ctx, tx, "token_id", in.TokenID[:])
	if err != nil {
		return 0, err
	}
	if t == nil {
		return 0, notFound("token")
	}
	a, err := accountByID(ctx, tx, t.principal)
	if err != nil {
		return 0, err
	}
	ok, err := administers(ctx, tx, c, a)
	if err != nil {
		return 0, err
	}
	if !ok {
		with, key := seen(c)
		var n int
		if err := tx.QueryRowContext(ctx, with+`SELECT count(*) FROM sub WHERE id = $2`, key, in.TokenID[:]).Scan(&n); err != nil {
			return 0, err
		}
		if n == 0 {
			return 0, notFound("token")
		}
	}
	at := now()
	var stopped int64
	if in.OnlyThis {
		r, err := tx.ExecContext(ctx, `UPDATE tokens SET expires_at = $1 WHERE token_id = $2 AND expires_at > $1 AND revoked_at IS NULL`, at, in.TokenID[:])
		if err != nil {
			return 0, err
		}
		if stopped, err = r.RowsAffected(); err != nil {
			return 0, err
		}
	} else {
		err := tx.QueryRowContext(ctx, `WITH RECURSIVE live(id, expires_at) AS (
				SELECT token_id, expires_at FROM tokens WHERE token_id = $1 AND revoked_at IS NULL
				UNION ALL SELECT c.token_id, c.expires_at FROM tokens c JOIN live l ON c.parent_id = l.id WHERE c.revoked_at IS NULL)
			SELECT count(*) FROM live WHERE expires_at > $2`, in.TokenID[:], at).Scan(&stopped)
		if err != nil {
			return 0, err
		}
		if err := exec(ctx, tx, `UPDATE tokens SET revoked_at = $1 WHERE token_id = $2 AND revoked_at IS NULL`, at, in.TokenID[:]); err != nil {
			return 0, err
		}
	}
	return stopped, Record(ctx, tx, c, none, "token_revoke", in)
}

// left lists the live tokens of services that a person, or an agent of theirs,
// made and that have no parent. Disabling the person does not stop them.
// With org, only the services of that owner.
func left(ctx context.Context, tx *sql.Tx, person, org format.RowID) ([]TokenInfo, error) {
	args, of := []any{person[:], now()}, ""
	if org != none {
		args, of = append(args, org[:]), " AND a.owner_id = $3"
	}
	return query(ctx, tx, scanToken, tokenColumns+`WHERE a.kind = 'service' AND t.parent_id IS NULL
		AND t.revoked_at IS NULL AND t.expires_at > $2
		AND (t.created_by = $1 OR b.owner_id = $1 AND b.kind = 'agent')`+of+`
		ORDER BY t.created_at, t.token_id`, args...)
}

// WhoamiInput is the input of whoami. Repo is owner/name, or empty.
type WhoamiInput struct {
	Repo string `json:"repo,omitempty"`
}

// Right is one right on a repository that the caller has now.
type Right struct {
	Right   string `json:"right"`
	Pattern string `json:"pattern,omitempty"` // of refs for land, of check names for check_report
}

// Whoami is the answer of whoami.
type Whoami struct {
	Account  string    `json:"account"`
	Owner    string    `json:"owner,omitempty"`       // of an agent
	Launcher string    `json:"launched_by,omitempty"` // of a run under a shared identity
	Label    string    `json:"label"`
	Expires  time.Time `json:"expires"`
	Rights   []Right   `json:"rights,omitempty"`
}

// WhoAmI is the operation whoami.
func WhoAmI(ctx context.Context, tx *sql.Tx, c *Caller, in WhoamiInput) (Whoami, error) {
	var out Whoami
	if err := signedIn(c); err != nil {
		return out, err
	}
	a, err := accountByID(ctx, tx, c.Principal)
	if err != nil {
		return out, err
	}
	out.Account, out.Label = a.name, c.Label
	if a.kind == "agent" {
		owner, err := accountByID(ctx, tx, a.owner)
		if err != nil {
			return out, err
		}
		out.Owner = owner.name
	}
	if c.Launcher != none {
		starter, err := accountByID(ctx, tx, c.Launcher)
		if err != nil {
			return out, err
		}
		out.Launcher = starter.name
	}
	if t, err := readToken(ctx, tx, "token_id", c.TokenID[:]); err != nil {
		return out, err
	} else if t != nil {
		out.Expires = time.UnixMicro(t.expires).UTC()
	}
	if in.Repo == "" {
		return out, nil
	}
	repo, err := repoByName(ctx, tx, in.Repo)
	if err != nil {
		return out, err
	}
	if err := Require(ctx, tx, c, Ask{Right: "read"}, repo, in.Repo); err != nil {
		return out, err
	}
	for _, right := range []string{"read", "write", "push_others", "check_request", "import", "repo_admin"} {
		answer, err := May(ctx, tx, c, Ask{Right: right}, repo)
		if err != nil {
			return out, err
		}
		if answer == Yes {
			out.Rights = append(out.Rights, Right{Right: right})
		}
	}
	grants, err := grantsAt(ctx, tx, c, repoPlaces(repo))
	if err != nil {
		return out, err
	}
	for _, right := range []string{"land", "check_report"} {
		if right == "check_report" && c.Launcher != none {
			continue
		}
		var patterns []string
		for _, g := range grants {
			switch {
			case g.right == right:
				patterns = append(patterns, g.pattern)
			case implies(g.right, right):
				patterns = append(patterns, "*")
			}
		}
		for _, layer := range c.Layers {
			patterns = narrowed(patterns, layer, repoPlaces(repo), right)
		}
		slices.Sort(patterns)
		for _, p := range slices.Compact(patterns) {
			out.Rights = append(out.Rights, Right{right, p})
		}
	}
	return out, nil
}

// narrowed is what the patterns of the grants and those of one layer share.
func narrowed(patterns []string, layer []ScopeItem, places []string, right string) (out []string) {
	for _, s := range layer {
		if !slices.ContainsFunc(s.In, func(in string) bool { return slices.Contains(places, in) }) {
			continue
		}
		var scoped []string
		for _, have := range s.Rights {
			switch {
			case have == right && right == "land":
				scoped = append(scoped, s.Refs...)
			case have == right:
				scoped = append(scoped, s.Checks...)
			case implies(have, right):
				scoped = append(scoped, "*")
			}
		}
		for _, p := range patterns {
			for _, q := range scoped {
				switch {
				case Match(p, q):
					out = append(out, q)
				case Match(q, p):
					out = append(out, p)
				}
			}
		}
	}
	return out
}
