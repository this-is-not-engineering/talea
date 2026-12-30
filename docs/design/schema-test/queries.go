package t

// Queries of the design files, with $n parameters. A few are written here because the file gives only words.
const gate = `SELECT DISTINCT r.check_name FROM ref_rules r WHERE r.repo_id=$1 AND r.pattern=$2 AND r.check_name<>''
  AND NOT EXISTS (SELECT 1 FROM checks c WHERE c.repo_id=r.repo_id AND c.changeset_id=$3 AND c.name=r.check_name AND c.pool_id=$4 AND c.state='pass')`

// checks.md, "Claiming a job": $1 repository, $2 name, $3 now, $4 token, $5 end of the lease
const claim = `UPDATE checks SET state = 'running', claimed_by = $4, lease_until = $5, attempts = attempts + 1, updated_at = $3
WHERE repo_id = $1 AND name = $2 AND state IN ('requested', 'running') AND lease_until <= $3 AND attempts < 2
  AND changeset_id = (SELECT changeset_id FROM checks
    WHERE repo_id = $1 AND name = $2 AND state IN ('requested', 'running') AND lease_until <= $3 AND attempts < 2
    ORDER BY requested_at LIMIT 1)
RETURNING changeset_id, attempts, requested_at`

// checks.md, "States": report. $7 now, $8 principal, $9 token, $10 requested_at, $11 attempt; 0: the report names no job
const report = `INSERT INTO checks (repo_id, changeset_id, name, pool_id, state, output, requested_by, requested_at,
                    claimed_by, lease_until, attempts, reported_by, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, NULL, $7, NULL, 0, 0, $8, $7)
ON CONFLICT (repo_id, changeset_id, name) DO UPDATE SET
  state = excluded.state, output = excluded.output, lease_until = 0,
  reported_by = excluded.reported_by, updated_at = excluded.updated_at
WHERE (checks.state <> 'running' OR checks.lease_until <= $7 OR checks.claimed_by = $9)
  AND (CAST($11 AS BIGINT) = 0 OR checks.requested_at = $10 AND checks.attempts = $11)
RETURNING state`
const lfsRead = `SELECT c2.size FROM lfs_objects l
  JOIN contents c2 ON c2.pool_id = l.pool_id AND c2.content_id = l.oid
  WHERE l.repo_id = $1 AND l.oid = $2 AND EXISTS (
    SELECT 1 FROM lfs_pointers p
      JOIN changeset_files cf ON cf.pool_id = p.pool_id AND cf.content_id = p.content_id
      JOIN changesets c ON c.pool_id = cf.pool_id AND c.changeset_id = cf.changeset_id
    WHERE p.pool_id = l.pool_id AND p.oid = l.oid AND (
      EXISTS (SELECT 1 FROM reached r WHERE r.repo_id = l.repo_id AND r.chain_id = c.chain_id AND r.depth >= c.depth)
      OR EXISTS (SELECT 1 FROM drafts d WHERE d.repo_id = l.repo_id AND d.changeset_id = c.changeset_id)))`
