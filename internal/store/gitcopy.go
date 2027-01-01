package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/format"
)

// What the git copy asks: the objects of a pool by their git ids, and what a
// repository may show of them (git-side.md, "Reads"). The caller of the
// functions that take a pool has the id from a ref or from Reachable.

// GitCommit is what the git copy needs of one changeset, without its text.
type GitCommit struct {
	ID      format.ID
	Git     format.GitID
	Tree    format.ID    // the root directory
	GitTree format.GitID // the tree line of the commit
	Parents []Parent     // first parent first
}

// GitCommit reads one changeset of a pool.
func (s *Store) GitCommit(ctx context.Context, pool format.RowID, id format.ID) (*GitCommit, error) {
	c := &GitCommit{ID: id}
	var git, tree, gitTree []byte
	err := s.db.Read.QueryRowContext(ctx, `SELECT c.git_id, c.tree_id, COALESCE(c.git_tree_fix, t.git_id)
		FROM changesets c CROSS JOIN trees t
		WHERE c.pool_id=$1 AND c.changeset_id=$2 AND t.pool_id=c.pool_id AND t.tree_id=c.tree_id`, pool[:], id[:]).Scan(&git, &tree, &gitTree)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noRevision()
	}
	if err != nil {
		return nil, err
	}
	c.Git, c.Tree, c.GitTree = format.GitID(git), format.ID(tree), format.GitID(gitTree)
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id, git []byte
		err := rows.Scan(&id, &git)
		if err == nil {
			c.Parents = append(c.Parents, Parent{format.ID(id), format.GitID(git)})
		}
		return err
	}, `SELECT p.changeset_id, p.git_id FROM changeset_parents e CROSS JOIN changesets p
		WHERE e.pool_id=$1 AND e.changeset_id=$2 AND p.pool_id=e.pool_id AND p.changeset_id=e.parent_id ORDER BY e.position`,
		pool[:], id[:])
	return c, err
}

// GitTag is one annotated tag and what it points to.
type GitTag struct {
	Git, TargetGit format.GitID
	Target         format.ID // a changeset, or a tag if Kind says so
	Kind           format.TargetKind
}

// GitTag reads one annotated tag of a pool.
func (s *Store) GitTag(ctx context.Context, pool format.RowID, id format.ID) (*GitTag, error) {
	var git, changeset, tag, targetGit []byte
	err := s.db.Read.QueryRowContext(ctx, `SELECT t.git_id, t.changeset_id, t.target_tag_id, COALESCE(g.git_id, c.git_id)
		FROM tags t CROSS JOIN changesets c LEFT JOIN tags g ON g.pool_id=t.pool_id AND g.tag_id=t.target_tag_id
		WHERE t.pool_id=$1 AND t.tag_id=$2 AND c.pool_id=t.pool_id AND c.changeset_id=t.changeset_id`,
		pool[:], id[:]).Scan(&git, &changeset, &tag, &targetGit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noRevision()
	}
	if err != nil {
		return nil, err
	}
	out := &GitTag{Git: format.GitID(git), TargetGit: format.GitID(targetGit), Target: format.ID(changeset), Kind: format.TargetChangeset}
	if tag != nil {
		out.Target, out.Kind = format.ID(tag), format.TargetTag
	}
	return out, nil
}

// GitObject finds the object of a pool that git knows under this id. kind is
// "commit", "tag", "blob" or "tree".
func (s *Store) GitObject(ctx context.Context, pool format.RowID, git format.GitID) (kind string, id format.ID, err error) {
	var b []byte
	err = s.db.Read.QueryRowContext(ctx, `SELECT 'commit', changeset_id FROM changesets WHERE pool_id=$1 AND git_id=$2
		UNION ALL SELECT 'tag', tag_id FROM tags WHERE pool_id=$1 AND git_id=$2
		UNION ALL SELECT 'blob', content_id FROM contents WHERE pool_id=$1 AND git_id=$2
		UNION ALL SELECT 'tree', tree_id FROM trees WHERE pool_id=$1 AND git_id=$2
		LIMIT 1`, pool[:], git[:]).Scan(&kind, &b)
	if errors.Is(err, sql.ErrNoRows) {
		return "", id, fmt.Errorf("%w: no such object", access.ErrNotFound)
	}
	if err != nil {
		return "", id, err
	}
	return kind, format.ID(b), nil
}

// GitTreeBytes is a git tree that is kept as it was received.
func (s *Store) GitTreeBytes(ctx context.Context, pool format.RowID, git format.GitID) (data []byte, err error) {
	err = s.db.Read.QueryRowContext(ctx, `SELECT data FROM git_trees WHERE pool_id=$1 AND git_id=$2`, pool[:], git[:]).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		err = fmt.Errorf("%w: the git tree %s is not kept", format.ErrDamaged, git)
	}
	return data, err
}

