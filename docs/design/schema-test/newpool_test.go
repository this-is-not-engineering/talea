package t

import (
	"testing"
	"time"
)

// TestNewPool: the queries behind a move, in a pool that came after the last ANALYZE.
func TestNewPool(t *testing.T) {
	d := both(t)[1]
	const n = 1000
	fill := func(p []byte) {
		d.ins(t, "pools", "pool_id", p, "salt_key", i32("k"), "created_at", 1)
		// a main line of chain 1, and 9 side lines that are merged into it
		d.do(t, `INSERT INTO changesets (pool_id, changeset_id, tail, git_id, tree_id, generation, chain_id, depth, committed_at, created_at) SELECT $1, sha256(int8send(g)), 'a', substr(sha256(int8send(-g)),1,20), sha256('t'::bytea), g, g%10+1, g, 1, 1 FROM generate_series(1,$2::bigint) g`, p, n)
		d.do(t, `INSERT INTO changeset_parents SELECT $1, sha256(int8send(g)), 0, sha256(int8send(g-1)) FROM generate_series(2,$2::bigint) g`, p, n)
	}
	for _, s := range []string{"1", "2", "3"} {
		fill(i16("old", s))
	}
	d.do(t, "ANALYZE")
	fill(i16("new"))
	run := func() time.Duration {
		s := time.Now()
		if r := d.rows(t, side, i16("new"), 3, 0, n); len(r) != 1 {
			t.Fatalf("%d chains", len(r))
		}
		d.rows(t, held, i16("new"), 3, n, i16("repo"))
		return time.Since(s).Round(100 * time.Microsecond)
	}
	good := run()
	d.do(t, "ALTER TABLE changesets ALTER COLUMN pool_id SET STATISTICS -1")
	d.do(t, "ALTER TABLE changeset_parents ALTER COLUMN pool_id SET STATISTICS -1")
	d.do(t, "DELETE FROM changeset_parents WHERE pool_id=$1", i16("new"))
	d.do(t, "DELETE FROM changesets WHERE pool_id=$1", i16("new"))
	d.do(t, "DELETE FROM pools WHERE pool_id=$1", i16("new"))
	d.do(t, "ANALYZE")
	fill(i16("new"))
	if _, err := d.Exec("SET statement_timeout = '3s'"); err != nil {
		t.Fatal(err)
	}
	_, err := d.Exec(d.q(side), i16("new"), 3, 0, n)
	t.Logf("postgres: %v without statistics for pool_id; with them: %v", good, err)
	if good > 200*time.Millisecond {
		t.Errorf("too slow")
	}
}

const side = `WITH span_rows AS MATERIALIZED (SELECT pool_id, changeset_id FROM changesets
  WHERE pool_id=$1 AND chain_id=$2 AND depth>$3 AND depth<=$4),
span_parents AS MATERIALIZED (SELECT e.pool_id, e.parent_id FROM span_rows CROSS JOIN changeset_parents e
  WHERE e.pool_id=span_rows.pool_id AND e.changeset_id=span_rows.changeset_id)
SELECT p.chain_id, max(p.depth) FROM span_parents CROSS JOIN changesets p
WHERE p.pool_id=span_parents.pool_id AND p.changeset_id=span_parents.parent_id AND p.chain_id<>$2
GROUP BY p.chain_id`
const held = `SELECT c.depth FROM changesets c WHERE c.pool_id=$1 AND c.chain_id=$2 AND c.depth<=$3 AND (
  EXISTS (SELECT 1 FROM refs r WHERE r.pool_id=c.pool_id AND r.changeset_id=c.changeset_id AND r.repo_id=$4)
  OR EXISTS (WITH kids AS MATERIALIZED (SELECT pool_id, changeset_id FROM changeset_parents
      WHERE pool_id=c.pool_id AND parent_id=c.changeset_id),
    k AS MATERIALIZED (SELECT k.chain_id, k.depth FROM kids CROSS JOIN changesets k
      WHERE k.pool_id=kids.pool_id AND k.changeset_id=kids.changeset_id)
    SELECT 1 FROM k CROSS JOIN reached h
    WHERE k.chain_id<>c.chain_id AND h.repo_id=$4 AND h.chain_id=k.chain_id AND h.depth>=k.depth))
ORDER BY c.depth DESC LIMIT 1`
