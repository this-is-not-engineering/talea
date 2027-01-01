package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// The names of changes (merging.md, "The stable name of a change").

// LandedError refuses a new version of a change that has landed.
type LandedError struct{ As format.ID }

func (e *LandedError) Error() string { return fmt.Sprintf("the change has landed as %s", e.As) }

// naming is what a new draft brings to its name.
type naming struct {
	// before is the changeset that the draft is a new version of; zero: not
	// known. replaces: the caller named it, so a landed change refuses.
	before   format.ID
	replaces bool
	// how is what the server did to make the draft, as in rewrites.
	how    string
	target string // the branch of a push to refs/for; "": unknown
	// taken are the changes that this push has used.
	taken map[[16]byte]bool
}

type inChange struct {
	id     [16]byte
	landed []byte // nil: open
}

func changeOf(ctx context.Context, tx *sql.Tx, repo, pool format.RowID, changeset format.ID) (*inChange, error) {
	var id []byte
	out := &inChange{}
	err := tx.QueryRowContext(ctx, `SELECT c.change_id, c.landed_id FROM change_versions v
		JOIN changes c ON c.repo_id=v.repo_id AND c.change_id=v.change_id
		WHERE v.pool_id=$1 AND v.changeset_id=$2 AND v.repo_id=$3`, pool[:], changeset[:], repo[:]).Scan(&id, &out.landed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.id = [16]byte(id)
	return out, nil
}

// nameChange makes the new draft id a version of a change. The caller holds the
// lock of the pool, so that two calls do not take one label.
func nameChange(ctx context.Context, tx *sql.Tx, repo, pool format.RowID, id format.ID, tail []byte, n naming) error {
	switch have, err := changeOf(ctx, tx, repo, pool, id); {
	case err != nil:
		return err
	case have != nil:
		if n.taken != nil {
			n.taken[have.id] = true
		}
		return nil
	}
	if n.before != (format.ID{}) {
		before, err := changeOf(ctx, tx, repo, pool, n.before)
		switch {
		case err != nil:
			return err
		case before == nil:
		case before.landed == nil:
			return addVersion(ctx, tx, repo, pool, before.id, id, n.taken)
		case n.replaces:
			return &LandedError{format.ID(before.landed)}
		}
	}
	label := format.ChangeLabel(tail)
	if label != "" {
		var open []byte
		err := tx.QueryRowContext(ctx, `SELECT change_id FROM changes WHERE repo_id=$1 AND label=$2 AND target=$3
			AND landed_id IS NULL AND label<>''`, repo[:], label, n.target).Scan(&open)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case n.how != "pick" && n.how != "revert" && n.how != "merge" && !n.taken[[16]byte(open)]:
			return addVersion(ctx, tx, repo, pool, [16]byte(open), id, n.taken)
		default:
			label = "" // the open change keeps it
		}
	}
	var change [16]byte
	rand.Read(change[:])
	if _, err := tx.ExecContext(ctx, `INSERT INTO changes (repo_id, change_id, label, target, versions, created_at)
		VALUES ($1,$2,$3,$4,0,$5)`, repo[:], change[:], label, n.target, now()); err != nil {
		return err
	}
	return addVersion(ctx, tx, repo, pool, change, id, n.taken)
}

