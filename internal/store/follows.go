package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// The rows of a follow (events.md, "Living beside another forge"). The runs are
// in gitcopy; the direction out and follow_switch are also in mirror.go.

// hookPause is the least time between two runs that the hook asks for.
const hookPause = 10 * time.Second

// Follow is the row of a follow, without its secrets.
type Follow struct {
	Direction string          `json:"direction"`
	URL       string          `json:"url"`
	State     string          `json:"state"`
	Problem   json.RawMessage `json:"problem"`
	Skipped   json.RawMessage `json:"skipped"`
	Failures  int64           `json:"failures"`
	LastTryAt int64           `json:"last_try_at"` // 0: no run yet
	LastOKAt  *int64          `json:"last_ok_at"`
	CreatedAt int64           `json:"created_at"`
	Principal format.RowID    `json:"principal_id"`
}

// FollowStarted is what follow_start and follow_switch return: the only time
// that the address of the hook is shown. Only the direction in has one.
type FollowStarted struct {
	Follow
	HookURL string `json:"hook_url,omitempty"`
}

// FollowState is what repo_get shows of a follow.
type FollowState struct {
	Direction string `json:"direction"`
	State     string `json:"state"`
	LastOKAt  *int64 `json:"last_ok_at"`
}

// FollowStartInput is the input of follow_start.
type FollowStartInput struct {
	Repo       string            `json:"repo"`
	Direction  string            `json:"direction"`
	URL        string            `json:"url"`
	Credential *ImportCredential `json:"credential,omitempty"`
}

// FollowInput is the input of follow_get and follow_stop.
type FollowInput struct {
	Repo string `json:"repo"`
}

// Overwrite is one ref of the forge that follow_run may replace.
type Overwrite struct {
	Ref   string `json:"ref"`
	Found string `json:"found"`
}

// FollowRunInput is the input of follow_run.
type FollowRunInput struct {
	Repo      string      `json:"repo"`
	Overwrite []Overwrite `json:"overwrite,omitempty"`
}

// FollowJobKey is the key of the job of a repository.
func FollowJobKey(repo format.RowID) string { return "follow/" + repo.String() }

func readFollow(ctx context.Context, q querier, repo format.RowID) (Follow, error) {
	var f Follow
	var problem sql.NullString
	var skipped string
	var lastOK sql.NullInt64
	var principal []byte
	err := q.QueryRowContext(ctx, `SELECT direction, url, state, problem, skipped, failures, last_try_at, last_ok_at,
		created_at, principal_id FROM follows WHERE repo_id=$1`, repo[:]).Scan(&f.Direction, &f.URL, &f.State, &problem,
		&skipped, &f.Failures, &f.LastTryAt, &lastOK, &f.CreatedAt, &principal)
	if err != nil {
		return Follow{}, err
	}
	if problem.Valid {
		f.Problem = json.RawMessage(problem.String)
	}
	if lastOK.Valid {
		f.LastOKAt = &lastOK.Int64
	}
	f.Skipped, f.Principal = json.RawMessage(skipped), format.RowID(principal)
	return f, nil
}

func noFollow() error {
	return fmt.Errorf("%w: this repository follows no other one", access.ErrNotFound)
}

// followRepo finds the repository and asks for the rights. lock: the caller
// changes the mode or the row, so no move and no other such call runs beside it.
func (s *Store) followRepo(ctx context.Context, tx *sql.Tx, c *access.Caller, name string, lock bool, rights ...string) (repoRow, error) {
	r, err := s.repoFor(ctx, tx, c, name, lock, rights...)
	if err == nil && (r.Mode == "deleted" || r.Mode == "purging") {
		err = noRepo()
	}
	return r, err
}

