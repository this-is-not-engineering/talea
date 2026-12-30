package access

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

const namePart = `[a-z0-9][a-z0-9-]{0,38}`

var (
	nameForm = regexp.MustCompile(`^` + namePart + `(\.` + namePart + `)?$`)
	reserved = []string{"admin", "api", "git", "hooks", "mcp", "root", "system", "tal", "v1", "v1beta"}
)

// plain tells a word that can be a part of owner/name. It keeps NUL and bad
// UTF-8 away from the database.
func plain(s string) bool {
	return s != "" && len(s) <= 100 && strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789._-") == ""
}

type account struct {
	id, owner           format.RowID
	kind, name, display string
	disabled            bool
}

// actsFor is whose grants count.
func (a *account) actsFor() format.RowID {
	if a.kind == "agent" {
		return a.owner
	}
	return a.id
}

func readAccount(ctx context.Context, tx *sql.Tx, where string, key any) (*account, error) {
	var id, owner []byte
	var disabled sql.NullInt64
	a := &account{}
	err := tx.QueryRowContext(ctx, `SELECT principal_id, owner_id, kind, name, display, disabled_at
		FROM principals WHERE `+where+` = $1 AND kind <> 'retired'`, key).
		Scan(&id, &owner, &a.kind, &a.name, &a.display, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("account")
	}
	if err != nil {
		return nil, err
	}
	a.id, a.owner, a.disabled = rowID(id), rowID(owner), disabled.Valid
	return a, nil
}

func accountByID(ctx context.Context, tx *sql.Tx, id format.RowID) (*account, error) {
	return readAccount(ctx, tx, "principal_id", id[:])
}

func accountByName(ctx context.Context, tx *sql.Tx, name string) (*account, error) {
	if !nameForm.MatchString(name) {
		return nil, notFound("account")
	}
	return readAccount(ctx, tx, "name", name)
}

// Account is an account as callers see it.
type Account struct {
	ID       format.RowID `json:"id"`
	Kind     string       `json:"kind"`
	Name     string       `json:"name"`
	Display  string       `json:"display"`
	Disabled bool         `json:"disabled"`
}

func (a *account) public() Account {
	return Account{a.id, a.kind, a.name, a.display, a.disabled}
}

func checkDisplay(display string) error {
	if display == "" {
		return nil
	}
	return format.CheckName(display)
}

func erasedName(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "erased:" + hex.EncodeToString(sum[:])
}

