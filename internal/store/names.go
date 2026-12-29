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

// maxNamed bounds what one ref of a push names, because the lock of the pool is
// held. A variable only for the tests.
var maxNamed = 1000

// nameReview names the first-parent chain of r.Head above what the branch
// contains, the oldest first, whether the repository had it before or not.
func nameReview(ctx context.Context, tx *sql.Tx, repo, pool format.RowID, r Review, taken map[[16]byte]bool) error {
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
	for id := r.Head; len(chain) < maxNamed; {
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

// closeChange marks the open change of version as landed with landed, if ref is
// its target.
func (x *mover) closeChange(ref string, version, landed format.ID) error {
	a, b := x.targets(ref)
	_, err := x.tx.ExecContext(x.ctx, `UPDATE changes SET landed_id=$1 WHERE repo_id=$2 AND landed_id IS NULL
		AND target IN ($5,$6)
		AND change_id IN (SELECT change_id FROM change_versions WHERE pool_id=$3 AND changeset_id=$4 AND repo_id=$2)`,
		landed[:], x.m.Repo[:], x.pool[:], version[:], a, b)
	return err
}

// closeGained closes the changes whose version a move has put on the branch
// ref: what no ref reached before, and the first-parent chain down to the old
// value, which another branch may have reached already.
func (x *mover) closeGained(ref string, cur, next *refTarget, raised []span) error {
	ctx, tx, repo := x.ctx, x.tx, x.m.Repo
	a, b := x.targets(ref)
	// Most moves have no open change, and then the history is not read.
	// shortcut: this reads every change of the repository; an index of the open
	// ones by target when that is too slow.
	var open int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM changes
		WHERE repo_id=$1 AND landed_id IS NULL AND target IN ($2,$3) LIMIT 1) c`, repo[:], a, b).Scan(&open); err != nil || open == 0 {
		return err
	}
	gained := slices.Clip(raised)
	if cur != nil {
		old, err := positionOf(ctx, tx, x.pool, cur.changeset)
		if err != nil {
			return err
		}
		tip, err := positionOf(ctx, tx, x.pool, next.changeset)
		if err != nil {
			return err
		}
		if err := down(ctx, tx, x.pool, tip, func(p position) (bool, error) {
			low := int64(0)
			if p.chain == old.chain {
				low = old.depth
			}
			gained = append(gained, span{p.chain, low, p.depth})
			return p.chain != old.chain, nil
		}); err != nil {
			return err
		}
	}
	for _, r := range gained {
		if _, err := tx.ExecContext(ctx, `UPDATE changes SET landed_id=(SELECT v.changeset_id FROM change_versions v
			JOIN changesets s ON s.pool_id=v.pool_id AND s.changeset_id=v.changeset_id
			WHERE v.repo_id=changes.repo_id AND v.change_id=changes.change_id AND s.chain_id=$3 AND s.depth>$4 AND s.depth<=$5
			ORDER BY v.version DESC LIMIT 1)
			WHERE repo_id=$1 AND landed_id IS NULL AND target IN ($6,$7) AND change_id IN (SELECT v.change_id FROM changesets s
			JOIN change_versions v ON v.pool_id=s.pool_id AND v.changeset_id=s.changeset_id AND v.repo_id=$1
			WHERE s.pool_id=$2 AND s.chain_id=$3 AND s.depth>$4 AND s.depth<=$5)`,
			repo[:], x.pool[:], r.chain, r.low, r.high, a, b); err != nil {
			return err
		}
	}
	return nil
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
