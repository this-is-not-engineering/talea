package access

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// place is where a grant stands.
type place struct {
	word    string // as in grants.scope
	repo    *Repo
	owner   *account // of owner/*
	service *account
}

// placeOf reads the words of a caller: *, owner/*, owner/name, service:name.
func placeOf(ctx context.Context, tx *sql.Tx, word string) (place, error) {
	if word == "*" || word == "server" {
		return place{word: "server"}, nil
	}
	if name, ok := strings.CutPrefix(word, "service:"); ok {
		s, err := accountByName(ctx, tx, name)
		if err != nil {
			return place{}, err
		}
		if s.kind != "service" {
			return place{}, notFound("service")
		}
		return place{word: "service:" + s.id.String(), service: s}, nil
	}
	if name, ok := strings.CutSuffix(word, "/*"); ok {
		o, err := accountByName(ctx, tx, name)
		if err != nil {
			return place{}, err
		}
		if o.owner != none || o.kind != "person" && o.kind != "group" {
			return place{}, notFound("owner")
		}
		return place{word: "owner:" + o.id.String(), owner: o}, nil
	}
	r, err := repoByName(ctx, tx, word)
	if err != nil {
		return place{}, err
	}
	return place{word: "repo:" + r.ID.String(), repo: r}, nil
}

// administer refuses a caller that may not give or list the rights of a place.
func administer(ctx context.Context, tx *sql.Tx, c *Caller, p place, name string) error {
	switch {
	case p.repo != nil:
		return Require(ctx, tx, c, Ask{Right: "repo_admin"}, p.repo, name)
	case p.owner != nil:
		return require(ctx, tx, c, "repo_admin", ownerPlaces(p.owner.id), name)
	case p.service != nil && p.service.owner != none:
		return require(ctx, tx, c, "repo_admin", ownerPlaces(p.service.owner), name)
	}
	return require(ctx, tx, c, "server_admin", serverPlaces(), name)
}

func insertGrant(ctx context.Context, tx *sql.Tx, principal format.RowID, scope, right, pattern string, by format.RowID, expires *time.Time) error {
	var until any
	if expires != nil {
		until = expires.UnixMicro()
	}
	return exec(ctx, tx, `INSERT INTO grants (principal_id, scope, right_name, pattern, created_by, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (principal_id, scope, right_name, pattern)
		DO UPDATE SET created_by = excluded.created_by, created_at = excluded.created_at, expires_at = excluded.expires_at`,
		principal[:], scope, right, pattern, by[:], now(), until)
}

// GrantSetInput is the input of grant_set. In is *, owner/*, owner/name or
// service:name.
type GrantSetInput struct {
	Principal string     `json:"principal"`
	In        string     `json:"in"`
	Right     string     `json:"right"`
	Pattern   string     `json:"pattern,omitempty"`
	Expires   *time.Time `json:"expires,omitempty"`
	Remove    bool       `json:"remove,omitempty"`
}

// Grant is one row of grants, with names.
type Grant struct {
	Principal string     `json:"principal"`
	Owner     string     `json:"owner,omitempty"` // whoever administers it is trusted with this right
	In        string     `json:"in"`
	Right     string     `json:"right"`
	Pattern   string     `json:"pattern,omitempty"`
	Expires   *time.Time `json:"expires,omitempty"`
}

