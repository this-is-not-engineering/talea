# Storage: the tables, the content files, and the life of stored data

This part owns the SQL schema and the directory of file contents. It says how a changeset is written, who may read an id, when data is deleted, and how to check, back up and restore a server. The main decision: **each repository keeps a small table, `reached`, that says how far its refs reach on each line of history.** The question "may this repository show this id?" is then two key lookups, with any length of history.

The complete DDL is in [`schema.sql`](schema.sql). It is the first migration, with all tables from step 1. `[P]` marks something that a probe showed; the last section has the details.

## Decisions

| Decision | Why | Alternative refused |
|---|---|---|
| One schema text for both databases | One set of tests. Three textual replacements give SQLite `STRICT` tables, which refuse text where bytes belong. | Two files. They drift apart. |
| `reached`: one row for each repository and chain of first parents | A check took 0.03 ms (SQLite) and 0.1 ms (PostgreSQL) in 86,839 changesets `[P]`. | *Walking back from the tips:* 260 to 910 ms `[P]`. *Skip pointers:* they still read about 20,000 rows there, because history with many merges defeats them `[P]`. *One row for each reached commit:* a fork would copy 86,839 rows, not 13,626. *Bitmaps:* a second format to keep right. |
| A tree row holds only the difference to the older version of its directory, if that is smaller | Trees of git's own repository: 149 MB, not 4,347 MB `[P]` | Full trees. Splitting wide directories into parts, which is a new hashed format. |
| Contents are one file each, compressed with gzip from the standard library | No new dependency, and as small as zstd: 70.1 MB against 72.6 MB `[P]` | *zstd:* it reads 3.5 times faster, 425 against 121 MB/s, but a source file of 14 KB needs 0.1 ms either way. *Packs:* much smaller, but they need a repack and locks. *Contents in the database:* backups and the WAL would carry them. |
| Each written file gets a new random name, stored in the row | A name is never reused, so deleting an old file cannot hit a new upload. The rule is the same on disk and in a bucket. | The hash as the name. An upload and the collector then need a common lock. |
| Foreign keys guard the collector | The database sees each race. The loser gets an error and runs again. | A grace time and hope. A stop of all writes. |
| The collector starts from what expired | Its cost is what it deletes. | Mark and sweep over the pool. |
| A deleted content row leaves its file for 14 days | A backup, or a restore to a point in time, still finds the file. | Stopping the collector during a backup. That does not help a restore from logs. |
| `ref_moves` has one number series for each repository | One total order. The git copy, snapshots and events use it. | One series for each ref, as in `proposal.md`. |

## Data

### Which index serves what

| Index | Query |
|---|---|
| `changesets` primary key | get by id |
| `changesets (pool_id, git_id)` | git id to changeset; refuses a second changeset for one commit |
| `changesets (pool_id, chain_id, depth)` | history by first parent; `advance` and `release`; two writers cannot both continue one chain |
| `changeset_parents_by_parent` | children: collector and `release` |
| `changeset_files_by_content`, `_by_path` | is a content still used, and by whom; history of a path |
| `contents (pool_id, git_id)` | git blob id to content |
| `trees_by_base`, `changeset_trees_by_tree` | is a tree still used |
| `refs_by_changeset`, `drafts_by_changeset` | is a changeset still named |
| `drafts_by_expiry`, `uploads_by_expiry` | what has expired |
| `drafts_by_time` | drafts of a repository, newest first (`reading.md`) |
| `ref_moves_by_ref`, `ref_moves_by_key` | log of one ref; the same `request_key` again |
| `landed_by_result`, `landed_by_move` | which source became this commit; foreign key |
| `jobs_by_time` | next job |

Every foreign key has an index on its own side where the parent row can be deleted. Without it each delete reads the whole child table.

### Chains and `reached`

A **chain** is a run of changesets in which each is the first parent of the next. `depth` counts first parents from the root, which has depth 1. A new changeset continues the chain of its first parent if the next place is free. Otherwise it starts a chain with a new random `chain_id`, and its depth goes on counting.

If a repository reaches a changeset, it reaches all changesets below it on the same chain. So one number for each chain is enough.

```sql
-- readable: $1 pool, $2 id, $3 repository, $4 now
SELECT 1 FROM changesets c WHERE c.pool_id=$1 AND c.changeset_id=$2 AND (
  EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=$3 AND h.chain_id=c.chain_id AND h.depth>=c.depth)
  OR EXISTS (SELECT 1 FROM drafts d WHERE d.repo_id=$3 AND d.changeset_id=c.changeset_id AND d.expires_at>$4))
```

An older changeset that only a draft reaches is not readable by its own id. The history of the draft still shows it.

**Example.** Chain A has c1 to c5. A branch starts at c3: d1 and d2 get chain B, depths 4 and 5. A merge m has the parents c5 and d2. It continues chain A at depth 6.

| Repository | Ref | Rows in `reached` |
|---|---|---|
| source | `main` = m | (A, 6), (B, 5) |
| fork | `dev` = d2 | (B, 5), (A, 3) |

