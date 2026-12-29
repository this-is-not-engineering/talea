package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// Required checks: docs/design/checks.md. The rows of the table checks are the
// results and the queue. The gate is in gate.go.

const (
	maxCheckNames   = 100 // of one changeset in one repository
	maxCheckOutput  = 20 << 10
	maxClaimMinutes = 360
	outputKept      = 90 * 24 * time.Hour
	emptyBatch      = 1000
	lostOutput      = "Two runners were lost."
)

const insertCheck = `INSERT INTO checks (repo_id, changeset_id, name, pool_id, state, output, requested_by, requested_at,
	claimed_by, lease_until, attempts, reported_by, updated_at) `

// A row comes back only if something changed.
const askCheck = insertCheck + `VALUES ($1,$2,$3,$4,'requested','',$5,$6,NULL,0,0,NULL,$6)
ON CONFLICT (repo_id, changeset_id, name) DO UPDATE SET
  state = 'requested', output = '', requested_by = excluded.requested_by,
  requested_at = excluded.requested_at, claimed_by = NULL, lease_until = 0, attempts = 0,
  reported_by = NULL, updated_at = excluded.updated_at
WHERE checks.state = 'fail'
RETURNING state`

// No row means that another runner has the job.
const reportCheck = insertCheck + `VALUES ($1,$2,$3,$4,$5,$6,NULL,$7,NULL,0,0,$8,$7)
ON CONFLICT (repo_id, changeset_id, name) DO UPDATE SET
  state = excluded.state, output = excluded.output, lease_until = 0,
  reported_by = excluded.reported_by, updated_at = excluded.updated_at
WHERE checks.state <> 'running' OR checks.lease_until <= $7 OR checks.claimed_by = $9
RETURNING state`

// lockChecks takes the repository row, as moveRefs does, so that a result and a
// move of a branch come one after the other. The pool first: the collector must
// not take the changeset away.
func (s *Store) lockChecks(ctx context.Context, tx *sql.Tx, pool, repo format.RowID) (repoRow, error) {
	if err := s.db.LockPool(ctx, tx, pool); err != nil {
		return repoRow{}, err
	}
	if s.db.Postgres() {
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM repos WHERE repo_id=$1 FOR NO KEY UPDATE`, repo[:]); err != nil {
			return repoRow{}, err
		}
	}
	r, err := findRepo(ctx, tx, repo.String())
	if err == nil && (r.Mode == "deleted" || r.Mode == "purging") {
		err = noRepo()
	}
	return r, err
}

// checkState is the state of a row; "": there is none. A running one whose
// lease has ended waits in the queue again.
func checkState(ctx context.Context, q querier, repo format.RowID, id format.ID, name string, t int64) (string, error) {
	var state string
	var lease int64
	err := q.QueryRowContext(ctx, `SELECT state, lease_until FROM checks WHERE repo_id=$1 AND changeset_id=$2 AND name=$3`,
		repo[:], id[:], name).Scan(&state, &lease)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if state == "running" && lease <= t {
		state = "requested"
	}
	return state, err
}

// checkEvent is the data of an event of the kind "check".
type checkEvent struct {
	ChangesetID format.ID    `json:"changeset_id"`
	GitID       format.GitID `json:"git_id"`
	Name        string       `json:"name"`
	State       string       `json:"state"`
	Ref         string       `json:"ref,omitempty"` // set when a refused move asked
}

func (s *Store) checkChanged(ctx context.Context, tx *sql.Tx, repo, pool format.RowID, by *format.RowID, e checkEvent) error {
	var git []byte
	if err := tx.QueryRowContext(ctx, `SELECT git_id FROM changesets WHERE pool_id=$1 AND changeset_id=$2`,
		pool[:], e.ChangesetID[:]).Scan(&git); err != nil {
		return err
	}
	e.GitID = format.GitID(git)
	_, err := s.AppendEvent(ctx, tx, repo, "check", nil, by, e)
	return err
}

// ask puts a check into the queue. by nil: the server asks by itself. A check
// that is open or has passed stays; asked tells whether the queue has a new job.
func (s *Store) ask(ctx context.Context, tx *sql.Tx, repo, pool format.RowID, id format.ID, name, ref string, by *format.RowID, t int64) (asked bool, err error) {
	var requester any
	if by != nil {
		requester = by[:]
	}
	var state string
	err = tx.QueryRowContext(ctx, askCheck, repo[:], id[:], name, pool[:], requester, t).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		// A request of the server becomes the caller's. No event.
		if by != nil {
			_, err = tx.ExecContext(ctx, `UPDATE checks SET requested_by=$4
				WHERE repo_id=$1 AND changeset_id=$2 AND name=$3 AND state='requested' AND requested_by IS NULL`,
				repo[:], id[:], name, requester)
			return false, err
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, s.checkChanged(ctx, tx, repo, pool, by, checkEvent{ChangesetID: id, Name: name, State: "requested", Ref: ref})
}

// openChecks is how many more checks the caller may ask for, under the limit
// open_checks of its account and, for an agent, of its owner.
func openChecks(ctx context.Context, tx *sql.Tx, c *access.Caller) (left, most int64, err error) {
	left = maxCheckNames * maxMoves
	ids := []format.RowID{c.Principal}
	if c.For != c.Principal {
		ids = append(ids, c.For)
	}
	for _, id := range ids {
		limit, err := access.Limit(ctx, tx, id, "open_checks")
		if err != nil {
			return 0, 0, err
		}
		var open int64
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM checks WHERE state IN ('requested','running')
			AND requested_by IN (SELECT principal_id FROM principals WHERE principal_id=$1 OR owner_id=$1)`, id[:]).Scan(&open); err != nil {
			return 0, 0, err
		}
		if limit-open < left {
			left, most = limit-open, limit
		}
	}
	return left, most, nil
}