// GrantSet is the operation grant_set. It takes d only to lock the repository,
// so that a branch move sees either the old rights or the new ones.
func GrantSet(ctx context.Context, d *db.DB, tx *sql.Tx, c *Caller, in GrantSetInput) (Grant, error) {
	var out Grant
	if err := notInRun(c); err != nil {
		return out, err
	}
	if !slices.Contains(scopeRights, in.Right) || in.Right == "credentials" {
		return out, invalid("there is no right %q", in.Right)
	}
	if in.Right == "land" || in.Right == "check_report" {
		if err := checkPattern(in.Pattern); err != nil {
			return out, err
		}
	} else if in.Pattern != "" {
		return out, invalid("%s has no pattern", in.Right)
	}
	if !in.Remove && in.Expires != nil && !in.Expires.After(time.Now()) {
		return out, invalid("expires is in the past")
	}

	p, err := placeOf(ctx, tx, in.In)
	if err != nil {
		return out, err
	}
	if p.repo != nil && d.Postgres() {
		if err := exec(ctx, tx, `SELECT 1 FROM repos WHERE repo_id = $1 FOR NO KEY UPDATE`, p.repo.ID[:]); err != nil {
			return out, err
		}
	}
	if err := administer(ctx, tx, c, p, in.In); err != nil {
		return out, err
	}
	switch {
	case (in.Right == "principal_admin" || in.Right == "server_admin") && p.word != "server":
		return out, invalid("%s is only on the server", in.Right)
	case (in.Right == "assume") != (p.service != nil):
		return out, invalid("assume is in service:<name>, and only assume is")
	}
	a, err := accountByName(ctx, tx, in.Principal)
	if err != nil {
		return out, err
	}
	switch {
	case a.kind == "agent":
		return out, invalid("an agent has no grants; it uses those of its owner")
	case p.word == "server" && a.owner != none:
		return out, invalid("a name with a dot gets no grant on the server")
	}
	out = Grant{Principal: a.name, In: in.In, Right: in.Right, Pattern: in.Pattern}
	if a.owner != none {
		o, err := accountByID(ctx, tx, a.owner)
		if err != nil {
			return out, err
		}
		out.Owner = o.name
	}
	if in.Remove {
		r, err := tx.ExecContext(ctx, `DELETE FROM grants WHERE principal_id = $1 AND scope = $2 AND right_name = $3 AND pattern = $4`,
			a.id[:], p.word, in.Right, in.Pattern)
		if err != nil {
			return out, err
		}
		if n, err := r.RowsAffected(); err != nil || n == 0 {
			return out, errors.Join(err, notFound("grant"))
		}
	} else {
		if err := insertGrant(ctx, tx, a.id, p.word, in.Right, in.Pattern, c.Principal, in.Expires); err != nil {
			return out, err
		}
		out.Expires = in.Expires
	}
	var repo format.RowID
	if p.repo != nil {
		repo = p.repo.ID
	}
	return out, Record(ctx, tx, c, repo, "grant_set", in)
}