The fork asks for c3: chain A, depth 3, and 3 ≥ 3. Yes. It asks for c4: 4 > 3. The answer is `not_found`, although the pool has it. If `main` is forced back to c5, (A, 6) becomes (A, 5) and (B, 5) goes away.

**`advance(repo, positions)`** runs after a ref got a new value. Repeat until the list is empty:

1. Take a position (chain, depth). If the row in `reached` is already as high, skip it.
2. Remember the old depth, 0 if there is no row. Write the new one.
3. Find the parents, on **other** chains, of the changesets between the old and the new depth. Add the highest one of each chain to the list.

**`release(repo, positions)`** runs after a ref left a value. The ref row is already changed. Repeat:

1. Take a position. If `reached` for its chain is not exactly this depth, skip it. Something higher holds it.
2. Find the highest depth, at most this one, that is still held: a ref of this repository names it, or it has a child on another chain that is itself reached.
3. Is it the same depth? Skip. Otherwise write the lower depth, or delete the row if nothing holds the chain.
4. Add the parents on other chains of the changesets just released.

After 1,000 steps, `release` stops and calls `rebuild`: it reads ids, chains and parents of the pool, walks from the refs in memory, and writes the rows that differ. This took 0.5 to 1.4 s for 86,839 changesets `[P]`. Without this limit one deletion took 6.6 s `[P]`. An import calls `rebuild` once at its end.

Write these queries with `CROSS JOIN … WHERE`, not `JOIN … ON`. SQLite then keeps the written order. In a probe it chose to scan the pool instead, and the query did not end in 60 seconds `[P]`. The exact text of the two inner queries:

```sql
-- parents on other chains: $1 pool, $2 chain, $3 old depth, $4 new depth
SELECT p.chain_id, max(p.depth) FROM changesets c CROSS JOIN changeset_parents e CROSS JOIN changesets p
WHERE c.pool_id=$1 AND c.chain_id=$2 AND c.depth>$3 AND c.depth<=$4
  AND e.pool_id=c.pool_id AND e.changeset_id=c.changeset_id
  AND p.pool_id=e.pool_id AND p.changeset_id=e.parent_id AND p.chain_id<>c.chain_id
GROUP BY p.chain_id;

-- highest depth still held: $1 pool, $2 chain, $3 depth, $4 repository
SELECT c.depth FROM changesets c WHERE c.pool_id=$1 AND c.chain_id=$2 AND c.depth<=$3 AND (
  EXISTS (SELECT 1 FROM refs r WHERE r.pool_id=c.pool_id AND r.changeset_id=c.changeset_id AND r.repo_id=$4)
  OR EXISTS (SELECT 1 FROM changeset_parents e CROSS JOIN changesets k CROSS JOIN reached h
    WHERE e.pool_id=c.pool_id AND e.parent_id=c.changeset_id
      AND k.pool_id=e.pool_id AND k.changeset_id=e.changeset_id AND k.chain_id<>c.chain_id
      AND h.repo_id=$4 AND h.chain_id=k.chain_id AND h.depth>=k.depth))
ORDER BY c.depth DESC LIMIT 1;
```

**Is `old` a first parent of `new`, at any distance?** (Rule for protected branches.) Same chain: compare depths. Another chain: go to the lowest changeset of `new`'s chain, take its first parent, and repeat, until the chain is the same or the depth is below `old`. The general question "is it an ancestor" uses the graph in `reading.md`.

### Trees

`trees` has one row for each distinct directory. `tree_id` and its bytes are in `format.md`. The column `data` is our own, not hashed, and can change with a migration. It is a list of entries in plain order:

```
uvarint name length ‖ name ‖ mode (1 byte) ‖ child id [32] ‖ uvarint size ‖ git id of the child [20]
```

If `base_id` is set, `data` has only the entries that differ from the base. An entry with mode 0 ends after the mode and means "removed".

**Writing.** The base is the node at the same path in the first parent. Use it if the full list is above 1,024 bytes, the difference is below half of it, and the base has `base_depth` below 31. Otherwise store the full list with `base_depth = 0`.

**Reading.** One recursive query returns the node and its bases, then the differences are applied from the last base up:

```sql
WITH RECURSIVE t(base_id, git_id, data, n) AS (
  SELECT base_id, git_id, data, 0 FROM trees WHERE pool_id=$1 AND tree_id=$2
  UNION ALL
  SELECT b.base_id, b.git_id, b.data, t.n+1 FROM t CROSS JOIN trees b
  WHERE b.pool_id=$1 AND b.tree_id=t.base_id)
SELECT git_id, data FROM t ORDER BY n;
```

Nodes never change, so a cache in memory (64 MiB, key `(pool_id, tree_id)`) needs no invalidation. A removal empties it.

`git_trees` keeps a received git tree only if ours would give another id. A node has a received id if `trees.git_id` differs from the id computed from its entries. `changeset_trees` lists the directories that a changeset wrote. Every node of a tree that is in use was written by a changeset that is in use. So this table alone tells the collector what is free.