// fullOfNames tells whether a changeset has no place for another name.
func fullOfNames(ctx context.Context, tx *sql.Tx, repo format.RowID, id format.ID) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM checks WHERE repo_id=$1 AND changeset_id=$2`, repo[:], id[:]).Scan(&n)
	return n >= maxCheckNames, err
}

// cleanOutput is the end of a log as text that both databases take.
func cleanOutput(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
	if len(s) > maxCheckOutput {
		s = s[len(s)-maxCheckOutput:]
		for len(s) > 0 && !utf8.RuneStart(s[0]) {
			s = s[1:]
		}
	}
	return s
}

// CheckSetInput is the input of check_set.
type CheckSetInput struct {
	Repo        string `json:"repo"`
	ChangesetID string `json:"changeset_id" jsonschema:"full changeset id or full git id"`
	Name        string `json:"name"`
	State       string `json:"state" jsonschema:"requested, pass or fail"`
	Output      string `json:"output,omitempty" jsonschema:"end of the log"`
	SourceRepo  string `json:"source_repo,omitempty" jsonschema:"the fork that has the changeset, for requested"`
}

// CheckSetOutput is the state after the call.
type CheckSetOutput struct {
	ChangesetID format.ID `json:"changeset_id"`
	Name        string    `json:"name"`
	State       string    `json:"state"`
}

func (in CheckSetInput) valid() error {
	invalid := func(field, message string) error {
		return noMove(format.ErrInvalid, map[string]any{"field": field}, "%s", message)
	}
	switch {
	case !checkName.MatchString(in.Name):
		return invalid("name", "name is not the name of a check")
	case in.State != "requested" && in.State != "pass" && in.State != "fail":
		return invalid("state", "state is requested, pass or fail")
	case in.SourceRepo != "" && in.State != "requested":
		return invalid("source_repo", "source_repo is for requested only")
	case len(in.ChangesetID) != 64 && len(in.ChangesetID) != 40 || !isHex(in.ChangesetID):
		return invalid("changeset_id", "changeset_id is a full changeset id or git id: a branch can move")
	}
	return nil
}

// fullID reads a full changeset id or git id in a repository, never a name.
func (s *Store) fullID(ctx context.Context, repo *Repo, id string) (format.ID, error) {
	read := s.byHexID
	if len(id) == hex.EncodedLen(len(format.GitID{})) {
		read = s.byGitID
	}
	r, err := read(ctx, repo, id)
	if err != nil {
		return format.ID{}, err
	}
	return r.id, nil
}

// CheckSet is the operation check_set: it asks for a check or reports one.
func (s *Store) CheckSet(ctx context.Context, c *access.Caller, in CheckSetInput) (out CheckSetOutput, err error) {
	if err := in.valid(); err != nil {
		return out, err
	}
	if c == nil || c.Anonymous {
		return out, fmt.Errorf("%w: sign in first", access.ErrDenied)
	}
	repo, err := s.OpenRepo(ctx, c, in.Repo, "read")
	if err != nil {
		return out, err
	}
	from := repo
	if in.SourceRepo != "" {
		if from, err = s.OpenRepo(ctx, c, in.SourceRepo, "read"); err != nil {
			return out, err
		}
		if from.Pool != repo.Pool {
			return out, noMove(format.ErrInvalid, map[string]any{"field": "source_repo"}, "%s is not a fork that shares its objects with %s", from.Name, repo.Name)
		}
	}
	id, err := s.fullID(ctx, from, in.ChangesetID)
	if err != nil {
		return out, err
	}
	changed := false
	err = s.update(ctx, func(tx *sql.Tx) error {
		changed = false
		r, err := s.lockChecks(ctx, tx, repo.Pool, repo.Access.ID)
		if err != nil {
			return err
		}
		if r.Mode == "archived" {
			return noMove(access.ErrDenied, map[string]any{"reason": r.Mode}, "the repository is archived")
		}
		rights := []access.Ask{{Right: "check_report", Arg: in.Name}}
		if in.State == "requested" {
			rights = []access.Ask{{Right: "check_request"}}
		}
		if in.SourceRepo != "" {
			rights = append(rights, access.Ask{Right: "write"})
		}
		for _, ask := range rights {
			if err := access.Require(ctx, tx, c, ask, &r.Access, r.Name); err != nil {
				return err
			}
		}
		if ok, err := readable(ctx, tx, repo.Pool, from.Access.ID, id); err != nil || !ok {
			return errors.Join(err, noRevisionIf(!ok))
		}
		if in.SourceRepo != "" {
			if err := showFork(ctx, tx, c, repo.Pool, repo.Access.ID, from.Access.ID, id); err != nil {
				return err
			}
		}
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		was, err := checkState(ctx, tx, repo.Access.ID, id, in.Name, t)
		if err != nil {
			return err
		}
		if was == "" {
			full, err := fullOfNames(ctx, tx, repo.Access.ID, id)
			if err != nil {
				return err
			}
			if full {
				return noMove(format.ErrInvalid, map[string]any{"limit": "check_names", "max": maxCheckNames},
					"a changeset has at most %d checks", maxCheckNames)
			}
		}
		out = CheckSetOutput{ChangesetID: id, Name: in.Name, State: in.State}
		if in.State == "requested" {
			if was == "" || was == "fail" {
				left, most, err := openChecks(ctx, tx, c)
				if err != nil {
					return err
				}
				if left <= 0 {
					return &LimitError{Limit: "open_checks", Max: most}
				}
			}
			if changed, err = s.ask(ctx, tx, repo.Access.ID, repo.Pool, id, in.Name, "", &c.Principal, t); err != nil {
				return err
			}
			out.State, err = checkState(ctx, tx, repo.Access.ID, id, in.Name, t)
			return err
		}
		var state string
		err = tx.QueryRowContext(ctx, reportCheck, repo.Access.ID[:], id[:], in.Name, repo.Pool[:], in.State,
			cleanOutput(in.Output), t, c.Principal[:], orNull(c.TokenID)).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return noMove(access.ErrConflict, map[string]any{"reason": "claimed"}, "another runner has %s now", in.Name)
		}
		if err != nil || was == state { // a repeated report writes no event
			return err
		}
		changed = true
		return s.checkChanged(ctx, tx, repo.Access.ID, repo.Pool, &c.Principal,
			checkEvent{ChangesetID: id, Name: in.Name, State: state})
	})
	if err != nil {
		return CheckSetOutput{}, err
	}
	if changed {
		db.Checks.Add(1, in.State)
		s.Wake(repo.Access.ID)
	}
	return out, nil
}

func noRevisionIf(missing bool) error {
	if missing {
		return noRevision()
	}
	return nil
}

// showFork makes a changeset of the fork from a draft of repo, with the LFS
// objects that it and the new ones below it name (checks.md, "Changesets of a
// fork").
func showFork(ctx context.Context, tx *sql.Tx, c *access.Caller, pool, repo, from format.RowID, id format.ID) error {
	return bringFork(ctx, tx, c, pool, repo, from, id, true)
}

// BringFork copies the LFS objects that a changeset of a fork and the new ones
// below it name. draft also makes it a draft of repo, so that it can be a parent
// or a value of a ref there. The caller has checked the right to read in from.
func (s *Store) BringFork(ctx context.Context, c *access.Caller, pool, repo, from format.RowID, id format.ID, draft bool) error {
	return s.update(ctx, func(tx *sql.Tx) error { return bringFork(ctx, tx, c, pool, repo, from, id, draft) })
}

func bringFork(ctx context.Context, tx *sql.Tx, c *access.Caller, pool, repo, from format.RowID, id format.ID, draft bool) error {
	var objects int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM lfs_objects WHERE repo_id=$1 LIMIT 1) o`,
		from[:]).Scan(&objects); err != nil {
		return err
	}
	t := now()
	for todo, seen := []format.ID{id}, map[format.ID]bool{id: true}; objects > 0 && len(todo) > 0; {
		at := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		known, err := readable(ctx, tx, pool, repo, at)
		if err != nil {
			return err
		}
		if known {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO lfs_objects (repo_id, oid, pool_id, principal_id, created_at)
			SELECT $1, o.oid, o.pool_id, $2, $3 FROM changeset_files f
			CROSS JOIN lfs_pointers p CROSS JOIN lfs_objects o
			WHERE f.pool_id=$4 AND f.changeset_id=$5 AND p.pool_id=f.pool_id AND p.content_id=f.content_id
			  AND o.repo_id=$6 AND o.oid=p.oid
			ON CONFLICT (repo_id, oid) DO NOTHING`, repo[:], c.Principal[:], t, pool[:], at[:], from[:]); err != nil {
			return err
		}
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var b []byte
			err := rows.Scan(&b)
			if err == nil && !seen[format.ID(b)] {
				seen[format.ID(b)] = true
				todo = append(todo, format.ID(b))
			}
			return err
		}, `SELECT parent_id FROM changeset_parents WHERE pool_id=$1 AND changeset_id=$2`, pool[:], at[:]); err != nil {
			return err
		}
	}
	if !draft {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO drafts (repo_id, changeset_id, pool_id, principal_id, created_at, expires_at)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (repo_id, changeset_id) DO UPDATE SET expires_at = excluded.expires_at WHERE drafts.expires_at < excluded.expires_at`,
		repo[:], id[:], pool[:], c.Principal[:], t, t+draftLife.Microseconds())
	return err
}

