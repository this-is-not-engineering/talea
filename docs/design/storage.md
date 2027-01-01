# Storage: the tables, the content files, and the life of stored data

This part owns the SQL schema and the directory of file contents. It says how the rows of a changeset are written, who may read an id, when data is deleted, and how to check, back up and restore a server. The main decision: **each repository keeps a small table, `reached`, that says how far its refs reach on each line of history.** The question "may this repository show this id?" is then two key lookups, with any length of history.

The complete DDL of all parts is in [`schema.sql`](schema.sql). It is the first migration, with all tables from step 1. `[P]` marks something that a probe showed; the last section has the details.

Only the Go package `store` names the tables `changesets`, `changeset_parents`, `changeset_files`, `changeset_trees`, `contents`, `trees`, `git_trees`, `tags`, `reached` and the view `git_ids`. All other packages call its functions. A test checks this (`quality.md`). So another way of storing (`fallback.md`) replaces one package.

## Decisions

| Decision | Why | Alternative refused |
|---|---|---|
| One schema text for both databases | One set of tests. Three textual replacements give SQLite `STRICT` tables, which refuse text where bytes belong. | Two files. They drift apart. |
| `reached`: one row for each repository and chain of first parents | A check took 0.03 ms (SQLite) and 0.1 ms (PostgreSQL) in 86,839 changesets `[P]`. | *Walking back from the tips:* 260 to 910 ms `[P]`. *Skip pointers:* they still read about 20,000 rows there, because history with many merges defeats them `[P]`. *One row for each reached commit:* a fork would copy 86,839 rows, not 13,626. *Bitmaps:* a second format to keep right. |
| A tree row holds only the difference to the older version of its directory, if that is smaller | Trees of git's own repository: 149 MB, not 4,347 MB `[P]` | Full trees. Splitting wide directories into parts, which is a new hashed format. |
| Contents are one file each, compressed with gzip from the standard library | No new dependency, and as small as zstd: 70.1 MB against 72.6 MB `[P]` | *zstd:* it reads 3.5 times faster, 425 against 121 MB/s, but a source file of 14 KB needs 0.1 ms either way. *Packs:* much smaller, but they need a repack and locks. *Contents in the database:* backups and the WAL would carry them. |
| Each written file gets a new random name, stored in the row | A name is never reused, so deleting an old file cannot hit a new upload. The rule is the same on disk and in a bucket. | The hash as the name. An upload and the collector then need a common lock. |
| On PostgreSQL the moves in one pool run one after the other | Chains belong to the pool, and a move can change them. Without this lock, 1 of 77 runs with three repositories ended with a wrong row in `reached` `[P]`. Creates do not wait. | A lock for each chain. More code, and a new order of locks. |
| Foreign keys guard the collector | The database sees each race. The loser gets an error and runs again. | A grace time and hope. A stop of all writes. |
| The collector starts from what expired | Its cost is what it deletes. | Mark and sweep over the pool. |
| A deleted content row leaves its file for 14 days | A backup, or a restore to a point in time, still finds the file. | Stopping the collector during a backup. That does not help a restore from logs. |
| `ref_moves` has one number series for each repository | One total order. The git copy, snapshots and events use it. | One series for each ref. Then two orders exist, and a push of two refs has no single place in the log. |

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
| `trees_by_git_id` | may git fetch this directory (`Reachable` in `git-side.md`) |
| `refs_by_changeset`, `drafts_by_changeset` | is a changeset still named |
| `refs_by_tag`, `tags_by_target` | is a tag still named; without them the deletion of 200 changesets took 365 ms on SQLite and 906 ms on PostgreSQL, with them 57 and 35 ms `[P]` |
| `drafts_by_principal` | limit of open drafts (`access.md`) |
| `drafts_by_expiry`, `uploads_by_expiry` | what has expired |
| `drafts_by_time` | drafts of a repository, newest first (`reading.md`) |
| `ref_moves_by_ref`, `ref_moves_by_key` | log of one ref; the same `request_key` again |
| `landed_by_result`, `landed_by_move` | which source became this commit; foreign key |
| `jobs_by_time` | next job |

Every foreign key has an index on its own side if the parent row is deleted in daily work. Without it each delete reads the whole child table.

### Chains and `reached`

A **chain** is a run of changesets in which each is the first parent of the next. `depth` counts first parents from the root, which has depth 1. Two rules make a branch stay on one chain:

- **A create** continues the chain of its first parent only if this repository does not reach that parent, and the next place is free. So a stack of drafts is one chain, and so is a line of history during an import. Every other new changeset starts a chain with a new random `chain_id`, and its depth goes on counting.
- **A move** that puts a new chain directly on the old value of the branch joins it to the chain of the old value.

Without these rules every draft on the tip takes the next place, although another one lands first. `reached` then grows with nearly every land. With them, 1, 2, 8 and 32 agents on one branch left exactly one row after 131 to 331 lands `[P]`. A new row comes only with a side line that is merged or forced in.

```sql
-- create: the chain to continue; no row: a new one. $1 pool, $2 first parent, $3 repository
SELECT p.chain_id FROM changesets p WHERE p.pool_id=$1 AND p.changeset_id=$2
  AND NOT EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=$3 AND h.chain_id=p.chain_id AND h.depth>=p.depth)
  AND NOT EXISTS (SELECT 1 FROM changesets c WHERE c.pool_id=p.pool_id AND c.chain_id=p.chain_id AND c.depth=p.depth+1);

-- move: join the new chain to the old one. $1 chain of the old value, $2 pool, $3 chain of the new value,
-- $4 its depth, $5 depth of the old value + 1, $6 old value, $7 repository
UPDATE changesets SET chain_id=$1 WHERE pool_id=$2 AND chain_id=$3 AND depth<=$4 AND $1<>$3
  AND EXISTS (SELECT 1 FROM changesets c CROSS JOIN changeset_parents e WHERE c.pool_id=$2 AND c.chain_id=$3 AND c.depth=$5
    AND e.pool_id=$2 AND e.changeset_id=c.changeset_id AND e.position=0 AND e.parent_id=$6)
  AND NOT EXISTS (SELECT 1 FROM changesets c WHERE c.pool_id=$2 AND c.chain_id=$1 AND c.depth=$5)
  AND NOT EXISTS (SELECT 1 FROM repos p CROSS JOIN reached h
    WHERE p.pool_id=$2 AND p.repo_id<>$7 AND h.repo_id=p.repo_id AND h.chain_id=$3);
```

If the join changed rows, the move also deletes the repository's own row in `reached` for the chain `$3`, unless its depth is above `$4`. The last condition of the join protects the rows of other repositories.

`chain_id` can therefore change. Only `reached` refers to it. No cache and no other table may hold it.

If a repository reaches a changeset, it reaches all changesets below it on the same chain. So one number for each chain is enough.

