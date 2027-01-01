package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// reached says how far the refs of a repository reach on each chain. All three
// functions that change it run inside the transaction that moves a ref.

// position is one changeset, named by its place.
type position struct{ chain, depth int64 }

// span is the run of one chain with low < depth <= high.
type span struct{ chain, low, high int64 }

// release calls rebuild after this many steps. Only the tests change it.
var releaseLimit = 1000

// MATERIALIZED, here and in the statements that TestStatementsOfAMove lists:
// each step reads the pool at most once for each row before it, whatever
// PostgreSQL expects of it. TestStatementsOfAMove counts that.
const otherChainParents = `WITH span_rows AS MATERIALIZED (SELECT pool_id, changeset_id FROM changesets
  WHERE pool_id=$1 AND chain_id=$2 AND depth>$3 AND depth<=$4),
span_parents AS MATERIALIZED (SELECT e.pool_id, e.parent_id FROM span_rows CROSS JOIN changeset_parents e
  WHERE e.pool_id=span_rows.pool_id AND e.changeset_id=span_rows.changeset_id)
SELECT p.chain_id, max(p.depth) FROM span_parents CROSS JOIN changesets p
WHERE p.pool_id=span_parents.pool_id AND p.changeset_id=span_parents.parent_id AND p.chain_id<>$2
GROUP BY p.chain_id`

const highestHeld = `SELECT c.depth FROM changesets c WHERE c.pool_id=$1 AND c.chain_id=$2 AND c.depth<=$3 AND (
  EXISTS (SELECT 1 FROM refs r WHERE r.pool_id=c.pool_id AND r.changeset_id=c.changeset_id AND r.repo_id=$4)
  OR EXISTS (WITH kids AS MATERIALIZED (SELECT pool_id, changeset_id FROM changeset_parents
      WHERE pool_id=c.pool_id AND parent_id=c.changeset_id),
    kid_rows AS MATERIALIZED (SELECT k.chain_id, k.depth FROM kids CROSS JOIN changesets k
      WHERE k.pool_id=kids.pool_id AND k.changeset_id=kids.changeset_id)
    SELECT 1 FROM kid_rows CROSS JOIN reached h
    WHERE kid_rows.chain_id<>c.chain_id AND h.repo_id=$4 AND h.chain_id=kid_rows.chain_id AND h.depth>=kid_rows.depth))
ORDER BY c.depth DESC LIMIT 1`

const setReached = `INSERT INTO reached (repo_id, chain_id, depth) VALUES ($1,$2,$3)
ON CONFLICT (repo_id, chain_id) DO UPDATE SET depth = excluded.depth`

const dropReached = `DELETE FROM reached WHERE repo_id=$1 AND chain_id=$2`

// reachedDepth is 0 if the repository does not reach the chain.
func reachedDepth(ctx context.Context, tx *sql.Tx, repo format.RowID, chain int64) (int64, error) {
	var d int64
	err := tx.QueryRowContext(ctx, `SELECT depth FROM reached WHERE repo_id=$1 AND chain_id=$2`, repo[:], chain).Scan(&d)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return d, err
}