func addVersion(ctx context.Context, tx *sql.Tx, repo, pool format.RowID, change [16]byte, id format.ID, taken map[[16]byte]bool) error {
	var version int64
	if err := tx.QueryRowContext(ctx, `UPDATE changes SET versions=versions+1 WHERE repo_id=$1 AND change_id=$2
		RETURNING versions`, repo[:], change[:]).Scan(&version); err != nil {
		return err
	}
	if taken != nil {
		taken[change] = true
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO change_versions (repo_id, change_id, version, changeset_id, pool_id)
		VALUES ($1,$2,$3,$4,$5)`, repo[:], change[:], version, id[:], pool[:])
	return err
}

// Review is a ref refs/for of a push: its last changeset and its branch.
type Review struct {
	Head   format.ID
	Branch string
}

// maxNamed bounds what one push names over all of its refs, because the lock of
// the pool is held. A variable only for the tests.
// shortcut: the rest of a longer push gets no name; name it after the push when
// somebody needs that.
var maxNamed = 1000

// nameReview names the first-parent chain of r.Head above what the branch
// contains or has landed, the oldest first, whether the repository had it
// before or not. left is what the push may still name.
func nameReview(ctx context.Context, tx *sql.Tx, repo, pool format.RowID, r Review, taken map[[16]byte]bool, left *int) error {
	if *left == 0 {
		return nil
	}
	var reach map[int64]int64
	var tip position
	err := tx.QueryRowContext(ctx, `SELECT c.chain_id, c.depth FROM refs r CROSS JOIN changesets c
		WHERE r.repo_id=$1 AND r.name=$2 AND c.pool_id=r.pool_id AND c.changeset_id=r.changeset_id`,
		repo[:], r.Branch).Scan(&tip.chain, &tip.depth)
	switch {
	case errors.Is(err, sql.ErrNoRows): // the first push of a branch
	case err != nil:
		return err
	default:
		if reach, err = reachOf(ctx, tx, pool, []position{tip}); err != nil {
			return err
		}
	}
	type one struct {
		id   format.ID
		tail []byte
	}
	var chain []one
	for id := r.Head; *left > 0; {
		c := one{id: id}
		var at position
		var parent []byte
		if err := tx.QueryRowContext(ctx, `SELECT c.tail, c.chain_id, c.depth, p.parent_id FROM changesets c
			LEFT JOIN changeset_parents p ON p.pool_id=c.pool_id AND p.changeset_id=c.changeset_id AND p.position=0
			WHERE c.pool_id=$1 AND c.changeset_id=$2`, pool[:], id[:]).Scan(&c.tail, &at.chain, &at.depth, &parent); err != nil {
			return err
		}
		if at.depth <= reach[at.chain] {
			break
		}
		// What landed rebased is on the branch under another id.
		var landed position
		switch err := tx.QueryRowContext(ctx, `SELECT c.chain_id, c.depth FROM landed l CROSS JOIN changesets c
			WHERE l.repo_id=$1 AND l.ref=$2 AND l.source_id=$3 AND c.pool_id=$4 AND c.changeset_id=l.landed_id`,
			repo[:], r.Branch, id[:], pool[:]).Scan(&landed.chain, &landed.depth); {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		}
		if landed.depth > 0 && landed.depth <= reach[landed.chain] {
			break
		}
		*left--
		chain = append(chain, c)
		if parent == nil {
			break
		}
		id = format.ID(parent)
	}
	for _, c := range slices.Backward(chain) {
		if err := nameChange(ctx, tx, repo, pool, c.id, c.tail, naming{target: r.Branch, taken: taken}); err != nil {
			return err
		}
	}
	return nil
}

// targets are the two values of changes.target that a move of ref closes: ref
// itself, and the empty one if ref is the default branch.
func (x *mover) targets(ref string) (string, string) {
	if ref == x.repo.DefaultBranch {
		return ref, ""
	}
	return ref, ref
}

// $1 landed, $2 repository, $3 pool, $4 version, $5 and $6 targets
const closeOpenChange = `WITH g AS MATERIALIZED (SELECT change_id FROM change_versions
  WHERE pool_id=$3 AND changeset_id=$4 AND repo_id=$2)
UPDATE changes SET landed_id=$1 WHERE repo_id=$2 AND landed_id IS NULL
  AND target IN ($5,$6) AND change_id IN (SELECT change_id FROM g)`

// closeChange marks the open change of version as landed with landed, if ref is
// its target.
func (x *mover) closeChange(ref string, version, landed format.ID) error {
	a, b := x.targets(ref)
	_, err := x.tx.ExecContext(x.ctx, closeOpenChange,
		landed[:], x.m.Repo[:], x.pool[:], version[:], a, b)
	return err
}

// $1 repository, $2 pool, $3 to $5 the span, $6 and $7 targets. The newest version in
// the span is picked before the update, so no step runs once for each change.
const closeGainedChanges = `WITH s AS MATERIALIZED (SELECT pool_id, changeset_id FROM changesets
  WHERE pool_id=$2 AND chain_id=$3 AND depth>$4 AND depth<=$5),
g AS MATERIALIZED (SELECT v.change_id, v.changeset_id,
  row_number() OVER (PARTITION BY v.change_id ORDER BY v.version DESC) AS newest FROM s CROSS JOIN change_versions v
  WHERE v.pool_id=s.pool_id AND v.changeset_id=s.changeset_id AND v.repo_id=$1)
UPDATE changes SET landed_id=g.changeset_id FROM g
WHERE g.newest=1 AND changes.repo_id=$1 AND changes.change_id=g.change_id AND changes.landed_id IS NULL AND changes.target IN ($6,$7)`

// closeGained closes the changes whose version a move has put on the branch
// ref, also one that another branch reached already.
func (x *mover) closeGained(ref string, cur, next *refTarget) error {
	ctx, tx, repo := x.ctx, x.tx, x.m.Repo
	a, b := x.targets(ref)
	// Most moves have no open change, and then the history is not read.
	var open int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM changes
		WHERE repo_id=$1 AND landed_id IS NULL AND target IN ($2,$3) LIMIT 1) c`, repo[:], a, b).Scan(&open); err != nil || open == 0 {
		return err
	}
	gained, err := x.gained(cur, next)
	if err != nil {
		return err
	}
	for _, r := range gained {
		if _, err := tx.ExecContext(ctx, closeGainedChanges,
			repo[:], x.pool[:], r.chain, r.low, r.high, a, b); err != nil {
			return err
		}
	}
	return nil
}