// free refuses a name that is reserved, taken, retired or was erased.
func free(ctx context.Context, tx *sql.Tx, name string) error {
	if slices.Contains(reserved, name) {
		return invalid("the name %q is reserved", name)
	}
	var n int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM principals WHERE name IN ($1, $2)`,
		name, erasedName(name)).Scan(&n)
	if err == nil && n > 0 {
		return fmt.Errorf("%w: the name %q is taken", ErrConflict, name)
	}
	return err
}

// PrincipalCreateInput is the input of principal_create.
type PrincipalCreateInput struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Display string `json:"display"`
}

// PrincipalCreate is the operation principal_create.
func PrincipalCreate(ctx context.Context, tx *sql.Tx, c *Caller, in PrincipalCreateInput) (Account, error) {
	if err := notInRun(c); err != nil {
		return Account{}, err
	}
	if !nameForm.MatchString(in.Name) {
		return Account{}, invalid("a name is one or two parts of [a-z0-9][a-z0-9-]*, at most 39 bytes each")
	}
	ownerName, _, dotted := strings.Cut(in.Name, ".")
	switch {
	case !slices.Contains([]string{"person", "agent", "service", "group"}, in.Kind):
		return Account{}, invalid("the kind is person, agent, service or group")
	case in.Kind == "person" && dotted:
		return Account{}, invalid("the name of a person has no dot")
	case in.Kind == "agent" && !dotted:
		return Account{}, invalid("the name of an agent is <owner>.<name>")
	}
	if err := checkDisplay(in.Display); err != nil {
		return Account{}, err
	}

	var owner format.RowID
	if dotted {
		o, err := accountByName(ctx, tx, ownerName)
		if err != nil {
			return Account{}, err
		}
		owner = o.id
		if in.Kind == "agent" {
			if o.id != c.Principal {
				return Account{}, denied("only %s makes its agents", o.name)
			}
			if o.kind != "person" && o.kind != "service" {
				return Account{}, invalid("the owner of an agent is a person or a service")
			}
		} else {
			if o.kind != "person" && o.kind != "group" {
				return Account{}, invalid("the owner of a team or a service is a person or a group")
			}
			if err := require(ctx, tx, c, "repo_admin", ownerPlaces(o.id), o.name); err != nil {
				return Account{}, err
			}
		}
		if o.disabled {
			return Account{}, invalid("%s is disabled", o.name)
		}
	} else if err := require(ctx, tx, c, "principal_admin", serverPlaces(), "the server"); err != nil {
		return Account{}, err
	}
	if err := free(ctx, tx, in.Name); err != nil {
		return Account{}, err
	}
	a, err := insertAccount(ctx, tx, c.Principal, in.Kind, in.Name, in.Display, owner)
	if err != nil {
		return Account{}, err
	}
	return a.public(), Record(ctx, tx, c, none, "principal_create", in)
}

// insertAccount writes the row and, for a new person, its rights on its own name.
func insertAccount(ctx context.Context, tx *sql.Tx, by format.RowID, kind, name, display string, owner format.RowID) (*account, error) {
	a := &account{id: newID(), owner: owner, kind: kind, name: name, display: display}
	err := exec(ctx, tx, `INSERT INTO principals (principal_id, kind, name, display, owner_id, created_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, a.id[:], kind, name, display, orNull(owner), orNull(by), now())
	if err != nil || kind != "person" {
		return a, err
	}
	if by == none {
		by = a.id
	}
	for _, right := range []string{"repo_admin", "repo_create"} {
		if err := insertGrant(ctx, tx, a.id, "owner:"+a.id.String(), right, "", by, nil); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// PrincipalSetInput is the input of principal_set.
type PrincipalSetInput struct {
	Name     string  `json:"name"`
	Display  *string `json:"display,omitempty"`
	NewName  *string `json:"new_name,omitempty"`
	Disabled *bool   `json:"disabled,omitempty"`
	Erase    bool    `json:"erase,omitempty"`
}

// PrincipalSetOutput is the account after the change. Left lists what the
// person made that goes on without them.
type PrincipalSetOutput struct {
	Account Account     `json:"account"`
	Left    []TokenInfo `json:"left,omitempty"`
	Trusts  []Trust     `json:"left_trusts,omitempty"`
}

// PrincipalSet is the operation principal_set. It takes d only to lock rows.
func PrincipalSet(ctx context.Context, d *db.DB, tx *sql.Tx, c *Caller, in PrincipalSetInput) (PrincipalSetOutput, error) {
	var out PrincipalSetOutput
	if err := notInRun(c); err != nil {
		return out, err
	}
	a, err := accountByName(ctx, tx, in.Name)
	if err != nil {
		return out, err
	}
	// A rename locks the repositories of the owner, in order, then the account.
	if d.Postgres() && (in.NewName != nil || in.Erase) {
		if err := exec(ctx, tx, `SELECT 1 FROM repos WHERE owner = $1 ORDER BY repo_id FOR UPDATE`, a.name); err != nil {
			return out, err
		}
		if err := exec(ctx, tx, `SELECT 1 FROM principals WHERE principal_id = $1 FOR UPDATE`, a.id[:]); err != nil {
			return out, err
		}
		if a, err = accountByID(ctx, tx, a.id); err != nil {
			return out, err
		}
		if a.name != in.Name { // another rename was first
			return out, notFound("account")
		}
	}
	if err := maySet(ctx, tx, c, a, in); err != nil {
		return out, err
	}

	if in.Display != nil {
		if err := checkDisplay(*in.Display); err != nil {
			return out, err
		}
		if err := exec(ctx, tx, `UPDATE principals SET display = $1 WHERE principal_id = $2`, *in.Display, a.id[:]); err != nil {
			return out, err
		}
		a.display = *in.Display
	}
	disable := in.Disabled != nil && *in.Disabled
	switch {
	case in.Erase:
		if a.kind != "person" || in.NewName != nil || in.Display != nil || in.Disabled != nil {
			return out, invalid("erase is for a person and stands alone")
		}
		if err := erase(ctx, tx, c, a); err != nil {
			return out, err
		}
		disable = true
	case in.NewName != nil:
		if err := rename(ctx, tx, c, a, *in.NewName); err != nil {
			return out, err
		}
	}
	switch {
	case disable:
		if err := exec(ctx, tx, `UPDATE principals SET disabled_at = COALESCE(disabled_at, $1) WHERE principal_id = $2`, now(), a.id[:]); err != nil {
			return out, err
		}
		a.disabled = true
		if out.Left, err = left(ctx, tx, a.id, none); err != nil {
			return out, err
		}
		if out.Trusts, err = leftTrusts(ctx, tx, a.id, none); err != nil {
			return out, err
		}
	case in.Disabled != nil:
		if err := exec(ctx, tx, `UPDATE principals SET disabled_at = NULL WHERE principal_id = $1`, a.id[:]); err != nil {
			return out, err
		}
		a.disabled = false
	}
	out.Account = a.public()
	return out, Record(ctx, tx, c, none, "principal_set", in)
}

func maySet(ctx context.Context, tx *sql.Tx, c *Caller, a *account, in PrincipalSetInput) error {
	onlyDisplay := in.NewName == nil && in.Disabled == nil && !in.Erase
	ok := onlyDisplay && a.id == c.Principal || a.kind == "agent" && a.owner == c.Principal
	if !ok && (a.kind == "group" || a.kind == "service") && a.owner != none {
		answer, err := has(ctx, tx, c, "repo_admin", ownerPlaces(a.owner))
		if err != nil {
			return err
		}
		ok = answer == Yes
	}
	if !ok {
		if err := require(ctx, tx, c, "principal_admin", serverPlaces(), a.name); err != nil {
			return err
		}
	}
	// A rename also renames the dotted names, so their grants count too.
	var n int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM grants g WHERE g.scope = 'server'
		AND (g.expires_at IS NULL OR g.expires_at > $2) AND g.principal_id IN (
			SELECT principal_id FROM principals WHERE principal_id = $1 OR owner_id = $1
			UNION SELECT m.group_id FROM group_members m JOIN principals p ON p.principal_id = m.principal_id
				WHERE p.principal_id = $1 OR p.owner_id = $1)`, a.id[:], now()).Scan(&n)
	if err != nil || n == 0 && !in.Erase {
		return err
	}
	return require(ctx, tx, c, "server_admin", serverPlaces(), a.name)
}

// rename changes the name, repos.owner and the dotted names below it, and
// blocks each old name.
func rename(ctx context.Context, tx *sql.Tx, c *Caller, a *account, name string) error {
	ownerName, _, _ := strings.Cut(a.name, ".")
	newOwner, _, dotted := strings.Cut(name, ".")
	if !nameForm.MatchString(name) || dotted != (a.owner != none) || dotted && newOwner != ownerName {
		return invalid("%q cannot be renamed to %q: the part before the dot never changes", a.name, name)
	}
	if err := free(ctx, tx, name); err != nil {
		return err
	}
	// The retired rows of an account and of all below it carry the id of the
	// top account, so that erase finds them.
	top := a.owner
	if top == none {
		top = a.id
	}
	move := func(id format.RowID, from, to string) error {
		if err := exec(ctx, tx, `UPDATE principals SET name = $1 WHERE principal_id = $2`, to, id[:]); err != nil {
			return err
		}
		retired := newID()
		return exec(ctx, tx, `INSERT INTO principals (principal_id, kind, name, display, owner_id, created_by, created_at)
			VALUES ($1, 'retired', $2, '', $3, $4, $5)`, retired[:], from, top[:], c.Principal[:], now())
	}
	if a.owner == none {
		type child struct {
			id   format.RowID
			name string
		}
		children, err := query(ctx, tx, func(r *sql.Rows) (ch child, err error) {
			var id []byte
			err = r.Scan(&id, &ch.name)
			ch.id = rowID(id)
			return
		}, `SELECT principal_id, name FROM principals WHERE owner_id = $1 AND kind <> 'retired' ORDER BY name`, a.id[:])
		if err != nil {
			return err
		}
		for _, ch := range children {
			_, last, _ := strings.Cut(ch.name, ".")
			if err := move(ch.id, ch.name, name+"."+last); err != nil {
				return err
			}
		}
		if err := exec(ctx, tx, `UPDATE repos SET owner = $1 WHERE owner = $2`, name, a.name); err != nil {
			return err
		}
	}
	if err := move(a.id, a.name, name); err != nil {
		return err
	}
	a.name = name
	return nil
}

func erase(ctx context.Context, tx *sql.Tx, c *Caller, a *account) error {
	var b [4]byte
	rand.Read(b[:])
	if err := rename(ctx, tx, c, a, "gone-"+hex.EncodeToString(b[:])); err != nil {
		return err
	}
	for _, stmt := range []string{
		`UPDATE principals SET display = '' WHERE principal_id = $1`,
		`DELETE FROM emails WHERE principal_id = $1`,
		`DELETE FROM identities WHERE principal_id = $1`,
	} {
		if err := exec(ctx, tx, stmt, a.id[:]); err != nil {
			return err
		}
	}
	a.display = ""
	names, err := query(ctx, tx, func(r *sql.Rows) (s string, err error) {
		err = r.Scan(&s)
		return
	}, `SELECT name FROM principals WHERE owner_id = $1 AND kind = 'retired'`, a.id[:])
	if err != nil {
		return err
	}
	for _, name := range names {
		if strings.HasPrefix(name, "erased:") {
			continue
		}
		if err := exec(ctx, tx, `UPDATE principals SET name = $1 WHERE name = $2`, erasedName(name), name); err != nil {
			return err
		}
	}
	return nil
}

// EmailSetInput is the input of email_set.
type EmailSetInput struct {
	Principal string `json:"principal"`
	Email     string `json:"email"`
	Primary   bool   `json:"primary"`
	Remove    bool   `json:"remove"`
}

// Email is one address of an account.
type Email struct {
	Email    string `json:"email"` // as given
	Primary  bool   `json:"primary"`
	ProvenBy string `json:"proven_by"`
}

// isAddress tells whether an email can have a row.
func isAddress(email string) bool {
	at := strings.LastIndexByte(email, '@')
	return format.CheckName(email) == nil && at >= 1 && at < len(email)-1 && !builtIn(strings.ToLower(email))
}

func builtIn(lower string) bool { return Host != "" && strings.HasSuffix(lower, "@users."+Host) }

// EmailSet is the operation email_set. It returns the addresses of the account.
func EmailSet(ctx context.Context, tx *sql.Tx, c *Caller, in EmailSetInput) ([]Email, error) {
	if err := notInRun(c); err != nil {
		return nil, err
	}
	lower := strings.ToLower(in.Email)
	// Every account has <name>@users.<host> without a row; nobody else may have it.
	if builtIn(lower) {
		return nil, invalid("the addresses at users.%s are built in", Host)
	}
	if !isAddress(in.Email) {
		return nil, invalid("not an email address")
	}
	a, err := accountByName(ctx, tx, in.Principal)
	if err != nil {
		return nil, err
	}
	// As in IdentitySet: no address stays behind an erasure that runs now.
	if err := lockAccount(ctx, tx, a.id); err != nil {
		return nil, err
	}
	if a, err = accountByName(ctx, tx, in.Principal); err != nil {
		return nil, err
	}
	if a.kind != "person" && a.kind != "service" {
		return nil, invalid("a %s has no addresses of its own", a.kind)
	}
	answer, err := has(ctx, tx, c, "principal_admin", serverPlaces())
	if err != nil {
		return nil, err
	}
	admin, self := answer == Yes, a.id == c.Principal && c.Credentials
	var holder []byte
	err = tx.QueryRowContext(ctx, `SELECT principal_id FROM emails WHERE email = $1`, lower).Scan(&holder)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	switch {
	case in.Remove:
		if !self {
			return nil, denied("only %s itself removes an address, with a token that allows credentials", a.name)
		}
		if rowID(holder) != a.id {
			return nil, notFound("address")
		}
		err = exec(ctx, tx, `DELETE FROM emails WHERE email = $1`, lower)
	case holder == nil:
		if !admin {
			return nil, denied("the account has no right principal_admin on the server")
		}
		err = exec(ctx, tx, `INSERT INTO emails (email, shown, principal_id, is_primary, proven_by, created_at)
			VALUES ($1, $2, $3, 0, 'admin', $4)`, lower, in.Email, a.id[:], now())
		// An administrator gives a first primary address, but takes none away:
		// that is the choice of the account.
		if err == nil && in.Primary {
			var n int
			err = tx.QueryRowContext(ctx, `SELECT count(*) FROM emails WHERE principal_id = $1 AND is_primary = 1`, a.id[:]).Scan(&n)
			if err == nil && n > 0 && !self {
				return nil, denied("only %s itself changes its primary address", a.name)
			}
			if err == nil {
				err = setPrimary(ctx, tx, a.id, lower)
			}
		}
	case !self && !(admin && !in.Primary):
		return nil, denied("only %s itself chooses its primary address, with a token that allows credentials", a.name)
	case rowID(holder) != a.id:
		return nil, fmt.Errorf("%w: the address belongs to another account", ErrConflict)
	case in.Primary:
		err = setPrimary(ctx, tx, a.id, lower)
	}
	if err != nil {
		return nil, err
	}
	if err := Record(ctx, tx, c, none, "email_set", in); err != nil {
		return nil, err
	}
	return query(ctx, tx, func(r *sql.Rows) (e Email, err error) {
		err = r.Scan(&e.Email, &e.Primary, &e.ProvenBy)
		return
	}, `SELECT shown, is_primary, proven_by FROM emails WHERE principal_id = $1 ORDER BY email`, a.id[:])
}

func setPrimary(ctx context.Context, tx *sql.Tx, id format.RowID, email string) error {
	return exec(ctx, tx, `UPDATE emails SET is_primary = CASE WHEN email = $1 THEN 1 ELSE 0 END WHERE principal_id = $2`, email, id[:])
}

// Ident is the name and address that the server writes in a committer or tagger
// line for an account.
func Ident(ctx context.Context, tx *sql.Tx, id format.RowID) (name, email string, err error) {
	a, err := accountByID(ctx, tx, id)
	if err != nil {
		return "", "", err
	}
	if name = a.display; name == "" {
		name = a.name
	}
	if a.kind != "agent" {
		err = tx.QueryRowContext(ctx, `SELECT shown FROM emails WHERE principal_id = $1 AND is_primary = 1`, id[:]).Scan(&email)
		if !errors.Is(err, sql.ErrNoRows) {
			return name, email, err
		}
	}
	if Host == "" {
		return "", "", errors.New("access: Host is not set")
	}
	return name, a.name + "@users." + Host, nil
}
