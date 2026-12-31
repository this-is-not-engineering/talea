package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/fault"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// moveRefs: storage.md, "The storage part of moveRefs", with the check of
// access.md and the rules for names of events.md.

const maxMoves = 1000

// MoveCall is one call of MoveRefs.
type MoveCall struct {
	Repo          format.RowID
	Caller        *access.Caller
	Epoch         int64  // of the home, as this server has it in memory
	Via           string // the word for ref_moves.via
	RequestKey    string // "": none
	Atomic        bool   // one refusal undoes all moves; always true for land and ref_set
	Moves         []Move // at most 1,000, deletions first
	JustStored    []format.ID
	DefaultBranch string // a follow sets it with its last moves; "": it stays
	// Still says in the transaction of the moves whether the job that makes them
	// may still write. nil: the call is no job.
	Still func(*sql.Tx) error
}

// Move is one ref. The ids are those of changesets, or of annotated tags. nil:
// the ref is absent.
type Move struct {
	Ref      string
	Old, New *format.ID
	Force    bool     // New need not contain Old
	Land     *Landing // only for land
}

// Landing is what land brings to a move.
type Landing struct {
	Source      format.ID
	SourceRepo  *format.RowID // nil: this repository
	How         string
	MergedFiles int
	Pairs       []Pair
	Lost        []format.ID // sources in Pairs whose work did not land
	// Planned is, for a dry run, what the changesets change that are not stored.
	Planned map[format.ID][]format.Change
}

// Pair is one entry of the mapping of merging.md.
type Pair struct {
	From format.ID `json:"from"`
	To   format.ID `json:"to"`
}

// Moved is the result for one ref.
type Moved struct {
	MoveNo, EventNo int64 // 0: this ref did not move
	Refused         error // why; in an atomic call only the refused move has it
}

// ErrMoved is "conflict": a ref is not at the value that the caller expected.
var ErrMoved = fmt.Errorf("%w", access.ErrConflict)

// ErrChecksMissing is "checks_missing".
var ErrChecksMissing = errors.New("checks_missing")

// MoveError is why a ref did not move, with the details of the answer.
type MoveError struct {
	Code    error // access.ErrDenied, access.ErrConflict or ErrMoved, format.ErrInvalid, ...
	Message string
	Details map[string]any

	ask *asking // missing checks that the call asks for after its transaction
}

func (e *MoveError) Error() string { return e.Code.Error() + ": " + e.Message }
func (e *MoveError) Unwrap() error { return e.Code }

func noMove(code error, details map[string]any, message string, args ...any) error {
	return &MoveError{Code: code, Message: fmt.Sprintf(message, args...), Details: details}
}

// isRefusal tells an answer about one ref from a failure of the call.
func isRefusal(err error) bool {
	return slices.ContainsFunc([]error{access.ErrDenied, access.ErrNotFound, access.ErrConflict, format.ErrInvalid, ErrChecksMissing},
		func(code error) bool { return errors.Is(err, code) })
}

// RefValue is one side of a move, as events and ref_log show it.
type RefValue struct {
	ChangesetID format.ID     `json:"changeset_id"`
	GitID       *format.GitID `json:"git_id"` // nil: the changeset is deleted
	TagID       *format.ID    `json:"tag_id,omitempty"`
}

// refEvent is the data of an event of the kind "ref".
type refEvent struct {
	Ref    string    `json:"ref"`
	MoveNo int64     `json:"move_no"`
	Old    *RefValue `json:"old"`
	New    *RefValue `json:"new"`
	Forced bool      `json:"forced"`
	Via    string    `json:"via"`
	// Only for land.
	How         string     `json:"how,omitempty"`
	SourceID    *format.ID `json:"source_id,omitempty"`
	MergedFiles *int       `json:"merged_files,omitempty"`
}

// refTarget is what a ref points to, or is to point to.
type refTarget struct {
	changeset format.ID
	tag       *format.ID // set for an annotated tag
	git       format.GitID
}

func (t *refTarget) id() format.ID {
	if t.tag != nil {
		return *t.tag
	}
	return t.changeset
}

func (t *refTarget) value() *RefValue {
	if t == nil {
		return nil
	}
	return &RefValue{ChangesetID: t.changeset, GitID: &t.git, TagID: t.tag}
}

// is tells whether a ref with this value is what the id names.
func is(t *refTarget, id *format.ID) bool {
	if t == nil || id == nil {
		return t == nil && id == nil
	}
	return t.id() == *id
}