// gained is what next reaches and cur did not, over every parent. What a
// resolved merge among it brought in is left out, because that has not landed
// (merging.md, "Security"), unless it is on the first-parent chain of next.
func (x *mover) gained(cur, next *refTarget) ([]span, error) {
	ctx, tx, pool := x.ctx, x.tx, x.pool
	tip, err := positionOf(ctx, tx, pool, next.changeset)
	if err != nil {
		return nil, err
	}
	have := map[int64]int64{}
	if cur != nil {
		old, err := positionOf(ctx, tx, pool, cur.changeset)
		if err != nil {
			return nil, err
		}
		if line, err := x.straight(old, tip); line != nil || err != nil {
			return line, err
		}
		// shortcut: a move that brings a merge reads the whole history of the
		// old value under the lock of the pool; stop both walks by generation
		// when that is too slow.
		if have, err = reachOf(ctx, tx, pool, []position{old}); err != nil {
			return nil, err
		}
	}
	gained, err := extend(ctx, tx, pool, have, []position{tip})
	if err != nil {
		return nil, err
	}
	var merges [][2]format.ID // from, onto
	for _, r := range gained {
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var from, onto []byte
			err := rows.Scan(&from, &onto)
			if err == nil {
				merges = append(merges, [2]format.ID{format.ID(from), format.ID(onto)})
			}
			return err
		}, `SELECT w.from_id, w.onto_id FROM changesets s CROSS JOIN rewrites w
			WHERE s.pool_id=$1 AND s.chain_id=$2 AND s.depth>$3 AND s.depth<=$4
			  AND w.pool_id=s.pool_id AND w.changeset_id=s.changeset_id AND w.how='merge' AND w.resolved_files>0`,
			pool[:], r.chain, r.low, r.high); err != nil {
			return nil, err
		}
	}
	if len(merges) == 0 {
		return gained, nil
	}
	line := map[int64]int64{} // how far the first-parent chain goes on each chain
	if err := down(ctx, tx, pool, tip, func(p position) (bool, error) {
		line[p.chain] = p.depth
		return true, nil
	}); err != nil {
		return nil, err
	}
	for _, m := range merges {
		from, err := positionOf(ctx, tx, pool, m[0])
		if err != nil {
			return nil, err
		}
		onto, err := positionOf(ctx, tx, pool, m[1])
		if err != nil {
			return nil, err
		}
		had, err := reachOf(ctx, tx, pool, []position{onto})
		if err != nil {
			return nil, err
		}
		brought, err := extend(ctx, tx, pool, had, []position{from})
		if err != nil {
			return nil, err
		}
		for _, lost := range brought {
			lost.low = max(lost.low, line[lost.chain])
			gained = without(gained, lost)
		}
	}
	return gained, nil
}

// straight is the first-parent chain of tip above old, if old is on it and no
// changeset above old is a merge: a land by rebase or squash. Then this is all
// that tip gained, and the old history is not read. Else nil.
func (x *mover) straight(old, tip position) (line []span, err error) {
	found := false
	if err := down(x.ctx, x.tx, x.pool, tip, func(p position) (bool, error) {
		if p.depth < old.depth {
			return false, nil
		}
		low := int64(0)
		if p.chain == old.chain {
			low, found = old.depth, true
		}
		line = append(line, span{p.chain, low, p.depth})
		return !found, nil
	}); err != nil || !found {
		return nil, err
	}
	for _, r := range line {
		var merges int
		if err := x.tx.QueryRowContext(x.ctx, `SELECT count(*) FROM (SELECT 1 FROM changesets c CROSS JOIN changeset_parents e
			WHERE c.pool_id=$1 AND c.chain_id=$2 AND c.depth>$3 AND c.depth<=$4
			  AND e.pool_id=c.pool_id AND e.changeset_id=c.changeset_id AND e.position=1 LIMIT 1) m`,
			x.pool[:], r.chain, r.low, r.high).Scan(&merges); err != nil || merges > 0 {
			return nil, err
		}
	}
	return line, nil
}

// without takes the range cut out of the ranges.
func without(spans []span, cut span) []span {
	if cut.low >= cut.high {
		return spans
	}
	var out []span
	for _, s := range spans {
		if s.chain != cut.chain || cut.high <= s.low || cut.low >= s.high {
			out = append(out, s)
			continue
		}
		if s.low < cut.low {
			out = append(out, span{s.chain, s.low, cut.low})
		}
		if cut.high < s.high {
			out = append(out, span{s.chain, cut.high, s.high})
		}
	}
	return out
}

// expireChanges deletes the changes whose versions have all gone with their
// drafts, 1,000 at a time.
func (s *Store) expireChanges(ctx context.Context) error {
	for {
		var n int64
		if err := s.update(ctx, func(tx *sql.Tx) (err error) {
			n, err = affected(ctx, tx, `DELETE FROM changes WHERE (repo_id, change_id) IN (SELECT repo_id, change_id FROM changes c
				WHERE NOT EXISTS (SELECT 1 FROM change_versions v WHERE v.repo_id=c.repo_id AND v.change_id=c.change_id) LIMIT $1)`, 1000)
			return err
		}); err != nil || n < 1000 {
			return err
		}
	}
}
