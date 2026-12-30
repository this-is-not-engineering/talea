package store

// The rules of tal verify for removed text (quality.md, "The rules").

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io/fs"
	"slices"

	"github.com/this-is-not-engineering/talea/internal/format"
)

// noErasedText looks, for each finished removal, for its prints in the contents,
// tails, tags and text columns of the pool.
func (s *Store) noErasedText(ctx context.Context, sum *Summary, report func(Fault)) error {
	type done struct{ id, pool format.RowID }
	var all []done
	err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var id, pool []byte
		err := rows.Scan(&id, &pool)
		if err == nil {
			all = append(all, done{format.RowID(id), format.RowID(pool)})
		}
		return err
	}, `SELECT removal_id, pool_id FROM removals WHERE state='done' ORDER BY removal_id`)
	if err != nil {
		return err
	}
	for _, r := range all {
		var ns needles
		err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
			var key, roll, sum []byte
			p := &Print{}
			err := rows.Scan(&key, &p.Len, &roll, &sum)
			if err == nil {
				p.Key, p.Roll, p.Mac = [32]byte(key), binary.BigEndian.Uint64(roll), [32]byte(sum)
				ns = append(ns, needle{print: p})
			}
			return err
		}, `SELECT key, length, roll, mac FROM removal_prints WHERE removal_id=$1`, r.id[:])
		if err != nil {
			return err
		}
		if len(ns) == 0 {
			continue
		}
		found := func(object string) {
			sum.Faults++
			report(Fault{Rule: "no_erased_text", Object: [2]string{r.id.String(), object}})
		}
		var contents []Content
		err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
			var id []byte
			c := Content{pool: r.pool}
			err := rows.Scan(&id, &c.name, &c.Size)
			c.ID = format.ID(id)
			contents = append(contents, c)
			return err
		}, `SELECT content_id, file_name, size FROM contents WHERE pool_id=$1`, r.pool[:])
		if err != nil {
			return err
		}
		for _, c := range contents {
			has, _, err := s.searchStored(ctx, &c, ns)
			if err != nil && !errors.Is(err, fs.ErrNotExist) { // content_bytes reports a missing or damaged file
				return err
			}
			if has >= 0 {
				found("content " + c.ID.String())
			}
		}
		texts := []struct{ name, stmt string }{
			{"changesets.tail", `SELECT tail FROM changesets WHERE pool_id=$1`},
			{"tags.tail", `SELECT tail FROM tags WHERE pool_id=$1`},
			{"changeset_files.path", `SELECT DISTINCT path FROM changeset_files WHERE pool_id=$1`},
		}
		for _, t := range texts {
			if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
				var b []byte
				err := rows.Scan(&b)
				if err == nil && ns.in(b) {
					found(t.name)
				}
				return err
			}, t.stmt, r.pool[:]); err != nil {
				return err
			}
		}
		for _, col := range slices.Clip(exchangedColumns) {
			if err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
				var v string
				err := rows.Scan(&v)
				if err != nil {
					return err
				}
				has := ns.in([]byte(v))
				if col.json {
					cleanJSON([]byte(v), func(text string) string {
						has = has || ns.in([]byte(text))
						return text
					})
				}
				if has {
					found(col.table + "." + col.column)
				}
				return nil
			}, `SELECT `+col.column+` FROM `+col.table+` WHERE `+col.column+` IS NOT NULL AND `+col.scope, r.id[:]); err != nil {
				return err
			}
		}
	}
	return nil
}

// RetiredPool is what no_retired looks at: the ids that no git directory of the
// pool may still have.
type RetiredPool struct {
	Pool  format.RowID
	IDs   []format.GitID
	Repos []format.RowID
	Base  *format.RowID
}

// RetiredPools lists the pools with replaced ids.
func (s *Store) RetiredPools(ctx context.Context) (out []*RetiredPool, err error) {
	at := map[format.RowID]*RetiredPool{}
	err = each(ctx, s.db.Read, func(rows *sql.Rows) error {
		var pool, git []byte
		if err := rows.Scan(&pool, &git); err != nil {
			return err
		}
		p := at[format.RowID(pool)]
		if p == nil {
			p = &RetiredPool{Pool: format.RowID(pool)}
			at[p.Pool], out = p, append(out, p)
		}
		p.IDs = append(p.IDs, format.GitID(git))
		return nil
	}, `SELECT pool_id, git_id FROM retired_git_ids ORDER BY pool_id, git_id`)
	if err != nil {
		return nil, err
	}
	for _, p := range out {
		err := each(ctx, s.db.Read, func(rows *sql.Rows) error {
			var id []byte
			err := rows.Scan(&id)
			if err == nil {
				p.Repos = append(p.Repos, format.RowID(id))
			}
			return err
		}, `SELECT repo_id FROM repos WHERE pool_id=$1`, p.Pool[:])
		if err != nil {
			return nil, err
		}
		base, _, err := s.BaseOf(ctx, p.Pool, format.RowID{})
		if err != nil {
			return nil, err
		}
		if base != nil {
			p.Base = &base.ID
		}
	}
	return out, nil
}