```sql
-- readable: $1 pool, $2 id, $3 repository, $4 now
SELECT 1 FROM changesets c WHERE c.pool_id=$1 AND c.changeset_id=$2 AND (
  EXISTS (SELECT 1 FROM reached h WHERE h.repo_id=$3 AND h.chain_id=c.chain_id AND h.depth>=c.depth)
  OR EXISTS (SELECT 1 FROM drafts d WHERE d.repo_id=$3 AND d.changeset_id=c.changeset_id AND d.expires_at>$4))
```

A changeset that is neither reached nor a draft itself is not readable by its own id, even if a draft stands on it. The history of that draft still shows it.

The id of an annotated tag is readable if a ref of this repository names it, directly or through a chain of tags. The tag of another fork is `not_found`.

**Example.** `main` has chain A with c1 to c5. Two drafts start at c3: d1 opens chain B at depth 4, and d2 continues it at depth 5. A merge m has the parents c5 and d2. It opens chain C at depth 6. When `main` moves from c5 to m, m joins chain A, and chain C is gone.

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

Both return the ranges that they raised or lowered; `moveRefs` needs them for the drafts.

After 1,000 steps, `release` stops and calls `rebuild`: it reads ids, chains and parents of the pool, walks from the refs in memory, writes the rows that differ, and returns the same ranges. This took 0.5 to 1.4 s for 86,839 changesets `[P]`. Without this limit one deletion took 6.6 s `[P]`.

On SQLite the order of a join must be fixed. Write these queries with `CROSS JOIN … WHERE`, not `JOIN … ON`. In a probe SQLite chose to scan the pool instead, and the query did not end in 60 seconds `[P]`. PostgreSQL needs the setting under "Database settings". The exact text of the two inner queries:

```sql
-- parents on other chains: $1 pool, $2 chain, $3 old depth, $4 new depth
WITH span_rows AS MATERIALIZED (SELECT pool_id, changeset_id FROM changesets
  WHERE pool_id=$1 AND chain_id=$2 AND depth>$3 AND depth<=$4),
span_parents AS MATERIALIZED (SELECT e.pool_id, e.parent_id FROM span_rows CROSS JOIN changeset_parents e
  WHERE e.pool_id=span_rows.pool_id AND e.changeset_id=span_rows.changeset_id)
SELECT p.chain_id, max(p.depth) FROM span_parents CROSS JOIN changesets p
WHERE p.pool_id=span_parents.pool_id AND p.changeset_id=span_parents.parent_id AND p.chain_id<>$2
GROUP BY p.chain_id;

-- highest depth still held: $1 pool, $2 chain, $3 depth, $4 repository
SELECT c.depth FROM changesets c WHERE c.pool_id=$1 AND c.chain_id=$2 AND c.depth<=$3 AND (
  EXISTS (SELECT 1 FROM refs r WHERE r.pool_id=c.pool_id AND r.changeset_id=c.changeset_id AND r.repo_id=$4)
  OR EXISTS (WITH kids AS MATERIALIZED (SELECT pool_id, changeset_id FROM changeset_parents
      WHERE pool_id=c.pool_id AND parent_id=c.changeset_id),
    kid_rows AS MATERIALIZED (SELECT k.chain_id, k.depth FROM kids CROSS JOIN changesets k
      WHERE k.pool_id=kids.pool_id AND k.changeset_id=kids.changeset_id)
    SELECT 1 FROM kid_rows CROSS JOIN reached h
    WHERE kid_rows.chain_id<>c.chain_id AND h.repo_id=$4 AND h.chain_id=kid_rows.chain_id AND h.depth>=kid_rows.depth))
ORDER BY c.depth DESC LIMIT 1;
```

**Is `old` a first parent of `new`, at any distance?** (Rule for protected branches.) Same chain: compare depths. Another chain: go to the lowest changeset of `new`'s chain, take its first parent, and repeat, until the chain is the same or the depth is below `old`. The general question "is it an ancestor" uses the graph in `reading.md`.

### Trees

`trees` has one row for each distinct directory. `tree_id` and its bytes are in `format.md`. The column `data` is our own, not hashed, and can change with a migration. It is a list of entries in plain order:

```
uvarint name length ‖ name ‖ mode (1 byte)
  ‖ child id [32]              not for mode 4 (submodule)
  ‖ uvarint size               only for modes 1 to 3
  ‖ git id of the child [20]
```

If `base_id` is set, `data` has only the entries that differ from the base. An entry with mode 0 ends after the mode and means "removed". An empty tree has empty bytes, not NULL. A nil slice in Go becomes NULL, and the insert fails.

**Writing.** The base is the node at the same path in the first parent. Use it if the full list is above 1,024 bytes, the difference is below half of it, and the base has `base_depth` below 31. Take `base_depth` from the stored row of the base. A node that was computed again may have a base in the database although it had none in memory, and the chain then grows without a limit. Otherwise store the full list with `base_depth = 0`.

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

1. Write to `tmp/`, and compute SHA-256 and the git id on the way. Stop with `too_large` at the limit that the caller of the function gives.
2. If the size is at most 8 MiB, compress with `gzip.DefaultCompression`. Keep the result if it is below 90 % of the size. Else keep the raw bytes.
3. `fsync` the file. Rename it to its name. `fsync` the directory. A new `<ab>` directory also needs an `fsync` of its parent.
4. Then insert the row, in the transaction that needs it, with `ON CONFLICT (pool_id, content_id) DO NOTHING`.
5. If the row was there already, delete the new file after the answer is sent.

Steps 1 to 3 run also when the pool has the content. The caller then cannot learn from the time or the traffic that another fork has it. `syncfs` once for each batch may replace step 3 in an import: 15,400 files a second against 1,360 `[P]`.

**Ids and ranges.** Ids are over the raw bytes, so compression never changes an id. It can be changed later without a migration.

`RowID`, a `[16]byte`, is the id of a repository, a pool or a principal. It stands in `internal/format` beside `ID`, because `access` needs it too and cannot import `store`.

```go
// Readable answers for each id of a changeset or tag. All other parts ask here, never the pool.
func (s *Store) Readable(ctx context.Context, repo RowID, ids []ID) ([]bool, error)

// ReadTrees returns up to 64 directory nodes, from the cache or the database.
func (s *Store) ReadTrees(ctx context.Context, pool RowID, trees []ID) ([]*Node, error)

// OpenContent returns the raw bytes and their size. ReadTail and ReadTag return the text of a changeset or tag.
// All three return ErrBlocked for what a removal blocks in this repository or in its pool.
func (s *Store) OpenContent(ctx context.Context, repo, pool RowID, content ID) (io.ReadSeekCloser, int64, error)
func (s *Store) ReadTail(ctx context.Context, repo, pool RowID, changeset ID) ([]byte, error)
func (s *Store) ReadTag(ctx context.Context, repo, pool RowID, tag ID) ([]byte, error)
```