### Content files

```
<data_dir>/contents/<pool id>/<ab>/<content id>.<16 random hex>[.gz]
```

`contents.file_name` holds the part after the pool id. In a bucket the same name is the object name (`Objects` in `servers.md`).

**Writing one content.** The bytes come as a stream.

1. Write to `tmp/`, and compute SHA-256 and the git id on the way. Stop with `too_large` at the limit.
2. If the size is at most 8 MiB, compress with `gzip.DefaultCompression`. Keep the result if it is below 90 % of the size. Else keep the raw bytes.
3. `fsync` the file. Rename it to its name. `fsync` the directory. A new `<ab>` directory also needs an `fsync` of its parent.
4. Then insert the row, in the transaction that needs it, with `ON CONFLICT (pool_id, content_id) DO NOTHING`.
5. If the row was there already, delete the new file after the answer is sent.

Steps 1 to 3 run also when the pool has the content. The caller then cannot learn from the time or the traffic that another fork has it. `syncfs` once for each batch may replace step 3 in an import: 15,400 files a second against 1,360 `[P]`.

**Ids and ranges.** Ids are over the raw bytes, so compression never changes an id. It can be changed later without a migration.

```go
type RowID [16]byte // a repository, a pool, a principal

// Readable answers for each id. All other parts ask here, never the pool.
func (s *Store) Readable(ctx context.Context, repo RowID, changesets []ID) ([]bool, error)

// ReadTrees returns up to 64 directory nodes, from the cache or the database.
func (s *Store) ReadTrees(ctx context.Context, pool RowID, trees []ID) ([]*Node, error)

// OpenContent returns the raw bytes and their size. A blocked content is the error ErrBlocked (removal part).
func (s *Store) OpenContent(ctx context.Context, pool RowID, content ID) (io.ReadSeekCloser, int64, error)
```

`ReadTrees` and `OpenContent` do not check rights. Their caller got the id from a readable changeset.

A raw file is returned as it is and can seek. A gzip file is decoded into memory, at most 8 MiB, and limited to `contents.size`; a longer or shorter result is an error. So `http.ServeContent` answers `Range` for both.

### Database settings

**SQLite.** `_txlock=immediate`, `busy_timeout=10000`, `journal_mode=WAL`, `synchronous=FULL`, `foreign_keys=1`, `cache_size=-65536`. One connection writes. Eight read, with `query_only=1`. `FULL` is needed: with `NORMAL` a power loss can undo a commit that a caller already heard about. The file must be on a local disk.

**PostgreSQL** 16 or newer. The server refuses to start if the encoding is not UTF-8, if the collation is not `C` or `C.UTF-8`, or if `fsync` or `full_page_writes` is off. It sets `synchronous_commit = on` for its own sessions. The isolation level is `READ COMMITTED`.

After an import run `ANALYZE`, and on SQLite `PRAGMA optimize` once a day.

**One transaction helper** for both. It runs the whole operation again, up to 5 times with a short random pause, if the database reports a lost race: PostgreSQL `40001`, `40P01`, `23503`, `23505`; SQLite 5, 787, 1555, 2067. Then it answers `unavailable`. "Whole" includes the checks before the transaction, because the parent may be gone.

## Operations

| Name | Input | Output | Right | Errors | Step | MCP |
|---|---|---|---|---|---|---|
| `PUT /v1/repos/<owner>/<name>/blobs` (`tal upload`) | raw bytes, `Content-Length` | `content_id`, `git_id`, `size` | `write` | `invalid`, `too_large`, `rate_limited`, `unavailable` | 1 | no |
| `draft_keep` | `repo`, `changeset_id`, `days` (1 to 90) | `expires_at` | `write` | `not_found`, `invalid` | 5 | no |
| `tal verify [--rebuild]` | | one JSON line for each fault, then counts; exit code 1 if there is a fault | shell on the server | | 1 | no |
| `tal backup <dir>` | | the new directory | shell on the server | | 1 | no |
| `tal restore <dir>` | | | shell on the server | | 1 | no |

`draft_keep` is for a product with open reviews. It extends the draft and the drafts below it, and never shortens.

Reading files is in `reading.md`, repositories and refs in `events.md`, `land` in `merging.md`.

### An upload

1. Check the right and the limits. Write the content as above.
2. In one transaction: read the pool row with a shared lock; insert `contents`; insert `uploads` with `expires_at` 24 hours from now, or extend the row.

The answer is the same if the pool had the bytes. `changeset_create` accepts a `content_id` only if `uploads` has a row for this repository and this caller. For a file that is already in the repository, the caller names revision and path.

### `changeset_create`

Before the transaction:

1. Check that each parent is readable. Load its row and the tree nodes on the changed paths.
2. Sort the changes by path. Drop each change that changes nothing. Otherwise one git commit gets two native ids `[P]`.
3. Write new contents to files. Compute the new nodes, the git ids and the native id (`format.md`).

