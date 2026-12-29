package store

// The operations repo_rename, repo_set, repo_delete and repo_restore
// (events.md, "Repositories").

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// deletedKept is how long a deleted repository can be restored.
const deletedKept = 30 * 24 * time.Hour

func purgeKey(repo format.RowID) string { return "purge_repo/" + repo.String() }

// purgeWork is the payload of a job "purge_repo". Only repo_restore reads it.
type purgeWork struct {
	Mode string `json:"mode"` // before the deletion
}

// changing is a repository that an operation is about to change: repo_admin
// checked, the row locked. deleted: the operation is for a deleted one only.
func (s *Store) changing(ctx context.Context, tx *sql.Tx, c *access.Caller, name string, deleted bool) (repoRow, error) {
	r, err := s.repoFor(ctx, tx, c, name, true, "repo_admin")
	switch {
	case err != nil:
	case deleted && r.Mode != "deleted" && r.Mode != "purging":
		err = fmt.Errorf("%w: the repository is not deleted", access.ErrNotFound)
	case r.Mode == "purging" || !deleted && r.Mode == "deleted":
		err = noRepo()
	}
	return r, err
}

// underRemoval answers unavailable while a removal has the repository closed or
// built: a change of the mode would open the old git copy.
func underRemoval(ctx context.Context, q querier, repo format.RowID) error {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM removal_repos x JOIN removals r ON r.removal_id=x.removal_id
		WHERE x.repo_id=$1 AND x.state<>'open' AND r.state IN ('blocked','running')`, repo[:]).Scan(&n)
	if err == nil && n > 0 {
		err = fmt.Errorf("%w: a removal is running", db.ErrUnavailable)
	}
	return err
}

// act runs one change of a repository and wakes who waits for its events.
func (s *Store) act(ctx context.Context, f func(tx *sql.Tx) (format.RowID, error)) error {
	var repo format.RowID
	err := s.update(ctx, func(tx *sql.Tx) (err error) { repo, err = f(tx); return })
	if err == nil {
		s.Wake(repo)
	}
	return err
}

// changed records a change and reads the repository as it is now.
func changed(ctx context.Context, tx *sql.Tx, c *access.Caller, repo format.RowID, op string, in any, out *Repository) error {
	if err := access.Record(ctx, tx, c, repo, op, in); err != nil {
		return err
	}
	r, err := findRepo(ctx, tx, repo.String())
	*out = r.public()
	return err
}

// RepoRenameInput is the input of repo_rename.
type RepoRenameInput struct {
	Repo string `json:"repo"`
	To   string `json:"to"` // owner/name
}

// RepoRename is the operation repo_rename. The old name works no more.
func (s *Store) RepoRename(ctx context.Context, c *access.Caller, in RepoRenameInput) (Repository, error) {
	var out Repository
	owner, name, err := newName(in.To)
	if err != nil {
		return out, err
	}
	err = s.act(ctx, func(tx *sql.Tx) (format.RowID, error) {
		r, err := s.changing(ctx, tx, c, in.Repo, false)
		if err != nil {
			return format.RowID{}, err
		}
		repo := r.Access.ID
		if err := s.roomFor(ctx, tx, c, owner, name, repo); err != nil {
			return repo, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE repos SET owner=$2, name=$3 WHERE repo_id=$1`, repo[:], owner, name); err != nil {
			return repo, err
		}
		if _, err := s.AppendEvent(ctx, tx, repo, "repo", nil, &c.Principal,
			map[string]any{"change": "renamed", "from": r.Name, "to": owner + "/" + name}); err != nil {
			return repo, err
		}
		err = changed(ctx, tx, c, repo, "repo_rename", in, &out)
		out.RenamedFrom = r.Name
		return repo, err
	})
	if err != nil {
		return Repository{}, err
	}
	return out, nil
}

// RepoSetInput is the input of repo_set.
type RepoSetInput struct {
	Repo       string  `json:"repo"`
	Visibility *string `json:"visibility,omitempty"`
	// The ids of the repositories that share the pool, to change the visibility.
	ConfirmForks  []string `json:"confirm_forks,omitempty"`
	DefaultBranch *string  `json:"default_branch,omitempty"`
	Archived      *bool    `json:"archived,omitempty"`
	// Only null: it removes the link to the source of a fork.
	ForkedFrom json.RawMessage `json:"forked_from,omitempty"`
}

