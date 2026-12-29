package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
)

// Rule is one rule about rows. Query must return no row; the first two columns
// of a returned row name the object. Damage breaks good data, so that the test
// sees the rule fire.
type Rule struct {
	Name, Damage, Query string
}

// Rules are the row rules of docs/design/quality.md, for tal verify and the job
// verify_rows.
var Rules = []Rule{
	{"move_numbers", `UPDATE repos SET move_no=move_no+1`, `
SELECT r.repo_id, r.move_no FROM repos r WHERE r.mode<>'purging' AND
  (r.move_no <> (SELECT count(*) FROM ref_moves m WHERE m.repo_id=r.repo_id)
   OR r.move_no <> (SELECT COALESCE(max(m.move_no),0) FROM ref_moves m WHERE m.repo_id=r.repo_id))`},
	{"event_numbers", `DELETE FROM events WHERE event_no=3`, `
SELECT repo_id, event_no FROM (
  SELECT repo_id, event_no, lead(event_no) OVER (PARTITION BY repo_id ORDER BY event_no) AS nxt FROM events) e
  WHERE nxt <> event_no+1 AND nxt <= event_no+1000000`},
	{"event_last", `UPDATE repos SET event_no=event_no+1`, `
SELECT r.repo_id, r.event_no FROM repos r WHERE r.mode<>'purging' AND
  r.event_no <> (SELECT COALESCE(max(e.event_no),0) FROM events e WHERE e.repo_id=r.repo_id)
  AND r.event_no < 1000000 + (SELECT COALESCE(max(e.event_no),0) FROM events e WHERE e.repo_id=r.repo_id)`},
	{"event_shown", `UPDATE repos SET event_shown=event_no+1`, `
SELECT r.repo_id, r.event_shown FROM repos r WHERE r.mode<>'purging' AND (r.event_shown < 0 OR r.event_shown > r.event_no
  OR (r.event_shown < r.event_no AND NOT EXISTS (SELECT 1 FROM events e WHERE e.repo_id=r.repo_id AND e.event_no=r.event_shown+1 AND e.move_no IS NOT NULL)))`},
	{"event_of_move", `UPDATE events SET move_no=NULL WHERE move_no=2`, `
SELECT m.repo_id, m.move_no FROM ref_moves m
  JOIN (SELECT repo_id, min(move_no) AS first FROM events GROUP BY repo_id) f ON f.repo_id=m.repo_id AND m.move_no>=f.first
  LEFT JOIN (SELECT repo_id, move_no, count(*) AS n FROM events WHERE move_no IS NOT NULL GROUP BY repo_id, move_no) e
    ON e.repo_id=m.repo_id AND e.move_no=m.move_no WHERE e.n IS DISTINCT FROM 1`},
	{"event_order", `UPDATE events SET move_no=CASE move_no WHEN 1 THEN 2 ELSE 1 END WHERE move_no IN (1,2)`, `
SELECT repo_id, event_no FROM (
  SELECT repo_id, event_no, move_no, lag(move_no) OVER (PARTITION BY repo_id ORDER BY event_no) AS prv FROM events WHERE move_no IS NOT NULL) e
  WHERE prv >= move_no`},
	{"move_chain", `UPDATE ref_moves SET old_id=new_id WHERE move_no=2`, `
SELECT repo_id, move_no FROM (
  SELECT repo_id, move_no, old_id, lag(new_id) OVER (PARTITION BY repo_id, ref ORDER BY move_no) AS prv FROM ref_moves) m
  WHERE old_id IS DISTINCT FROM prv AND NOT EXISTS (SELECT 1 FROM repos r WHERE r.repo_id=m.repo_id AND r.mode='purging')`},
	{"ref_is_last_move", `DELETE FROM refs`, `
SELECT l.repo_id, l.ref FROM (
  SELECT m.repo_id, m.ref, m.move_no, m.new_id, m.new_tag_id, row_number() OVER (PARTITION BY m.repo_id, m.ref ORDER BY m.move_no DESC) AS n FROM ref_moves m) l
  LEFT JOIN refs r ON r.repo_id=l.repo_id AND r.name=l.ref
  WHERE l.n=1 AND ((l.new_id IS NULL AND r.name IS NOT NULL) OR (l.new_id IS NOT NULL AND
    (r.name IS NULL OR r.changeset_id<>l.new_id OR r.move_no<>l.move_no OR r.tag_id IS DISTINCT FROM l.new_tag_id)))
  UNION ALL SELECT r.repo_id, r.name FROM refs r JOIN repos o ON o.repo_id=r.repo_id
  WHERE o.mode<>'purging' AND NOT EXISTS (SELECT 1 FROM ref_moves m WHERE m.repo_id=r.repo_id AND m.ref=r.name)`},
	{"ref_inside_ref", `INSERT INTO refs SELECT repo_id, name || '/x', pool_id, changeset_id, NULL, move_no FROM refs`, `
SELECT a.repo_id, a.name FROM refs a JOIN refs b ON b.repo_id=a.repo_id AND b.name > a.name || '/' AND b.name < a.name || '0'`},
	{"landed_ref", `UPDATE landed SET ref='refs/heads/other'`, `
SELECT l.repo_id, l.move_no FROM landed l JOIN ref_moves m ON m.repo_id=l.repo_id AND m.move_no=l.move_no WHERE m.ref<>l.ref OR m.new_id IS NULL`},
	{"parent_positions", `UPDATE changeset_parents SET position=1`, `
SELECT p.changeset_id, count(*) FROM changeset_parents p GROUP BY p.pool_id, p.changeset_id HAVING max(p.position)<>count(*)-1 OR min(p.position)<>0`},
	{"generation", `UPDATE changesets SET generation=generation+1 WHERE depth=2`, `
SELECT c.changeset_id, c.generation FROM changesets c WHERE c.generation <> 1 + COALESCE(
  (SELECT max(q.generation) FROM changeset_parents p JOIN changesets q ON q.pool_id=p.pool_id AND q.changeset_id=p.parent_id WHERE p.pool_id=c.pool_id AND p.changeset_id=c.changeset_id),0)`},
	{"depth_and_chain", `UPDATE changesets SET depth=depth+100 WHERE depth=3`, `
SELECT c.changeset_id, c.depth FROM changesets c
  LEFT JOIN changeset_parents p ON p.pool_id=c.pool_id AND p.changeset_id=c.changeset_id AND p.position=0
  LEFT JOIN changesets q ON q.pool_id=p.pool_id AND q.changeset_id=p.parent_id
  LEFT JOIN changesets b ON b.pool_id=c.pool_id AND b.chain_id=c.chain_id AND b.depth=c.depth-1
  WHERE c.depth <> 1+COALESCE(q.depth,0) OR (b.changeset_id IS NOT NULL AND b.changeset_id IS DISTINCT FROM q.changeset_id)
    OR (q.chain_id = c.chain_id AND b.changeset_id IS NULL)`},
	{"root_tree", `UPDATE changesets SET tree_id=changeset_id WHERE depth=2`, `
SELECT c.changeset_id, c.depth FROM changesets c WHERE NOT EXISTS (SELECT 1 FROM trees t WHERE t.pool_id=c.pool_id AND t.tree_id=c.tree_id)`},
	{"tree_base", `UPDATE trees SET base_depth=4`, `
SELECT t.tree_id, t.base_depth FROM trees t LEFT JOIN trees b ON b.pool_id=t.pool_id AND b.tree_id=t.base_id
  WHERE t.base_depth <> CASE WHEN t.base_id IS NULL THEN 0 ELSE b.base_depth+1 END OR t.base_depth>31`},
	{"reached", `UPDATE reached SET depth=depth-1`, `
WITH RECURSIVE a(repo_id, pool_id, id) AS (
    SELECT repo_id, pool_id, changeset_id FROM refs
    UNION SELECT a.repo_id, a.pool_id, p.parent_id FROM a CROSS JOIN changeset_parents p WHERE p.pool_id=a.pool_id AND p.changeset_id=a.id),
  w AS (SELECT a.repo_id, c.chain_id, max(c.depth) AS depth FROM a CROSS JOIN changesets c WHERE c.pool_id=a.pool_id AND c.changeset_id=a.id GROUP BY a.repo_id, c.chain_id)
  SELECT w.repo_id, w.chain_id FROM w LEFT JOIN reached h ON h.repo_id=w.repo_id AND h.chain_id=w.chain_id WHERE h.depth IS DISTINCT FROM w.depth
  UNION ALL SELECT h.repo_id, h.chain_id FROM reached h LEFT JOIN w ON h.repo_id=w.repo_id AND h.chain_id=w.chain_id WHERE w.depth IS NULL`},
	{"unowned_changeset", `DELETE FROM drafts`, `
SELECT c.changeset_id, c.depth FROM changesets c WHERE
  NOT EXISTS (SELECT 1 FROM changeset_parents p WHERE p.pool_id=c.pool_id AND p.parent_id=c.changeset_id)
  AND NOT EXISTS (SELECT 1 FROM refs r WHERE r.pool_id=c.pool_id AND r.changeset_id=c.changeset_id)
  AND NOT EXISTS (SELECT 1 FROM drafts d WHERE d.pool_id=c.pool_id AND d.changeset_id=c.changeset_id)
  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.kind IN ('collect','split_pool'))`},
	{"unowned_tree", `DELETE FROM changeset_trees`, `
SELECT t.tree_id, t.base_depth FROM trees t WHERE
  NOT EXISTS (SELECT 1 FROM changeset_trees c WHERE c.pool_id=t.pool_id AND c.tree_id=t.tree_id)
  AND NOT EXISTS (SELECT 1 FROM trees b WHERE b.pool_id=t.pool_id AND b.base_id=t.tree_id)
  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.kind IN ('collect','split_pool'))
  AND NOT EXISTS (SELECT 1 FROM removals r WHERE r.pool_id=t.pool_id AND r.state='running')`},
	{"unowned_content", `DELETE FROM changeset_files`, `
SELECT t.content_id, t.size FROM contents t WHERE
  NOT EXISTS (SELECT 1 FROM changeset_files f WHERE f.pool_id=t.pool_id AND f.content_id=t.content_id)
  AND NOT EXISTS (SELECT 1 FROM uploads u WHERE u.pool_id=t.pool_id AND u.content_id=t.content_id)
  AND NOT EXISTS (SELECT 1 FROM lfs_objects l WHERE l.pool_id=t.pool_id AND l.oid=t.content_id)
  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.kind IN ('collect','split_pool'))
  AND NOT EXISTS (SELECT 1 FROM removals r WHERE r.pool_id=t.pool_id AND r.state='running')`},
	{"home_row", `UPDATE homes SET epoch=0`, `
SELECT r.repo_id, 0 FROM repos r LEFT JOIN homes h ON h.repo_id=r.repo_id WHERE h.repo_id IS NULL OR h.epoch<1`},
	{"removing_mode", `UPDATE repos SET mode='removing'`, `
SELECT r.repo_id, 0 FROM repos r WHERE (r.mode='removing') <> EXISTS (
  SELECT 1 FROM removal_repos x JOIN removals m ON m.removal_id=x.removal_id
  WHERE x.repo_id=r.repo_id AND x.state<>'open' AND x.old_mode<>'deleted' AND m.state IN ('blocked','running'))`},
	{"removal_ended", `UPDATE removals SET request=removal_id WHERE state='done'`, `
SELECT removal_id, 0 FROM removals WHERE state IN ('done','cancelled') AND request IS NOT NULL
  UNION ALL SELECT w.removal_id, count(*) FROM removal_rewrites w JOIN removals m ON m.removal_id=w.removal_id WHERE m.state IN ('done','cancelled') GROUP BY w.removal_id`},
	{"removed_content", `INSERT INTO removal_targets SELECT m.removal_id, 'content', c.content_id, c.pool_id, NULL FROM removals m JOIN contents c ON c.pool_id=m.pool_id WHERE m.state='done'`, `
SELECT c.content_id, c.size FROM contents c JOIN removal_targets t ON t.pool_id=c.pool_id AND t.target_id=c.content_id AND t.kind IN ('content','lfs')
  JOIN removals m ON m.removal_id=t.removal_id WHERE m.state='done' AND c.created_at<=m.finished_at`},
	{"retired_id_in_use", `INSERT INTO retired_git_ids SELECT m.pool_id, t.git_id, 'tag', t.tag_id, m.removal_id FROM removals m JOIN tags t ON t.pool_id=m.pool_id`, `
SELECT c.changeset_id, 0 FROM changesets c JOIN retired_git_ids g ON g.pool_id=c.pool_id AND g.git_id=c.git_id
  UNION ALL SELECT t.tag_id, 0 FROM tags t JOIN retired_git_ids g ON g.pool_id=t.pool_id AND g.git_id=t.git_id`},
	{"erased_known", `UPDATE removals SET state='blocked'`, `
SELECT e.object_id, 0 FROM erased e LEFT JOIN removals m ON m.removal_id=e.removal_id WHERE m.state IS NULL OR m.state NOT IN ('running','done')`},
	{"account_name", `UPDATE principals SET name = 'anna' WHERE name = 'ana'`, `
SELECT p.principal_id, p.name FROM principals p LEFT JOIN principals o ON o.principal_id = p.owner_id
  WHERE p.kind <> 'retired' AND ((p.owner_id IS NOT NULL) <> (p.name LIKE '%.%')
    OR (p.owner_id IS NOT NULL AND p.name NOT LIKE o.name || '.%') OR (p.kind = 'agent' AND p.owner_id IS NULL))`},
	{"repo_owner", `UPDATE repos SET owner='nobody' WHERE owner='ana'`, `
SELECT r.repo_id, r.owner FROM repos r WHERE NOT EXISTS (SELECT 1 FROM principals p
  WHERE p.name = r.owner AND p.kind IN ('person', 'group') AND p.owner_id IS NULL)`},
	{"grant_holder", `UPDATE grants SET right_name = 'server_admin' WHERE right_name = 'repo_admin'`, `
SELECT g.principal_id, g.right_name FROM grants g JOIN principals p ON p.principal_id = g.principal_id
  WHERE p.kind NOT IN ('person', 'service', 'group') OR (g.scope = 'server' AND p.owner_id IS NOT NULL)
    OR (g.scope <> 'server' AND g.right_name IN ('server_admin', 'principal_admin'))
    OR (g.right_name = 'assume') <> (g.scope LIKE 'service:%')`},
	{"member_kind", `UPDATE principals SET kind = 'agent' WHERE name = 'bob'`, `
SELECT m.group_id, m.principal_id FROM group_members m JOIN principals g ON g.principal_id = m.group_id
  JOIN principals p ON p.principal_id = m.principal_id WHERE g.kind <> 'group' OR p.kind NOT IN ('person', 'service')`},
	{"token_chain", `UPDATE tokens SET principal_id=(SELECT principal_id FROM principals WHERE name='bob') WHERE parent_id IS NOT NULL`, `
SELECT t.token_id, p.token_id FROM tokens t JOIN tokens p ON p.token_id = t.parent_id
  JOIN principals a ON a.principal_id = t.principal_id
  WHERE (t.principal_id <> p.principal_id AND a.kind <> 'service' AND a.owner_id IS DISTINCT FROM p.principal_id) OR t.ssh_key_id IS NOT NULL`},
	{"one_primary", `UPDATE emails SET is_primary = 1`, `
SELECT principal_id, count(*) FROM emails WHERE is_primary = 1 GROUP BY principal_id HAVING count(*) > 1`},
	{"rule_value", `UPDATE ref_rules SET on_result = 1 WHERE check_name = ''`, `
SELECT repo_id, pattern FROM ref_rules WHERE on_result NOT IN (0, 1) OR (on_result = 1 AND check_name = '')`},
	{"one_signing_key", `UPDATE signing_keys SET valid_until = NULL`, `
SELECT max(public_key), count(*) FROM signing_keys WHERE valid_until IS NULL HAVING count(*) > 1`},
	{"rewrite_row", `UPDATE rewrites SET how='land'`, `
SELECT changeset_id, merged_files FROM rewrites WHERE from_id=changeset_id
  OR how NOT IN ('rebase','merge','squash','pick','revert') OR merged_files<0 OR resolved_files<0`},
	{"change_version", `UPDATE changes SET versions=0`, `
SELECT v.change_id, v.version FROM change_versions v JOIN changes c ON c.repo_id=v.repo_id AND c.change_id=v.change_id
  WHERE v.version<1 OR v.version>c.versions`},
	{"lfs_pointer_size", `UPDATE contents SET size=1024`, `
SELECT p.content_id, c.size FROM lfs_pointers p JOIN contents c ON c.pool_id=p.pool_id AND c.content_id=p.content_id WHERE c.size>=1024`},
	{"check_row", `UPDATE checks SET reported_by=NULL`, `
SELECT changeset_id, name FROM checks WHERE state NOT IN ('requested','running','pass','fail') OR attempts NOT IN (0,1,2)
  OR (state='requested' AND (claimed_by IS NOT NULL OR attempts<>0)) OR (state='running' AND (claimed_by IS NULL OR attempts=0 OR lease_until=0))
  OR (state='pass' AND reported_by IS NULL)`},
	{"import_row", `UPDATE imports SET credential=principal_id WHERE state='done'`, `
SELECT i.repo_id, i.started_at FROM imports i WHERE i.state NOT IN ('waiting','running','done','failed','stopped')
  OR (i.state IN ('waiting','running')) <> (i.finished_at IS NULL) OR (i.finished_at IS NOT NULL AND i.credential IS NOT NULL)`},
}

// Fault is one object that a rule reports.
type Fault struct {
	Rule   string    `json:"rule"`
	Object [2]string `json:"object"`
}

// CheckRows runs every row rule. Each is one statement, so it sees one state of
// the database and can run beside a working server.
func (s *Store) CheckRows(ctx context.Context) ([]Fault, error) {
	var out []Fault
	for _, r := range Rules {
		faults, err := check(ctx, s.db.Read, r)
		if err != nil {
			return out, err
		}
		out = append(out, faults...)
	}
	return out, nil
}

func check(ctx context.Context, q querier, r Rule) ([]Fault, error) {
	var out []Fault
	err := each(ctx, q, func(rows *sql.Rows) error {
		var object [2]any
		if err := rows.Scan(&object[0], &object[1]); err != nil {
			return err
		}
		f := Fault{Rule: r.Name}
		for i, v := range object {
			if b, ok := v.([]byte); ok {
				f.Object[i] = hex.EncodeToString(b)
			} else {
				f.Object[i] = fmt.Sprint(v)
			}
		}
		out = append(out, f)
		return nil
	}, r.Query)
	if err != nil {
		return nil, fmt.Errorf("rule %s: %w", r.Name, err)
	}
	return out, nil
}