// CheckListInput is the input of check_list.
type CheckListInput struct {
	Repo  string `json:"repo"`
	Rev   string `json:"rev"`
	Ref   string `json:"ref,omitempty" jsonschema:"branch: also list its missing checks"`
	WaitS int    `json:"wait_s,omitempty" jsonschema:"wait up to 25 s for a result"`
}

// Check is one row of check_list.
type Check struct {
	Name        string   `json:"name"`
	State       string   `json:"state"`
	Output      string   `json:"output"`
	RequestedAt int64    `json:"requested_at"`
	UpdatedAt   int64    `json:"updated_at"`
	By          *EventBy `json:"by,omitempty"` // who reported
}

// CheckListOutput is the output of check_list.
type CheckListOutput struct {
	ChangesetID format.ID    `json:"changeset_id"`
	GitID       format.GitID `json:"git_id"`
	Checks      []Check      `json:"checks"`
	Missing     []string     `json:"missing,omitzero"` // only with ref
	Ref         string       `json:"-"`
}

func (o CheckListOutput) open() (names []string) {
	for _, c := range o.Checks {
		if c.State == "requested" || c.State == "running" {
			names = append(names, c.Name)
		}
	}
	return names
}

// CheckList is the operation check_list. It holds no database connection while
// it waits.
func (s *Store) CheckList(ctx context.Context, c *access.Caller, in CheckListInput) (out CheckListOutput, err error) {
	if in.WaitS < 0 || in.WaitS > maxWaitS {
		return out, fmt.Errorf("%w: wait_s is 0 to %d", format.ErrInvalid, maxWaitS)
	}
	ref := in.Ref
	if ref != "" {
		if !strings.HasPrefix(ref, "refs/") {
			ref = "refs/heads/" + ref
		}
		if err := format.CheckRefName(ref); err != nil {
			return out, err
		}
	}
	if c == nil {
		return out, fmt.Errorf("%w: sign in first", access.ErrDenied)
	}
	repo, err := s.OpenRepo(ctx, c, in.Repo, "read")
	if err != nil {
		return out, err
	}
	at, err := s.Resolve(ctx, repo, in.Rev)
	if err != nil {
		return out, err
	}
	done := s.events.done()
	wake, forget := s.watch([]format.RowID{repo.Access.ID}) // before the first read
	defer forget()
	end := time.NewTimer(time.Duration(in.WaitS) * time.Second)
	defer end.Stop()
	var waited []string // the open ones of the first read
	for first, timeUp := true, in.WaitS == 0; ; first = false {
		// A token that was revoked during the wait sees nothing more.
		if !first && c.TokenID != (format.RowID{}) {
			if c, err = s.resolveAgain(ctx, c); err != nil {
				return CheckListOutput{}, err
			}
		}
		if out, err = s.readChecks(ctx, c, repo, at.id, ref); err != nil {
			return CheckListOutput{}, err
		}
		open := out.open()
		if first {
			waited = open
		}
		got := slices.ContainsFunc(waited, func(n string) bool { return !slices.Contains(open, n) })
		if timeUp || got || len(open) == 0 {
			return out, nil
		}
		select {
		case <-wake:
		case <-end.C:
			timeUp = true
		case <-done:
			return out, nil
		case <-ctx.Done():
			return CheckListOutput{}, ctx.Err()
		}
	}
}