// repoFor finds a repository in any mode, checks the rights and locks the row
// if lock is set.
func (s *Store) repoFor(ctx context.Context, tx *sql.Tx, c *access.Caller, name string, lock bool, rights ...string) (repoRow, error) {
	var none repoRow
	if c == nil || c.Anonymous {
		return none, fmt.Errorf("%w: sign in first", access.ErrDenied)
	}
	repo, err := findRepo(ctx, tx, name)
	if err != nil {
		return none, err
	}
	for _, right := range rights {
		if err := access.Require(ctx, tx, c, access.Ask{Right: right}, &repo.Access, repo.Name); err != nil {
			return none, err
		}
	}
	if !lock || !s.db.Postgres() {
		return repo, nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM repos WHERE repo_id=$1 FOR NO KEY UPDATE`, repo.Access.ID[:]); err != nil {
		return none, err
	}
	// The mode as it is under the lock.
	return findRepo(ctx, tx, repo.Access.ID.String())
}

func (s *Store) setMode(ctx context.Context, tx *sql.Tx, repo format.RowID, by format.RowID, from, to string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE repos SET mode=$2 WHERE repo_id=$1`, repo[:], to); err != nil {
		return err
	}
	_, err := s.AppendEvent(ctx, tx, repo, "repo", nil, &by, map[string]any{"change": "mode", "from": from, "to": to})
	return err
}

// followStartable is every check of follow_start that needs no connection.
func (s *Store) followStartable(ctx context.Context, tx *sql.Tx, c *access.Caller, name string, lock bool) (repoRow, error) {
	repo, err := s.followRepo(ctx, tx, c, name, lock, "import", "repo_admin")
	if err != nil {
		return repo, err
	}
	switch _, err := readFollow(ctx, tx, repo.Access.ID); {
	case err == nil:
		return repo, fmt.Errorf("%w: this repository follows already: follow_stop ends that", access.ErrConflict)
	case !errors.Is(err, sql.ErrNoRows):
		return repo, err
	}
	switch {
	case repo.Mode == "removing":
		return repo, fmt.Errorf("%w: a removal is running", db.ErrUnavailable)
	case repo.Mode != "normal":
		return repo, noMove(access.ErrDenied, map[string]any{"reason": repo.Mode}, "the repository is %s", repo.Mode)
	}
	return repo, nil
}

// FollowCheckStart refuses a follow_start before the source is asked.
func (s *Store) FollowCheckStart(ctx context.Context, c *access.Caller, in FollowStartInput) error {
	if in.Direction != "in" && in.Direction != "out" {
		return fmt.Errorf(`%w: direction is "in" or "out"`, format.ErrInvalid)
	}
	if err := CheckImportURL(in.URL); err != nil {
		return err
	}
	if in.Credential != nil && !goodCredential(*in.Credential) {
		return fmt.Errorf("%w: credential is a user and a password", format.ErrInvalid)
	}
	return s.view(ctx, func(tx *sql.Tx) error {
		_, err := s.followStartable(ctx, tx, c, in.Repo, false)
		return err
	})
}