// readTarget reads a changeset or an annotated tag of a pool. nil: neither.
func readTarget(ctx context.Context, q querier, pool format.RowID, id format.ID) (*refTarget, error) {
	var git, changeset []byte
	err := q.QueryRowContext(ctx, `SELECT git_id FROM changesets WHERE pool_id=$1 AND changeset_id=$2`, pool[:], id[:]).Scan(&git)
	if err == nil {
		return &refTarget{changeset: id, git: format.GitID(git)}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	err = q.QueryRowContext(ctx, `SELECT git_id, changeset_id FROM tags WHERE pool_id=$1 AND tag_id=$2`, pool[:], id[:]).Scan(&git, &changeset)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &refTarget{changeset: format.ID(changeset), tag: &id, git: format.GitID(git)}, nil
}

// mover is one run of the transaction of moveRefs.
type mover struct {
	s     *Store
	ctx   context.Context
	tx    *sql.Tx
	m     *MoveCall
	pool  format.RowID
	repo  repoRow
	epoch int64 // of the home, as the database has it
	just  map[format.ID]bool
	out   []Moved

	wrote    bool  // an event was written
	freeHand *bool // see job

	same   map[*Move]bool // see sameAsSources
	retest []string       // passed on the source only: see testTip
}

// MoveRefs is the only function that changes refs. An error refuses the whole
// call. After a move the caller calls syncCopy with the last event number.
func (s *Store) MoveRefs(ctx context.Context, m MoveCall) ([]Moved, error) {
	switch {
	case m.Caller == nil || m.Caller.Anonymous:
		return nil, fmt.Errorf("%w: sign in first", access.ErrDenied)
	case len(m.Moves) > maxMoves:
		return nil, fmt.Errorf("%w: one call moves at most %d refs", format.ErrInvalid, maxMoves)
	case len(m.RequestKey) > 255 || !isText(m.RequestKey):
		return nil, fmt.Errorf("%w: request_key is at most 255 bytes of text", format.ErrInvalid)
	}
	var x *mover
	var err error
	// Step 1 begins again if a split moved the repository to another pool.
	for try := 0; ; try++ {
		var pool format.RowID
		if pool, err = poolOf(ctx, s.db.Read, m.Repo); err != nil {
			return nil, err
		}
		var same map[*Move]bool
		if same, err = s.sameAsSources(ctx, pool, &m); err != nil {
			return nil, err
		}
		err = s.db.Retry(ctx, func() error {
			return s.db.Tx(ctx, func(tx *sql.Tx) error {
				x = s.mover(ctx, tx, &m, pool)
				x.same = same
				if err := x.run(); err != nil {
					return err
				}
				if x.wrote {
					fault.Point("move.in_tx")
				}
				return nil
			})
		})
		if try == 5 || !errors.Is(err, errStale) {
			break
		}
	}
	if x == nil {
		return nil, err
	}
	if err == nil || isRefusal(err) {
		for _, moved := range x.out {
			var refused *MoveError
			if errors.As(moved.Refused, &refused) && refused.ask != nil {
				// The move stays refused; a failure to ask shows in not_requested.
				_ = s.askMissing(ctx, &m, refused)
			}
		}
	}
	if err != nil {
		for i := range x.out {
			x.out[i] = Moved{Refused: x.out[i].Refused}
		}
		return x.out, err
	}
	if x.wrote {
		fault.Point("move.committed")
		s.Wake(m.Repo)
	}
	return x.out, nil
}

// CheckMove is the dry run of land: it gives the error that MoveRefs would give
// now for the one move of m, and writes nothing. planned are the changesets that
// the call would add on top of New, highest first; they need not be stored.
func (s *Store) CheckMove(ctx context.Context, m MoveCall, planned []access.Step) error {
	if m.Caller == nil || m.Caller.Anonymous || len(m.Moves) != 1 {
		return fmt.Errorf("%w: sign in first, and name one move", access.ErrDenied)
	}
	pool, err := poolOf(ctx, s.db.Read, m.Repo)
	if err != nil {
		return err
	}
	same, err := s.sameAsSources(ctx, pool, &m)
	if err != nil {
		return err
	}
	return s.view(ctx, func(tx *sql.Tx) error {
		x := s.mover(ctx, tx, &m, pool)
		x.same = same
		if err := x.open(false); err != nil {
			return err
		}
		if err := x.checkCall(); err != nil {
			return err
		}
		_, _, err := x.check(&m.Moves[0], planned)
		return err
	})
}

func (s *Store) mover(ctx context.Context, tx *sql.Tx, m *MoveCall, pool format.RowID) *mover {
	x := &mover{s: s, ctx: ctx, tx: tx, m: m, pool: pool, just: map[format.ID]bool{}, out: make([]Moved, len(m.Moves))}
	for _, id := range m.JustStored {
		x.just[id] = true
	}
	return x
}

// open is step 1: it locks the pool, then the repository and its home
// (servers.md, "Writing as the home"). On SQLite the transaction is the lock.
// write is false for CheckMove, which takes none.
func (x *mover) open(write bool) error {
	lock := `SELECT r.pool_id, h.epoch FROM repos r JOIN homes h ON h.repo_id=r.repo_id WHERE r.repo_id=$1`
	if write && x.s.db.Postgres() {
		if _, err := x.tx.ExecContext(x.ctx, `SELECT 1 FROM pools WHERE pool_id=$1 FOR NO KEY UPDATE`, x.pool[:]); err != nil {
			return err
		}
		lock += ` FOR NO KEY UPDATE`
	}
	var pool []byte
	err := x.tx.QueryRowContext(x.ctx, lock, x.m.Repo[:]).Scan(&pool, &x.epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return noRepo()
	}
	if err != nil {
		return err
	}
	if format.RowID(pool) != x.pool {
		return errStale
	}
	if x.repo, err = findRepo(x.ctx, x.tx, x.m.Repo.String()); err != nil {
		return err
	}
	return x.s.fixJoins(x.ctx, x.tx)
}

// checkCall is the start of step 3: the epoch and the mode refuse the whole
// call.
func (x *mover) checkCall() error {
	if x.epoch != x.m.Epoch {
		return ErrNotHome
	}
	mode, via := x.repo.Mode, x.m.Via
	switch {
	case mode == "deleted" || mode == "purging":
		return noRepo()
	case mode == "archived", mode == "following" && via != "follow":
		return noMove(access.ErrDenied, map[string]any{"reason": mode}, "the repository is %s", mode)
	case mode != "following" && via == "follow":
		return noMove(access.ErrDenied, map[string]any{"reason": mode}, "the repository does not follow another one now")
	case mode == "removing":
		if err := x.landsInRemoval(); err != nil {
			return err
		}
		if x.m.Still != nil {
			return x.m.Still(x.tx)
		}
	case x.m.Still != nil:
		return x.m.Still(x.tx)
	}
	return nil
}

func (x *mover) run() error {
	if err := x.open(true); err != nil {
		return err
	}
	hadBranch := true
	if x.m.Via == "git" || x.m.Via == "import" {
		var n int
		if err := x.tx.QueryRowContext(x.ctx, `SELECT count(*) FROM refs WHERE repo_id=$1 AND name>'refs/heads/' AND name<'refs/heads0'`,
			x.m.Repo[:]).Scan(&n); err != nil {
			return err
		}
		hadBranch = n > 0
	}
	checked := false
	for i := range x.m.Moves {
		mv := &x.m.Moves[i]
		if x.m.RequestKey != "" { // step 2
			earlier, err := requested(x.ctx, x.tx, x.pool, x.m.Repo, x.m.Caller, x.m.RequestKey, mv.Ref)
			if err != nil {
				if err := x.refuse(i, err); err != nil {
					return err
				}
				continue
			}
			if earlier != nil {
				x.out[i] = Moved{MoveNo: earlier.MoveNo, EventNo: earlier.EventNo}
				continue
			}
		}
		if !checked {
			if err := x.checkCall(); err != nil {
				return err
			}
			checked = true
		}
		cur, next, err := x.check(mv, nil) // steps 3 to 5
		if err != nil {
			if err := x.refuse(i, err); err != nil {
				return err
			}
			continue
		}
		if x.repo.Mode == "removing" && next != nil {
			if err := x.holdsRemoved(next.changeset); err != nil {
				if err := x.refuse(i, err); err != nil {
					return err
				}
				continue
			}
		}
		// The LFS objects of what lands from a fork with its own ids: after the
		// path rules, before the ref makes it readable here.
		if mv.Land != nil && mv.Land.SourceRepo != nil && next != nil {
			if err := giveObjects(x.ctx, x.tx, x.m.Caller, x.pool, x.m.Repo, *mv.Land.SourceRepo, next.changeset); err != nil {
				return err
			}
		}
		if err := x.apply(mv, cur, next, &x.out[i]); err != nil { // steps 6 to 11
			return err
		}
	}
	if x.m.DefaultBranch != "" { // only these two bring one, also without a move
		if x.m.Via != "follow" && (x.m.Via != "import" || hadBranch) {
			return fmt.Errorf("%w: only a follow, or an import into a repository without a branch, sets the default branch with its moves", format.ErrInvalid)
		}
		if err := x.checkCall(); err != nil {
			return err
		}
		if err := access.Require(x.ctx, x.tx, x.m.Caller, access.Ask{Right: "import"}, &x.repo.Access, x.repo.Name); err != nil {
			return err
		}
	}
	return x.defaultBranch(hadBranch)
}

// refuse leaves one ref out, or returns the error that ends the call.
func (x *mover) refuse(i int, err error) error {
	if !isRefusal(err) {
		return err
	}
	x.out[i].Refused = err
	if x.m.Atomic {
		return err
	}
	return nil
}

// job tells whether this is a follow, or an import into a repository where
// nobody has moved a ref: then the right import is all that is asked for.
func (x *mover) job() (bool, error) {
	if x.m.Via == "follow" { // checkCall has seen the mode
		return true, nil
	}
	if x.m.Via != "import" {
		return false, nil
	}
	if x.freeHand == nil {
		var n int
		if err := x.tx.QueryRowContext(x.ctx, `SELECT count(*) FROM (SELECT 1 FROM ref_moves
			WHERE repo_id=$1 AND via NOT IN ('import','follow','fork') LIMIT 1) m`, x.m.Repo[:]).Scan(&n); err != nil {
			return false, err
		}
		free := n == 0
		x.freeHand = &free
	}
	return *x.freeHand, nil
}

// current is the value of a ref now. nil: absent.
func (x *mover) current(ref string) (*refTarget, error) {
	var changeset, tag []byte
	err := x.tx.QueryRowContext(x.ctx, `SELECT changeset_id, tag_id FROM refs WHERE repo_id=$1 AND name=$2`,
		x.m.Repo[:], ref).Scan(&changeset, &tag)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	id := format.ID(changeset)
	if tag != nil {
		id = format.ID(tag)
	}
	return readTarget(x.ctx, x.tx, x.pool, id)
}

// check is steps 3 to 5 for one ref. It writes nothing. The expected value is
// compared first: the walks of the rules start from it.
func (x *mover) check(mv *Move, planned []access.Step) (cur, next *refTarget, err error) {
	ctx, tx, repo := x.ctx, x.tx, &x.repo.Access
	if err = format.CheckRefName(mv.Ref); err != nil {
		return nil, nil, err
	}
	tag := strings.HasPrefix(mv.Ref, "refs/tags/")
	job, err := x.job()
	if err != nil {
		return nil, nil, err
	}
	ask := access.Ask{Right: "land", Arg: mv.Ref}
	if job {
		ask = access.Ask{Right: "import"}
	}
	if err = access.Require(ctx, tx, x.m.Caller, ask, repo, x.repo.Name); err != nil {
		return nil, nil, err
	}
	if cur, err = x.current(mv.Ref); err != nil {
		return nil, nil, err
	}
	if !is(cur, mv.Old) {
		var now any
		if cur != nil {
			now = cur.id()
		}
		return nil, nil, noMove(ErrMoved, map[string]any{"current": now}, "%s is not at the expected value", mv.Ref)
	}
	if is(cur, mv.New) && len(planned) == 0 {
		return cur, cur, nil // nothing to move
	}
	if mv.New != nil {
		if next, err = x.newValue(mv); err != nil {
			return nil, nil, err
		}
		if !tag && next.tag != nil {
			return nil, nil, noMove(format.ErrInvalid, nil, "a branch cannot point to a tag object")
		}
		if cur == nil {
			if err = x.freeName(mv.Ref); err != nil {
				return nil, nil, err
			}
		}
	}
	if job {
		return cur, next, nil
	}
	switch {
	case tag && cur != nil && next != nil:
		return nil, nil, noMove(access.ErrDenied, nil, "%s: a tag is created once and never moved", mv.Ref)
	case tag && next == nil:
		if err = access.Require(ctx, tx, x.m.Caller, access.Ask{Right: "repo_admin"}, repo, x.repo.Name); err != nil {
			return nil, nil, err
		}
	case !tag && next == nil && mv.Ref == x.repo.DefaultBranch:
		return nil, nil, noMove(access.ErrDenied, nil, "%s is the default branch and cannot be deleted", mv.Ref)
	}
	protected, err := access.Protected(ctx, tx, repo.ID, mv.Ref)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case protected:
		err = x.checkProtected(mv.Ref, cur, next, planned)
	case !tag && cur != nil && next != nil && !mv.Force:
		var ok bool
		if ok, err = contains(ctx, tx, x.pool, next.changeset, cur.changeset); err == nil && !ok {
			err = noMove(access.ErrConflict, nil, "%s: the new value does not contain the old one; run git pull --rebase, or force it", mv.Ref)
		}
	}
	if err == nil && next != nil {
		head := next.changeset
		if len(planned) > 0 {
			head = planned[0].Changeset
		}
		err = x.gate(mv, head)
	}
	if err != nil {
		return nil, nil, err
	}
	return cur, next, nil
}

