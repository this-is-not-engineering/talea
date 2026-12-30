package store

// The rows of the outgoing mirror and of follow_switch (events.md, "The switch"
// and "Phase B: one run"). The runs are in gitcopy.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// maxOverwrite is how many refs one follow_run may replace.
const maxOverwrite = 1000

// MirrorJobKey and SwitchJobKey are the keys of the jobs of a repository.
func MirrorJobKey(repo format.RowID) string { return "mirror/" + repo.String() }
func SwitchJobKey(repo format.RowID) string { return "follow_switch/" + repo.String() }

// ErrStillWritten: a ref moved here between the comparison with the forge and
// the end of a switch.
var ErrStillWritten = errors.New("a ref moved during the switch")

// lockRepo takes the row lock of moveRefs. On SQLite the transaction is it.
func (s *Store) lockRepo(ctx context.Context, tx *sql.Tx, repo format.RowID) error {
	if !s.db.Postgres() {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT 1 FROM repos WHERE repo_id=$1 FOR NO KEY UPDATE`, repo[:])
	return err
}

// newJob replaces the job of this key: an earlier one that still runs may not
// end this one.
func (s *Store) newJob(ctx context.Context, tx *sql.Tx, key, kind string, repo format.RowID, payload any) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE job_key=$1`, key); err != nil {
		return err
	}
	return s.AddJob(ctx, tx, key, kind, repo, payload, 0)
}

// MirrorPayload is the payload of the job of a mirror: what follow_run allows
// the next push to replace.
type MirrorPayload struct {
	Overwrite []Overwrite `json:"overwrite,omitempty"`
}

// mirrorRun is follow_run for the direction out.
func (s *Store) mirrorRun(ctx context.Context, tx *sql.Tx, repo repoRow, f Follow, overwrite []Overwrite) error {
	id := repo.Access.ID
	switch {
	case repo.Mode == "removing":
		return fmt.Errorf("%w: a removal is running", db.ErrUnavailable)
	case repo.Mode != "normal" && repo.Mode != "archived":
		return fmt.Errorf("%w: the repository is %s", access.ErrConflict, repo.Mode)
	}
	// One query for each, inside the write transaction.
	if len(overwrite) > maxOverwrite {
		return fmt.Errorf("%w: overwrite has at most %d refs", format.ErrInvalid, maxOverwrite)
	}
	seen := map[string]bool{}
	for _, o := range overwrite {
		if seen[o.Ref] {
			return fmt.Errorf("%w: overwrite names %s twice", format.ErrInvalid, o.Ref)
		}
		seen[o.Ref] = true
		var git format.GitID
		if !strings.HasPrefix(o.Ref, "refs/heads/") && !strings.HasPrefix(o.Ref, "refs/tags/") || format.CheckRefName(o.Ref) != nil ||
			o.Found != "" && git.UnmarshalText([]byte(o.Found)) != nil {
			return fmt.Errorf(`%w: overwrite is a list of {"ref","found"}, found being a git id or ""`, format.ErrInvalid)
		}
		var had int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM ref_moves WHERE repo_id=$1 AND ref=$2 LIMIT 1) m`,
			id[:], o.Ref).Scan(&had); err != nil {
			return err
		}
		if had == 0 {
			return fmt.Errorf("%w: this repository never had %s: a mirror leaves it alone", format.ErrInvalid, o.Ref)
		}
	}
	if f.State == "stopped" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE job_key=$1`, MirrorJobKey(id)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE follows SET state='running', problem=$2, failures=0 WHERE repo_id=$1`,
			id[:], keepSwitch(f.Problem, nil)); err != nil {
			return err
		}
	}
	if err := s.due(ctx, tx, MirrorJobKey(id), "mirror", id, 0); err != nil {
		return err
	}
	if len(overwrite) == 0 {
		return nil
	}
	payload, err := json.Marshal(MirrorPayload{overwrite})
	if err != nil {
		return err
	}
	// A list that no run has used is not replaced: its caller was told that it
	// is taken.
	var waits string
	if err := tx.QueryRowContext(ctx, `SELECT payload FROM jobs WHERE job_key=$1`, MirrorJobKey(id)).Scan(&waits); err != nil {
		return err
	}
	if waits != "{}" && waits != string(payload) {
		return fmt.Errorf("%w: an earlier overwrite waits for its run: try again after it", access.ErrConflict)
	}
	_, err = tx.ExecContext(ctx, `UPDATE jobs SET payload=$2 WHERE job_key=$1`, MirrorJobKey(id), string(payload))
	return err
}

// MirrorUsed forgets what follow_run allowed, once a run has pushed with it. A
// later follow_run keeps its own.
func (s *Store) MirrorUsed(ctx context.Context, j *Job) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE jobs SET payload='{}' WHERE job_key=$1 AND payload=$2`, j.Key, string(j.Payload))
		return err
	})
}

