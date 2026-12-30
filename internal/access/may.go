package access

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// ScopeItem is one item of the scope of a token. A request passes when one item
// allows all of it.
type ScopeItem struct {
	In     []string `json:"in"` // same words as grants.scope
	Rights []string `json:"rights"`
	Refs   []string `json:"refs,omitempty"`   // for land; none means no ref
	Paths  []string `json:"paths,omitempty"`  // for write and land; none means every path
	Checks []string `json:"checks,omitempty"` // for check_report; none means no check
}

// Match tells whether a pattern, which is an exact name or a prefix that ends
// in *, matches a name.
func Match(pattern, name string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(name, prefix)
	}
	return pattern == name
}

func matchAny(patterns []string, name string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool { return Match(p, name) })
}

// implies tells whether the right have, in a grant or a scope, allows want.
func implies(have, want string) bool {
	switch {
	case have == want:
		return true
	case want == "read": // a right on a repository always includes read of it
		switch have {
		case "write", "land", "push_others", "check_request", "check_report", "import", "repo_admin", "server_admin":
			return true
		}
	case have == "server_admin":
		return want != "check_report" && want != "assume" && want != "credentials"
	case have == "repo_admin":
		switch want {
		case "write", "land", "push_others", "check_request", "import":
			return true
		}
	}
	return false
}

// covers tells whether one item allows the question in one of these places.
func (s ScopeItem) covers(places []string, a Ask) bool {
	if !slices.ContainsFunc(s.In, func(in string) bool { return slices.Contains(places, in) }) {
		return false
	}
	ok := slices.ContainsFunc(s.Rights, func(have string) bool {
		if !implies(have, a.Right) {
			return false
		}
		switch { // repo_admin covers all refs
		case a.Right == "land" && have == "land":
			return matchAny(s.Refs, a.Arg)
		case a.Right == "check_report" && have == "check_report":
			return matchAny(s.Checks, a.Arg)
		}
		return true
	})
	if !ok || a.Path == nil || len(s.Paths) == 0 || a.Right != "write" && a.Right != "land" {
		return ok
	}
	return slices.ContainsFunc(s.Paths, func(p string) bool { return under(*a.Path, []byte(p)) })
}

// under tells whether path is dir or below it. The empty dir is the whole tree.
func under(path, dir []byte) bool {
	rest, ok := bytes.CutPrefix(path, dir)
	return len(dir) == 0 || ok && (len(rest) == 0 || rest[0] == '/')
}

func layersAllow(layers [][]ScopeItem, places []string, a Ask) bool {
	for _, layer := range layers {
		if !slices.ContainsFunc(layer, func(s ScopeItem) bool { return s.covers(places, a) }) {
			return false
		}
	}
	return true
}

// The places where a grant can stand, broadest first.
func serverPlaces() []string                  { return []string{"server"} }
func ownerPlaces(owner format.RowID) []string { return []string{"server", "owner:" + owner.String()} }
func repoPlaces(r *Repo) []string             { return append(ownerPlaces(r.Owner), "repo:"+r.ID.String()) }

type grant struct{ right, pattern string }

const groupsOf = `(SELECT m.group_id FROM group_members m JOIN principals g ON g.principal_id = m.group_id
	WHERE m.principal_id = $1 AND g.disabled_at IS NULL)`

// grantsAt reads the grants of caller.For and of its groups at these places. A
// run under a shared identity gets none from the server.
func grantsAt(ctx context.Context, tx *sql.Tx, c *Caller, places []string) ([]grant, error) {
	if c.Launcher != none {
		places = slices.DeleteFunc(slices.Clone(places), func(p string) bool { return p == "server" })
	}
	if len(places) == 0 {
		return nil, nil
	}
	at := func(i int) string { return places[min(i, len(places)-1)] }
	return query(ctx, tx, func(r *sql.Rows) (g grant, err error) {
		err = r.Scan(&g.right, &g.pattern)
		return
	}, `SELECT right_name, pattern FROM grants
		WHERE (principal_id = $1 OR principal_id IN `+groupsOf+`)
		AND (expires_at IS NULL OR expires_at > $2) AND scope IN ($3, $4, $5)`,
		c.For[:], now(), at(0), at(1), at(2))
}

func granted(grants []grant, a Ask) bool {
	return slices.ContainsFunc(grants, func(g grant) bool {
		if g.right == a.Right && (a.Right == "land" || a.Right == "check_report") {
			return Match(g.pattern, a.Arg)
		}
		return implies(g.right, a.Right)
	})
}

// May answers one question. An error means that the database failed; the answer
// is then NoGrant.
func May(ctx context.Context, tx *sql.Tx, c *Caller, a Ask, r *Repo) (Answer, error) {
	return may(ctx, tx, c, a, r, 0)
}