// newValue is step 4: the ref may point to the value if this repository can
// read it, or the source that the caller named, or this call has stored it.
func (x *mover) newValue(mv *Move) (*refTarget, error) {
	unknown := noParent()
	next, err := readTarget(x.ctx, x.tx, x.pool, *mv.New)
	if err != nil {
		return nil, err
	}
	if next == nil {
		return nil, unknown
	}
	if x.just[*mv.New] {
		return next, nil
	}
	ok, err := readable(x.ctx, x.tx, x.pool, x.m.Repo, *mv.New)
	if err != nil {
		return nil, err
	}
	if !ok && mv.Land != nil && mv.Land.SourceRepo != nil {
		source, err := findRepo(x.ctx, x.tx, mv.Land.SourceRepo.String())
		if err != nil {
			return nil, err
		}
		if source.Pool != x.pool || source.Mode == "deleted" || source.Mode == "purging" {
			return nil, unknown
		}
		answer, err := access.May(x.ctx, x.tx, x.m.Caller, access.Ask{Right: "read"}, &source.Access)
		if err != nil {
			return nil, err
		}
		if answer == access.Yes {
			if ok, err = readable(x.ctx, x.tx, x.pool, source.Access.ID, *mv.New); err != nil {
				return nil, err
			}
		}
	}
	if !ok {
		return nil, unknown
	}
	return next, nil
}