// resolveAgain reads the token of a caller that waited.
func (s *Store) resolveAgain(ctx context.Context, c *access.Caller) (out *access.Caller, err error) {
	err = s.view(ctx, func(tx *sql.Tx) (err error) {
		out, err = access.Resolve(ctx, tx, access.Credential{TokenID: c.TokenID}, c.Via)
		return err
	})
	return out, err
}

func (s *Store) readChecks(ctx context.Context, c *access.Caller, repo *Repo, id format.ID, ref string) (out CheckListOutput, err error) {
	err = s.view(ctx, func(tx *sql.Tx) error {
		out = CheckListOutput{ChangesetID: id, Checks: []Check{}, Ref: ref}
		r, err := opened(ctx, tx, c, repo.Access.ID.String())
		if err != nil {
			return err
		}
		if ok, err := readable(ctx, tx, r.Pool, r.Access.ID, id); err != nil || !ok {
			return errors.Join(err, noRevisionIf(!ok))
		}
		var git []byte
		if err := tx.QueryRowContext(ctx, `SELECT git_id FROM changesets WHERE pool_id=$1 AND changeset_id=$2`,
			r.Pool[:], id[:]).Scan(&git); err != nil {
			return err
		}
		out.GitID = format.GitID(git)
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		passed := map[string]bool{}
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var row Check
			var lease int64
			var by []byte
			var name sql.NullString
			if err := rows.Scan(&row.Name, &row.State, &row.Output, &row.RequestedAt, &row.UpdatedAt, &lease, &by, &name); err != nil {
				return err
			}
			if row.State == "running" && lease <= t {
				row.State = "requested"
			}
			if by != nil {
				row.By = &EventBy{ID: format.RowID(by), Name: name.String}
			}
			passed[row.Name] = row.State == "pass"
			out.Checks = append(out.Checks, row)
			return nil
		}, `SELECT c.name, c.state, c.output, c.requested_at, c.updated_at, c.lease_until, c.reported_by, p.name
			FROM checks c LEFT JOIN principals p ON p.principal_id=c.reported_by
			WHERE c.repo_id=$1 AND c.changeset_id=$2 ORDER BY c.name`, r.Access.ID[:], id[:]); err != nil {
			return err
		}
		if ref == "" {
			return nil
		}
		need, err := checkNeed(ctx, tx, r.Access.ID, ref)
		if err != nil {
			return err
		}
		out.Missing = []string{}
		for name := range need {
			if !passed[name] {
				out.Missing = append(out.Missing, name)
			}
		}
		slices.Sort(out.Missing)
		return nil
	})
	return out, err
}