// GrantListInput is the input of grant_list. Exactly one of In and Principal is set.
type GrantListInput struct {
	In        string `json:"in,omitempty"`
	Principal string `json:"principal,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
}

// GrantList is the operation grant_list.
func GrantList(ctx context.Context, tx *sql.Tx, c *Caller, in GrantListInput) (rows []Grant, next string, err error) {
	if err := notInRun(c); err != nil {
		return nil, "", err
	}
	if (in.In == "") == (in.Principal == "") {
		return nil, "", invalid("name in or principal")
	}
	var where string
	var key any
	if in.In != "" {
		p, err := placeOf(ctx, tx, in.In)
		if err != nil {
			return nil, "", err
		}
		if err := administer(ctx, tx, c, p, in.In); err != nil {
			return nil, "", err
		}
		where, key = "g.scope = $1", p.word
	} else {
		a, err := accountByName(ctx, tx, in.Principal)
		if err != nil {
			return nil, "", err
		}
		if a.id != c.Principal && a.id != c.For {
			if err := require(ctx, tx, c, "server_admin", serverPlaces(), "the server"); err != nil {
				return nil, "", err
			}
		}
		where, key = "g.principal_id = $1", a.id[:]
	}
	var last format.RowID
	var scope, right, pattern string
	args := []any{key}
	if in.Cursor != "" {
		if err := readCursor(in.Cursor, &last, &scope, &right, &pattern); err != nil {
			return nil, "", err
		}
		where += " AND (g.principal_id, g.scope, g.right_name, g.pattern) > ($2, $3, $4, $5)"
		args = append(args, last[:], scope, right, pattern)
	}
	type row struct {
		Grant
		id format.RowID
	}
	found, err := query(ctx, tx, func(r *sql.Rows) (g row, err error) {
		var id []byte
		var owner sql.NullString
		var expires sql.NullInt64
		err = r.Scan(&id, &g.Principal, &owner, &g.In, &g.Right, &g.Pattern, &expires)
		g.id, g.Owner, g.Expires = rowID(id), owner.String, timeOf(expires)
		return
	}, `SELECT g.principal_id, p.name, o.name, g.scope, g.right_name, g.pattern, g.expires_at FROM grants g
		JOIN principals p ON p.principal_id = g.principal_id
		LEFT JOIN principals o ON o.principal_id = p.owner_id
		WHERE `+where+` ORDER BY g.principal_id, g.scope, g.right_name, g.pattern LIMIT 101`, args...)
	if err != nil {
		return nil, "", err
	}
	if len(found) > pageSize {
		found = found[:pageSize]
		g := found[pageSize-1]
		next = makeCursor(g.id, g.In, g.Right, g.Pattern)
	}
	for _, g := range found {
		if g.In, err = named(ctx, tx, g.In); err != nil {
			return nil, "", err
		}
		rows = append(rows, g.Grant)
	}
	return rows, next, nil
}

// named turns a stored place into the words of a caller. What is gone keeps its id.
func named(ctx context.Context, tx *sql.Tx, word string) (string, error) {
	kind, hex, _ := strings.Cut(word, ":")
	var id format.RowID
	if word == "server" {
		return "*", nil
	}
	if err := id.UnmarshalText([]byte(hex)); err != nil {
		return word, nil
	}
	var a, b string
	stmt := `SELECT name, '' FROM principals WHERE principal_id = $1`
	if kind == "repo" {
		stmt = `SELECT owner, name FROM repos WHERE repo_id = $1`
	}
	err := tx.QueryRowContext(ctx, stmt, id[:]).Scan(&a, &b)
	if errors.Is(err, sql.ErrNoRows) {
		return word, nil
	}
	switch kind {
	case "repo":
		return a + "/" + b, err
	case "owner":
		return a + "/*", err
	}
	return "service:" + a, err
}

// AccessChangeListInput is the input of access_change_list.
type AccessChangeListInput struct {
	Repo   string     `json:"repo,omitempty"`
	After  *time.Time `json:"after,omitempty"`
	Cursor string     `json:"cursor,omitempty"`
}

// AccessChange is one change of access.
type AccessChange struct {
	ID        format.RowID  `json:"id"`
	At        time.Time     `json:"at"`
	Account   string        `json:"account"`
	TokenID   *format.RowID `json:"token_id,omitempty"`
	Operation string        `json:"operation"`
	Input     string        `json:"input"`
}

// AccessChangeList is the operation access_change_list, oldest first.
func AccessChangeList(ctx context.Context, tx *sql.Tx, c *Caller, in AccessChangeListInput) (rows []AccessChange, next string, err error) {
	if err := notInRun(c); err != nil {
		return nil, "", err
	}
	after, last := int64(0), format.RowID{}
	if in.After != nil {
		after = in.After.UnixMicro() + 1 // every id is above the zero one
	}
	if in.Cursor != "" {
		if err := readCursor(in.Cursor, &after, &last); err != nil {
			return nil, "", err
		}
	}
	where, args := "", []any{after, last[:]}
	if in.Repo != "" {
		r, err := repoByName(ctx, tx, in.Repo)
		if err != nil {
			return nil, "", err
		}
		if err := Require(ctx, tx, c, Ask{Right: "repo_admin"}, r, in.Repo); err != nil {
			return nil, "", err
		}
		where, args = " AND x.repo_id = $3", append(args, r.ID[:])
	} else if err := require(ctx, tx, c, "server_admin", serverPlaces(), "the server"); err != nil {
		return nil, "", err
	}
	rows, err = query(ctx, tx, func(r *sql.Rows) (x AccessChange, err error) {
		var id, token []byte
		var at int64
		err = r.Scan(&id, &at, &x.Account, &token, &x.Operation, &x.Input)
		x.ID, x.At = rowID(id), time.UnixMicro(at).UTC()
		if token != nil {
			t := rowID(token)
			x.TokenID = &t
		}
		return
	}, `SELECT x.change_id, x.created_at, p.name, x.token_id, x.operation, x.input FROM access_changes x
		JOIN principals p ON p.principal_id = x.principal_id
		WHERE (x.created_at, x.change_id) > ($1, $2)`+where+` ORDER BY x.created_at, x.change_id LIMIT 101`, args...)
	if err != nil {
		return nil, "", err
	}
	if len(rows) > pageSize {
		rows = rows[:pageSize]
		x := rows[pageSize-1]
		next = makeCursor(x.At.UnixMicro(), x.ID)
	}
	return rows, next, nil
}