In one transaction:

4. Read `pools.salt_key` with `FOR KEY SHARE` (SQLite: without this clause). If it or a parent's git id is not the one used in step 3, run again.
5. Insert `contents`, in order of id, then `trees`, bases first. Both do nothing if the row exists.
6. Choose the chain: that of the first parent if `depth + 1` is free on it, else a new one.
7. Insert `changesets`, or do nothing if the id exists. **Only if it was inserted**, insert `changeset_parents`, `changeset_files` and `changeset_trees`.
8. Insert `origins`. Insert `drafts` for 14 days, or raise `expires_at` if the row exists.
9. Go down the first parents while they are drafts of this repository, and raise their expiry too. Stop at the first one that already lives until one day before the new date. A stack of n drafts then costs n updates once a day, not for each new draft.
10. Commit. After the answer, delete own files that were not needed.

A repeated call gives the same id and a new expiry date, nothing else.

**After a unique violation**, roll back and look up the git ids of the changeset and of its new contents. Three cases:

- A row has the same git id and another native id, and its bytes are equal: use that row.
- The same, but the bytes differ: `invalid`. This is a SHA-1 collision. A second try would fail in the same way.
- No such row: another create took the place in the chain. Run again.

### The storage part of `moveRefs`

`merging.md` has the steps of `land` around it. All of this is one transaction.

1. `UPDATE repos SET move_no = move_no + 1, event_no = event_no + 1 WHERE repo_id = $1 RETURNING …`. This is the row lock on both databases. Several refs in one call take several numbers.
2. Epoch, mode, rights, path rules, required checks: other parts.
3. Check that the new changeset is readable in this repository, or in the source repository that the caller named and may read. Without this check a caller could move a branch to a private changeset of another fork. Then read the ref. Compare with the expected old value, "absent" included. If it differs, roll back and answer `conflict`.
4. Write or delete the row in `refs`.
5. `advance` for the new value, then `release` for the old one.
6. If the old changeset is not reached any more, insert it as a draft of 14 days for the caller. So a wrong force push or deletion can be undone, and the collector needs no other starting point.
7. Insert `ref_moves`. `forced` is 1 if the old changeset is not an ancestor of the new one.
8. Upsert `landed`. Append the event. Commit.

If `request_key` is set, look it up after step 1. If it is there, roll back and return the earlier result.

A create does not wait for this lock: it takes only a `KEY SHARE` lock on `repos` through its foreign keys.

### `repo_fork`

In one transaction: lock the source row (`FOR SHARE`), so that `refs` and `reached` belong together. Insert `repos`. Copy `refs` and `reached` with `INSERT … SELECT`. Write one row in `ref_moves` for each ref, `via = 'fork'`. Copying refs and `reached` took 65 to 220 ms for 1,024 refs and 13,626 chains `[P]`. Drafts and uploads are not copied.

## Expiry and deletion

| Thing | Life | Extended by |
|---|---|---|
| Upload | 24 hours | the same upload |
| Draft | 14 days | the same create, a draft on top of it, `draft_keep` |
| Old tip after a force push or deletion | 14 days, as a draft | the same |
| File of a deleted content row | 14 days | never |
| File without a row, after a crash | 7 days | never |

**The job `expire`** runs every 10 minutes, and again at once if it found a full batch of 100. For each expired draft, one transaction:

1. `DELETE FROM drafts … AND expires_at <= now RETURNING pool_id`. No row: someone extended it. Stop.
2. Call `collect` with this changeset.

For an expired upload: delete the row, and call `collect` with its content.

**`collect(tx, pool, changesets, contents)`**

1. Lock the pool: `UPDATE pools SET created_at = created_at WHERE pool_id = $1`. Two collectors that each delete one of two children would otherwise both see the other child, and both leave the parent for ever `[P]`. Creates do not wait for this lock.
2. Take a changeset from the list. Remember its parents, trees and contents. Delete it if no ref, no draft and no child names it. The tables that hang on it follow by `ON DELETE CASCADE`. If it was deleted, add its parents to the list.
3. After 200 changesets, put the rest of the list into a new job `collect`.
4. Delete each remembered tree that has no row in `changeset_trees` and is no base. Then try its base.
5. Delete each content, remembered or given, that has no row in `changeset_files` or `uploads`. A foreign key of another part, such as `lfs_objects`, also keeps it; test it in the same statement.
6. Put the names of the files into a job `unlink`, `run_after` in 14 days, payload `{"pool": "…", "names": […]}`, at most 1,000 names.

The delete of the `collect` job is in the same transaction as its work.

**Why a create is safe against this.** A create inserts a row that points to a content, tree or parent. If the collector deletes it first, the insert finds no target and gets a foreign key error, and the create runs again: it writes the content again, or answers `not_found` for the parent. If the create is first, the delete gets the error and the collector runs again.

**An import or a push** stores many changesets before any ref names them. Each of its transactions must insert a draft for every new changeset without a child. After a crash they expire like others. Without this the rows stay for ever.