// keepSwitch is follows.problem with the new problem and the word of the last
// switch, which stays until the next one. nil: none.
func keepSwitch(old []byte, next []byte) any {
	var was, now map[string]json.RawMessage
	if json.Unmarshal(old, &was) != nil || was["switch"] == nil {
		if next == nil {
			return nil
		}
		return string(next)
	}
	if next == nil || json.Unmarshal(next, &now) != nil {
		now = map[string]json.RawMessage{}
	}
	now["switch"] = was["switch"]
	b, err := json.Marshal(now)
	if err != nil { // of what was just read
		return string(next)
	}
	return string(b)
}

// MirrorRef is what moved on one ref since the forge last had it. A git id ""
// is an absent ref.
type MirrorRef struct {
	Ref    string
	Expect string          // before the first move
	Known  bool            // false: the changeset of Expect is gone
	Want   string          // after the last one
	Given  map[string]bool // every value that a move gave it
	At     int64           // when the last one was made
}

// MirrorMoves gives the refs that moved after the move number after, up to upTo:
// the last move that the git copy has.
func (s *Store) MirrorMoves(ctx context.Context, repo format.RowID, after int64) (upTo int64, refs []*MirrorRef, err error) {
	pool, err := poolOf(ctx, s.db.Read, repo)
	if err != nil {
		return 0, nil, err
	}
	err = s.view(ctx, func(tx *sql.Tx) error {
		refs = nil
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT MIN(e.move_no)-1 FROM events e
			  WHERE e.repo_id=r.repo_id AND e.event_no>r.event_shown AND e.move_no IS NOT NULL), r.move_no)
			FROM repos r WHERE r.repo_id=$1`, repo[:]).Scan(&upTo); err != nil {
			return err
		}
		at := map[string]*MirrorRef{}
		return each(ctx, tx, func(rows *sql.Rows) error {
			var name string
			var oldID, newID, oldGit, newGit []byte
			var made int64
			if err := rows.Scan(&name, &oldID, &newID, &oldGit, &newGit, &made); err != nil {
				return err
			}
			hexOf := func(git []byte) string {
				if git == nil {
					return ""
				}
				return format.GitID(git).String()
			}
			m := at[name]
			if m == nil {
				m = &MirrorRef{Ref: name, Expect: hexOf(oldGit), Known: oldID == nil || oldGit != nil, Given: map[string]bool{}}
				at[name], refs = m, append(refs, m)
			}
			m.Want, m.At = hexOf(newGit), made
			m.Given[m.Want] = true
			return nil
		}, `SELECT m.ref, m.old_id, m.new_id,
			CASE WHEN m.old_tag_id IS NULL THEN oc.git_id ELSE ot.git_id END,
			CASE WHEN m.new_tag_id IS NULL THEN nc.git_id ELSE nt.git_id END, m.created_at
			FROM ref_moves m
			LEFT JOIN changesets oc ON oc.pool_id=$4 AND oc.changeset_id=m.old_id
			LEFT JOIN tags ot ON ot.pool_id=$4 AND ot.tag_id=m.old_tag_id
			LEFT JOIN changesets nc ON nc.pool_id=$4 AND nc.changeset_id=m.new_id
			LEFT JOIN tags nt ON nt.pool_id=$4 AND nt.tag_id=m.new_tag_id
			WHERE m.repo_id=$1 AND m.move_no>$2 AND m.move_no<=$3 ORDER BY m.move_no`, repo[:], after, upTo, pool[:])
	})
	return upTo, refs, err
}

// HasObjects says whether the repository was given an LFS object.
func (s *Store) HasObjects(ctx context.Context, repo format.RowID) (bool, error) {
	var n int
	err := s.db.Read.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM lfs_objects WHERE repo_id=$1 LIMIT 1) o`, repo[:]).Scan(&n)
	return n > 0, err
}