// FollowStart writes the row and the job. The caller has passed
// FollowCheckStart and asked the source. For the direction in it sets the mode
// following and returns the token of the hook, of which only the hash is kept.
func (s *Store) FollowStart(ctx context.Context, c *access.Caller, in FollowStartInput, key []byte) (Follow, string, error) {
	var token string
	var hash []byte
	if in.Direction == "in" {
		token, hash = newHook()
	}
	var out Follow
	var id format.RowID
	err := s.update(ctx, func(tx *sql.Tx) error {
		repo, err := s.followStartable(ctx, tx, c, in.Repo, true)
		if err != nil {
			return err
		}
		id = repo.Access.ID
		var sealed []byte
		if in.Credential != nil {
			if sealed, err = sealCredential(key, id, in.URL, *in.Credential); err != nil {
				return err
			}
		}
		var hook any
		if hash != nil {
			hook = hash
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO follows (repo_id, direction, url, credential, hook_hash, principal_id,
			state, skipped, failures, pushed_move, last_try_at, created_at) VALUES ($1,$2,$3,$4,$5,$6,'running','[]',0,0,0,$7)`,
			id[:], in.Direction, in.URL, sealed, hook, c.Principal[:], now()); err != nil {
			return err
		}
		key, kind := MirrorJobKey(id), "mirror"
		if in.Direction == "in" {
			key, kind = FollowJobKey(id), "follow"
			if err := s.setMode(ctx, tx, id, c.Principal, "normal", "following"); err != nil {
				return err
			}
		}
		if err := s.newJob(ctx, tx, key, kind, id, struct{}{}); err != nil {
			return err
		}
		out, err = readFollow(ctx, tx, id)
		return err
	})
	if err != nil {
		return Follow{}, "", err
	}
	s.Wake(id)
	return out, token, nil
}

// FollowGet is follow_get.
func (s *Store) FollowGet(ctx context.Context, c *access.Caller, in FollowInput) (out Follow, err error) {
	err = s.view(ctx, func(tx *sql.Tx) error {
		repo, err := s.followRepo(ctx, tx, c, in.Repo, false, "repo_admin")
		if err != nil {
			return err
		}
		if out, err = readFollow(ctx, tx, repo.Access.ID); errors.Is(err, sql.ErrNoRows) {
			return noFollow()
		}
		return err
	})
	if err != nil {
		return Follow{}, err
	}
	return out, nil
}

// FollowRun is follow_run: the next run is now, also after a stop.
func (s *Store) FollowRun(ctx context.Context, c *access.Caller, in FollowRunInput) (out Follow, err error) {
	var id format.RowID
	err = s.update(ctx, func(tx *sql.Tx) error {
		repo, err := s.followRepo(ctx, tx, c, in.Repo, true, "repo_admin")
		if err != nil {
			return err
		}
		id = repo.Access.ID
		f, err := readFollow(ctx, tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return noFollow()
		}
		if err != nil {
			return err
		}
		switch {
		case f.State == "switching":
			return fmt.Errorf("%w: the follow is switching its direction", access.ErrConflict)
		case f.Direction == "out":
			if err := s.mirrorRun(ctx, tx, repo, f, in.Overwrite); err != nil {
				return err
			}
			out, err = readFollow(ctx, tx, id)
			return err
		case len(in.Overwrite) > 0:
			return fmt.Errorf("%w: overwrite is for the direction out", format.ErrInvalid)
		case repo.Mode == "removing":
			return fmt.Errorf("%w: a removal is running", db.ErrUnavailable)
		case repo.Mode != "normal" && repo.Mode != "following":
			return fmt.Errorf("%w: the repository is %s", access.ErrConflict, repo.Mode)
		}
		if f.State == "stopped" {
			// The run that stopped it may not have ended its job yet, and would
			// delete the run that is asked for here.
			if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE job_key=$1`, FollowJobKey(id)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE follows SET state='running', problem=$2, failures=0 WHERE repo_id=$1`,
				id[:], keepSwitch(f.Problem, nil)); err != nil {
				return err
			}
		}
		if repo.Mode == "normal" {
			// Somebody may have worked here since: the next run is a first one again.
			if _, err := tx.ExecContext(ctx, `UPDATE follows SET last_ok_at=NULL WHERE repo_id=$1`, id[:]); err != nil {
				return err
			}
			if err := s.setMode(ctx, tx, id, c.Principal, "normal", "following"); err != nil {
				return err
			}
		}
		if err := s.due(ctx, tx, FollowJobKey(id), "follow", id, 0); err != nil {
			return err
		}
		out, err = readFollow(ctx, tx, id)
		return err
	})
	if err != nil {
		return Follow{}, err
	}
	s.Wake(id)
	return out, nil
}

// FollowStop is follow_stop: the row goes, and the repository takes writes again.
func (s *Store) FollowStop(ctx context.Context, c *access.Caller, in FollowInput) error {
	var id format.RowID
	err := s.update(ctx, func(tx *sql.Tx) error {
		repo, err := s.followRepo(ctx, tx, c, in.Repo, true, "repo_admin")
		if err != nil {
			return err
		}
		id = repo.Access.ID
		f, err := readFollow(ctx, tx, id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return noFollow()
		case err != nil:
			return err
		case f.State == "switching":
			return fmt.Errorf("%w: the follow is switching its direction", access.ErrConflict)
		case repo.Mode == "removing":
			return fmt.Errorf("%w: a removal is running", db.ErrUnavailable)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM follows WHERE repo_id=$1`, id[:]); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE job_key IN ($1,$2,$3)`,
			FollowJobKey(id), MirrorJobKey(id), SwitchJobKey(id)); err != nil {
			return err
		}
		if repo.Mode != "following" {
			return nil
		}
		return s.setMode(ctx, tx, id, c.Principal, "following", "normal")
	})
	if err == nil {
		s.Wake(id)
	}
	return err
}

// FollowHook is the incoming hook: the job of the follow with this token runs
// soon. An unknown token is no error.
func (s *Store) FollowHook(ctx context.Context, token string) error {
	hash := sha256.Sum256([]byte(token))
	return s.update(ctx, func(tx *sql.Tx) error {
		var repo []byte
		var last int64
		err := tx.QueryRowContext(ctx, `SELECT repo_id, last_try_at FROM follows WHERE hook_hash=$1 AND direction='in'`,
			hash[:]).Scan(&repo, &last)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		id := format.RowID(repo)
		wait := max(0, time.Duration(last-t)*time.Microsecond+hookPause)
		return s.due(ctx, tx, FollowJobKey(id), "follow", id, wait)
	})
}

// FollowRow is what the job of a follow reads from its row.
type FollowRow struct {
	ImportRun // Repo, Principal, URL, State and the credential
	Direction string
	Skipped   []byte // JSON list
	LastOKAt  *int64
	Failures  int64
	CreatedAt int64 // tells a follow from a later one of the same repository
	Problem   []byte
	// Direction out: the forge has every move up to this one.
	PushedMove int64
	LastTryAt  int64 // when the run before this one began; 0: none did
}

// FollowRow reads the row of a repository for its job. nil: there is none.
func (s *Store) FollowRow(ctx context.Context, repo format.RowID) (*FollowRow, error) {
	r := &FollowRow{ImportRun: ImportRun{Repo: repo}}
	var principal []byte
	var skipped string
	var lastOK sql.NullInt64
	err := s.db.Read.QueryRowContext(ctx, `SELECT direction, url, credential, principal_id, state, skipped, last_ok_at,
		failures, created_at, problem, pushed_move, last_try_at FROM follows WHERE repo_id=$1`, repo[:]).Scan(&r.Direction, &r.URL, &r.sealed,
		&principal, &r.State, &skipped, &lastOK, &r.Failures, &r.CreatedAt, &r.Problem, &r.PushedMove, &r.LastTryAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.Principal, r.Skipped = format.RowID(principal), []byte(skipped)
	if lastOK.Valid {
		r.LastOKAt = &lastOK.Int64
	}
	return r, nil
}

// FollowCheck says in the transaction of the caller whether the worker of job
// may still write for the follow that was made at created: the errors are those
// of ImportCheck. The kind of the job says what the row must be: a follow and a
// mirror run, a switch switches.
func FollowCheck(ctx context.Context, tx *sql.Tx, j *Job, created, epoch int64) error {
	var state, direction, mode string
	var at, home, attempts int64
	err := tx.QueryRowContext(ctx, `SELECT f.state, f.direction, f.created_at, r.mode, h.epoch, j.attempts
		FROM follows f JOIN repos r ON r.repo_id=f.repo_id JOIN homes h ON h.repo_id=f.repo_id JOIN jobs j ON j.job_key=$2
		WHERE f.repo_id=$1`, j.Repo[:], j.Key).Scan(&state, &direction, &at, &mode, &home, &attempts)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrImportStopped
	case err != nil:
		return err
	}
	ran := state == "running" || state == "failing"
	ok := direction == "in" && ran
	switch j.Kind {
	case "mirror":
		ok = direction == "out" && ran
	case "follow_switch":
		ok = state == "switching"
	}
	switch {
	case at != created || !ok || attempts != j.Attempts || home != epoch:
		return ErrImportStopped
	case j.Kind == "mirror" && (mode == "removing" || mode == "deleted" || mode == "purging"),
		j.Kind != "mirror" && mode != "following":
		return fmt.Errorf("%w: %s", ErrImportMode, mode)
	}
	return nil
}

// FollowTried notes that a run begins; the hook counts from here.
func (s *Store) FollowTried(ctx context.Context, repo format.RowID, created int64) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE follows SET last_try_at=$3 WHERE repo_id=$1 AND created_at=$2`, repo[:], created, t)
		return err
	})
}