**The job `purge_repo`** (30 days after `repo_delete`) first deletes the long tables of the repository in batches of 10,000 rows: events, checks, `landed`, then `ref_moves`. Its last transaction adds one `collect` job with all changesets in `refs` and `drafts` and all contents in `uploads`, and deletes the rest, `repos` last. If no repository is left, the last `collect` of the pool deletes `git_trees` and the pool.

**Splitting a pool** (`repositories.md`). Job `split_pool`:

1. Insert the new pool with the old `salt_key` and `split_from`. `expire` leaves this repository alone while the job exists.
2. Copy what the repository reaches or has as a draft, in order of `generation`, 500 changesets in each transaction. With each changeset go its parents, files, contents, `changeset_trees`, `trees` with all their bases, `git_trees`, `tags`, `origins`, and the rows of other parts for these objects. Insert only what is missing. Hard-link the content files, or copy them in a bucket. Files come before rows.
3. In one last transaction: lock the repository row with `FOR UPDATE`. Copy what is new since. `UPDATE repos SET pool_id = <new>`. The composite foreign keys carry the new value to `refs`, `drafts` and `uploads` `[P]`. Add a `collect` job for the old pool with all tips and drafts.

A create that still names the old pool then fails on its foreign key and runs again `[P]`.

## Jobs

```sql
UPDATE jobs SET lease_until = $1, attempts = attempts + 1
WHERE lease_until <= $2 AND job_key = (
  SELECT job_key FROM jobs WHERE run_after <= $2 AND lease_until <= $2 AND kind IN (…)
  ORDER BY run_after LIMIT 1)
RETURNING job_key, kind, repo_id, payload, attempts;      -- $1 now + 5 minutes, $2 now
```

- The text is the same on both databases. The repeated `lease_until <= $2` matters: on PostgreSQL the second of two servers waits for the row and then tests it again. 16 workers took 2,000 jobs, none twice `[P]`. Kinds that need the git copy use the query in `servers.md`.
- Four goroutines run jobs. Each looks every second, and at once after a job was added in this process. One of them does only short kinds, so that a long import does not stop expiry.
- The lease is renewed every minute. If the renewal finds another `attempts`, the job stops: someone else has it.
- **A job must be safe to run twice.** A lease can end while the first worker still runs.
- Done, single job: delete the row, `WHERE job_key = … AND attempts = <mine>`.
- Done, repeating job: `lease_until = 0`, `attempts = 0`, and the newer of the next time and a `run_after` that someone set meanwhile (`events.md` has the statement).
- Failed: `lease_until = 0`, `last_error`, `run_after = now + min(1 hour, 1 minute · 2^attempts)`. A job is never dropped. The metric `tal_jobs_oldest_seconds` by kind shows one that is stuck.

## Schema upgrades

`migrations/<version>.sql` is embedded in the program. `servers.md` defines the numbers and what two neighbouring releases may do to each other. The runner:

1. Take the lock. PostgreSQL: `pg_advisory_lock` on one connection. SQLite: the lock file of `data_dir`.
2. Read `max(version)`. If it is newer than this program allows, stop with a clear message and change nothing.
3. For each missing file: begin, run the text, insert into `schema_migrations`, commit. Both databases undo DDL in a rollback, so a crash leaves the old or the new schema.
4. A PostgreSQL index on a large table needs `CREATE INDEX CONCURRENTLY`, which cannot run in a transaction. Such a file holds this one statement and starts with `-- no transaction`. Before a retry, drop an index of that name if it is invalid.

If the text must differ, there are two files, `<version>.sqlite.sql` and `<version>.postgres.sql`. The main case: SQLite cannot add a foreign key, a `UNIQUE` or a `CHECK` to a table. It needs a new table, a copy and a rename. For this the runner sets `foreign_keys = OFF` before `BEGIN` and runs `PRAGMA foreign_key_check` before `COMMIT`. This is why the schema has no `CHECK` on lists of words.

There are no steps back. To go back on SQLite, restore the backup. A test loads the first schema with data, upgrades both databases, and compares tables, columns and indexes.

## `tal verify`

It can run beside the server. It reads in pages by primary key, so no transaction stays open. A row that disappears meanwhile is not a fault.

1. **Contents.** Each file exists, decodes, has `size` bytes, and gives `content_id` and `git_id`.
2. **Trees.** Rebuild each node from its bases. Compute both ids. Each child exists.
3. **Changesets**, in order of `generation`. Apply the changes to the tree of the first parent and compare `tree_id`. Compute the native id and the git id, `generation`, `depth`, `committed_at`, and that the chain is that of the first parent or new.
4. **Repositories.** Under a shared lock on the repository row, compute `reached` in memory and compare. With `--rebuild`, write it.
5. **Tags** and `git_trees`: compute the ids.

Objects with a row in `erased` or a removal follow the rules of those parts. For 5,687 changesets, steps 2 to 4 took 0.9 s `[P]`. Step 1 is bounded by decoding and hashing, about 100 MB/s for each core.