// freeName refuses a name inside a name: the git copy cannot hold a and a/b.
// The deletions of the call come first, so they are gone by now.
func (x *mover) freeName(name string) error {
	var other string
	taken := func(stmt string, args ...any) error {
		err := x.tx.QueryRowContext(x.ctx, stmt, append([]any{x.m.Repo[:]}, args...)...).Scan(&other)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return noMove(access.ErrConflict, nil, "%s cannot exist beside %s", name, other)
	}
	// Above the third part there is only refs/heads or refs/tags.
	for p := name; strings.Count(p, "/") > 2; {
		p = p[:strings.LastIndexByte(p, '/')]
		if err := taken(`SELECT name FROM refs WHERE repo_id=$1 AND name=$2`, p); err != nil {
			return err
		}
	}
	// '0' is the byte after '/'.
	return taken(`SELECT name FROM refs WHERE repo_id=$1 AND name>$2 AND name<$3 LIMIT 1`, name+"/", name+"0")
}

// checkProtected is steps 6 to 8 of "The check in moveRefs" (access.md).
func (x *mover) checkProtected(ref string, cur, next *refTarget, planned []access.Step) error {
	ctx, tx := x.ctx, x.tx
	if next == nil {
		return noMove(access.ErrDenied, nil, "%s is protected and cannot be deleted", ref)
	}
	tip, err := positionOf(ctx, tx, x.pool, next.changeset)
	if err != nil {
		return err
	}
	var old *position
	if cur != nil {
		p, err := positionOf(ctx, tx, x.pool, cur.changeset)
		if err != nil {
			return err
		}
		ok, err := onFirstParents(ctx, tx, x.pool, p, tip)
		if err != nil {
			return err
		}
		if !ok {
			return noMove(access.ErrConflict, nil, "%s is protected and the new value does not have the old one as a first parent; run git pull --rebase", ref)
		}
		old = &p
	}
	// Without a path rule and a scope nothing can refuse a path, and the
	// history is not read.
	if len(x.m.Caller.Layers) == 0 {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM path_rules WHERE repo_id=$1`, x.m.Repo[:]).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
	}
	steps, err := x.steps(old, tip)
	if err != nil {
		return err
	}
	refusal, err := access.PathsAllowed(ctx, tx, x.m.Caller, &x.repo.Access, ref, cur == nil, append(slices.Clip(planned), steps...))
	if err != nil || refusal == nil {
		return err
	}
	details := map[string]any{"path": string(refusal.Path)}
	if refusal.Changeset != (format.ID{}) {
		details["changeset_id"] = refusal.Changeset
	}
	if len(refusal.Groups) == 0 {
		return noMove(access.ErrDenied, details, "the token does not allow land of %q on %s", refusal.Path, ref)
	}
	details["groups"] = refusal.Groups
	return noMove(access.ErrDenied, details, "only %s may change %q on %s", strings.Join(refusal.Groups, ", "), refusal.Path, ref)
}

// steps are the changesets on the first-parent chain of tip, down to old, with
// their paths. A new ref: down to the first one that a protected ref reaches.
func (x *mover) steps(old *position, tip position) ([]access.Step, error) {
	ctx, tx := x.ctx, x.tx
	var reach map[int64]int64
	if old == nil {
		var patterns []string
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var p string
			err := rows.Scan(&p)
			patterns = append(patterns, p)
			return err
		}, `SELECT pattern FROM ref_rules WHERE repo_id=$1 UNION SELECT pattern FROM path_rules WHERE repo_id=$1`, x.m.Repo[:]); err != nil {
			return nil, err
		}
		var tips []position
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var name string
			var p position
			err := rows.Scan(&name, &p.chain, &p.depth)
			if err == nil && slices.ContainsFunc(patterns, func(m string) bool { return access.Match(m, name) }) {
				tips = append(tips, p)
			}
			return err
		}, `SELECT r.name, c.chain_id, c.depth FROM refs r CROSS JOIN changesets c
			WHERE r.repo_id=$1 AND c.pool_id=r.pool_id AND c.changeset_id=r.changeset_id`, x.m.Repo[:]); err != nil {
			return nil, err
		}
		var err error
		if reach, err = reachOf(ctx, tx, x.pool, tips); err != nil {
			return nil, err
		}
	}
	var steps []access.Step
	err := down(ctx, tx, x.pool, tip, func(p position) (bool, error) {
		low, last := int64(0), false
		switch {
		case old != nil && p.chain == old.chain:
			low, last = old.depth, true
		case old == nil && reach[p.chain] > 0:
			low, last = min(reach[p.chain], p.depth), true
		}
		err := each(ctx, tx, func(rows *sql.Rows) error {
			var id, path []byte
			if err := rows.Scan(&id, &path); err != nil {
				return err
			}
			if n := len(steps); n == 0 || steps[n-1].Changeset != format.ID(id) {
				steps = append(steps, access.Step{Changeset: format.ID(id)})
			}
			steps[len(steps)-1].Paths = append(steps[len(steps)-1].Paths, path)
			return nil
		}, `SELECT c.changeset_id, f.path FROM changesets c CROSS JOIN changeset_files f
			WHERE c.pool_id=$1 AND c.chain_id=$2 AND c.depth>$3 AND c.depth<=$4
			  AND f.pool_id=c.pool_id AND f.changeset_id=c.changeset_id
			ORDER BY c.depth DESC, f.path`, x.pool[:], p.chain, low, p.depth)
		return !last, err
	})
	return steps, err
}

// apply is steps 6 to 11 for a ref that passed the check.
func (x *mover) apply(mv *Move, cur, next *refTarget, out *Moved) error {
	ctx, tx, m := x.ctx, x.tx, x.m
	repo := m.Repo[:]
	if is(cur, mv.New) {
		// land with nothing left to add: the sources landed with what is there.
		if mv.Land == nil || cur == nil {
			return nil
		}
		var moveNo int64
		if err := tx.QueryRowContext(ctx, `SELECT move_no FROM refs WHERE repo_id=$1 AND name=$2`, repo, mv.Ref).Scan(&moveNo); err != nil {
			return err
		}
		return x.landed(mv, cur.changeset, moveNo)
	}

	// Step 6. Only a ref that passed takes a number, so the numbers have no gap.
	var moveNo int64
	if err := tx.QueryRowContext(ctx, `UPDATE repos SET move_no=move_no+1 WHERE repo_id=$1 RETURNING move_no`, repo).Scan(&moveNo); err != nil {
		return err
	}
	var err error
	var oldID, oldTag, newID, newTag []byte
	if cur != nil {
		oldID = cur.changeset[:]
		if cur.tag != nil {
			oldTag = cur.tag[:]
		}
	}
	if next != nil {
		newID = next.changeset[:]
		if next.tag != nil {
			newTag = next.tag[:]
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO refs (repo_id, name, pool_id, changeset_id, tag_id, move_no) VALUES ($1,$2,$3,$4,$5,$6)
			ON CONFLICT (repo_id, name) DO UPDATE SET changeset_id=excluded.changeset_id, tag_id=excluded.tag_id, move_no=excluded.move_no`,
			repo, mv.Ref, x.pool[:], newID, newTag, moveNo)
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM refs WHERE repo_id=$1 AND name=$2`, repo, mv.Ref)
	}
	if err != nil {
		return err
	}

	// Step 7.
	if cur != nil && next != nil && cur.changeset != next.changeset && strings.HasPrefix(mv.Ref, "refs/heads/") {
		if err := join(ctx, tx, x.pool, m.Repo, cur.changeset, next.changeset); err != nil {
			return err
		}
	}
	var raised, lowered []span
	for _, side := range []struct {
		t     *refTarget
		spans *[]span
		walk  func(context.Context, *sql.Tx, format.RowID, format.RowID, []position) ([]span, error)
	}{{next, &raised, x.s.advance}, {cur, &lowered, x.s.release}} {
		if side.t == nil {
			continue
		}
		p, err := positionOf(ctx, tx, x.pool, side.t.changeset)
		if err != nil {
			return err
		}
		if *side.spans, err = side.walk(ctx, tx, x.pool, m.Repo, []position{p}); err != nil {
			return err
		}
	}

	// Step 8. What is on a branch now is no draft; what left one is, for 14 days.
	if next != nil && strings.HasPrefix(mv.Ref, "refs/heads/") {
		if err := x.closeGained(mv.Ref, cur, next); err != nil {
			return err
		}
	}
	for _, r := range raised {
		if _, err := tx.ExecContext(ctx, dropGainedDrafts,
			repo, x.pool[:], r.chain, r.low, r.high); err != nil {
			return err
		}
	}
	t := now()
	for _, r := range lowered {
		if _, err := tx.ExecContext(ctx, `INSERT INTO drafts (repo_id, changeset_id, pool_id, principal_id, created_at, expires_at)
			SELECT $1, changeset_id, pool_id, NULL, $2, $3 FROM changesets WHERE pool_id=$4 AND chain_id=$5 AND depth>$6 AND depth<=$7
			ON CONFLICT (repo_id, changeset_id) DO UPDATE SET expires_at = excluded.expires_at WHERE drafts.expires_at < excluded.expires_at`,
			repo, t, t+draftLife.Microseconds(), x.pool[:], r.chain, r.low, r.high); err != nil {
			return err
		}
	}

	// Step 9.
	forced := false
	if cur != nil && next != nil {
		ok, err := contains(ctx, tx, x.pool, next.changeset, cur.changeset)
		if err != nil {
			return err
		}
		forced = !ok
	}
	c := m.Caller
	var actingFor, key any
	if c.Label != "" {
		actingFor = c.Label
	}
	if m.RequestKey != "" {
		key = m.RequestKey
	}
	var forcedNumber int64
	if forced {
		forcedNumber = 1
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO ref_moves (repo_id, move_no, ref, old_id, new_id, old_tag_id, new_tag_id,
		forced, principal_id, token_id, acting_for, launched_by, via, request_key, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		repo, moveNo, mv.Ref, oldID, newID, oldTag, newTag, forcedNumber, c.Principal[:], orNull(c.TokenID), actingFor,
		orNull(c.Launcher), m.Via, key, t); err != nil {
		return err
	}

	data := refEvent{Ref: mv.Ref, MoveNo: moveNo, Old: cur.value(), New: next.value(), Forced: forced, Via: m.Via}
	if mv.Land != nil && next != nil { // step 10
		if err := x.landed(mv, next.changeset, moveNo); err != nil {
			return err
		}
		data.How, data.SourceID, data.MergedFiles = mv.Land.How, &mv.Land.Source, &mv.Land.MergedFiles
	}
	eventNo, err := x.s.AppendEvent(ctx, tx, m.Repo, "ref", &moveNo, &c.Principal, data) // step 11
	if err != nil {
		return err
	}
	x.wrote = true
	*out = Moved{MoveNo: moveNo, EventNo: eventNo}
	if mv.Land != nil && next != nil {
		return x.testTip(cur, next, mv.Land.Source)
	}
	return nil
}

// landed is step 10: it records where each source of the move landed, and
// where each changeset landed that the source was rewritten from, so that any
// earlier version of a change answers (merging.md, "How land works", step 9).
// A result with a resolution counts for its own id only.
func (x *mover) landed(mv *Move, tip format.ID, moveNo int64) error {
	ctx, tx, repo := x.ctx, x.tx, x.m.Repo
	other := repo // the rewrites of a source in a fork are in the fork
	if mv.Land.SourceRepo != nil {
		other = *mv.Land.SourceRepo
	}
	for _, pair := range mv.Land.Pairs {
		if slices.Contains(mv.Land.Lost, pair.From) {
			continue
		}
		seen := map[format.ID]bool{pair.From: true}
		for todo := []format.ID{pair.From}; len(todo) > 0; {
			source := todo[len(todo)-1]
			todo = todo[:len(todo)-1]
			var was []byte
			err := tx.QueryRowContext(ctx, `SELECT landed_id FROM landed WHERE repo_id=$1 AND ref=$2 AND source_id=$3`,
				repo[:], mv.Ref, source[:]).Scan(&was)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			keep := false
			if err == nil {
				if keep, err = contains(ctx, tx, x.pool, tip, format.ID(was)); err != nil {
					return err
				}
			}
			if !keep {
				if _, err := tx.ExecContext(ctx, `INSERT INTO landed (repo_id, ref, source_id, landed_id, move_no) VALUES ($1,$2,$3,$4,$5)
					ON CONFLICT (repo_id, ref, source_id) DO UPDATE SET landed_id=excluded.landed_id, move_no=excluded.move_no`,
					repo[:], mv.Ref, source[:], pair.To[:], moveNo); err != nil {
					return err
				}
			}
			// An earlier version that was squashed away is not on the branch.
			if err := x.closeChange(mv.Ref, source, pair.To); err != nil {
				return err
			}
			if err := each(ctx, tx, func(rows *sql.Rows) error {
				var from []byte
				err := rows.Scan(&from)
				if err == nil && !seen[format.ID(from)] {
					seen[format.ID(from)] = true
					todo = append(todo, format.ID(from))
				}
				return err
			}, `SELECT from_id FROM rewrites WHERE pool_id=$1 AND changeset_id=$2 AND repo_id IN ($3,$4)
				AND how IN ('rebase','merge','squash') AND resolved_files=0`, x.pool[:], source[:], repo[:], other[:]); err != nil {
				return err
			}
		}
	}
	return nil
}

// LandCandidates gives the drafts that an earlier land of source has made on
// this tip for the same caller, newest first (merging.md, "How land works",
// step 4). Only land's own count: a draft of changeset_combine can hold a
// resolution that this call did not ask for.
func (s *Store) LandCandidates(ctx context.Context, repo format.RowID, c *access.Caller, source, onto format.ID, how string) (ids []format.ID, err error) {
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			ids = append(ids, format.ID(id))
		}
		return err
	}, `SELECT w.changeset_id FROM rewrites w CROSS JOIN drafts d CROSS JOIN origins o
		WHERE w.repo_id=$1 AND w.from_id=$2 AND w.onto_id=$3 AND w.how=$4
		  AND d.repo_id=w.repo_id AND d.changeset_id=w.changeset_id AND d.expires_at>$5
		  AND o.pool_id=w.pool_id AND o.changeset_id=w.changeset_id AND o.repo_id=w.repo_id
		  AND o.principal_id=$6 AND o.via='land' AND o.launched_by IS NOT DISTINCT FROM $7
		ORDER BY d.created_at DESC, w.changeset_id`,
		repo[:], source[:], onto[:], how, now(), c.Principal[:], orNull(c.Launcher))
	return ids, err
}

// Earlier is the move that a request_key has made already.
type Earlier struct {
	MoveNo, EventNo int64      // EventNo is 0 when the event is gone
	Old, New        *format.ID // the changeset, or the tag; nil: absent
}

// Requested is step 2: the move of this ref that the caller made with this key,
// if the ref still contains its result. nil: there is none. A dropped result,
// or the key of another starter of a shared identity, is invalid.
func (s *Store) Requested(ctx context.Context, repo format.RowID, c *access.Caller, key, ref string) (out *Earlier, err error) {
	pool, err := poolOf(ctx, s.db.Read, repo)
	if err != nil {
		return nil, err
	}
	err = s.view(ctx, func(tx *sql.Tx) error {
		if err := s.fixJoins(ctx, tx); err != nil {
			return err
		}
		out, err = requested(ctx, tx, pool, repo, c, key, ref)
		return err
	})
	return out, err
}

func requested(ctx context.Context, tx *sql.Tx, pool, repo format.RowID, c *access.Caller, key, ref string) (*Earlier, error) {
	var moveNo int64
	var oldID, newID, oldTag, newTag, launcher []byte
	err := tx.QueryRowContext(ctx, `SELECT move_no, old_id, new_id, old_tag_id, new_tag_id, launched_by FROM ref_moves
		WHERE repo_id=$1 AND principal_id=$2 AND request_key=$3 AND ref=$4`, repo[:], c.Principal[:], key, ref).
		Scan(&moveNo, &oldID, &newID, &oldTag, &newTag, &launcher)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var by format.RowID
	copy(by[:], launcher)
	if by != c.Launcher {
		return nil, noMove(format.ErrInvalid, map[string]any{"reason": "request_key"}, "another starter used this request_key")
	}
	dropped := noMove(format.ErrInvalid, map[string]any{"reason": "request_key"}, "what this request_key moved %s to is gone; send a new key", ref)
	var now, tag []byte
	err = tx.QueryRowContext(ctx, `SELECT changeset_id, tag_id FROM refs WHERE repo_id=$1 AND name=$2`, repo[:], ref).Scan(&now, &tag)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	switch {
	case newID == nil || now == nil:
		if newID != nil || now != nil {
			return nil, dropped
		}
	case newTag != nil:
		if !bytes.Equal(newTag, tag) {
			return nil, dropped
		}
	default:
		ok, err := contains(ctx, tx, pool, format.ID(now), format.ID(newID))
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, dropped
		}
	}
	e := &Earlier{MoveNo: moveNo, Old: EitherID(oldTag, oldID), New: EitherID(newTag, newID)}
	err = tx.QueryRowContext(ctx, `SELECT event_no FROM events WHERE repo_id=$1 AND move_no=$2 ORDER BY event_no DESC LIMIT 1`,
		repo[:], moveNo).Scan(&e.EventNo)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return e, err
}

// EitherID is the tag of a side of a move, else its changeset. nil: absent.
func EitherID(tag, changeset []byte) *format.ID {
	for _, b := range [][]byte{tag, changeset} {
		if b != nil {
			id := format.ID(b)
			return &id
		}
	}
	return nil
}

// defaultBranch sets the default branch of a follow, or of a first push that
// did not bring the one that is set (events.md).
func (x *mover) defaultBranch(hadBranch bool) error {
	ctx, tx, repo, old := x.ctx, x.tx, x.m.Repo, x.repo.DefaultBranch
	name, first := x.m.DefaultBranch, false
	// An import's counts only when the branch came.
	if x.m.Via == "import" && name != "" {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM refs WHERE repo_id=$1 AND name=$2`, repo[:], name).Scan(&n); err != nil {
			return err
		}
		if first = n > 0; !first {
			name = ""
		}
	}
	if name == "" && !hadBranch && x.wrote {
		var branches []string
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var b string
			err := rows.Scan(&b)
			branches = append(branches, b)
			return err
		}, `SELECT name FROM refs WHERE repo_id=$1 AND name>'refs/heads/' AND name<'refs/heads0'`, repo[:]); err != nil {
			return err
		}
		switch {
		case slices.Contains(branches, old):
		case slices.Contains(branches, "refs/heads/master"):
			name, first = "refs/heads/master", true
		case len(branches) == 1:
			name, first = branches[0], true
		}
	}
	if name == "" || name == old {
		return nil
	}
	if err := format.CheckRefName(name); err != nil || !strings.HasPrefix(name, "refs/heads/") {
		return fmt.Errorf("%w: the default branch is a branch, refs/heads/…", format.ErrInvalid)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repos SET default_branch=$2 WHERE repo_id=$1`, repo[:], name); err != nil {
		return err
	}
	if first { // the protecting rule moves with it
		if _, err := tx.ExecContext(ctx, `DELETE FROM ref_rules WHERE repo_id=$1 AND pattern=$2 AND check_name=''`, repo[:], old); err != nil {
			return err
		}
	}
	// A new default branch is protected, as that of a new repository is.
	if _, err := tx.ExecContext(ctx, `INSERT INTO ref_rules (repo_id, pattern, check_name, on_result, created_by, created_at)
		VALUES ($1,$2,'',0,$3,$4) ON CONFLICT (repo_id, pattern, check_name) DO NOTHING`, repo[:], name, x.m.Caller.Principal[:], now()); err != nil {
		return err
	}
	x.wrote = true
	_, err := x.s.AppendEvent(ctx, tx, repo, "repo", nil, &x.m.Caller.Principal,
		map[string]any{"change": "default_branch", "from": old, "to": name})
	return err
}

// landsInRemoval: while a removal is open only land and ref_set move, and not in
// a repository that followed or was archived before.
func (x *mover) landsInRemoval() error {
	var n int
	if x.m.Via == "land" || x.m.Via == "ref_set" {
		if err := x.tx.QueryRowContext(x.ctx, `SELECT count(*) FROM removal_repos p CROSS JOIN removals r
			WHERE r.removal_id=p.removal_id AND p.repo_id=$1 AND r.state IN ('blocked','running')
			AND p.old_mode IN ('following','archived')`, x.m.Repo[:]).Scan(&n); err != nil || n == 0 {
			return err
		}
	}
	return fmt.Errorf("%w: a removal is running", db.ErrUnavailable)
}

// holdsRemoved looks at the changesets that are new on a branch: one of them may
// name what is being removed (removal.md, "When things fail").
func (x *mover) holdsRemoved(tip format.ID) error {
	for todo, seen := []format.ID{tip}, map[format.ID]bool{tip: true}; len(todo) > 0; {
		at := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		var old, named int
		if err := x.tx.QueryRowContext(x.ctx, `SELECT count(*) FROM reached h CROSS JOIN changesets c
			WHERE h.repo_id=$1 AND c.pool_id=$2 AND c.changeset_id=$3 AND h.chain_id=c.chain_id AND h.depth>=c.depth`,
			x.m.Repo[:], x.pool[:], at[:]).Scan(&old); err != nil {
			return err
		}
		if old > 0 {
			continue
		}
		if err := x.tx.QueryRowContext(x.ctx, `SELECT count(*) FROM removal_targets t CROSS JOIN removals r
			WHERE r.removal_id=t.removal_id AND r.state IN ('blocked','running') AND t.pool_id=$1
			AND (t.kind IN ('changeset','tail') AND t.target_id=$2 OR t.kind IN ('content','lfs') AND t.target_id IN
			  (SELECT content_id FROM changeset_files WHERE pool_id=$1 AND changeset_id=$2 AND content_id IS NOT NULL))`,
			x.pool[:], at[:]).Scan(&named); err != nil {
			return err
		}
		if named > 0 {
			return fmt.Errorf("%w: this names data that is being removed", db.ErrUnavailable)
		}
		if err := each(x.ctx, x.tx, func(rows *sql.Rows) error {
			var b []byte
			err := rows.Scan(&b)
			if err == nil && !seen[format.ID(b)] {
				seen[format.ID(b)] = true
				todo = append(todo, format.ID(b))
			}
			return err
		}, `SELECT parent_id FROM changeset_parents WHERE pool_id=$1 AND changeset_id=$2`, x.pool[:], at[:]); err != nil {
			return err
		}
	}
	return nil
}

// what a move raised is on a branch, so it is no draft
const dropGainedDrafts = `WITH s AS MATERIALIZED (SELECT changeset_id FROM changesets
  WHERE pool_id=$2 AND chain_id=$3 AND depth>$4 AND depth<=$5)
DELETE FROM drafts WHERE repo_id=$1 AND changeset_id IN (SELECT changeset_id FROM s)`
