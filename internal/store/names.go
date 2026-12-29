package store

import (
	"cmp"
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

// nameReview names the changesets of a push that stand under r.Head, the oldest
// first. added are those that the repository did not have.
func nameReview(ctx context.Context, tx *sql.Tx, repo, pool format.RowID, r Review, added map[format.ID]bool,
	taken map[[16]byte]bool) error {
	type one struct {
		id         format.ID
		tail       []byte
		generation int64
	}
	var chain []one
	seen := map[format.ID]bool{}
	for todo := []format.ID{r.Head}; len(todo) > 0; {
		id := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[id] || !added[id] {
			continue
		}
		seen[id] = true
		c := one{id: id}
		if err := tx.QueryRowContext(ctx, `SELECT tail, generation FROM changesets WHERE pool_id=$1 AND changeset_id=$2`,
			pool[:], id[:]).Scan(&c.tail, &c.generation); err != nil {
			return err
		}
		chain = append(chain, c)
		if err := each(ctx, tx, func(rows *sql.Rows) error {
			var parent []byte
			err := rows.Scan(&parent)
			if err == nil {
				todo = append(todo, format.ID(parent))
			}
			return err
		}, `SELECT parent_id FROM changeset_parents WHERE pool_id=$1 AND changeset_id=$2 ORDER BY position`,
			pool[:], id[:]); err != nil {
			return err
		}
	}
	slices.SortFunc(chain, func(a, b one) int {
		return cmp.Or(cmp.Compare(a.generation, b.generation), slices.Compare(a.id[:], b.id[:]))
	})
	for _, c := range chain {
		if err := nameChange(ctx, tx, repo, pool, c.id, c.tail, naming{target: r.Branch, taken: taken}); err != nil {
			return err
		}
	}
	return nil
}

// closeChange marks the open change of version as landed with landed.
func closeChange(ctx context.Context, tx *sql.Tx, repo, pool format.RowID, version, landed format.ID) error {
	_, err := tx.ExecContext(ctx, `UPDATE changes SET landed_id=$1 WHERE repo_id=$2 AND landed_id IS NULL
		AND change_id IN (SELECT change_id FROM change_versions WHERE pool_id=$3 AND changeset_id=$4 AND repo_id=$2)`,
		landed[:], repo[:], pool[:], version[:])
	return err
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