// PointedObjects gives the LFS objects of the repository that the pointers among
// these git objects name. Other ids are passed over.
func (s *Store) PointedObjects(ctx context.Context, repo format.RowID, ids []format.GitID) (out []MissingObject, err error) {
	pool, err := poolOf(ctx, s.db.Read, repo)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	args := []any{repo[:], pool[:]}
	var in []byte
	for _, id := range ids {
		args = append(args, id[:])
		in = strconv.AppendInt(append(in, ",$"...), int64(len(args)), 10)
	}
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var o MissingObject
		var oid []byte
		if err := rows.Scan(&oid, &o.Size); err != nil {
			return err
		}
		o.OID = format.ID(oid)
		out = append(out, o)
		return nil
	}, `SELECT DISTINCT o.oid, b.size FROM contents c
		JOIN lfs_pointers p ON p.pool_id=c.pool_id AND p.content_id=c.content_id
		JOIN lfs_objects o ON o.repo_id=$1 AND o.oid=p.oid
		JOIN contents b ON b.pool_id=c.pool_id AND b.content_id=o.oid
		WHERE c.pool_id=$2 AND c.git_id IN (`+string(in[1:])+`)`, args...)
	return out, err
}

// MoveNo is repos.move_no.
func (s *Store) MoveNo(ctx context.Context, repo format.RowID) (n int64, err error) {
	err = s.db.Read.QueryRowContext(ctx, `SELECT move_no FROM repos WHERE repo_id=$1`, repo[:]).Scan(&n)
	return n, err
}

// FollowSwitchInput is the input of follow_switch.
type FollowSwitchInput struct {
	Repo       string            `json:"repo"`
	Direction  string            `json:"direction"`
	Credential *ImportCredential `json:"credential,omitempty"`
}

// SwitchPayload is the payload of the job of follow_switch.
type SwitchPayload struct {
	Direction  string `json:"direction"`
	Credential []byte `json:"credential,omitempty"` // encrypted; nil: that of the row
	Hook       []byte `json:"hook,omitempty"`       // the hash of the token, for 'in'
}

// FollowSwitch is follow_switch: the state becomes switching and a job does the
// rest. For the direction in it returns the token of the new hook.
func (s *Store) FollowSwitch(ctx context.Context, c *access.Caller, in FollowSwitchInput, key []byte) (out Follow, token string, err error) {
	switch {
	case in.Direction != "in" && in.Direction != "out":
		return Follow{}, "", fmt.Errorf(`%w: direction is "in" or "out"`, format.ErrInvalid)
	case in.Credential != nil && !goodCredential(*in.Credential):
		return Follow{}, "", fmt.Errorf("%w: credential is a user and a password", format.ErrInvalid)
	}
	var id format.RowID
	err = s.update(ctx, func(tx *sql.Tx) error {
		repo, err := s.followRepo(ctx, tx, c, in.Repo, true, "import", "repo_admin")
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
		if repo.Mode == "removing" {
			return fmt.Errorf("%w: a removal is running", db.ErrUnavailable)
		}
		if err := underRemoval(ctx, tx, id); err != nil {
			return err
		}
		from := map[string]string{"in": "normal", "out": "following"}[in.Direction]
		switch {
		case f.State == "switching":
			return fmt.Errorf("%w: the follow is switching its direction", access.ErrConflict)
		case f.Direction == in.Direction:
			return fmt.Errorf("%w: the direction is %q already", access.ErrConflict, in.Direction)
		case f.State == "stopped":
			return fmt.Errorf("%w: the follow is stopped: follow_run starts it again", access.ErrConflict)
		case repo.Mode == "archived":
			return noMove(access.ErrDenied, map[string]any{"reason": repo.Mode}, "the repository is %s", repo.Mode)
		case repo.Mode != from:
			return fmt.Errorf("%w: the repository is %s", access.ErrConflict, repo.Mode)
		}
		p := SwitchPayload{Direction: in.Direction}
		if in.Credential != nil {
			if p.Credential, err = sealCredential(key, id, f.URL, *in.Credential); err != nil {
				return err
			}
		}
		if in.Direction == "in" {
			token, p.Hook = newHook()
		}
		var problem map[string]json.RawMessage
		var next []byte
		if json.Unmarshal(f.Problem, &problem) == nil {
			delete(problem, "switch")
			if len(problem) > 0 {
				if next, err = json.Marshal(problem); err != nil {
					return err
				}
			}
		}
		var stored any
		if next != nil {
			stored = string(next)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE follows SET state='switching', problem=$2 WHERE repo_id=$1`, id[:], stored); err != nil {
			return err
		}
		if err := s.newJob(ctx, tx, SwitchJobKey(id), "follow_switch", id, p); err != nil {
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

// newHook makes the token of an incoming hook and the hash that is kept.
func newHook() (string, []byte) {
	var b [32]byte
	rand.Read(b[:])
	token := base64.RawURLEncoding.EncodeToString(b[:])
	hash := sha256.Sum256([]byte(token))
	return token, hash[:]
}

// SwitchFollowing is step 1 of the way back: the mode becomes following while
// the direction is still out. After a crash it is that already.
func (s *Store) SwitchFollowing(ctx context.Context, j *Job, by format.RowID, created, epoch int64) error {
	err := s.update(ctx, func(tx *sql.Tx) error {
		if err := s.lockRepo(ctx, tx, j.Repo); err != nil {
			return err
		}
		var mode string
		if err := tx.QueryRowContext(ctx, `SELECT mode FROM repos WHERE repo_id=$1`, j.Repo[:]).Scan(&mode); err != nil {
			return err
		}
		if mode == "normal" {
			if err := s.setMode(ctx, tx, j.Repo, by, "normal", "following"); err != nil {
				return err
			}
		}
		return FollowCheck(ctx, tx, j, created, epoch)
	})
	if err == nil {
		s.Wake(j.Repo)
	}
	return err
}

// SwitchDone is the last step of a switch. moveNo is repos.move_no as it was
// when the forge and this repository were compared; skipped is the JSON list of
// the refs that were left out, or nil.
func (s *Store) SwitchDone(ctx context.Context, j *Job, by format.RowID, created, epoch, moveNo int64, p SwitchPayload, skipped []byte) error {
	err := s.update(ctx, func(tx *sql.Tx) error {
		if err := s.lockRepo(ctx, tx, j.Repo); err != nil {
			return err
		}
		if err := FollowCheck(ctx, tx, j, created, epoch); err != nil {
			return err
		}
		var now_ int64
		if err := tx.QueryRowContext(ctx, `SELECT move_no FROM repos WHERE repo_id=$1`, j.Repo[:]).Scan(&now_); err != nil {
			return err
		}
		if now_ != moveNo {
			return ErrStillWritten
		}
		var credential, list any
		if p.Credential != nil {
			credential = p.Credential
		}
		if skipped != nil {
			list = string(skipped)
		}
		pushed, gone, kind, key := moveNo, FollowJobKey(j.Repo), "mirror", MirrorJobKey(j.Repo)
		if p.Direction == "in" {
			pushed, gone, kind, key = 0, MirrorJobKey(j.Repo), "follow", FollowJobKey(j.Repo)
		}
		var hook any
		if p.Hook != nil {
			hook = p.Hook
		}
		if _, err := tx.ExecContext(ctx, `UPDATE follows SET direction=$2, state='running', problem=NULL, failures=0,
			pushed_move=$3, hook_hash=$4, credential=COALESCE($5, credential), skipped=COALESCE(CAST($6 AS TEXT), skipped),
			last_try_at=0, last_ok_at=$7 WHERE repo_id=$1`, j.Repo[:], p.Direction, pushed, hook, credential, list, now()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE job_key=$1`, gone); err != nil {
			return err
		}
		if err := s.newJob(ctx, tx, key, kind, j.Repo, struct{}{}); err != nil {
			return err
		}
		if p.Direction == "out" {
			return s.setMode(ctx, tx, j.Repo, by, "following", "normal")
		}
		return nil
	})
	if err == nil {
		s.Wake(j.Repo)
	}
	return err
}