// ClaimInput is the input of claim.
type ClaimInput struct {
	Name    string `json:"name"`
	Minutes int    `json:"minutes"`
	WaitS   int    `json:"wait_s,omitempty"`
}

// CheckJob is what a runner gets.
type CheckJob struct {
	Repo        string       `json:"repo"`
	ChangesetID format.ID    `json:"changeset_id"`
	GitID       format.GitID `json:"git_id"`
	Name        string       `json:"name"`
	Attempt     int64        `json:"attempt"`
	LeaseUntil  int64        `json:"lease_until"`
	Tree        string       `json:"tree"` // the path of the tar
}

// ClaimOutput is the output of claim. Job is nil when there is none.
type ClaimOutput struct {
	Job *CheckJob `json:"job"`
}

// claimPause is how long claim waits before it looks again.
var claimPause = time.Second

// Claim is the operation claim: it gives the caller the oldest job of this name
// that it may serve, for a fixed time.
func (s *Store) Claim(ctx context.Context, c *access.Caller, in ClaimInput) (out ClaimOutput, err error) {
	switch {
	case !checkName.MatchString(in.Name):
		return out, fmt.Errorf("%w: name is not the name of a check", format.ErrInvalid)
	case in.Minutes < 1 || in.Minutes > maxClaimMinutes:
		return out, fmt.Errorf("%w: minutes is 1 to %d", format.ErrInvalid, maxClaimMinutes)
	case in.WaitS < 0 || in.WaitS > maxWaitS:
		return out, fmt.Errorf("%w: wait_s is 0 to %d", format.ErrInvalid, maxWaitS)
	case c == nil || c.Anonymous:
		return out, fmt.Errorf("%w: sign in first", access.ErrDenied)
	}
	done := s.events.done()
	end := time.Now().Add(time.Duration(in.WaitS) * time.Second)
	for first := true; ; first = false {
		// Directly before each try: a job must not go to a runner that left.
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if !first && c.TokenID != (format.RowID{}) {
			if c, err = s.resolveAgain(ctx, c); err != nil {
				return out, err
			}
		}
		if out.Job, err = s.claimOnce(ctx, c, in); err != nil || out.Job != nil {
			return out, err
		}
		left := time.Until(end)
		if left <= 0 {
			return out, nil
		}
		select {
		case <-time.After(min(claimPause, left)):
		case <-done:
			return out, nil
		case <-ctx.Done():
			return out, ctx.Err()
		}
	}
}