// fixJoins keeps the written order of the CROSS JOINs on PostgreSQL, to the end
// of the transaction. SQLite does so by itself. Without statistics PostgreSQL
// still starts "highest depth held" at reached, and reads every changeset of the
// reached chains once for each changeset of one chain.
func (s *Store) fixJoins(ctx context.Context, tx *sql.Tx) error {
	if !s.db.Postgres() {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SET LOCAL join_collapse_limit = 1`)
	return err
}

// parentsOffChain is the highest parent on each other chain of the changesets in r.
func parentsOffChain(ctx context.Context, tx *sql.Tx, pool format.RowID, r span) ([]position, error) {
	var out []position
	err := each(ctx, tx, func(rows *sql.Rows) error {
		var p position
		err := rows.Scan(&p.chain, &p.depth)
		out = append(out, p)
		return err
	}, otherChainParents, pool[:], r.chain, r.low, r.high)
	return out, err
}

// advance runs after a ref got a new value. It gives the ranges that it raised.
func (s *Store) advance(ctx context.Context, tx *sql.Tx, pool, repo format.RowID, todo []position) ([]span, error) {
	if err := s.fixJoins(ctx, tx); err != nil {
		return nil, err
	}
	var raised []span
	for len(todo) > 0 {
		p := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		old, err := reachedDepth(ctx, tx, repo, p.chain)
		if err != nil {
			return nil, err
		}
		if old >= p.depth {
			continue
		}
		if _, err := tx.ExecContext(ctx, setReached, repo[:], p.chain, p.depth); err != nil {
			return nil, err
		}
		r := span{p.chain, old, p.depth}
		raised = append(raised, r)
		parents, err := parentsOffChain(ctx, tx, pool, r)
		if err != nil {
			return nil, err
		}
		todo = append(todo, parents...)
	}
	return raised, nil
}

// release runs after a ref left a value; the ref row is already changed. It
// gives the ranges that it lowered.
func (s *Store) release(ctx context.Context, tx *sql.Tx, pool, repo format.RowID, todo []position) ([]span, error) {
	if err := s.fixJoins(ctx, tx); err != nil {
		return nil, err
	}
	var lowered []span
	for steps := 0; len(todo) > 0; steps++ {
		if steps == releaseLimit {
			rest, err := rebuild(ctx, tx, pool, repo)
			return append(lowered, rest...), err
		}
		p := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		depth, err := reachedDepth(ctx, tx, repo, p.chain)
		if err != nil {
			return nil, err
		}
		if depth != p.depth {
			continue // something higher holds it
		}
		var held int64
		err = tx.QueryRowContext(ctx, highestHeld, pool[:], p.chain, p.depth, repo[:]).Scan(&held)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		switch held {
		case p.depth:
			continue
		case 0:
			_, err = tx.ExecContext(ctx, dropReached, repo[:], p.chain)
		default:
			_, err = tx.ExecContext(ctx, setReached, repo[:], p.chain, held)
		}
		if err != nil {
			return nil, err
		}
		r := span{p.chain, held, p.depth}
		lowered = append(lowered, r)
		parents, err := parentsOffChain(ctx, tx, pool, r)
		if err != nil {
			return nil, err
		}
		todo = append(todo, parents...)
	}
	return lowered, nil
}

// rebuild computes reached of a repository in memory from its refs, writes the
// rows that differ and gives the ranges that it lowered.
func rebuild(ctx context.Context, tx *sql.Tx, pool, repo format.RowID) ([]span, error) {
	type changeset struct {
		position
		parents []format.ID
		seen    bool
	}
	all := map[format.ID]*changeset{}
	err := each(ctx, tx, func(rows *sql.Rows) error {
		var id []byte
		c := &changeset{}
		err := rows.Scan(&id, &c.chain, &c.depth)
		if err == nil {
			all[format.ID(id)] = c
		}
		return err
	}, `SELECT changeset_id, chain_id, depth FROM changesets WHERE pool_id=$1`, pool[:])
	if err != nil {
		return nil, err
	}
	err = each(ctx, tx, func(rows *sql.Rows) error {
		var id, parent []byte
		err := rows.Scan(&id, &parent)
		// nil: a create committed after the first read. No ref reaches it.
		if c := all[format.ID(id)]; err == nil && c != nil {
			c.parents = append(c.parents, format.ID(parent))
		}
		return err
	}, `SELECT changeset_id, parent_id FROM changeset_parents WHERE pool_id=$1`, pool[:])
	if err != nil {
		return nil, err
	}
	var todo []format.ID
	err = each(ctx, tx, func(rows *sql.Rows) error {
		var id []byte
		err := rows.Scan(&id)
		if err == nil {
			todo = append(todo, format.ID(id))
		}
		return err
	}, `SELECT changeset_id FROM refs WHERE repo_id=$1`, repo[:])
	if err != nil {
		return nil, err
	}

	want := map[int64]int64{}
	for len(todo) > 0 {
		c := all[todo[len(todo)-1]]
		todo = todo[:len(todo)-1]
		if c.seen {
			continue
		}
		c.seen = true
		want[c.chain] = max(want[c.chain], c.depth)
		todo = append(todo, c.parents...)
	}

	have := map[int64]int64{}
	err = each(ctx, tx, func(rows *sql.Rows) error {
		var p position
		err := rows.Scan(&p.chain, &p.depth)
		have[p.chain] = p.depth
		return err
	}, `SELECT chain_id, depth FROM reached WHERE repo_id=$1`, repo[:])
	if err != nil {
		return nil, err
	}

	var lowered []span
	for chain, old := range have {
		depth := want[chain]
		if depth < old {
			lowered = append(lowered, span{chain, depth, old})
		}
		if depth == 0 {
			if _, err := tx.ExecContext(ctx, dropReached, repo[:], chain); err != nil {
				return nil, err
			}
		}
	}
	for chain, depth := range want {
		if have[chain] != depth {
			if _, err := tx.ExecContext(ctx, setReached, repo[:], chain, depth); err != nil {
				return nil, err
			}
		}
	}
	return lowered, nil
}

const joinChains = `UPDATE changesets SET chain_id=$1 WHERE pool_id=$2 AND chain_id=$3 AND depth<=$4 AND $1<>$3
  AND EXISTS (SELECT 1 FROM changesets c CROSS JOIN changeset_parents e WHERE c.pool_id=$2 AND c.chain_id=$3 AND c.depth=$5
    AND e.pool_id=$2 AND e.changeset_id=c.changeset_id AND e.position=0 AND e.parent_id=$6)
  AND NOT EXISTS (SELECT 1 FROM changesets c WHERE c.pool_id=$2 AND c.chain_id=$1 AND c.depth=$5)
  AND NOT EXISTS (SELECT 1 FROM repos p CROSS JOIN reached h
    WHERE p.pool_id=$2 AND p.repo_id<>$7 AND h.repo_id=p.repo_id AND h.chain_id=$3)`

// join puts the chain of next on the chain of old, the earlier value of a
// branch, if it starts directly on old and no other repository reaches it.
func join(ctx context.Context, tx *sql.Tx, pool, repo format.RowID, old, next format.ID) error {
	var from, to position
	for id, p := range map[format.ID]*position{old: &from, next: &to} {
		err := tx.QueryRowContext(ctx, `SELECT chain_id, depth FROM changesets WHERE pool_id=$1 AND changeset_id=$2`,
			pool[:], id[:]).Scan(&p.chain, &p.depth)
		if err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, joinChains, from.chain, pool[:], to.chain, to.depth, from.depth+1, old[:], repo[:])
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM reached WHERE repo_id=$1 AND chain_id=$2 AND depth<=$3`, repo[:], to.chain, to.depth)
	return err
}