func may(ctx context.Context, tx *sql.Tx, c *Caller, a Ask, r *Repo, level int) (Answer, error) {
	if c == nil || r == nil {
		return NoGrant, nil
	}
	if c.Launcher != none {
		switch a.Right {
		case "read", "write", "land", "check_request":
		default:
			return NoScope, nil
		}
	}
	places := repoPlaces(r)
	if !layersAllow(c.Layers, places, a) {
		return NoScope, nil
	}
	if a.Right == "read" && r.Visibility == "public" && (!c.Anonymous || AnonymousRead) {
		return Yes, nil
	}
	if c.Anonymous {
		return NoGrant, nil
	}
	if r.ForkedFrom != nil {
		source, err := repoByID(ctx, tx, *r.ForkedFrom)
		switch {
		case errors.Is(err, ErrNotFound): // a source that is gone counts as unreadable
			places = serverPlaces()
		case err != nil:
			return NoGrant, err
		case source.Visibility != "public":
			if level == 10 {
				return NoGrant, nil
			}
			account := *c
			account.Layers = nil
			answer, err := may(ctx, tx, &account, Ask{Right: "read"}, source, level+1)
			if err != nil || answer != Yes {
				return answer, err
			}
		}
	}
	grants, err := grantsAt(ctx, tx, c, places)
	if err != nil || !granted(grants, a) {
		return NoGrant, err
	}
	return Yes, nil
}

// has is May for a question that is not about one repository.
func has(ctx context.Context, tx *sql.Tx, c *Caller, right string, places []string) (Answer, error) {
	if c == nil || c.Anonymous {
		return NoGrant, nil
	}
	if !layersAllow(c.Layers, places, Ask{Right: right}) {
		return NoScope, nil
	}
	grants, err := grantsAt(ctx, tx, c, places)
	if err != nil || !granted(grants, Ask{Right: right}) {
		return NoGrant, err
	}
	return Yes, nil
}

func refusal(answer Answer, right, where string) error {
	switch answer {
	case Yes:
		return nil
	case NoScope:
		return denied("the token does not allow %s on %s", right, where)
	}
	return denied("the account has no right %s on %s", right, where)
}

func require(ctx context.Context, tx *sql.Tx, c *Caller, right string, places []string, where string) error {
	answer, err := has(ctx, tx, c, right, places)
	if err != nil {
		return err
	}
	return refusal(answer, right, where)
}

// Require is the answer to the caller: not_found if it may not read the
// repository, with the same text as for a missing one, else denied if it lacks
// the right. name is the owner/name of the repository, for the text.
func Require(ctx context.Context, tx *sql.Tx, c *Caller, a Ask, r *Repo, name string) error {
	answer, err := May(ctx, tx, c, Ask{Right: "read"}, r)
	if err != nil {
		return err
	}
	if answer != Yes {
		return notFound("repository")
	}
	if answer, err = May(ctx, tx, c, a, r); err != nil {
		return err
	}
	if a.Arg != "" {
		name += " " + a.Arg
	}
	return refusal(answer, a.Right, name)
}

const repoColumns = `SELECT r.repo_id, p.principal_id, r.visibility, r.forked_from FROM repos r
	JOIN principals p ON p.name = r.owner AND p.kind IN ('person', 'group') `

func oneRepo(ctx context.Context, tx *sql.Tx, where string, args ...any) (*Repo, error) {
	var id, owner, forked []byte
	r := &Repo{}
	err := tx.QueryRowContext(ctx, repoColumns+where, args...).Scan(&id, &owner, &r.Visibility, &forked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("repository")
	}
	if err != nil {
		return nil, err
	}
	r.ID, r.Owner = rowID(id), rowID(owner)
	if forked != nil {
		source := rowID(forked)
		r.ForkedFrom = &source
	}
	return r, nil
}

// repoByID also finds a repository that is deleted and not yet purged: its
// grants still decide for its forks.
func repoByID(ctx context.Context, tx *sql.Tx, id format.RowID) (*Repo, error) {
	return oneRepo(ctx, tx, `WHERE r.repo_id = $1`, id[:])
}

// repoByName takes owner/name.
func repoByName(ctx context.Context, tx *sql.Tx, name string) (*Repo, error) {
	owner, repo, ok := strings.Cut(strings.ToLower(name), "/")
	if !ok || !plain(owner) || !plain(repo) {
		return nil, notFound("repository")
	}
	return oneRepo(ctx, tx, `WHERE r.owner = $1 AND r.name = $2 AND r.mode NOT IN ('deleted', 'purging')`, owner, repo)
}

// RequireServerAdmin is for what belongs to no repository, such as a removal of
// a whole pool.
func RequireServerAdmin(ctx context.Context, tx *sql.Tx, c *Caller) error {
	return require(ctx, tx, c, "server_admin", serverPlaces(), "the server")
}