// claimOnce is steps 3 to 6 of "Claiming a job". The list is read up to three
// times, because other runners take from it too.
func (s *Store) claimOnce(ctx context.Context, c *access.Caller, in ClaimInput) (*CheckJob, error) {
	for range 3 {
		type waiting struct {
			id   format.RowID
			name string
		}
		var repos []waiting
		err := s.view(ctx, func(tx *sql.Tx) error {
			repos = nil
			reporter, err := access.MayReport(ctx, tx, c, in.Name)
			if err != nil {
				return err
			}
			if !reporter.Somewhere() {
				return fmt.Errorf("%w: no right check_report on %s", access.ErrDenied, in.Name)
			}
			t, err := s.clock(ctx, tx)
			if err != nil {
				return err
			}
			var all []waiting
			if err := each(ctx, tx, func(rows *sql.Rows) error {
				var id []byte
				var owner, name string
				err := rows.Scan(&id, &owner, &name)
				if err == nil {
					all = append(all, waiting{format.RowID(id), owner + "/" + name})
				}
				return err
			}, `SELECT c.repo_id, r.owner, r.name FROM checks c JOIN repos r ON r.repo_id = c.repo_id
				WHERE c.name = $1 AND c.state IN ('requested', 'running') AND c.lease_until <= $2 AND c.attempts < 2
				  AND r.mode IN ('normal', 'following')
				GROUP BY c.repo_id, r.owner, r.name ORDER BY MIN(c.requested_at)`, in.Name, t); err != nil {
				return err
			}
			for _, w := range all {
				r, err := findRepo(ctx, tx, w.id.String())
				if err != nil {
					return err
				}
				ok, err := reporter.On(ctx, tx, &r.Access)
				if err != nil {
					return err
				}
				if ok {
					repos = append(repos, w)
				}
			}
			return nil
		})
		if err != nil || len(repos) == 0 {
			return nil, err
		}
		for _, w := range repos {
			job, err := s.take(ctx, c, in, w.id)
			if job != nil {
				job.Repo, job.Tree = w.name, "/v1/repos/"+w.name+"/archive/"+job.ChangesetID.String()+".tar?lfs=true"
			}
			if err != nil || job != nil {
				return job, err
			}
		}
	}
	return nil, nil
}