Only `Readable` checks what a repository may see. The callers of the others got the id from a readable changeset. The repository is an input because a `repo_admin` can block something in one repository and not in its forks. `Reachable`, the same question for the git ids that a fetch asks for, is in `git-side.md`; it also belongs to this package.

A raw file is returned as it is and can seek. A gzip file is decoded into memory, at most 8 MiB, and limited to `contents.size`; a longer or shorter result is an error. So `http.ServeContent` answers `Range` for both.

### Database settings

**SQLite.** `_txlock=immediate`, `busy_timeout=10000`, `journal_mode=WAL`, `synchronous=FULL`, `foreign_keys=1`, `cache_size=-65536`. One connection writes. Eight read, with `query_only=1`. `FULL` is needed: with `NORMAL` a power loss can undo a commit that a caller already heard about. The file must be on a local disk.

**PostgreSQL** 16 or newer. The server refuses to start if the encoding is not UTF-8, if the collation is not `C` or `C.UTF-8`, or if `fsync` or `full_page_writes` is off. It sets `synchronous_commit = on` for its own sessions. The isolation level is `READ COMMITTED`.

The time limits of a connection are in `servers.md`.

**Placeholders.** Every statement in the code uses `$1`, `$2` and so on. Both drivers bind them by number, also when one is repeated or they are out of order `[P]`. A name such as `:repo`, or a `?`, in the SQL of these files stands for such a number. PostgreSQL refuses both forms.

The import job runs `ANALYZE` at its end. On SQLite the server runs `PRAGMA optimize` once a day. **On PostgreSQL the columns `pool_id` and `repo_id` have no statistics.** The migration runner sends this at its end:

```sql
DO $$ DECLARE r record; BEGIN
  FOR r IN SELECT a.attrelid::regclass AS t, a.attname AS c
    FROM pg_attribute a JOIN pg_class k ON k.oid = a.attrelid
    WHERE k.relkind = 'r' AND k.relnamespace = current_schema()::regnamespace
      AND a.attname IN ('pool_id', 'repo_id') AND a.attstattarget IS DISTINCT FROM 0
  LOOP EXECUTE format('ALTER TABLE %s ALTER COLUMN %I SET STATISTICS 0', r.t, r.c); END LOOP;
END $$;
```

The reason: a pool that is newer than the last `ANALYZE` is not in the statistics, and PostgreSQL then expects one row for it. Every index that begins with `pool_id` looks equally good, and it reads the whole pool in a loop inside a loop. In a new pool with 200 changesets the query for "parents on other chains", written with plain joins, took 1.6 s, and with 1,000 it did not end in 3 s. Without statistics it took 2.5 ms `[P]`.

That is not enough in a database with fewer than 300 changesets. PostgreSQL takes a 200th of the rows for one pool, which is one row or less, and every index looks equally good again. A move holds the pool meanwhile. So these statements of a move take each step in a `MATERIALIZED` CTE: the two queries above, the parent below a chain, the two that close changes, and the one that drops the drafts of what a move raised. A land beside 260 or 280 changesets took 4 to 8 s while the first query and the one for gained changes used plain joins, and less than 1 s with the CTEs. In a pool of 254 changesets "highest depth held", over a chain of 70, took 480 ms with plain joins and 3 ms with the CTEs `[P]`.

**One transaction helper** for both. It runs the whole operation again, up to 5 times with a short random pause, if the database reports a lost race: PostgreSQL `40001`, `40P01`, `23503`, `23505`; SQLite 5, 787, 1555, 2067. Then it answers `unavailable`. "Whole" includes the checks before the transaction, because the parent may be gone. A time limit (`55P03`, `57014`, `25P03`) or a lost connection is `unavailable` at once, without another try.

**Order of locks**, for all parts: on PostgreSQL the shared advisory lock below, then `pools`, then `repos` in order of `repo_id`, then `homes`, then other rows. A transaction that moves refs or writes an event takes the repository with `FOR NO KEY UPDATE`; `FOR UPDATE` would wait for every open create. Running again after `40P01` stays as the safety net.

**`LockPool(tx, pool)`** is the only way to take a pool row `FOR KEY SHARE`. On PostgreSQL it first takes the shared advisory lock of `removal.md` ("Step 3: the block"). A removal needs the row `FOR UPDATE`, and without the second lock new creates pass it again and again. A transaction that later moves refs, too, calls it at its beginning. On SQLite it does nothing.

## Operations

| Name | Input | Output | Right | Errors | Step | MCP |
|---|---|---|---|---|---|---|
| `draft_keep` | `repo`, `changeset_id`, `days` (1 to 90) | `expires_at` | `write` | `not_found`, `invalid` | 5 | no |
| `tal verify [--rebuild]` | | one JSON line for each fault, then counts; exit code 1 if there is a fault | shell on the server | | 1 | no |
| `tal backup <dir>` | | the new directory | shell on the server | | 1 | no |
| `tal restore <dir>` | | | shell on the server | | 1 | no |

`draft_keep` is for a product with open reviews. It extends the draft and the drafts below it, and never shortens. It answers `denied` in an archived repository.

Uploads and `changeset_create` are defined in `writing.md`, reading in `reading.md`, repositories and refs in `events.md`, `land` in `merging.md`. This file has their storage part.

### The storage part of an upload

The function `RefuseRemoved` (`removal.md`) and the write of the content come before the transaction. There are no removals until step 5 of the plan. Until then this function returns at once, here and in a create. The limit is 100 MiB. From step 5 on it is 5 GiB, because the bytes may become an LFS object; `changeset_create` then holds ordinary files to 100 MiB.

In one transaction:

1. Call `LockPool`. Read which removals the pool has. If there is one that `RefuseRemoved` did not see, run again.
2. Insert `contents`. Insert `uploads` with `expires_at` 24 hours from now, or extend the row.

`changeset_create` accepts a `content_id` only if `uploads` has a row for this repository and this caller. For a file that is already in the repository, the caller names revision and path.

### The storage part of a new changeset

One function serves `changeset_create`, `land`, `changeset_combine`, import and push. Before the transaction:

1. Check that each parent is readable. Load its row and the tree nodes on the changed paths. The lookup of a path stops at an entry that is no directory.
2. Sort the changes by path. Drop each change that changes nothing. Otherwise one git commit gets two native ids `[P]`.
3. Call `RefuseRemoved` for the contents, names and message. Write new contents to files. Compute the new nodes, the git ids and the native id (`format.md`).

In one transaction:

4. Call `LockPool`. Read `pools.salt_key` and the removals of the pool. If the key, a parent's git id or the list of removals is not the one used in step 3, run again. If a removal is in the phase `hold` and a parent waits for its new value, answer `unavailable` (`removal.md`, which names the other cases of that phase).
5. Insert `contents`, in order of id, then `trees`, bases first. Both do nothing if the row exists. A new content that is an LFS pointer also gets a row in `lfs_pointers` (`large-files.md`).
6. Choose the chain with the query under "Chains". Read the parent's row here again: a move may have changed its chain.
7. Insert `changesets`, or do nothing if the id exists. **Only if it was inserted**, insert `changeset_parents`, `changeset_files` and `changeset_trees`.
8. Insert `origins`. Insert `drafts` for 14 days with the caller's account, or raise `expires_at` if the row exists.
9. Go down the first parents while they are drafts of this repository, and raise their expiry too. Stop at the first one that already lives until one day before the new date. A stack of n drafts then costs n updates once a day, not for each new draft.
10. Commit. After the answer, delete own files that were not needed.