// SwitchGiveUp ends a switch that cannot go on: the direction stays as it was,
// the repository takes writes again if it took them before, and problem.switch
// says why.
func (s *Store) SwitchGiveUp(ctx context.Context, repo, by format.RowID, created int64, problem []byte) error {
	err := s.update(ctx, func(tx *sql.Tx) error {
		if err := s.lockRepo(ctx, tx, repo); err != nil {
			return err
		}
		var direction, state, mode string
		var old sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT f.direction, f.state, f.problem, r.mode FROM follows f
			JOIN repos r ON r.repo_id=f.repo_id WHERE f.repo_id=$1 AND f.created_at=$2`, repo[:], created).
			Scan(&direction, &state, &old, &mode)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if mode == "following" && direction == "out" {
			if err := s.setMode(ctx, tx, repo, by, "following", "normal"); err != nil {
				return err
			}
		}
		var all map[string]json.RawMessage
		if json.Unmarshal([]byte(old.String), &all) != nil || all == nil {
			all = map[string]json.RawMessage{}
		}
		all["switch"] = problem
		b, err := json.Marshal(all)
		if err != nil {
			return err
		}
		if state == "switching" {
			state = "running"
			key, kind := FollowJobKey(repo), "follow"
			if direction == "out" {
				key, kind = MirrorJobKey(repo), "mirror"
			}
			if err := s.due(ctx, tx, key, kind, repo, 0); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE follows SET state=$2, problem=$3 WHERE repo_id=$1`, repo[:], state, string(b))
		return err
	})
	if err == nil {
		s.Wake(repo)
	}
	return err
}

// SetCredential makes a run use another encrypted credential than the row has.
func (r *FollowRow) SetCredential(sealed []byte) { r.sealed = sealed }
