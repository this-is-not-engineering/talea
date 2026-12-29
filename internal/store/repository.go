package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The operations repo_create, repo_get and repo_list (events.md). Step 1 writes
// no events.

var (
	ownerForm = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}$`)
	nameForm  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)
)

// Repository is a repository as callers see it.
type Repository struct {
	ID            format.RowID `json:"repo_id"`
	Repo          string       `json:"repo"`
	Visibility    string       `json:"visibility"`
	DefaultBranch string       `json:"default_branch"`
	Mode          string       `json:"mode"`
	CreatedAt     int64        `json:"created_at"`
	EventNo       int64        `json:"event_no"` // the shown one
	// Only repo_get fills the two below.
	ForkedFrom  string `json:"forked_from,omitempty"`  // if the caller can read the source
	StoredBytes *int64 `json:"stored_bytes,omitempty"` // of the pool, for who administers
	// Of repo_get too.
	Follow *FollowState `json:"follow,omitempty"`
}

func (r repoRow) public() Repository {
	return Repository{ID: r.Access.ID, Repo: r.Name, Visibility: r.Access.Visibility, DefaultBranch: r.DefaultBranch,
		Mode: r.Mode, CreatedAt: r.createdAt, EventNo: r.eventShown}
}

// RepoCreateInput is the input of repo_create.
type RepoCreateInput struct {
	Repo          string `json:"repo"`
	Visibility    string `json:"visibility,omitempty"`     // default private
	DefaultBranch string `json:"default_branch,omitempty"` // default refs/heads/main
}

// RepoCreate is the operation repo_create. server is the home of the new
// repository, the server that runs the call; zero: nobody.
func (s *Store) RepoCreate(ctx context.Context, c *access.Caller, server format.RowID, in RepoCreateInput) (Repository, error) {
	var out Repository
	if c == nil || c.Anonymous {
		return out, fmt.Errorf("%w: sign in first", access.ErrDenied)
	}
	if in.Visibility == "" {
		in.Visibility = "private"
	}
	if in.DefaultBranch == "" {
		in.DefaultBranch = "refs/heads/main"
	}
	owner, name, _ := strings.Cut(strings.ToLower(in.Repo), "/")
	switch {
	case !ownerForm.MatchString(owner) || !nameForm.MatchString(name) || strings.Contains(name, "..") ||
		strings.HasSuffix(name, ".git") || strings.HasSuffix(name, ".lock"):
		return out, fmt.Errorf("%w: repo is owner/name, the name 1 to 100 of a-z 0-9 . _ -, not ending in .git or .lock", format.ErrInvalid)
	case in.Visibility != "private" && in.Visibility != "public":
		return out, fmt.Errorf("%w: visibility is private or public", format.ErrInvalid)
	case !strings.HasPrefix(in.DefaultBranch, "refs/heads/"):
		return out, fmt.Errorf("%w: default_branch is a branch, refs/heads/…", format.ErrInvalid)
	}
	if err := format.CheckRefName(in.DefaultBranch); err != nil {
		return out, err
	}
	err := s.db.Retry(ctx, func() error {
		return s.db.Tx(ctx, func(tx *sql.Tx) (err error) {
			out, err = s.repoCreate(ctx, tx, c, server, owner, name, in)
			return err
		})
	})
	if err != nil {
		return Repository{}, err
	}
	return out, nil
}

func (s *Store) repoCreate(ctx context.Context, tx *sql.Tx, c *access.Caller, server format.RowID,
	owner, name string, in RepoCreateInput) (Repository, error) {
	var none Repository
	// A rename of the owner must not pass between (access.md).
	lock := `SELECT principal_id FROM principals WHERE name=$1 AND kind IN ('person','group') AND owner_id IS NULL`
	if s.db.Postgres() {
		lock += ` FOR KEY SHARE`
	}
	var b []byte
	var ownerID format.RowID // zero if there is none: then only a grant on the server is left
	switch err := tx.QueryRowContext(ctx, lock, owner).Scan(&b); {
	case err == nil:
		ownerID = format.RowID(b)
	case !errors.Is(err, sql.ErrNoRows):
		return none, err
	}
	answer, err := access.May(ctx, tx, c, access.Ask{Right: "repo_create"}, &access.Repo{Owner: ownerID})
	switch {
	case err != nil:
		return none, err
	case answer == access.NoScope:
		return none, fmt.Errorf("%w: the token does not allow repo_create on %s", access.ErrDenied, owner)
	case answer != access.Yes:
		return none, fmt.Errorf("%w: the account has no right repo_create on %s", access.ErrDenied, owner)
	case ownerID == (format.RowID{}):
		return none, fmt.Errorf("%w: there is no owner %s", format.ErrInvalid, owner)
	}
	var taken, owned int64
	if err := tx.QueryRowContext(ctx, `SELECT count(CASE WHEN name=$2 THEN 1 END), count(CASE WHEN mode<>'purging' THEN 1 END)
		FROM repos WHERE owner=$1`, owner, name).Scan(&taken, &owned); err != nil {
		return none, err
	}
	if taken > 0 {
		return none, fmt.Errorf("%w: the repository %s/%s exists", access.ErrConflict, owner, name)
	}
	limit, err := access.Limit(ctx, tx, ownerID, "owned_repos")
	if err != nil {
		return none, err
	}
	if limit != access.NoLimit && owned >= limit {
		return none, &LimitError{Limit: "owned_repos", Max: limit}
	}
	pool, err := InsertPool(ctx, tx)
	if err != nil {
		return none, err
	}
	repo, err := InsertRepo(ctx, tx, RepoRow{Pool: pool, Owner: owner, Name: name, Visibility: in.Visibility,
		DefaultBranch: in.DefaultBranch, Server: server})
	if err != nil {
		return none, err
	}
	// A new repository protects its default branch (access.md).
	if _, err := tx.ExecContext(ctx, `INSERT INTO ref_rules (repo_id, pattern, check_name, on_result, created_by, created_at)
		VALUES ($1,$2,'',0,$3,$4)`, repo[:], in.DefaultBranch, c.Principal[:], now()); err != nil {
		return none, err
	}
	if _, err := s.AppendEvent(ctx, tx, repo, "repo", nil, &c.Principal, map[string]any{"change": "created",
		"visibility": in.Visibility, "default_branch": in.DefaultBranch, "forked": false}); err != nil {
		return none, err
	}
	r, err := findRepo(ctx, tx, repo.String())
	return r.public(), err
}

// RepoGetInput is the input of repo_get.
type RepoGetInput struct {
	Repo string `json:"repo"`
}

// RepoGet is the operation repo_get. It also shows a deleted repository.
func (s *Store) RepoGet(ctx context.Context, c *access.Caller, in RepoGetInput) (Repository, error) {
	var out Repository
	err := s.view(ctx, func(tx *sql.Tx) error {
		r, err := findRepo(ctx, tx, in.Repo)
		if err != nil {
			return err
		}
		if r.Mode == "purging" {
			return noRepo()
		}
		if err := access.Require(ctx, tx, c, access.Ask{Right: "read"}, &r.Access, r.Name); err != nil {
			return err
		}
		out = r.public()
		switch f, err := readFollow(ctx, tx, r.Access.ID); {
		case err == nil:
			out.Follow = &FollowState{f.Direction, f.State, f.LastOKAt}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if r.Access.ForkedFrom != nil {
			source, err := findRepo(ctx, tx, r.Access.ForkedFrom.String())
			switch {
			case errors.Is(err, access.ErrNotFound): // the source is gone
			case err != nil:
				return err
			case source.Mode != "deleted" && source.Mode != "purging":
				answer, err := access.May(ctx, tx, c, access.Ask{Right: "read"}, &source.Access)
				if err != nil {
					return err
				}
				if answer == access.Yes {
					out.ForkedFrom = source.Name
				}
			}
		}
		answer, err := access.May(ctx, tx, c, access.Ask{Right: "repo_admin"}, &r.Access)
		if err != nil || answer != access.Yes {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT CAST(COALESCE(sum(stored_size),0) AS BIGINT) FROM contents WHERE pool_id=$1`,
			r.Pool[:]).Scan(&out.StoredBytes)
	})
	if err != nil {
		return Repository{}, err
	}
	return out, nil
}