A repeated call with the same `time` gives the same id and a new expiry date, nothing else.

**An import or a push** stores many changesets before any ref names them. Each transaction of an import inserts a draft for every new changeset that has no child in the same transaction, with `principal_id` NULL. A push makes every new changeset a draft, because the commits of a refused push stay readable. `principal_id` is then the caller for the last changeset of each pushed ref, and NULL for all others. A row with NULL counts for nobody's limit, so a long branch does not use it up. Step 8 of `moveRefs` deletes the drafts that are on a branch. The others expire, also after a crash; without them the rows would stay for ever. `advance` in each move is enough for `reached`: 1,031 refs of git's repository with 13,626 rows took 2.1 s on SQLite and 7.0 s on PostgreSQL `[P]`.

**After a unique violation**, roll back and look up the git ids of the changeset and of its new contents. Three cases:

- A row has the same git id and another native id, and its bytes are equal: use that row.
- The same, but the bytes differ: `invalid`. This is a SHA-1 collision. A second try would fail in the same way.
- No such row: another create took the place in the chain. Run again.

### The storage part of `moveRefs`

`merging.md` has the steps of `land` around it. The texts of all parts write `moveRefs`, `appendEvent` and `syncCopy`. In Go the three names begin with a capital letter, because other packages call them. `SyncCopy` is in `gitcopy`, the others are in `store`:

```go
// MoveRefs is the only function that changes refs. An error refuses the whole call.
func (s *Store) MoveRefs(ctx context.Context, m MoveCall) ([]Moved, error)

type MoveCall struct {
	Repo          RowID
	Caller        *access.Caller
	Epoch         int64  // of the home, as this server has it in memory
	Via           string // the word for ref_moves.via
	RequestKey    string // "": none
	Atomic        bool   // one refusal undoes all moves; always true for land and ref_set
	Moves         []Move // at most 1,000, deletions first
	JustStored    []ID   // changesets and tags that this import, follow or push has stored or found
	DefaultBranch string // a follow sets it with its last moves; "": it stays
}

// The ids are those of changesets, or of annotated tags. nil: the ref is absent.
type Move struct {
	Ref      string
	Old, New *ID
	Force    bool     // New need not contain Old. A push always sets it: git does not send the option of its user
	Land     *Landing // only for land
}

type Landing struct {
	Source      ID
	SourceRepo  *RowID // nil: this repository
	How         string
	MergedFiles int
	Pairs       []Pair // the mapping of merging.md
}

type Pair struct {
	From ID `json:"from"`
	To   ID `json:"to"`
}

type Moved struct {
	MoveNo, EventNo int64 // 0: this ref did not move
	Refused         error // why; in an atomic call only the refused move has it
}

// AppendEvent writes one event and returns its number. The caller holds the lock on the repository row.
func (s *Store) AppendEvent(ctx context.Context, tx *sql.Tx, repo RowID, kind string,
	moveNo *int64, principal *RowID, data any) (int64, error)
```

All of this is one transaction. Step 1 runs once. Steps 2 to 11 run for each move, one after the other. **"Roll back" below means the whole call if it is atomic. In any other push, import or follow only this ref is left out, and the others go on.** Steps 2 to 5 write nothing, so there is nothing to undo for it. A wrong epoch or mode refuses the whole call in every case.

1. Lock the pool: `SELECT 1 FROM pools WHERE pool_id = $1 FOR NO KEY UPDATE`. Then lock the repository and its home with the statement in `servers.md`. If the repository is in another pool by now, run again. On SQLite, `BEGIN IMMEDIATE` is the lock.
2. If `request_key` is set and has a row, roll back. If the row has another `launched_by` than the caller, answer `invalid`: two people who use one shared identity must not get each other's result. Return the earlier result if the ref still contains it. If a later move dropped it, answer `invalid`.
3. Compare the epoch (`servers.md`), then the mode and the rules for names of refs (`events.md`), then rights and path rules (`access.md`), then the required checks (`checks.md`). For the last one `land` passes its source, the repository of the source, and the pairs of a new changeset and the one that it was made from.
4. May the ref point to the new value? It must be readable in this repository, or in the source repository that the caller named and may read, or be one of `JustStored`. Without this check a caller could move a branch to a private changeset of another fork. The value of a branch is a commit, never a tag.
5. Read the ref. Compare with the expected old value, "absent" included. If it differs, roll back and answer `conflict`.
6. Take the next number: `UPDATE repos SET move_no = move_no + 1 WHERE repo_id = $1 RETURNING move_no`. Only a ref that passed steps 2 to 5 takes one, so the numbers have no gap. Then write or delete the row in `refs`.
7. Join the chain of the new value if the condition holds. Then `advance` for the new value and `release` for the old one.
8. **Drafts.** Delete the drafts of this repository in the ranges that `advance` raised, because they are on a branch now. In the ranges that `release` lowered, insert each changeset as a draft of 14 days with `principal_id` NULL; an existing draft only gets the later date. So everything that a forced push or a deletion drops stays readable by id and can be put back, and the collector needs no other starting point.
9. Insert `ref_moves`. `forced` is 1 if the old changeset is not an ancestor of the new one.
10. For a `land`, write `landed`. A row that exists stays if the tip still contained its `landed_id`; else it is replaced (`merging.md`). Ask again for the tests that only the source has passed (`checks.md`).
11. Call `appendEvent` (`events.md`), which alone raises `event_no`.

After the last move, set the default branch if the call or the rule for a first push (`events.md`) asks for it. Commit. Return `move_no` and `event_no` for each ref.

If a required check is missing, the ref is refused, and `moveRefs` rolls back in the sense above. After that transaction, a second one asks for the check. If the source came from another repository, it also makes the source a draft here, so that a runner of this repository can read it (`checks.md`, `merging.md`).

A create does not wait for these locks: it takes only `KEY SHARE` locks on `pools` and `repos`.

### `repo_fork`

In one transaction:

1. Call `LockPool`. If a removal of the whole pool is open, answer `unavailable`. Read the source row `FOR SHARE`, so that `refs` and `reached` belong together. Then read the row of the new owner in `principals` `FOR KEY SHARE`.
2. Insert `repos`, `homes` with epoch 1 and this server, and the rule for the default branch (`access.md`).
3. Copy `refs` and `reached` with `INSERT … SELECT`. Copy the rows of `lfs_objects` that the fork's `reached` needs (`large-files.md`).
4. Write one row in `ref_moves` for each ref, `via = 'fork'`. Call `appendEvent` for `created` and for each ref.
5. Add the job for the git copy, and at the first fork of the pool the job `base` (`servers.md`).