## Backup and restore

**Order: first the database, then the contents.** Every row in the database copy then has its file, because files are written before rows and no file goes away for 14 days. The other order loses files. In three tests with writers at work, contents first left 45 of 197, 30 of 143 and 167 of 761 rows without a file. Database first left none `[P]`.

`tal backup <dir>`:

1. Make `<dir>/<UTC time>.partial/`.
2. SQLite: `VACUUM INTO '…/tal.db'` on an own connection. PostgreSQL: `pg_dump -Fc`. Both give one consistent state while others write.
3. Read the names of the content files from that same state: on SQLite from the copy, on PostgreSQL in a transaction whose snapshot `pg_dump --snapshot` also used. For each `file_name`: hard-link it from the newest finished backup in `<dir>` if it is there. Otherwise copy it. If a file is missing, a removal ran meanwhile: start again. If it is missing again, stop with an error.
4. Copy `removals/`. `fsync` everything.
5. Write `manifest.json` (release, schema version, database kind, counts, time). Rename the directory without `.partial`.

To drop an old backup, delete its directory. A backup must end within 14 days, or step 5 refuses. The database copy holds `salt_key`, token hashes and all messages, so protect it like the server. With PostgreSQL and archived logs, copy the contents **after** the time you want to return to. In a bucket, versions do this part (`servers.md`).

`tal restore <dir>`, with the server stopped:

1. Refuse if there is no manifest, or if the target has a database. For SQLite that means `tal.db`, `tal.db-wal` or `tal.db-shm`. **An old `-wal` beside a new `tal.db` destroys it.** It happened in a probe by accident, and then in 3 of 3 tries `[P]`.
2. Copy missing files to `contents/` and `removals/`. Never delete one there.
3. SQLite: copy to a temporary name, `fsync`, rename. PostgreSQL: `pg_restore --single-transaction --exit-on-error` into an empty database.
4. Do what `tal db restored` does (`servers.md`), and set `lease_until = 0` in `jobs`.
5. Run `tal verify`. Start the server only if it passes.

## How large, how fast

A native store is larger than a git pack. Packs store differences between versions of a file; we do not.

| | caddy | cli |
|---|---|---|
| Changesets, merges, refs | 5,687, 528, 205 | 14,076, 3,456, 533 |
| `.git` as cloned | 24 MB | 87 MB |
| Contents: number, raw | 16,146, 222 MB | 31,483, 485 MB |
| Contents as stored | 70 MB (109 MB in blocks of 4 KiB) | 200 MB (276 MB); files above 8 MiB stay raw |
| SQLite file | 41 MB | 114 MB |
| PostgreSQL | 52 MB | not measured |
| **Sum with SQLite, in blocks** | **150 MB, 6 times `.git`** | **390 MB, 4.5 times** |
| The same without compression | 298 MB | 667 MB |

Rows for caddy: 26,489 `changeset_files`, 19,205 `trees`, 21,595 `changeset_trees`, 484 `reached`. The git copy comes on top. For git's own repository (332 MB) a sample of one in 60 files gives about 1.6 GB of contents.

| On 4 cores | SQLite | PostgreSQL |
|---|---|---|
| Load caddy | 6.4 s | 6.3 s |
| `readable`, median and 95 %, 86,839 changesets | 0.03, 0.06 ms | 0.10, 0.18 ms |
| Deleting one of 1,024 refs: median, worst | 0.03 ms, 1.3 s | 0.06 ms, 1.1 s |
| Rows for `file_read`, nodes cached or not, median | 0.05, 0.9 ms | 0.25, 1.3 ms |
| `changeset_create`, 1 caller | 231/s | 166/s |
| `changeset_create`, 16 callers | 292/s | 458/s |
| Create and move, 16 callers, one repository | 182/s | 196/s |
| Transactions of one row, 1 and 16 callers | 4,990, 4,121/s | 6,386, 16,635/s |

The disk of the test machine does not wait for its own cache (`nobarrier`). On a disk that does, each `fsync` costs more, and the write rates are lower. No rights check, git copy or event is in these numbers.

## When things fail

| What | Outcome |
|---|---|
| The server dies between a file and its row | A file without a row. The weekly sweep deletes it after 7 days. |
| It dies inside a transaction | Nothing of it exists. |
| It dies after the commit and before the answer | The caller repeats. The same create gives the same id; `request_key` gives the same move. |
| Two creates of the same changeset | One inserts, the other finds the row. Same id. |
| Two creates on one parent | One continues the chain. The other hits `UNIQUE (pool, chain, depth)`, runs again and starts a chain. |
| Create against collector | One gets a foreign key error and runs again. |
| Two moves of one ref | The second waits for the row lock, then gets `conflict`. |
| `unlink` stops halfway | It runs again. A missing file is no error. |
| The disk is full | Writes answer `unavailable`. Reads go on. No row names a half-written file. |
| A content file is damaged | `unavailable` and an error in the log. `tal verify` finds it. Restore this one file from a backup: its name is the same. |
| SQLite is locked longer than 10 s | `unavailable`. |
| A very large ref deletion | It holds the repository row for up to a second or more. On SQLite all writers wait. |

