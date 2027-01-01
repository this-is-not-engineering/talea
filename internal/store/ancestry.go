package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// The walks over the history that moveRefs and ref_list need (storage.md,
// "Chains and reached").

func positionOf(ctx context.Context, q querier, pool format.RowID, id format.ID) (p position, err error) {
	err = q.QueryRowContext(ctx, `SELECT chain_id, depth FROM changesets WHERE pool_id=$1 AND changeset_id=$2`,
		pool[:], id[:]).Scan(&p.chain, &p.depth)
	return p, err
}

// The first parent of the lowest changeset of a chain.
const belowChain = `WITH low AS MATERIALIZED (SELECT pool_id, changeset_id FROM changesets
  WHERE pool_id=$1 AND chain_id=$2 ORDER BY depth LIMIT 1),
up AS MATERIALIZED (SELECT e.pool_id, e.parent_id FROM low CROSS JOIN changeset_parents e
  WHERE e.pool_id=low.pool_id AND e.changeset_id=low.changeset_id AND e.position=0)
SELECT p.chain_id, p.depth FROM up CROSS JOIN changesets p
WHERE p.pool_id=up.pool_id AND p.changeset_id=up.parent_id`

// down walks the first parents of from, one chain at a time: f gets the highest
// changeset of each chain that the walk meets, until it says stop or the root
// is passed.
func down(ctx context.Context, q querier, pool format.RowID, from position, f func(position) (more bool, err error)) error {
	for p := from; ; {
		more, err := f(p)
		if err != nil || !more {
			return err
		}
		err = q.QueryRowContext(ctx, belowChain, pool[:], p.chain).Scan(&p.chain, &p.depth)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// onFirstParents tells whether old is tip or a first parent of it, at any
// distance.
func onFirstParents(ctx context.Context, q querier, pool format.RowID, old, tip position) (found bool, err error) {
	err = down(ctx, q, pool, tip, func(p position) (bool, error) {
		if p.depth < old.depth {
			return false, nil
		}
		found = p.chain == old.chain
		return !found, nil
	})
	return found, err
}

// The walk stops below the generation of the changeset that is looked for.
const isAncestor = `WITH RECURSIVE a(id) AS (
    SELECT changeset_id FROM changesets WHERE pool_id=$1 AND changeset_id=$2
    UNION SELECT e.parent_id FROM a CROSS JOIN changeset_parents e CROSS JOIN changesets c
      WHERE e.pool_id=$1 AND e.changeset_id=a.id AND c.pool_id=$1 AND c.changeset_id=e.parent_id AND c.generation>=$4)
  SELECT 1 FROM a WHERE id=$3 LIMIT 1`

// contains tells whether id is tip or one of its ancestors, over any parent.
func contains(ctx context.Context, q querier, pool format.RowID, tip, id format.ID) (bool, error) {
	var old, next position
	var generation int64
	err := q.QueryRowContext(ctx, `SELECT chain_id, depth, generation FROM changesets WHERE pool_id=$1 AND changeset_id=$2`,
		pool[:], id[:]).Scan(&old.chain, &old.depth, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if next, err = positionOf(ctx, q, pool, tip); err != nil {
		return false, err
	}
	if ok, err := onFirstParents(ctx, q, pool, old, next); ok || err != nil {
		return ok, err
	}
	var one int
	err = q.QueryRowContext(ctx, isAncestor, pool[:], tip[:], id[:], generation).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Contains tells whether id is tip or one of its ancestors. The caller has
// checked that the repository may show both.
func (s *Store) Contains(ctx context.Context, pool format.RowID, tip, id format.ID) (ok bool, err error) {
	err = s.view(ctx, func(tx *sql.Tx) error {
		if err := s.fixJoins(ctx, tx); err != nil {
			return err
		}
		ok, err = contains(ctx, tx, pool, tip, id)
		return err
	})
	return ok, err
}

// reachOf is advance in memory: how far these tips reach on each chain.
func reachOf(ctx context.Context, tx *sql.Tx, pool format.RowID, todo []position) (map[int64]int64, error) {
	depth := map[int64]int64{}
	_, err := extend(ctx, tx, pool, depth, todo)
	return depth, err
}

// extend adds to have what todo reaches, and gives the ranges that it added.
func extend(ctx context.Context, tx *sql.Tx, pool format.RowID, have map[int64]int64, todo []position) (added []span, err error) {
	for len(todo) > 0 {
		p := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		old := have[p.chain]
		if old >= p.depth {
			continue
		}
		have[p.chain] = p.depth
		added = append(added, span{p.chain, old, p.depth})
		parents, err := parentsOffChain(ctx, tx, pool, span{p.chain, old, p.depth})
		if err != nil {
			return nil, err
		}
		todo = append(todo, parents...)
	}
	return added, nil
}