Copying refs and `reached` took 65 to 220 ms for 1,024 refs and 13,626 chains `[P]`. Drafts and uploads are not copied.

## Expiry and deletion

| Thing | Life | Extended by |
|---|---|---|
| Upload | 24 hours | the same upload |
| Draft | 14 days | the same create, a draft on top of it, `draft_keep` |
| Each changeset that a forced push or a deletion drops | 14 days, as a draft | the same |
| File of a deleted content row | 14 days | never |
| File without a row, after a crash | 7 days | never |

**The job `expire`** runs every 10 minutes, and again at once if it found a full batch of 100. It leaves a pool alone while a removal in it is `blocked` or `running`: the plan names its drafts. For each expired draft, one transaction:

1. Lock the pool, as in `collect`.
2. `DELETE FROM drafts … AND expires_at <= now`. No row: someone extended it. Stop.
3. Delete the rows in `checks` of this repository for the changeset, if no ref reaches it.
4. Call `collect` with this changeset.

For an expired upload: lock the pool, delete the row, and call `collect` with its content. The job also calls the functions for old tokens and SSH keys (`access.md`), for the output of old checks (`checks.md`), for changes without versions (`merging.md`) and for rows of `lfs_objects` that no pointer needs (`large-files.md`).

**`collect(tx, pool, changesets, contents)`**

1. Lock the pool: `SELECT 1 FROM pools WHERE pool_id = $1 FOR NO KEY UPDATE`. Two collectors that each delete one of two children would otherwise both see the other child, and both leave the parent for ever `[P]`. Creates do not wait for this lock.
2. Take a changeset from the list. Remember its parents, trees and contents. Delete it if no ref, no draft and no child names it. The tables that hang on it, tags included, follow by `ON DELETE CASCADE`. `erased` does not: delete its rows for the changeset and its tags in the same statement group. If the changeset was deleted, add its parents to the list.
3. After 200 changesets, put the rest of the list into a new job `collect`.
4. Delete each remembered tree that has no row in `changeset_trees` and is no base. Then try its base.
5. Delete each content, remembered or given, that has no row in `changeset_files`, `uploads` or `lfs_objects`.
6. Put the names of the files into a job `unlink`, `run_after` in 14 days, payload `{"pool": "…", "names": […]}`, at most 1,000 names.

The delete of the `collect` job is in the same transaction as its work. If the pool has no repository and no other `collect` job then, delete its `git_trees` and `snapshots`, and the pool. Like `expire`, the job leaves a pool alone while a removal in it is `blocked` or `running`, and tries again a minute later: a changeset that it would take can have a new form that the removal has yet to switch to.

**Why a create is safe against this.** A create inserts a row that points to a content, tree or parent. If the collector deletes it first, the insert finds no target and gets a foreign key error, and the create runs again: it writes the content again, or answers `not_found` for the parent. If the create is first, the delete gets the error and the collector runs again.

**The job `purge_repo`** runs 30 days after `repo_delete`, on any server. Its `job_key` is `purge_repo/<repo id in hex>`. Its payload is `{"mode": "normal"}`, with the mode that the repository had before the deletion. Only `repo_restore` reads it (`events.md`).

1. In the first transaction, lock the repository row. If the mode is not `deleted`, or the 30 days are not over, stop. Come back later if a removal that names the repository is `blocked` or `running`, or if a job `split_pool` or `unborrow` for it exists. Set the mode to `purging`. From now on every call answers `not_found`, `repo_restore` too, so nobody gets a repository back that is half empty.
2. Delete in batches of 10,000 rows, in this order: `events`, `checks`, `landed`, `ref_moves`. `events` and `landed` name rows of `ref_moves`. In `events` and `ref_moves` the lowest numbers go first, so the rules about gaps hold between two batches (`quality.md`).
3. In the last transaction, lock the pool and the repository. Add one `collect` job with all changesets in `refs` and `drafts` and all contents in `uploads` and `lfs_objects`. Give the rows of `rewrites` about merges with a resolution to the repositories of the pool that have the merge, or `land` there would answer "already" for a source without its work (`merging.md`). Delete `refs`, `reached`, `drafts`, `uploads`, `lfs_objects`, `change_versions`, `changes`, `rewrites`, `follows`, `imports`, `ref_rules`, `path_rules`, the `snapshots` with kind `copy`, the `grants` with this repository as their scope, its rows in `jobs` of the kinds that only a home runs (`servers.md`), and `repos`. `homes` and `copies` follow. Without the home such a job would wait for ever. Clear `forked_from` in the forks of a public repository (`access.md`).

`origins`, `access_changes` and `removal_repos` stay as records. The base of the pool stays while another repository is in it (`servers.md`).

**Splitting a pool.** The job `split_pool` moves one repository to a pool of its own, when its visibility changes (`events.md`). It is a long job, and every step can run again.

1. If a removal of the pool or a block of this repository is open, come back later. Insert the new pool with the old `salt_key` and `split_from`. Keep its id in the payload of the job, with the number of removals of the old pool that concern this repository, also the cancelled ones. While the job exists, `expire` leaves this repository alone, its drafts, uploads and LFS rows, and `repo_fork` of it answers `unavailable`, because a fork made now would stay in the old pool.
2. Copy what the repository reaches or has as a draft, in order of `generation`, 500 changesets in each transaction. With each changeset go its parents, files, contents, `changeset_trees`, `trees` with all their bases, `origins`, `erased` and `lfs_pointers`. Of `git_trees` go only those of the copied trees, and of the directories without a file that they name: the others hold file names of other forks. A copied changeset gets a negative `chain_id` of its own until step 4, because a move may renumber the chains of the old pool meanwhile, and `UNIQUE (chain_id, depth)` could then clash. With the last batch go the contents that `uploads` and `lfs_objects` of the repository name. Insert only what is missing. **Files come before rows:** set the time of the file to now, then hard-link it. A link has the time of the old file, and `objects_sweep` deletes an old file without a row. In a bucket, copy.
3. Each of these transactions looks for a removal first and then locks the old pool. A removal counts if one is open, or if the number of step 1 has changed: one can start and end between two batches. Then delete the rows and the directory of the new pool, and begin again when the removal has ended. So a removal waits for one batch and this deletion, not for the split, and no copy of a secret is left behind.
4. In one last transaction: lock the old pool `FOR NO KEY UPDATE`, then the repository `FOR UPDATE`. Then look for a removal once more, as in step 3.
   - Copy what is new since step 2.
   - Copy the annotated tags that a ref of the repository names or has named (`refs`, `ref_moves`), with the tags that they point to and their `erased` rows. A tag that only another fork has stays behind. Tags go here and not with the batches, because one can be made on a changeset that was copied already.
   - Give each copied changeset the `chain_id` that it has in the old pool now. Leave one that has left the old pool since its batch.
   - Copy the block list of the old pool: all rows of `removal_targets`, `retired_git_ids` and `removal_prints`, the last with new `print_id`. Without it a removed secret could come back through the new pool.
   - Delete the repository's rows in `rewrites`, `change_versions` and `checks` whose changeset is not in the new pool. It expired here and lives on only in a fork. Such a row would stop the next statement `[P]`.
   - `UPDATE repos SET pool_id = <new>`. The composite foreign keys carry the new value to every table that has the pair `[P]`.
   - Add a `collect` job for the old pool with all tips, drafts, uploads and LFS objects, and the job `unborrow` (`servers.md`). If something left the old pool after its batch, add a `collect` job for the new pool too: with the changesets that still have a negative `chain_id`, and the contents that no file, upload or LFS row of that pool names.