## Security

- **The pool is not a right.** Every read by id goes through `readable`. All ids that a caller names are checked, parents too. `not_found` has the same text for "unknown" and "not yours".
- **Knowing a hash gives nothing.** A `content_id` is accepted only from its own uploader. An upload does the same work and gives the same answer if the pool has the bytes.
- **Forks delete nothing of each other.** A changeset goes only when no ref, draft or child in the whole pool names it.
- **A forced push does not hide.** The dropped commits are a draft for 14 days, so readers of the repository can still read them by id. To hide something at once, use a removal.
- **Decompression.** Only files that we wrote are decoded, and at most `size` bytes.
- **Names of files** are made from hex digits of ours, never from input. Paths of a repository exist only in rows.
- **SHA-1 collisions.** The unique git ids keep the first file. The second gets `invalid`.
- **Limits** on uploads and drafts belong to the access part. Without them one account can fill the disk for 14 days.
- **The file of a deleted content stays on disk for 14 days.** Nobody can read it through the server, because it has no row. A removal of a secret must not wait: it deletes the files at once, and also runs the waiting `unlink` jobs of the pool.

## Left out

| What | Why | What brings it back |
|---|---|---|
| Differences between versions of a file | They would save a lot: git's pack is 3 times smaller than our contents for caddy. But they need a repack, locks, and rules for deleting a base. | Contents that cost more than the servers |
| zstd | A dependency for the same size | Decoding shows up in a profile |
| Sending the stored gzip bytes to HTTP clients | The coded form needs its own `ETag` | Bandwidth as a measured problem |
| Partitions, replicas for reading | Nothing measured needs them | More than one database server is busy |
| Group commit in our code for SQLite | 230 creates a second with one writer | A server on SQLite that is too slow, and cannot move to PostgreSQL |
| `git_trees` and tag rows that no ref needs, while the pool lives | A few kilobytes | A repository with very many moved tags |
| Repair in `tal verify` except `reached` | A wrong derived row means a bug. It should be seen. | A real case |
| Encryption on disk | The disk or the bucket does it | |

## Tests that prove it

Each runs on both databases.

1. **Same schema.** Load `schema.sql`. On SQLite, a text in a `BYTEA` column fails.
2. **Real history.** Import three public repositories. All git ids equal the originals. `tal verify` is silent.
3. **`reached`.** Fork, then delete all refs in random order. Compare with a full walk after each of 20 of them. No row is left at the end.
4. **Isolation.** In a pool with two repositories, ask each for every changeset. The answers equal `git rev-list` from its refs, plus its drafts.
5. **Races.** Eight creators, three collectors, forced moves, two repositories, ten distinct contents, 60 seconds. Every created file is readable at once. At the end `verify` is silent. After all drafts expired, nothing is left that no ref reaches. Then purge one repository; the same holds.
6. **Kill.** `SIGKILL` during test 5, start again. `verify` is silent. There are only files without rows, and the sweep removes them.
7. **Backup.** `tal backup` during test 5, restore elsewhere, `verify`, one clone. Repeat with a collector that deletes contents during the copy.
8. **Restore refuses** a target with a `tal.db-wal`.
9. **Split.** Split a pool while creates run. Both pools pass `verify`. The old one loses what only the moved repository had.
10. **Jobs.** 16 workers, 2,000 jobs, each runs once. Kill a worker: its job runs again after the lease.
11. **Damage.** Change one byte in a content file, a tree and a `tail`. `verify` names each.
12. **Upgrade.** Kill the server in a migration. The next start finishes it. An older program refuses the new schema.
13. **Stack.** 2,000 drafts on each other: creating the last one costs the same as the tenth.
14. **Power loss**, on a machine whose power can be cut: every acknowledged land is there.

## Needs from other parts

- **Import, follow, push:** in each transaction a draft for every new changeset without a child. `rebuild` at the end of an import. Contents through the function here.
- **servers:** `objects_sweep` must also skip every name in the payload of an `unlink` job. Such a file is old and has no row. The sweep must read `contents` first and `jobs` second. The sweep runs with local disks too.
- **removal:** run the `unlink` jobs of the pool at once, and empty the tree cache on every server. Take `pools … FOR UPDATE` before exchanging parents.
- **Every part with a table that names a changeset:** a foreign key to `changesets` with `ON DELETE CASCADE`, or none and a note that the row may outlive it. A table that must **keep** a content alive: a foreign key to `contents`, and one line in step 5 of `collect`.
- **access:** limits on drafts of one account and on bytes in uploads. `expire` calls its function for old tokens and keys.
- **merging:** `expire` calls its function for changes without versions.
- **large files:** `expire` calls its function for `lfs_objects`. The function that inserts contents calls `ParsePointer`.

## Conflicts