// FollowOutcome is how a run ended.
type FollowOutcome struct {
	State    string // "running", "failing" or "stopped"
	Problem  []byte // JSON; nil: none
	Skipped  []byte // JSON list; nil: as it was
	Failures int64
	// PushedMove is set by a mirror run that brought the forge up to it.
	PushedMove *int64
}

// FollowEnd writes how a run ended into its row, if it is still there and no
// person or removal has changed its state meanwhile.
func (s *Store) FollowEnd(ctx context.Context, repo format.RowID, created int64, o FollowOutcome) error {
	var problem, skipped, ok any
	if o.Skipped != nil {
		skipped = string(o.Skipped)
	}
	if o.State == "running" {
		ok = now()
	}
	var pushed any
	if o.PushedMove != nil {
		pushed = *o.PushedMove
	}
	return s.update(ctx, func(tx *sql.Tx) error {
		var old []byte
		err := tx.QueryRowContext(ctx, `SELECT problem FROM follows WHERE repo_id=$1 AND created_at=$2`, repo[:], created).Scan(&old)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		problem = keepSwitch(old, o.Problem)
		_, err = tx.ExecContext(ctx, `UPDATE follows SET state=$3, problem=$4, failures=$5,
			skipped=COALESCE(CAST($6 AS TEXT), skipped), last_ok_at=COALESCE(CAST($7 AS BIGINT), last_ok_at),
			pushed_move=COALESCE(CAST($8 AS BIGINT), pushed_move)
			WHERE repo_id=$1 AND created_at=$2 AND state IN ('running','failing')`,
			repo[:], created, o.State, problem, o.Failures, skipped, ok, pushed)
		return err
	})
}