const maxReachable = 1000 // ids in one query

// The condition "this repository may show the changeset c": $3 repository, $4 now.
const readableC = `(EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=$3 AND h.chain_id=c.chain_id AND h.depth>=c.depth)
  OR EXISTS (SELECT 1 FROM drafts d WHERE d.repo_id=$3 AND d.changeset_id=c.changeset_id AND d.expires_at>$4))`

// $1 pool; $2 are the ids, which come as the common table ids. CROSS JOIN keeps the order for SQLite.
const reachableSQL = `SELECT i.id FROM ids i WHERE
  EXISTS (SELECT 1 FROM changesets c WHERE c.pool_id=$1 AND c.git_id=i.id AND ` + readableC + `)
  OR EXISTS (SELECT 1 FROM contents k CROSS JOIN changeset_files f CROSS JOIN changesets c
    WHERE k.pool_id=$1 AND k.git_id=i.id AND f.pool_id=$1 AND f.content_id=k.content_id
      AND c.pool_id=$1 AND c.changeset_id=f.changeset_id AND ` + readableC + `)
  OR EXISTS (SELECT 1 FROM trees t CROSS JOIN changeset_trees w CROSS JOIN changesets c
    WHERE t.pool_id=$1 AND t.git_id=i.id AND w.pool_id=$1 AND w.tree_id=t.tree_id
      AND c.pool_id=$1 AND c.changeset_id=w.changeset_id AND ` + readableC + `)`

// reachableQuery puts the ids in front of reachableSQL. On PostgreSQL, OFFSET 0
// keeps each EXISTS a look-up for one id. With many ids it would else hash all
// of the pool, with a join that grows with its square: pool_id has no
// statistics (storage.md, "Database settings").
func reachableQuery(postgres bool) (with, query string) {
	if postgres {
		return `WITH ids(id) AS (SELECT unnest($2::bytea[])) `,
			strings.ReplaceAll(reachableSQL, readableC+`)`, readableC+` OFFSET 0)`)
	}
	return `WITH ids(id) AS MATERIALIZED (SELECT unhex(value) FROM json_each($2)) `, reachableSQL
}

// Reachable says for each git id whether this repository may show the object:
// a commit that is readable here, a tag under a ref, a file or directory that a
// readable changeset wrote, or the empty directory.
func (s *Store) Reachable(ctx context.Context, repo format.RowID, ids []format.GitID) ([]bool, error) {
	pool, err := poolOf(ctx, s.db.Read, repo)
	if err != nil {
		return nil, err
	}
	allowed := map[format.GitID]bool{format.GitHash("tree", nil): true}
	for some := range slices.Chunk(ids, maxReachable) {
		with, query := reachableQuery(s.db.Postgres())
		var arg any
		if s.db.Postgres() {
			list := make([][]byte, len(some))
			for i := range some {
				list[i] = some[i][:]
			}
			arg = list
		} else {
			list := make([]string, len(some))
			for i := range some {
				list[i] = hex.EncodeToString(some[i][:])
			}
			b, err := json.Marshal(list)
			if err != nil {
				return nil, err
			}
			arg = string(b)
		}
		if err := s.view(ctx, func(tx *sql.Tx) error {
			if err := s.fixJoins(ctx, tx); err != nil {
				return err
			}
			if err := each(ctx, tx, func(rows *sql.Rows) error {
				var id []byte
				err := rows.Scan(&id)
				if err == nil {
					allowed[format.GitID(id)] = true
				}
				return err
			}, with+query, pool[:], arg, repo[:], now()); err != nil {
				return err
			}
			// Tags are few: each one that is asked for is checked by itself.
			var tags []format.ID
			var gits []format.GitID
			if err := each(ctx, tx, func(rows *sql.Rows) error {
				var tag, git []byte
				err := rows.Scan(&tag, &git)
				if err == nil {
					tags, gits = append(tags, format.ID(tag)), append(gits, format.GitID(git))
				}
				return err
			}, with+`SELECT t.tag_id, t.git_id FROM ids i CROSS JOIN tags t WHERE t.pool_id=$1 AND t.git_id=i.id`, pool[:], arg); err != nil {
				return err
			}
			for i, tag := range tags {
				var one int
				err := tx.QueryRowContext(ctx, readableTag, pool[:], tag[:], repo[:]).Scan(&one)
				if err == nil {
					allowed[gits[i]] = true
				} else if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	out := make([]bool, len(ids))
	for i, id := range ids {
		out[i] = allowed[id]
	}
	return out, nil
}