1. **`gaps.md`: contents before the database** in a backup. It is the wrong way round. See the measurement above. `servers.md` agrees with this file.
2. **`proposal.md`, `research/storage.md`:** a move is an insert of `(name, sequence + 1)`. Here a counter of the repository gives the number, and the compare is on the row in `refs`, under the row lock. Two orders would exist otherwise.
3. **`repositories.md`:** a fork is "one row and one row per branch and tag". It also needs its rows in `reached`: 484 for caddy, 13,626 for git's repository.
4. **`repositories.md`:** a draft "or an ancestor of one of its tips" is readable. An ancestor that only a draft reaches is not readable by id here. The text allows both readings.
5. **`git_ids`** is a view, not a table. The ids stand in the rows of the objects. A table would store each native id again.
6. **The brief: ids of 32 bytes.** Ids of rows, such as `repo_id`, are 16 random bytes. Ids of objects are 32.
7. **`design.md`:** zstd and a skip-tree graph in later steps. Neither is needed.
8. **`merging.md`, step 2 of `land`:** it returns the old result if `landed` has a row. It must also check that this result is still on the branch. After a force push that dropped it, the caller would hear "landed" about a change that is gone.
9. **`servers.md`:** the collector stops during a backup. With the 14 days before `unlink` it need not.
10. **`events.md`:** commits that a forced push drops are "readable to nobody". Here they are a draft for 14 days, also in a repository that follows a forge. The gain is that a mistake can be undone.
11. **`reading.md`** names `pools.removal_no`. The column is `repos.removal_no`, as in `servers.md` and `removal.md`.

## Checked and not checked

All on 2026-12-27. Go 1.27.5, git 2.43.0, PostgreSQL 16.16, `modernc.org/sqlite` 1.64.0, `pgx` 5.14.0, `klauspost/compress` 1.21.0, 4 cores, ext4 with `nobarrier`. Other programs used the machine too, so times are rough.

**Ran, with a Go program of about 2,800 lines that has the schema, trees, `reached`, create, move, collect, jobs and verify:**

| What | Result |
|---|---|
| `schema.sql` on both databases | Loads unchanged |
| Load of caddy (both databases) and cli (SQLite) | Git trees of all commits equal the originals |
| Trees of git's repository, computed but not stored | 171,005 nodes, 149 MB. 98 of 86,839 roots need a received tree, the same number as in `format.md` |
| `reached`, caddy and git's repository, both databases | All refs of a fork deleted in random order. 9 comparisons with a full walk in each run, all equal, with and without the limit of 1,000 steps |
| Races: 8 creators, 3 collectors, 10 to 15 s, several runs | PostgreSQL 1,765 creates, 263 repeated transactions; SQLite 1,641. Nothing unreadable, nothing left over, also after the purge of a repository |
| Without the pool lock | Changesets were left over in one of two runs. Two `psql` sessions in a fixed order showed the reason |
| `SIGKILL` in the race: 3 rounds on PostgreSQL with the last state checked, 2 on SQLite, then one more on each with full expiry | `verify` silent; 5 to 11 files without a row |
| `SIGKILL` of SQLite during writes, 3 times | `integrity_check` says `ok` |
| Backup in both orders, with restore and `verify` | As told above. The probe did not run a collector meanwhile |
| Split of caddy in one transaction | All 205 refs got the new pool, `verify` silent. 2.3 s on PostgreSQL, 27 s on SQLite. This is why the text above says batches |

The format in the probe was simpler than `format.md`: no salts, no parts, no mode 6. Sizes of trees are nearly the same. Hashing will cost a little more.

**Read** on 2026-12-27:

- https://www.sqlite.org/pragma.html (`synchronous`, `foreign_keys`), https://www.sqlite.org/wal.html (one writer, no network file system, the WAL belongs to its database), https://www.sqlite.org/lang_vacuum.html (`VACUUM INTO` gives one consistent state), https://www.sqlite.org/lang_altertable.html
- https://www.postgresql.org/docs/16/explicit-locking.html, https://www.postgresql.org/docs/16/app-pgdump.html
- https://man7.org/linux/man-pages/man2/fsync.2.html (the directory needs its own `fsync`)
- https://www.rfc-editor.org/rfc/rfc9110.html, section 8.8.3.3 (another `ETag` for a coded form)

From memory, not read again: `CREATE INDEX CONCURRENTLY`, `syncfs`, advisory locks.

**Not checked:**

- The commands `tal backup`, `tal restore` and `tal verify` as programs, the hard links, and names read inside an exported snapshot.
- The split in batches, a split beside writers, and the migration runner. `CONCURRENTLY` was not run.
- A real power loss. A bucket. Several servers.
- `forced`, the walk over chains for protected branches, `draft_keep`, the daily limit in step 9 of create, the renewal of leases.
- The delay before `unlink`. The probe deleted at once, which is harder for the races.
- The answers for SHA-1 collisions. They follow from the unique indexes.
- More than 86,839 changesets. `rebuild` grows with the pool: a million changesets may need 10 seconds or more, with the repository locked.