// RepoSet is the operation repo_set.
func (s *Store) RepoSet(ctx context.Context, c *access.Caller, in RepoSetInput) (Repository, error) {
	var out Repository
	if in.ForkedFrom != nil && string(in.ForkedFrom) != "null" {
		return out, fmt.Errorf("%w: forked_from can only be set to null", format.ErrInvalid)
	}
	if in.DefaultBranch != nil {
		if err := checkDefaultBranch(*in.DefaultBranch); err != nil {
			return out, err
		}
	}
	err := s.act(ctx, func(tx *sql.Tx) (format.RowID, error) {
		r, err := s.changing(ctx, tx, c, in.Repo, false)
		if err != nil {
			return format.RowID{}, err
		}
		repo := r.Access.ID
		event := func(data map[string]any) error {
			_, err := s.AppendEvent(ctx, tx, repo, "repo", nil, &c.Principal, data)
			return err
		}
		split := false
		if in.Visibility != nil {
			if split, err = s.setVisibility(ctx, tx, c, &r, *in.Visibility, in.ConfirmForks); err != nil {
				return repo, err
			}
		}
		if in.ForkedFrom != nil {
			if err := access.Require(ctx, tx, c, access.Ask{Right: "server_admin"}, &r.Access, r.Name); err != nil {
				return repo, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE repos SET forked_from=NULL WHERE repo_id=$1`, repo[:]); err != nil {
				return repo, err
			}
		}
		if b := in.DefaultBranch; b != nil && *b != r.DefaultBranch {
			if _, err := tx.ExecContext(ctx, `UPDATE repos SET default_branch=$2 WHERE repo_id=$1`, repo[:], *b); err != nil {
				return repo, err
			}
			if err := protectDefault(ctx, tx, repo, *b, c.Principal); err != nil {
				return repo, err
			}
			if err := event(map[string]any{"change": "default_branch", "from": r.DefaultBranch, "to": *b}); err != nil {
				return repo, err
			}
		}
		if in.Archived != nil {
			if err := underRemoval(ctx, tx, repo); err != nil {
				return repo, err
			}
			to := "normal"
			if *in.Archived {
				to = "archived"
			}
			switch r.Mode {
			case to:
			case "normal", "archived":
				if err := s.setMode(ctx, tx, repo, c.Principal, r.Mode, to); err != nil {
					return repo, err
				}
			default:
				return repo, fmt.Errorf("%w: the repository is %s", access.ErrConflict, r.Mode)
			}
		}
		err = changed(ctx, tx, c, repo, "repo_set", in, &out)
		out.Splitting = split
		return repo, err
	})
	if err != nil {
		return Repository{}, err
	}
	return out, nil
}

// RepoDeleteOutput is the answer of repo_delete.
type RepoDeleteOutput struct {
	PurgeAt int64 `json:"purge_at" jsonschema:"microseconds since 1970"`
}

// RepoDelete is the operation repo_delete. The name stays taken until the purge.
func (s *Store) RepoDelete(ctx context.Context, c *access.Caller, in RepoGetInput) (out RepoDeleteOutput, err error) {
	err = s.act(ctx, func(tx *sql.Tx) (format.RowID, error) {
		r, err := s.changing(ctx, tx, c, in.Repo, false)
		if err != nil {
			return format.RowID{}, err
		}
		repo := r.Access.ID
		if err := underRemoval(ctx, tx, repo); err != nil {
			return repo, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE repos SET mode='deleted' WHERE repo_id=$1`, repo[:]); err != nil {
			return repo, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE follows SET state='stopped',
			problem='{"reason":"deleted","text":"the repository was deleted"}' WHERE repo_id=$1`, repo[:]); err != nil {
			return repo, err
		}
		if err := s.AddJob(ctx, tx, purgeKey(repo), "purge_repo", repo, purgeWork{r.Mode}, deletedKept); err != nil {
			return repo, err
		}
		if out.PurgeAt, err = purgeAt(ctx, tx, repo); err != nil {
			return repo, err
		}
		if _, err := s.AppendEvent(ctx, tx, repo, "repo", nil, &c.Principal,
			map[string]any{"change": "deleted", "purge_at": out.PurgeAt}); err != nil {
			return repo, err
		}
		return repo, access.Record(ctx, tx, c, repo, "repo_delete", in)
	})
	if err != nil {
		return RepoDeleteOutput{}, err
	}
	return out, nil
}

func purgeAt(ctx context.Context, q querier, repo format.RowID) (int64, error) {
	var t int64
	err := q.QueryRowContext(ctx, `SELECT run_after FROM jobs WHERE job_key=$1`, purgeKey(repo)).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return t, err
}

// RepoRestore is the operation repo_restore. An archived repository stays
// archived; everything else is normal again. A follow stays stopped.
func (s *Store) RepoRestore(ctx context.Context, c *access.Caller, in RepoGetInput) (Repository, error) {
	var out Repository
	err := s.act(ctx, func(tx *sql.Tx) (format.RowID, error) {
		r, err := s.changing(ctx, tx, c, in.Repo, true)
		if err != nil {
			return format.RowID{}, err
		}
		repo := r.Access.ID
		if r.Mode == "purging" {
			return repo, noRepo()
		}
		if err := underRemoval(ctx, tx, repo); err != nil {
			return repo, err
		}
		var payload string
		err = tx.QueryRowContext(ctx, `SELECT payload FROM jobs WHERE job_key=$1`, purgeKey(repo)).Scan(&payload)
		var w purgeWork
		if err == nil {
			err = json.Unmarshal([]byte(payload), &w)
		} else if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		if err != nil {
			return repo, err
		}
		mode := "normal"
		if w.Mode == "archived" {
			mode = w.Mode
		}
		if _, err := tx.ExecContext(ctx, `UPDATE repos SET mode=$2 WHERE repo_id=$1`, repo[:], mode); err != nil {
			return repo, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE job_key=$1`, purgeKey(repo)); err != nil {
			return repo, err
		}
		if _, err := s.AppendEvent(ctx, tx, repo, "repo", nil, &c.Principal,
			map[string]any{"change": "restored", "mode": mode}); err != nil {
			return repo, err
		}
		return repo, changed(ctx, tx, c, repo, "repo_restore", in, &out)
	})
	if err != nil {
		return Repository{}, err
	}
	return out, nil
}

// newName reads owner/name for a new or a moved repository.
func newName(repo string) (owner, name string, err error) {
	owner, name, _ = strings.Cut(strings.ToLower(repo), "/")
	if !ownerForm.MatchString(owner) || !nameForm.MatchString(name) || strings.Contains(name, "..") ||
		strings.HasSuffix(name, ".git") || strings.HasSuffix(name, ".lock") {
		err = fmt.Errorf("%w: a repository is owner/name, the name 1 to 100 of a-z 0-9 . _ -, not ending in .git or .lock", format.ErrInvalid)
	}
	return owner, name, err
}

func checkDefaultBranch(branch string) error {
	if !strings.HasPrefix(branch, "refs/heads/") {
		return fmt.Errorf("%w: default_branch is a branch, refs/heads/…", format.ErrInvalid)
	}
	return format.CheckRefName(branch)
}

// protectDefault adds the rule that protects a default branch (access.md).
func protectDefault(ctx context.Context, tx *sql.Tx, repo format.RowID, branch string, by format.RowID) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO ref_rules (repo_id, pattern, check_name, on_result, created_by, created_at)
		VALUES ($1,$2,'',0,$3,$4) ON CONFLICT (repo_id, pattern, check_name) DO NOTHING`, repo[:], branch, by[:], now())
	return err
}

// roomFor checks that c may have a repository owner/name. moved is the
// repository that takes the name, zero for a new one.
func (s *Store) roomFor(ctx context.Context, tx *sql.Tx, c *access.Caller, owner, name string, moved format.RowID) error {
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
		return err
	}
	answer, err := access.May(ctx, tx, c, access.Ask{Right: "repo_create"}, &access.Repo{Owner: ownerID})
	switch {
	case err != nil:
		return err
	case answer == access.NoScope:
		return fmt.Errorf("%w: the token does not allow repo_create on %s", access.ErrDenied, owner)
	case answer != access.Yes:
		return fmt.Errorf("%w: the account has no right repo_create on %s", access.ErrDenied, owner)
	case ownerID == (format.RowID{}):
		return fmt.Errorf("%w: there is no owner %s", format.ErrInvalid, owner)
	}
	var taken, owned int64
	if err := tx.QueryRowContext(ctx, `SELECT count(CASE WHEN name=$2 THEN 1 END),
		count(CASE WHEN mode<>'purging' AND repo_id<>$3 THEN 1 END) FROM repos WHERE owner=$1`,
		owner, name, moved[:]).Scan(&taken, &owned); err != nil {
		return err
	}
	if taken > 0 {
		return fmt.Errorf("%w: the repository %s/%s exists", access.ErrConflict, owner, name)
	}
	limit, err := access.Limit(ctx, tx, ownerID, "owned_repos")
	if err != nil {
		return err
	}
	if limit != access.NoLimit && owned >= limit {
		return &LimitError{Limit: "owned_repos", Max: limit}
	}
	return nil
}