// RepoListInput is the input of repo_list.
type RepoListInput struct {
	Owner   string `json:"owner,omitempty"`
	Deleted bool   `json:"deleted,omitempty"` // the deleted ones that the caller administers
	Limit   int    `json:"limit,omitempty"`   // default 100, at most 1,000
	Cursor  string `json:"cursor,omitempty"`
}

// RepoList is the operation repo_list: what the caller may read, in the order of
// owner and name. next is "" on the last page.
func (s *Store) RepoList(ctx context.Context, c *access.Caller, in RepoListInput) (rows []Repository, next string, err error) {
	switch {
	case c == nil:
		return nil, "", fmt.Errorf("%w: sign in first", access.ErrDenied)
	case in.Limit < 0 || in.Limit > 1000:
		return nil, "", fmt.Errorf("%w: limit is 1 to 1000", format.ErrInvalid)
	case in.Limit == 0:
		in.Limit = 100
	}
	position, err := base64.RawURLEncoding.DecodeString(in.Cursor)
	if err != nil || !isText(string(position)) || !isText(in.Owner) {
		return nil, "", fmt.Errorf("%w: the cursor or the owner cannot be read", format.ErrInvalid)
	}
	after, afterName, _ := strings.Cut(string(position), "/")
	owner := strings.ToLower(in.Owner)
	right, modes := "read", `r.mode NOT IN ('deleted','purging')`
	if in.Deleted {
		right, modes = "repo_admin", `r.mode='deleted'`
	}
	// shortcut: May is asked for every repository in the order of the names.
	// Filter by the grants of the caller in SQL when a server has thousands.
	const batch = 100
	err = s.view(ctx, func(tx *sql.Tx) error {
		rows = []Repository{}
		for after, afterName := after, afterName; ; {
			var found []repoRow
			if err := each(ctx, tx, func(r *sql.Rows) error {
				row, err := scanRepo(r)
				found = append(found, row)
				return err
			}, selectRepo+`WHERE (r.owner, r.name) > ($1,$2) AND (CAST($3 AS TEXT)='' OR r.owner=$3) AND `+modes+`
				ORDER BY r.owner, r.name LIMIT $4`, after, afterName, owner, batch); err != nil {
				return err
			}
			for _, r := range found {
				after, afterName, _ = strings.Cut(r.Name, "/")
				answer, err := access.May(ctx, tx, c, access.Ask{Right: right}, &r.Access)
				if err != nil {
					return err
				}
				if answer != access.Yes {
					continue
				}
				if len(rows) == in.Limit { // one more exists
					next = base64.RawURLEncoding.EncodeToString([]byte(rows[len(rows)-1].Repo))
					return nil
				}
				rows = append(rows, r.public())
			}
			if len(found) < batch {
				next = ""
				return nil
			}
		}
	})
	if err != nil {
		return nil, "", err
	}
	return rows, next, nil
}