A call that read the old pool before the switch finds out in its own transaction. `changeset_create`, `land` and `ref_set` read the repository's pool again and plan again. An upload or a push fails on its foreign key and is answered `unavailable`. `FOR UPDATE` waits for every open create in the repository. If it reaches the time limit, the job tries again.

## Jobs

```sql
UPDATE jobs SET lease_until = $1, attempts = attempts + 1
WHERE lease_until <= $2 AND job_key = (
  SELECT job_key FROM jobs WHERE run_after <= $2 AND lease_until <= $2 AND kind IN (…)
  ORDER BY run_after LIMIT 1)
RETURNING job_key, kind, repo_id, payload, attempts;      -- $1 now + 5 minutes, $2 now
```

- `now` is the clock of the database on PostgreSQL (`servers.md`). The text is the same on both databases. The repeated `lease_until <= $2` matters: on PostgreSQL the second of two servers waits for the row and then tests it again. 16 workers took 2,000 jobs, none twice `[P]`. Kinds that need the git copy use the query in `servers.md`. Each change of home sets, in its transaction: `UPDATE jobs SET lease_until = 0, run_after = :now WHERE repo_id = :repo AND attempts > 0 AND kind IN (the kinds of a home)`.
- Nine goroutines run jobs, and each looks every second. Four do the jobs on rows and contents, such as `expire`, `collect` and `split_pool`. Two do `import`, `follow`, `follow_switch` and `mirror`, and two do `purge_repo` and the other jobs on git copies, so that a long import does not stop expiry. One does only `removal_*`, so that nothing can hold up a removal: `removal_scan` and `removal_run`, and when none of these is due, `removal_repo` of its homes.
- **The lease is the proof.** The worker keeps the `lease_until` that it wrote. It renews every minute. Each renewal and each end has `WHERE job_key = $1 AND lease_until = $2`, with the kept value as `$2`. No row: someone else has the job, so stop and write nothing more. `attempts` is no proof, because a repeating job sets it back to 0. A removal's job also checks the lease at the end of each of its transactions, and writes nothing without it. On PostgreSQL the renewal goes on beside that transaction; on SQLite it waits.
- **A job must be safe to run twice.** A lease can end while the first worker still runs.
- Done, single job: delete the row.
- Done, repeating job: `lease_until = 0`, `attempts = 0`, and the newer of the next time and a `run_after` that someone set meanwhile (`events.md` has the statement).
- Failed: `lease_until = 0`, `last_error`, `run_after = now + min(1 hour, 1 minute · 2^attempts)`. A job is never dropped. The metric `tal_job_late_seconds` by kind shows one that is stuck.
- The job `verify_rows` runs the row rules of `quality.md` once a day.

## Schema upgrades

`migrations/<version>.sql` is embedded in the program. `servers.md` defines the numbers and what two neighbouring releases may do to each other. The runner:

1. Take the lock. PostgreSQL: `pg_advisory_lock` on one connection. SQLite: the lock file of `data_dir`.
2. Read `max(version)`. If it is newer than this program allows, stop with a clear message and change nothing.
3. For each missing file: begin, run the text, insert into `schema_migrations`, commit. Both databases undo DDL in a rollback, so a crash leaves the old or the new schema.
4. A PostgreSQL index on a large table needs `CREATE INDEX CONCURRENTLY`, which cannot run in a transaction. Such a file holds this one statement and starts with `-- no transaction`. Before a retry, drop an index of that name if it is invalid. This statement and the wait for the lock of step 1 run without time limits (`servers.md`).
5. On PostgreSQL, run the block under "Database settings".

If the text must differ, there are two files, `<version>.sqlite.sql` and `<version>.postgres.sql`. The main case: SQLite cannot add a foreign key, a `UNIQUE` or a `CHECK` to a table. It needs a new table, a copy and a rename. For this the runner sets `foreign_keys = OFF` before `BEGIN` and runs `PRAGMA foreign_key_check` before `COMMIT`. This is why the schema has no `CHECK` on lists of words.

There are no steps back. To go back on SQLite, restore the backup. A test loads the first schema with data, upgrades both databases, and compares tables, columns and indexes.

## `tal verify`

`quality.md` has the rules, for rows, for bytes and for the git copy. This file has only the way they run.

The command can run beside the server. It reads in pages by primary key, so no transaction stays open. A row that disappears meanwhile is not a fault. Changesets come in order of `generation`. `reached` is computed in memory under a shared lock on the repository row; with `--rebuild` the command writes it. Objects with a row in `erased` or a removal follow the rules of those parts.

For 5,687 changesets, all trees, changesets and `reached` took 0.9 s `[P]`. The time for contents is that of decoding and hashing, about 100 MB/s for each core.

## Backup and restore

**Order: first the database, then the contents.** Every row in the database copy then has its file, because files are written before rows and no file goes away for 14 days. The other order loses files. In three tests with writers at work, contents first left 45 of 197, 30 of 143 and 167 of 761 rows without a file. Database first left none `[P]`.

`tal backup <dir>`:

1. Make `<dir>/<UTC time>.partial/`.
2. SQLite: `VACUUM INTO '…/tal.db'` on an own connection. PostgreSQL: `pg_dump -Fc`. Both give one consistent state while others write, and the collector goes on.
3. Read the names of the content files from that same state: on SQLite from the copy, on PostgreSQL in a transaction whose snapshot `pg_dump --snapshot` also used. This connection sets `idle_in_transaction_session_timeout` and `statement_timeout` to 0. For each `file_name`: hard-link it from the newest finished backup in `<dir>` if it is there. Otherwise copy it. If a file is missing, a removal ran meanwhile: start again. If it is missing again, stop with an error.
4. Copy `removals/`. `fsync` everything. `keys/` is **not** copied, and the command says so at its end: keep a copy of it in another place. With a bucket, step 3 is left out: the contents stay in the bucket, and its versions keep what was deleted. `tal restore` then needs the same `contents` setting, and puts back the missing files of `removals/`.
5. Write `manifest.json` (release, schema version, database kind, counts, time). Rename the directory without `.partial`.