// FollowNotContained is the end of a first run that found commits which exist
// only here: the repository takes writes again, and the follow stops.
func (s *Store) FollowNotContained(ctx context.Context, j *Job, by format.RowID, created, epoch int64, problem []byte) error {
	err := s.update(ctx, func(tx *sql.Tx) error {
		if s.db.Postgres() {
			if _, err := tx.ExecContext(ctx, `SELECT 1 FROM repos WHERE repo_id=$1 FOR NO KEY UPDATE`, j.Repo[:]); err != nil {
				return err
			}
		}
		if err := FollowCheck(ctx, tx, j, created, epoch); err != nil {
			return err
		}
		if err := s.setMode(ctx, tx, j.Repo, by, "following", "normal"); err != nil {
			return err
		}
		var old []byte
		if err := tx.QueryRowContext(ctx, `SELECT problem FROM follows WHERE repo_id=$1`, j.Repo[:]).Scan(&old); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE follows SET state='stopped', problem=$2 WHERE repo_id=$1`, j.Repo[:], keepSwitch(old, problem))
		return err
	})
	if err == nil {
		s.Wake(j.Repo)
	}
	return err
}

// FollowReport writes the report of a run that brought something new where
// import_get shows it. An import that still runs keeps its row.
func (s *Store) FollowReport(ctx context.Context, repo, by format.RowID, report []byte) error {
	t := now()
	return s.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO imports (repo_id, url, principal_id, state, report, started_at, finished_at)
			VALUES ($1,'',$2,'done',$3,$4,$4)
			ON CONFLICT (repo_id) DO UPDATE SET url='', credential=NULL, principal_id=excluded.principal_id, token_id=NULL,
			state='done', progress=NULL, report=excluded.report, finished_at=excluded.finished_at,
			started_at=CASE WHEN imports.started_at >= excluded.started_at THEN imports.started_at+1 ELSE excluded.started_at END
			WHERE imports.state NOT IN ('waiting','running')`, repo[:], by[:], string(report), t)
		return err
	})
}