// take claims the oldest job of a repository. nil: another runner was faster.
// The conditions stand in the outer UPDATE too: PostgreSQL tests them again
// after it waited for another runner.
func (s *Store) take(ctx context.Context, c *access.Caller, in ClaimInput, repo format.RowID) (job *CheckJob, err error) {
	var waited int64
	err = s.update(ctx, func(tx *sql.Tx) error {
		job = nil
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		j := &CheckJob{Name: in.Name, LeaseUntil: t + (time.Duration(in.Minutes) * time.Minute).Microseconds()}
		var id []byte
		var requested int64
		err = tx.QueryRowContext(ctx, `UPDATE checks SET state = 'running', claimed_by = $4, lease_until = $5, attempts = attempts + 1, updated_at = $3
			WHERE repo_id = $1 AND name = $2 AND state IN ('requested', 'running') AND lease_until <= $3 AND attempts < 2
			  AND changeset_id = (SELECT changeset_id FROM checks
			    WHERE repo_id = $1 AND name = $2 AND state IN ('requested', 'running') AND lease_until <= $3 AND attempts < 2
			    ORDER BY requested_at LIMIT 1)
			RETURNING changeset_id, attempts, requested_at`,
			repo[:], in.Name, t, orNull(c.TokenID), j.LeaseUntil).Scan(&id, &j.Attempt, &requested)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		j.ChangesetID = format.ID(id)
		var git []byte
		if err := tx.QueryRowContext(ctx, `SELECT c.git_id FROM changesets c JOIN repos r ON r.pool_id=c.pool_id
			WHERE r.repo_id=$1 AND c.changeset_id=$2`, repo[:], id).Scan(&git); err != nil {
			return err
		}
		j.GitID, job, waited = format.GitID(git), j, t-requested
		return nil
	})
	if err != nil {
		return nil, err
	}
	if job != nil {
		db.CheckWaitSeconds.Observe(float64(waited) / 1e6)
	}
	return job, nil
}

// LoseChecks fails the checks whose second runner is gone too. Every server
// runs it every 10 seconds; two that do so at once write one event.
func (s *Store) LoseChecks(ctx context.Context) error {
	type row struct {
		repo, pool format.RowID
		id         format.ID
		name       string
	}
	var lost []row
	t, err := s.clock(ctx, s.db.Read)
	if err != nil {
		return err
	}
	// Without the first condition on state SQLite does not use the index.
	if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var repo, pool, id []byte
		var r row
		err := rows.Scan(&repo, &pool, &id, &r.name)
		if err == nil {
			r.repo, r.pool, r.id = format.RowID(repo), format.RowID(pool), format.ID(id)
			lost = append(lost, r)
		}
		return err
	}, `SELECT repo_id, pool_id, changeset_id, name FROM checks
		WHERE state IN ('requested', 'running') AND state = 'running' AND attempts >= 2 AND lease_until <= $1`, t); err != nil {
		return err
	}
	for _, r := range lost {
		failed := false
		err := s.update(ctx, func(tx *sql.Tx) error {
			failed = false
			// In any mode: the check of a deleted repository is over too.
			if s.db.Postgres() {
				if _, err := tx.ExecContext(ctx, `SELECT 1 FROM repos WHERE repo_id=$1 FOR NO KEY UPDATE`, r.repo[:]); err != nil {
					return err
				}
			}
			res, err := tx.ExecContext(ctx, `UPDATE checks SET state='fail', output=$5, lease_until=0, updated_at=$4
				WHERE repo_id=$1 AND changeset_id=$2 AND name=$3 AND state='running' AND attempts >= 2 AND lease_until <= $4`,
				r.repo[:], r.id[:], r.name, t, lostOutput)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n == 0 {
				return err
			}
			failed = true
			return s.checkChanged(ctx, tx, r.repo, r.pool, nil, checkEvent{ChangesetID: r.id, Name: r.name, State: "fail"})
		})
		if err != nil {
			return err
		}
		if failed {
			db.Checks.Add(1, "lost")
			s.Wake(r.repo)
		}
	}
	return nil
}

// emptyOutput drops the logs that are older than the events of their results.
func (s *Store) emptyOutput(ctx context.Context) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		t, err := s.clock(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE checks SET output='' WHERE (repo_id, changeset_id, name) IN
			(SELECT repo_id, changeset_id, name FROM checks WHERE output <> '' AND updated_at < $1 ORDER BY updated_at LIMIT $2)`,
			t-outputKept.Microseconds(), emptyBatch)
		return err
	})
}