To drop an old backup, delete its directory. A backup must end within 14 days, or step 5 refuses. The database copy holds `salt_key`, token hashes and all messages, so protect it like the server. With PostgreSQL and archived logs, copy the contents **after** the time you want to return to. In a bucket, versions do this part (`servers.md`).

`tal restore <dir>`, with the server stopped:

1. Refuse if there is no manifest, or if the target has a database. For SQLite that means `tal.db`, `tal.db-wal` or `tal.db-shm`. **An old `-wal` beside a new `tal.db` destroys it.** It happened in a probe by accident, and then in 3 of 3 tries `[P]`.
2. Copy missing files to `contents/` and `removals/`. Never delete one there.
3. SQLite: copy to a temporary name, `fsync`, rename. PostgreSQL: `pg_restore --single-transaction --exit-on-error` into an empty database.
4. Do what `tal db restored` does (`servers.md`), and set `lease_until = 0` in `jobs`.
5. Run `tal verify`. Start the server only if it passes. A missing file that a file of `removals/` names is not counted, unless the restored database has that removal as `done` or `cancelled`. The other removals run again or go on by themselves (`removal.md`).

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
| Two creates on one draft | One continues the chain. The other hits `UNIQUE (pool, chain, depth)`, runs again and starts a chain. |
| Create against collector | One gets a foreign key error and runs again. |
| Two moves of one ref | The second waits for the lock, then gets `conflict`. |
| One ref of a push that is not atomic is refused | The other refs move. The refused one takes no number and leaves no row. |
| A worker loses its lease and goes on | Its next renewal or end changes no row. It stops. |
| A removal begins during a split | The split deletes its half-made pool and starts again later. |
| A row lock is not free within the limit | `unavailable` for a call. A job tries again. |
| `unlink` stops halfway | It runs again. A missing file is no error. |
| The disk is full | Writes answer `unavailable`. Reads go on. No row names a half-written file. |
| A content file is damaged | `unavailable` and an error in the log. `tal verify` finds it. Restore this one file from a backup: its name is the same. |
| SQLite is locked longer than 10 s | `unavailable`. |
| A very large ref deletion | It holds the pool for a second or more. Moves in the forks wait. On SQLite all writers wait. |

## Security

- **The pool is not a right.** Every read by id goes through `readable`. All ids that a caller names are checked, parents too. `not_found` has the same text for "unknown" and "not yours".
- **Knowing a hash gives nothing.** A `content_id` is accepted only from its own uploader. An upload does the same work and gives the same answer if the pool has the bytes.
- **Forks delete nothing of each other.** A changeset goes only when no ref, draft or child in the whole pool names it.
- **A forced push does not hide.** All dropped commits are drafts for 14 days, so readers of the repository can still read them by id. To hide something at once, use a removal.
- **Decompression.** Only files that we wrote are decoded, and at most `size` bytes.
- **Names of files** are made from hex digits of ours, never from input. Paths of a repository exist only in rows.
- **What was removed does not come back.** `RefuseRemoved` runs in every create and upload, and once more under the lock of the pool if a removal began meanwhile. A split takes the block list along.
- **SHA-1 collisions.** The unique git ids keep the first file. The second gets `invalid`.
- **Limits** on uploads and drafts belong to the access part. Without them one account can fill the disk for 14 days.
- **The file of a deleted content stays on disk for 14 days.** Nobody can read it through the server, because it has no row. A removal of a secret must not wait: it deletes at once the files that hold the text, also those that wait for a job `unlink` (`removal.md`, "`purge`").

## Left out

| What | Why | What brings it back |
|---|---|---|
| Differences between versions of a file | They would save a lot: git's pack is 3 times smaller than our contents for caddy. But they need a repack, locks, and rules for deleting a base. | Contents that cost more than the servers |
| zstd | A dependency for the same size | Decoding shows up in a profile |
| Sending the stored gzip bytes to HTTP clients | The coded form needs its own `ETag` | Bandwidth as a measured problem |
| Partitions, replicas for reading | Nothing measured needs them | More than one database server is busy |
| Group commit in our code for SQLite | 230 creates a second with one writer | A server on SQLite that is too slow, and cannot move to PostgreSQL |
| `git_trees` and tag rows that no ref needs, while the pool lives | A few kilobytes | A repository with very many moved tags |
| A stop of the collector during a backup | The 14 days before `unlink` do the same | A backup that needs longer |
| Repair in `tal verify` except `reached` | A wrong derived row means a bug. It should be seen. | A real case |
| Encryption on disk | The disk or the bucket does it | |

## Tests that prove it

Each runs on both databases.

1. **Same schema.** Load `schema.sql`. On SQLite, a text in a `BYTEA` column fails.
2. **Real history.** Import three public repositories. All git ids equal the originals. `tal verify` is silent.
3. **`reached`.** Fork, then delete all refs in random order. Compare with a full walk after each of 20 of them. No row is left at the end. Then random stacks, merges, lands, forced moves and deletions in three repositories of one pool, one after the other and at once. Every changeset that leaves the refs is a draft, and no draft is on a branch.
4. **One chain.** 1, 2, 8 and 32 agents draft on the tip and land. The number of rows in `reached` does not grow.
5. **New pool.** After `ANALYZE`, make a pool with 1,000 changesets. The queries of `advance` and `release` stay below 200 ms.
6. **Isolation.** In a pool with two repositories, ask each for every changeset. The answers equal `git rev-list` from its refs, plus its drafts.
7. **Races.** Eight creators, three collectors, forced moves, two repositories, ten distinct contents, 60 seconds. Every created file is readable at once. At the end `verify` is silent. After all drafts expired, nothing is left that no ref reaches. Then purge one repository; the same holds.
8. **Kill.** `SIGKILL` during test 7, start again. `verify` is silent. There are only files without rows, and the sweep removes them.
9. **Backup.** `tal backup` during test 7, restore elsewhere, `verify`, one clone. Repeat with a collector that deletes contents during the copy.
10. **Restore refuses** a target with a `tal.db-wal`.
11. **Split.** Split a pool while creates and moves run. Kill it between two batches. Both pools pass `verify`. The old one loses what only the moved repository had. After an earlier removal, the secret is refused in the new pool. A removal that begins in the middle ends, and leaves no copy.
12. **Jobs.** 16 workers, 2,000 jobs, each runs once. Kill a worker: its job runs again after the lease. Pause one longer than its lease: it writes nothing more.
13. **Damage.** Change one byte in a content file, a tree and a `tail`. `verify` names each.
14. **Upgrade.** Kill the server in a migration. The next start finishes it. An older program refuses the new schema.
15. **Stack.** 2,000 drafts on each other: creating the last one costs the same as the tenth.
16. **Power loss**, on a machine whose power can be cut: every acknowledged land is there.

## For a new table

- It names a changeset: a foreign key to `changesets` with `ON DELETE CASCADE`, or none and a note that the row may outlive it.
- It has `repo_id`: a place in the purge. It has `pool_id`: a place in the split.
- It must **keep** a content alive: a foreign key to `contents`, one line in step 5 of `collect`, and one in the rule `unowned_content` of `quality.md`.

## Checked and not checked

All on 2026-12-27. Go 1.27.5, git 2.43.0, PostgreSQL 16.16, `modernc.org/sqlite` 1.64.0, `pgx` 5.14.0, `klauspost/compress` 1.21.0, 4 cores, ext4 with `nobarrier`. Other programs used the machine too, so times are rough.

**Ran, with a Go program of about 3,000 lines that has the schema, trees, `reached`, create, move, collect, jobs and verify:**

| What | Result |
|---|---|
| Load of caddy (both databases) and cli (SQLite) | Git trees of all commits equal the originals |
| Trees of git's repository, computed but not stored | 171,005 nodes, 149 MB, without the limit of 31 bases for a node that is computed again. 98 of 86,839 roots need a received tree, the same number as in `format.md` |
| The limit of 31 bases with the depth from the stored row, two smaller repositories | Longest chain 31. The trees grow by 2 to 3 %: 7.7 to 7.9 MB, 4.0 to 4.1 MB |
| The rules for chains: 1, 2, 8 and 32 agents draft on the tip and land by rebase, 4 s each, both databases; 8 agents with a branch of their own | 131 to 331 lands, one row in `reached` each time. A move took 1.7 to 5.6 ms on average, on a busy machine |
| The same with two repositories of one pool that sometimes take each other's `main` by force | SQLite 934 lands, 37 and 38 rows; PostgreSQL 546 lands, 29 and 29 rows |
| Random stacks, merges, lands, forced moves and deletions in three repositories of one pool | One after the other: 8 runs of 120 moves on each database. After every move `reached` equals a full walk, each dropped changeset is readable, and no draft is on a branch. Nine at once, `reached` compared at the end: 8 runs on SQLite, more than 80 on PostgreSQL, all equal |
| The last one without the lock on the pool, PostgreSQL | 1 of 77 runs ended with a wrong row |
| `reached`, caddy and git's repository, both databases | All refs of a fork deleted in random order. 9 comparisons with a full walk in each run, all equal, with and without the limit of 1,000 steps |
| Races: 8 creators, 3 collectors, forced moves, 15 s, with the rules for chains and drafts | PostgreSQL 1,570 creates, 192 moves; SQLite 2,455 and 337. Nothing unreadable, `verify` silent, nothing left over, also after the purge of a repository |
| The collector without the pool lock | Changesets were left over in one of two runs. Two `psql` sessions in a fixed order showed the reason |
| `SIGKILL` in the race: 3 rounds on PostgreSQL with the last state checked, 2 on SQLite, then one more on each with full expiry | `verify` silent; 5 to 11 files without a row |
| `SIGKILL` of SQLite during writes, 3 times | `integrity_check` says `ok` |
| Backup in both orders, with restore and `verify` | As told above. The probe did not run a collector meanwhile |
| Split of caddy in one transaction | All 205 refs got the new pool, `verify` silent. 2.3 s on PostgreSQL, 27 s on SQLite. This is why the text above says batches |

**Ran, with the tests of `schema.sql`** (`schema-test/run.sh`)**:** the file loads unchanged on both databases and gives the same tables, keys and indexes. A life of two forks with a removal, the end of a split and a purge, in the order given above: a stale `chain_id`, the block list with its new prints, drafts without an account, a stop at a row in `rewrites`. A purge in batches with the rules of `quality.md` after each one. 500 rows of `checks` given out once each. The plans of 43 queries of all parts with 20,000 changesets, on PostgreSQL without statistics for `pool_id`. The new pool without these statistics.

**Ran, with small tests on the same schema:**

- `LockPool` on PostgreSQL beside 20 callers that create, 6 that move refs and 4 that do both in one transaction. No deadlock. A transaction with the locks of a removal waited 81 ms at most in 12 tries. Without the advisory lock it waited 17.6 s, until the load stopped.
- A push that is not atomic, with one refused ref of three: the numbers have no gap, on both databases.
- `$1` repeated and out of order, on both drivers. PostgreSQL refuses `:name` and `?`.
- The Go blocks of this file compile with `Caller` of `access.md`, and the packages have no cycle.

The format in the probe was simpler than `format.md`: no salts, no parts, no mode 6. Sizes of trees are nearly the same. Hashing will cost a little more.

**Read** on 2026-12-27:

- https://www.sqlite.org/pragma.html (`synchronous`, `foreign_keys`), https://www.sqlite.org/wal.html (one writer, no network file system, the WAL belongs to its database), https://www.sqlite.org/lang_vacuum.html (`VACUUM INTO` gives one consistent state), https://www.sqlite.org/lang_altertable.html
- https://www.postgresql.org/docs/16/explicit-locking.html, https://www.postgresql.org/docs/16/app-pgdump.html
- https://man7.org/linux/man-pages/man2/fsync.2.html (the directory needs its own `fsync`)
- https://www.rfc-editor.org/rfc/rfc9110.html, section 8.8.3.3 (another `ETag` for a coded form)

From memory, not read again: `CREATE INDEX CONCURRENTLY`, `syncfs`, advisory locks.

**Not checked:**

- Queries that join on `pool_id` other than the six statements of a move named under "Database settings", in a database with fewer than 300 changesets.
- The commands `tal backup`, `tal restore` and `tal verify` as programs, the hard links, and names read inside an exported snapshot.
- The split in batches, a split beside writers or a removal, `RefuseRemoved` under the lock, and the migration runner. `CONCURRENTLY` was not run here.
- A forced push that drops very many commits. It writes one draft for each.
- The speed of "create and move" with the join of chains and the drafts of step 8. The table has it without them.
- The other parts' share of `moveRefs`, `repo_fork`, `expire` and `purge_repo`.
- A real power loss. A cloud object store other than one run by hand (see `servers.md`). Servers on several machines; several ran on one (`servers.md`).
- `forced`, the walk over chains for protected branches, `draft_keep`, the daily limit in step 9 of create, the renewal of leases.
- The delay before `unlink`. The probe deleted at once, which is harder for the races.
- The answers for SHA-1 collisions. They follow from the unique indexes.
- More than 86,839 changesets. `rebuild` grows with the pool: a million changesets may need 10 seconds or more, with the pool locked.

**Built (2026-12-29):** the split of a pool and `draft_keep` as server code. Their tests ran on both databases on one machine. Not tested: truly parallel writers during a split; erased rows and LFS rows that go through one. The text on calls that read the old pool was taken from the code; for uploads and pushes it was not run.

Run on 2026-12-31 on PostgreSQL with 100,000 repositories: the statement that a change of home sets took 9 ms for one repository, without an index on `jobs.repo_id`. With 100,000 due jobs that all belong to other homes, taking a job of a home took 260 to 330 ms, for each idle runner once a second. Both are from a test program on one machine.
