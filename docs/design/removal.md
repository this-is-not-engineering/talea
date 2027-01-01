# Removing a secret or personal data

This part removes something from the history of a repository: from file contents, from a message or an author line, and from a path name. The main decision: **a removal has two halves.** The first half blocks reading and takes about a second. The second half rewrites, and can take hours. Our own changeset ids never change. Git ids do, from the first affected commit on.

A removal does not make a leaked key safe. Clones, CI logs and forges elsewhere have it already. **Change the key first.** Then decide if a removal is still worth its cost. For personal data there is often no other way.

`[P]` marks what a probe showed; see the last section.

## Decisions

| Decision | Why | Refused |
|---|---|---|
| Block first, rewrite later, as two calls. | The person who finds the leak is rarely the one who may change ids in every fork. | One call that does everything. |
| `repo_admin` may block in the own repository. Only `server_admin` may rewrite. | A rewrite changes git ids in all forks. A block by a fork's administrator must not close the source. | `repo_admin` rewrites. |
| The usual input is the secret text itself. The server finds all places and replaces only that text. | If 30 versions of `config.yml` hold the key, all 30 stay useful without it. | Only "erase this file". It stays possible. |
| Lands go on during the rewrite. Git waits. | The tool API can hide one file. A git clone cannot: it needs every object. | Stopping all work for hours. |
| New values are prepared beside the old ones and exchanged in one transaction. | A crash before it changes nothing. A crash after it needs only the clean-up. | Changing rows step by step. |
| The new git copy is made from the old one plus the changed objects. | Most objects stay. The new ids were equal to those of `git filter-repo` `[P]`. | A full export from the native rows. It is the way back if the old copy is lost. |
| **No public list of old and new git ids.** A caller sends an old id and gets the new one. | An old git id is a hash over the removed bytes. With a list, any reader could test guesses. Who has an old clone can translate every id in it, which is what a list would be for. | A public list. |
| An old clone is refused by commit id, by content id, and by a fingerprint of the removed text. | Each one catches a case that the others miss. | Only the first. A person who edits the old file could bring the key back `[P]`. |
| An LFS object is deleted without a rewrite. | History has only the pointer. No git id changes. | Treating it like an ordinary file. |

## Words

- A **target** is one thing to remove: a content, an LFS object, a tail (message and header lines of one changeset), an annotated tag, or a path component.
- A **literal** is a piece of text to remove wherever it stands.
- A **mask** is what stands there afterwards. Default `***REMOVED***`.
- **Affected** changesets are those that hold a target, and all their descendants.

How an erased part looks in the native format, with salts, tokens and the columns of the table `erased`, is defined in `format.md`. This file decides when and by whom it happens.

## Data

It uses the rules at the top of `schema.sql`. It loads on SQLite and PostgreSQL `[P]`.

```sql
CREATE TABLE removals (                  -- one row for each request and pool
  removal_id   BYTEA  NOT NULL PRIMARY KEY CHECK (length(removal_id) = 16),
  case_id      BYTEA  NOT NULL,          -- the same for all pools of one request
  pool_id      BYTEA  NOT NULL,          -- no foreign key: the row outlives the pool
  repo_id      BYTEA,                    -- set: a block by a repo_admin, for this repository only
  state        TEXT   NOT NULL,          -- 'blocked', 'running', 'done', 'cancelled'
  phase        TEXT   NOT NULL,          -- 'scan', 'ready', then 'rewrite', 'copies', 'hold', 'switch', 'open', 'purge', ''
  position     BYTEA,                    -- where the phase goes on after a crash
  whole_repo   BIGINT NOT NULL,          -- 1: every read of the repositories is refused meanwhile
  plan_id      BYTEA,                    -- SHA-256 over the sorted targets and repositories; set with 'ready'
  request      BYTEA,                    -- JSON with the literals; NULL as soon as the removal ends
  reason       TEXT   NOT NULL,          -- for the log; must not hold the secret
  created_by   BYTEA  NOT NULL,
  created_at   BIGINT NOT NULL,
  started_by   BYTEA,
  started_at   BIGINT,
  finished_at  BIGINT,
  last_error   TEXT
) /*sqlite STRICT */;
CREATE INDEX removals_by_pool ON removals (pool_id, state);

CREATE TABLE removal_targets (           -- the block list; server only, never shown with its ids
  removal_id   BYTEA  NOT NULL REFERENCES removals (removal_id),
  kind         TEXT   NOT NULL,          -- 'content', 'lfs', 'tail', 'tag', 'name'
  target_id    BYTEA  NOT NULL,          -- content id, content id, changeset id, tag id, SHA-256 of the component
  pool_id      BYTEA  NOT NULL,
  replacement  BYTEA,                    -- new content id, NULL, new tail, new tag tail, new component
  PRIMARY KEY (removal_id, pool_id, kind, target_id) -- a pool split off gets copies of the rows
) /*sqlite WITHOUT ROWID, STRICT */;
CREATE INDEX removal_targets_by_id ON removal_targets (pool_id, kind, target_id);

CREATE TABLE removal_prints (            -- recognise a removed literal without holding it
  print_id     BYTEA  NOT NULL PRIMARY KEY CHECK (length(print_id) = 16),
  removal_id   BYTEA  NOT NULL REFERENCES removals (removal_id),
  pool_id      BYTEA  NOT NULL,
  repo_id      BYTEA,                    -- as in removals: a block for one repository only
  key          BYTEA  NOT NULL,          -- 32 random bytes; all prints of a pool share one key
  length       BIGINT NOT NULL,          -- of the literal
  roll         BYTEA  NOT NULL,          -- 8 bytes: rolling hash with a base from key
  mac          BYTEA  NOT NULL           -- HMAC-SHA256(key, literal)
) /*sqlite STRICT */;
CREATE INDEX removal_prints_by_pool ON removal_prints (pool_id);

CREATE TABLE removal_repos (
  removal_id   BYTEA  NOT NULL REFERENCES removals (removal_id),
  repo_id      BYTEA  NOT NULL,
  old_mode     TEXT   NOT NULL,          -- repos.mode before the block; 'deleted' stays 'deleted'
  state        TEXT   NOT NULL,          -- 'closed', 'built', 'open'
  PRIMARY KEY (removal_id, repo_id)
) /*sqlite WITHOUT ROWID, STRICT */;

CREATE TABLE removal_rewrites (          -- prepared new values; deleted at the end
  removal_id       BYTEA  NOT NULL REFERENCES removals (removal_id),
  object_id        BYTEA  NOT NULL,      -- changeset or tag
  kind             TEXT   NOT NULL,      -- 'commit' or 'tag'
  new_git_id       BYTEA  NOT NULL,
  new_tree_id      BYTEA,                -- NULL for a tag
  new_git_tree_fix BYTEA,
  new_tail         BYTEA,                -- NULL: the tail stays
  new_changes      BYTEA,                -- the 'changes' part in the bytes of format.md; NULL: it stays
  record           BYTEA,                -- with the salts: the row for erased; NULL: no part is erased
  tail_salt        BYTEA,
  changes_salt     BYTEA,
  git_tree_salt    BYTEA,
  signed_tail_salt BYTEA,
  PRIMARY KEY (removal_id, object_id)
) /*sqlite STRICT */;

CREATE TABLE retired_git_ids (           -- old ids of commits and tags; server only
  pool_id      BYTEA  NOT NULL,
  git_id       BYTEA  NOT NULL CHECK (length(git_id) = 20),
  kind         TEXT   NOT NULL,          -- 'commit' or 'tag'
  native_id    BYTEA  NOT NULL,          -- its row in changesets or tags has the present git id
  removal_id   BYTEA  NOT NULL REFERENCES removals (removal_id),
  PRIMARY KEY (pool_id, git_id)
) /*sqlite WITHOUT ROWID, STRICT */;

CREATE TABLE erased (
  pool_id          BYTEA  NOT NULL REFERENCES pools (pool_id),
  object_id        BYTEA  NOT NULL,      -- changeset_id or tag_id; no foreign key, whoever deletes the object deletes this row
  removal_id       BYTEA  NOT NULL,      -- the last removal that changed this object; no foreign key, tal verify checks it
  record           BYTEA  NOT NULL,      -- the bytes that hash to object_id
  tail_salt        BYTEA,                -- NULL: this part is erased
  changes_salt     BYTEA,                -- NULL: erased; always NULL for a tag
  git_tree_salt    BYTEA,                -- NULL: erased, or the record has no such part
  signed_tail_salt BYTEA,                -- NULL: erased, or the record has no such part
  PRIMARY KEY (pool_id, object_id)
) /*sqlite STRICT */;
```

`request` holds the literal in clear text while the removal runs. That is no loss: until the end, the same database or store holds the secret itself. The job needs the text again after a crash. It is set to NULL at the end of the purge, before `VACUUM`, or in the transaction that sets `cancelled`. Targets, prints and retired ids stay after `done`, because they keep the text out. When a pool is split later, the new pool gets copies of them (`storage.md`).

After a second removal an old id still leads to the present one, because `native_id` never changes.

### States

```
            removal_create                removal_start
  (nothing) ─────────────► blocked/scan ─► blocked/ready ─────────────► running ─► done
                               │                │                       rewrite, copies, (hold,)
                               └── removal_cancel ──► cancelled         switch, open, purge
```

`removal_cancel` works only in `blocked`. After `removal_start` there is no way back. If it was started by mistake, it still runs to its end.

## Operations

None is an MCP tool. An agent would put the secret into its context, and its owner's `repo_admin` does not belong in a run token.

| Operation | Input | Output | Right | Errors | Step |
|---|---|---|---|---|---|
| `removal_create` | `repo`, or `from`: a block that a `repo_admin` made, with `repo` then optional; one or more of `literals: [{find, mask?, keep_out?}]`, `files: [{path, rev?}]`, `changesets: [id]`, `tags: [name]`; `whole_repo?`; `all_pools?`; `reason` | `removal_id`, what is blocked now | `repo_admin` for the own repository; `server_admin` for the pool | `invalid`, `too_large`, `rate_limited`, `denied`; `conflict` with the id of the open block if the caller has one for this repository: use `from` | 5 |
| `removal_get` | `removal_id`, `cursor?` | State, phase, progress, `last_error`, `plan_id`, and the plan: places, counts, repositories, warnings. A `repo_admin` sees only the paths, places and repositories of the own repository, without the number of versions, and none of the counts, messages, warnings and the time, which are those of the pool; `reason` and `last_error` only for a block of that account. `last_error` also says, when read, that work has waited 2 minutes for a home. | The same | `not_found` | 5 |
| `removal_list` | `repo?`, `limit?` = 100, at most 1,000, `cursor?` | Rows without `request`, newest first | The same | | 5 |
| `removal_start` | `removal_id`, `plan_id`: what the caller has read | State | `server_admin` | `conflict` if the plan has changed, or for a block of one repository | 5 |
| `removal_cancel` | `removal_id` | State | Who created it, or `server_admin` | `conflict` when it runs | 5 |
| `git_id_lookup` | `repo`, `ids`: at most 1,000 old or present git ids | For each: `new_id` if it was replaced, else nothing | `read` | `rate_limited` | 5 |

Input rules:

- A literal has 6 bytes to 16 KiB. It may contain line feeds, for a private key. At most 100 in one request. Longer ones are applied first.
- A mask has at most 200 bytes, no line feed, NUL, `<` or `>`, and does not contain any of the literals. No mask may hold a literal of the removal and no `reason` may hold one; with `from` this is checked again after the two requests are joined. For a person, a good mask is `Former member`.
- `keep_out` stores a fingerprint, so that the text is refused in future. Default: yes from 20 bytes on, because a fingerprint of a short text lets a writer guess it (see "Security"). Use `true` for a shorter text only if it is random. Use `false` for a person's name, or nobody can ever write that name again in this pool.
- `files` with `rev` means the content at that place. Without `rev` it means **every version** of the path, for example a `.env` that was committed many times. The whole content is replaced by `erased <token>`. A version that comes after the plan goes too, unless a file at another path has the same bytes, or it is empty. Such a version stays, also with a secret in it: the plan did not show that other file, and the removal would take it, or every empty file, with it.
- `changesets` erases the whole tail of these changesets: author, committer and message.
- `from` takes over the request of a block that a `repo_admin` made, and adds what the call brings. For `server_admin` the new removal covers the pool. A `repo_admin` can use it on the own block to add a second text. Only who made the block of that repository, or a `server_admin`, takes it over. A `server_admin` takes over all open blocks of the case. The old row becomes `cancelled` in the same transaction, and nothing opens in between. So nobody has to send the secret twice.
- `all_pools` searches every pool of the server. Without it, `server_admin` gets the pool of `repo` and all pools that were split from it or that it was split from (`pools.split_from`). Each pool with a target gets its own row with the same `case_id`.

The command reads the secret from a file or from standard input, never from the command line. There it would stay in the shell history and in the process list:

```
tal removal create acme/shop --literals-file - --reason 'payment key, ticket 812'
```

The input holds one literal on each line, or a JSON array `[{"find", "mask", "keep_out"}]`, which a literal with line feeds needs. The other targets are `--file <path>[@<rev>]`, `--changeset`, `--tag` and `--whole-repo`; `--all-pools` and `--from <removal_id>` widen. `tal removal get|list|start|cancel` and `tal git-id-lookup` are the other operations.

The wrapper that writes `access_changes.input` and the request log leaves out `literals`, `files` and `reason`. `tal` is only a comfortable way to call these operations. Each one works with plain `POST /v1/<operation>`.

## The procedure

| # | Who | What | Takes |
|---|---|---|---|
| 1 | Finder | Tells an administrator. A product with a secret scanner calls `removal_create` itself. | |
| 2 | Owner of the key | Makes a new key, turns off the old one. | |
| 3 | `repo_admin` | `removal_create`. Reads are blocked when it returns. A clone that runs ends within 2 seconds. | about 1 second |
| 4 | Server | Scans the pool for all places. | minutes |
| 5 | Team | Lands a normal change that takes the secret out of the present files. Not required, but else the program runs with a mask as its key. | |
| 6 | `server_admin` | Takes the block over with `from` if a `repo_admin` made it. Reads the plan, talks to the owners of the forks, calls `removal_start`. | |
| 7 | Server | Rewrites, builds new git copies, switches, opens git again, purges. | minutes to hours |
| 8 | Everyone | Follows the text that git shows on the next push, or clones again. | |
| 9 | Operator | Waits until old backups have expired. Asks CI, forges and mirrors to delete their copies. | days |

### Step 3: the block

In one transaction:

1. Take the advisory lock of the pool (below) and lock its row with `FOR UPDATE`, several pools in order of id. Then, in a new statement, read the repositories of the pool and lock them in order of id. For a `repo_admin` this is one repository. For `server_admin` it is every one. A fork that is being made at this moment needs the pool row too, so it is either in the list, or it waits and finds the mode `removing`. Without the lock on the pool the fork stayed `normal` `[P]`.
2. Insert the `removals` row, a `removal_prints` row for each literal with `keep_out`, and a `removal_targets` row for each target that is known already. `files` with a `rev` and `changesets` are known, and go into every searched pool that has the object. The places of literals are not.
3. For each repository insert a `removal_repos` row and set `repos.mode = 'removing'`. `old_mode` is `repos.mode`, or, if another removal holds the repository, the `old_mode` in that row. A deleted repository gets the row, but keeps its mode, or it would become visible again.
4. Append the event `removal` with the state `started` to each repository.

**On PostgreSQL the row lock alone can wait without end.** A create takes the row `FOR KEY SHARE`, and it does not queue behind a waiting `FOR UPDATE`. So new creates pass it for ever. With 20 clients whose creates took 100 ms each, the removal got the row after 4 seconds in one run and only when the load stopped, after 24 seconds, in another. `lock_timeout` of 5 and 7 seconds did not fire `[P]`. That is the one moment at which a removal must not wait. So there is a second lock, which has a queue:

```sql
SELECT pg_advisory_xact_lock_shared($1);  -- LockPool, before it takes the pool row FOR KEY SHARE
SELECT pg_advisory_xact_lock($1);         -- this transaction, `hold` and `switch`
```

The first is in `LockPool` (`storage.md`). Every transaction that takes the row `FOR KEY SHARE` calls it. Both stand before the first lock on the pool row in their transaction, else a `land` that creates and moves could deadlock with the removal. `$1` is the first 8 bytes of `pool_id` as a signed number. Two pools with the same number only wait for each other. A create that comes later now waits behind the removal, which gets its turn when the open creates have ended: about 100 ms in the same test `[P]`. For this lock `lock_timeout` does fire `[P]`. The three transactions of the removal set it to 30 seconds and try again, up to 5 times. The row lock stays: it is what makes the exchange correct, and the second lock only gives the order. SQLite has one writer and needs neither.

While a removal of a whole pool is open, no repository joins the pool and none leaves it. `repo_fork` answers `unavailable`, also for a source that is open again: the fork would borrow from the old base. A job `split_pool` deletes the half-filled new pool, which may hold the secret, and starts again when the removal has ended. A request that has a row for that half-made pool too ends it like any other, with nothing to do: the targets of the new pool go with it, at whatever step the removal is, and what was prepared for it goes with the next round. Its file in `removals/` is there only if the job wrote it before the pool went. It does the same while a block holds the repository that it moves. A job `base` writes no row while a removal holds the source that it built from.

Then:

- **Git closes.** The git handler reads the mode at the start of each request. It answers 503 with `Retry-After: 600`. Over SSH the reason goes out as the packet `ERR <text>`, with exit status 1; the person sees `fatal: remote error: <text>`. A clone that already runs would go on sending the secret. So each server asks every 2 seconds, in one query, for the modes of all repositories that it is sending from. It stops the git processes, those of incoming pushes included, the long downloads and the pushes of an outgoing mirror for those that are `removing`. This needs no message between servers.
- **The tools go on**, except for the targets. Three functions are the only way to stored bytes: `OpenContent`, `ReadTail`, `ReadTag`. Each gets the repository and not only the pool, because a block can hold for one repository. While a removal is open for it, each function asks `removal_targets`, and searches what it read for the literals before it returns the first byte. So a literal is blocked everywhere at once, before the scan knows a single place. It returns `ErrBlocked`. The answer of `raw` is then `unavailable`: "this file is blocked by removal 3f2a…". In a call for several files only this file has `"omitted":"blocked"` (`reading.md`). A content above 100 MiB is refused until the scan has read it.
- `history`, `diff` and search show a gap and not an error for the whole call. The archive route, which a runner uses, breaks its connection: a test on half of the files means nothing.
- **Moves.** In the mode `removing`, `moveRefs` accepts `land` and `ref_set`, and refuses import, follow and push. If `old_mode` is `following` or `archived`, it refuses all of them.
- **Answers with free text**, such as the output of a check, go through one function on their way out. It replaces the literals of open removals, or what their restore prints find, in the decoded strings of the JSON, in every operation that names a repository, except `repo_get`, `whoami`, `git_id_lookup` and those of removals. Errors are masked too, and while the repository is hidden they lose the details of a conflict. An archive is refused while a path holds a literal.
- **New data with a literal is refused**, by the prints (see "What clients see"). This also stops a merge on the server that would write a new version of the file with the secret. Literals with `keep_out: false` are not refused, except in the phase `hold` (see "Step 7"). A merge that has to read a blocked file cannot go on either: `unavailable`, "a removal blocks this", without the id of the removal.
- **HTTP caches.** `raw` and LFS answers have `Cache-Control: private, no-cache`. A cache must ask each time. The block is checked **before** the `ETag` is compared, or a 304 would confirm the old copy.
- **Memory caches** may hold file bytes by id, because the check comes first. They may not hold the result of the check.

`whole_repo` refuses every read of the repository. Use it when the exact text is not known. For a removal of a path name it is always set, until the switch: names stand in too many answers to hide one of them.

A block by a `repo_admin` does not close the forks. The secret can still be read there until a `server_admin` takes the block over. The answer of `removal_create` says so when the pool has more than one repository.

### Step 4: the scan

A job, `removal_scan`. It goes on from `position` after a crash. `position` also keeps when the first scan started. What was made since then is searched at the end once more, because its id may be lower than the last one that was read. A search for what is new begins 180 s before the last one: a row can commit 60 s after it took its time, and the clocks of two servers may differ by 120 s. A cancel during the scan leaves `request` empty.

1. Read each content of the pool, in the order of `content_id`, in pieces that overlap by the length of the longest literal. Look for the literals with `bytes.Contains`. A hit is a `content` target. A step here reads 8 contents at once, also in a round of `rewrite`: from a bucket one reader is slower than a few writers. If the content has a row in `lfs_objects` and no changeset lists it, the kind is `lfs`.
2. Look in each `changesets.tail` and `tags.tail`, in each different path component of `changeset_files`, in ref names, and in the text columns (below). Path components come from `changeset_files`, so the name of an empty directory is not found.
3. For each target, find the changesets that hold it (`changeset_files_by_content`), and the repositories that reach them (`reached`, `drafts`).
4. Find the affected changesets: read all changesets of the pool with their parents in the order of `generation`, and mark each one that holds a target or has a marked parent. One pass over 200,000 rows took 2 to 6 seconds `[P]`.
5. Search the tails of all other changesets and tags for old ids of affected ones, whole or shortened. They are for the plan only.
6. Compute `plan_id`. Keep the plan in `removals.position` and write the phase `ready`.

The transaction that writes `ready` adds a job `removal_repo` for each repository that has no affected changeset. Its home opens it if the copy has none of the old objects (`git cat-file --batch-check`), deletes its `copy` snapshots and makes `snapshot` due. If only drafts are affected, git is often open again at this point. A repository whose git copy cannot be read stays closed, and the scan goes on. After the switch its copy is built anew all the same (see "Step 7"). A restore opens nothing this way. The scan leaves the cache alone.

The plan in `removal_get` lists, without ever repeating the literal: the paths with the number of versions, the first changeset with date and author, the branches where it is **still in the present files**, messages, tags, names, LFS objects, refs and rules that contain it, drafts, all repositories with their owners, the number of git ids that will change, how many of those commits lose a signature, the messages from step 5, and a time estimate from the speed of the scan.

Lands that name no target do not change the plan. The number of ids grows, but `plan_id` stays.

Warnings it gives: more than 1,000 contents match; most contents and changesets match, so the literal is probably too short; a content to remove is empty, and that is the content of every empty file of the pool; a repository follows another host.

**What the scan does not find:** text inside zip, docx or pdf files, in base64 or URL encoding, or split over two lines. The caller can add more literals, such as the base64 form. A scanner such as gitleaks knows more patterns; a product runs it and passes what it finds.

### Step 7: the rewrite

A job, `removal_run`. Each phase can be repeated. For the crash tests of `quality.md`, `fault.Point` stands after each stored `position` (`removal.scan`, `removal.rewrite`), after the search of a round (`removal.searched`), between a finished directory and its row (`removal.copies`), before the switch (`removal.switch_round`), after the search for late contents (`removal.switch_searched`) and before its commit (`removal.in_switch`), after the new copy is brought up to date (`removal.open_repaired`), between the rename and the transaction (`removal.open_renamed`), and after the files are gone (`removal.purge_files`). `removal.step` stands after the work of a step on one repository, before its job ends.

The jobs `removal_scan`, `removal_run` and `removal_repo` change rows only while they hold their lease (`storage.md`).

**`rewrite`.** Prepare all new values beside the old ones.

1. Choose the random tokens and store them in `removal_targets.replacement`. From here on a second run gives the same result.
2. For each content target, make the new content: each literal exchanged for its mask. A content with a NUL is binary, and there the whole content becomes `erased <token>`, because a mask of another length would break it. Store it like any content. If the masked bytes are themselves a content that goes, the whole content becomes `erased <token>` too.
3. For each tail or tag target, make the new tail in the same way, then check the author and committer lines with the validator. A line that is no longer valid becomes `erased <erased>` with the old time.
4. For each `name` target, the whole component becomes `erased-<token>`.
5. Take the affected changesets in the order (`generation`, `changeset_id`). A row in `removal_rewrites` means done. Before one, do the affected changesets that it needs and that are not done: its parents, and those whose old id its message names. For each: rewrite its root tree, its changes and its tail as "Rewriting" in `format.md` says, with the rule there for two commits that get the same git id. Exchange the old ids in the message, as below. Compute the git id. Write the row. Commit every 1,000 rows and store `position`.
6. The same for each tag on an affected changeset.
7. Search the changesets, contents and texts that were created since the last search, and repeat steps 2 to 6 for what is affected. Stop when a round finds fewer than 100, and after three rounds in any case. This also finds a `keep_out: false` name that someone used meanwhile. A round reads the tags and then the changesets before it searches, and rewrites only those. A row means done, so none may get one before it is searched. What comes later is for the next round.

**Old ids in messages.** An old id that stays is a test for guesses, because everything else about the commit is still there. From a masked file and 12 digits of the old id in a later message, a Python loop found a password of 6 digits in under 2 seconds `[P]`. So in the message of a rewritten commit or tag, take each run of 7 to 40 hex digits that no other hex digit touches. If it is the start of exactly one commit or tag id of the pool, and that id gets replaced, write the same number of digits of the new id. A letter may stand before it, as in `v2.1-14-g1a2b3c4`, and capitals count too.

The order in step 5 matters. In git's own repository 10,753 ids stand in messages, and 239 of them name a commit with a higher `generation`, for example after a cherry-pick `[P]`. Without the extra rule those stay. The rule has no circle, because a hash can only name what was there before it. If a short id makes a circle by chance, it stays.

A message on a branch that is not affected keeps an old id, because a change there would give new ids to that branch too. The plan lists these messages. To change them as well, name the id as a literal with `keep_out: false`.

New tree nodes and contents are inserted at once. They have new ids, so they disturb nobody.

**`copies`.** Before this phase starts, the server writes `removals/<removal_id>.json` next to the pool's contents, **outside the database**. One request with several pools gives one file for each pool. The file has no literal. It holds:

- the row of the removal without `request` and `reason`, its rows in `removal_targets` and `removal_prints`, the ids of its repositories, the ids of the contents, changesets and tags that it replaces whole, and the ids of the blocks that it took over with `from`. Of `replacement` only the new content id and the new component are written. A new tail is not: it holds what stays of the old one, and a later removal may take that out. The reason stays out for the same cause, so a restored removal that had no row has an empty reason;
- for each content that it replaces whole, the places where it stands: the changeset id and a print of the path. They are for the rule `erased_place` of `tal verify` (`quality.md`);
- for each content and tail, a list of offset, length and new text, so that the new bytes can be made again from the old ones. For a tail each entry also has the length of the text it was made from, and edits for a text of another length do not fit. There is one edit for each place that differs: an unchanged line is not copied into the file, because a later removal may take it out. The edits of a tail are made from it without signatures (of a tag only the one at its end) and without `x-duplicate`. A header `x-duplicate` goes into them only if its value is a number: one of the writer's own may hold a text that a later removal takes out. If they do not fit at a restore, because a tag had a second signature block and lost it, the whole tail is erased. A content that is replaced whole has one edit over all of its bytes, made from the size in its row. The old file is not read, so it may be gone;
- **restore prints**: a print and the mask of every literal, also with `keep_out: false`, and a print of each path in `files` without `rev`. Their key is `HMAC-SHA256(pools.salt_key, "restore prints")`. The file does not hold this key. It never changes, so it is in every backup of the database. These prints serve only a restore. They refuse no new data, except in the phase `hold` of a removal that runs again.

If a crash comes after the file is written, it stays as it is. The next try does not write it again.

See "Snapshots, backups and restore".

1. **The base** of the pool, if it holds an old object. One server builds it, and the others fetch it from object storage as usual. The tips of a base are in its file list (`servers.md`).
2. **Each repository** in `removal_repos` that is `closed`. A job `removal_repo` on its home does it. Only `removal_run` runs rounds, one before these jobs; the phase `open` brings what was not searched.
3. When it is complete, set `state = 'built'`.

Building one directory:

```
input: old directory, new base (or none), the rows of removal_rewrites it needs
1. Make an empty bare repository T that borrows from the old directory (objects/info/alternates).
2. Write the changed commits, tags, trees and contents as one pack. git index-pack --stdin in T.
   Repack only these objects: git pack-objects --no-reuse-delta, with names as hints.
3. Create the refs of the repository in T, with the new ids.
4. git rev-list --objects --all --not <new ids of the base's tips>  |  git pack-objects
   into a new directory N. N borrows only from the new base. For this walk T borrows
   from the new base too: a fork may not reach each of its tips.
5. Write the refs in N. Delete T.
6. Check N:  git fsck --connectivity-only;
   git cat-file --batch-check of every old id: all must be "missing";
   each ref has the id that the rows say.
```

Step 2 repacks because git does not look for deltas between objects that lie in one pack without deltas. Without it, a copy of 336 MB became 1.6 GB `[P]`. Step 4 gives a pack with only what the new refs reach. That is what keeps the secret out, and step 6 proves it. In step 6 a content that goes is not an old id if the removal makes it of another content by a mask: the new copy has it as that new form. A restore can give a removal such a pair. The old directory must not be an alternate of N at any time.

If the old directory is lost or damaged, the copy is built from the native rows after the switch, like every lost copy. A base whose files are gone, on the disk and in the bucket, loses its row in `copies`, and the new copies are built complete.

**`hold`.** Do step 7 of `rewrite` again. In normal work a round or two find a few changesets, and the phase goes on to `switch`. If the third round still finds 100 or more, somebody creates them faster than the job can follow. Then the job locks the pool for a moment, as in "Step 3: the block", so that open creates end, and sets the phase `hold`. From now on a new changeset whose parent has a row in `removal_rewrites` is refused with `unavailable`, also when a `land` would make it. So is one whose parent is newer than the start of the job and builds on such a changeset, and one with a literal in its tail or in a path. A path that is only deleted does not count. A new annotated tag on such a changeset or tag, or with a literal in its text, is refused the same way. So is a new changeset or tag with the header `x-duplicate`, which is how somebody takes a new git id first (step 2 of `switch`). Refused too are a new version of a path that `files` names without `rev`, and a new content with a literal, also with `keep_out: false` and also when it is only uploaded. Else one writer who repeats it keeps the switch away. The refusal names no literal. It tells a writer no more than a read does, because a content with a literal is blocked while the removal is open. One more round finds the rest.

**`switch`.** One transaction:

1. Take the advisory lock of the pool, as in "Step 3: the block". Lock the row of the pool with `FOR UPDATE`, then the rows of its repositories in order of id with `FOR NO KEY UPDATE`. Whoever creates a changeset calls `LockPool` first in its transaction and then reads `pools.salt_key`. So no changeset can be half created with an old parent id `[P]`.
2. First look whether a changeset or tag of the pool has a git id that a row of `removal_rewrites` gives to another one. A push of the same rewrite, with the same mask, does that, also from an open fork. The two cannot share an id. So in this transaction delete all rows of the removal, set the repositories that are `built` back to `closed`, drop the new base from `position`, set the phase `hold`, and end the transaction without the exchange. The job builds the copies again, as in `copies`, and the first round of it chooses another id (rule 6 of "Rewriting" in `format.md`). All rows go, because descendants and messages name the id, and the copies and the base go because they were made from the rows. From now on nobody can push the next id, which has the header `x-duplicate`. A commit or tag with no affected parent or target can still be taken once with its plain form. So a writer with many such objects can cost as many rewrites, one after the other. `hold` now lasts as long as the rewrite and the copies take.

   The contents that came since the last round are searched before this transaction, because a download from a bucket must not keep it open. They are read 8 at a time, and again until fewer than 8 are new, at most 10 times. What comes after that, and is named by a new changeset, is searched inside the transaction, for at most 2 seconds. So harmless writers do not hold the switch away, as long as 8 readers are faster than they are. Those who bring a text again are stopped by `hold`. If the time runs out, or a content holds a literal, the job goes round again. A download that was cut off this way goes on into the cache.

   Step 7 of `rewrite` for the last few changesets ran just before this transaction. Check that nothing to rewrite was created since: nothing that builds on a changeset or tag with a new form, no changeset or tag made since that has no row and holds a literal in its text, also if the round found it, and no new changeset with a literal in a path or in a content or with a new version of a path that `files` names without `rev`, if the version goes (see "Operations"). If something was, leave the transaction, run that step again and try again. After three tries set the phase `hold`, so that one writer cannot keep the switch away. After six, give `unavailable`, and the job tries again.

   A repository that the scan opened may have got an affected changeset or tag since, by a push or a call. If one of its branches, tags or drafts names an object with a new form, or a ref was moved to one since the removal began, close it again, with the event `started` without `by`, and end the transaction without the exchange. The job builds its copy as in `copies`, and then switches. This comes before anything above that sends the job round again. A writer to such a repository would bring something new each time.
3. Insert the old git ids into `retired_git_ids`.
4. Copy record and salts from `removal_rewrites` into `erased`, with this `removal_id`.
5. Update `changesets` (`git_id`, `tree_id`, `git_tree_fix`, `tail`), the rows in `changeset_files` and `changeset_trees` where they changed, and `tags`.
6. For each repository of the removal: raise `repos.removal_no`, and delete its rows in `snapshots`. That includes one that the scan opened: since then a push may have left objects in its copy that no row tells of, so the copy is built anew before its next use, and the purge deletes the old one. Delete the row of the old base, which is found by `pool_id`, because its `repo_id` may be gone. Register the new base under the new number. Set `ready = -1` in the rows of `copies` of these repositories. Set the phase `open`.

It took 40 to 45 seconds for 200,000 changesets, on a busy machine `[P]`. The transaction sets `statement_timeout = 0` for itself. Writers wait 5 seconds, on SQLite 10, and then get `unavailable`. Readers do not wait.

Branch rows and `ref_moves` name native ids, so they do not change. Checks, approvals, landed rows and origins stay valid.

**`open`.** For each repository, by a job `removal_repo` on its home, when its row is `built`:

1. Bring the new directory up to date with the ordinary function that repairs a copy that is behind. It adds what was landed since `copies`.
2. Run check 6 again, against the refs that the copy got, because lands go on. Under the maintenance lock, move the old directory aside and rename the new one to the place for the present epoch (`servers.md`). A `land` may still write into the old one, so only the purge deletes it. After a crash the new one may be there already.
3. In one transaction: `removal_repos.state = 'open'`, and `repos.mode = old_mode` if no other removal holds the repository.

Git is open again. The tools show the masked text since the switch. Between `switch` and `open` a land still works, but its event waits until the new copy has it (`events.md`).

**`purge`.**

1. Delete the rows in `uploads`, `lfs_objects` and `lfs_pointers` that name a removed content or LFS object. They would keep it. Delete the new contents that nothing uses.
2. Each home first deletes its old git directories, those moved aside included (`removal_repo`). Then `removal_run` deletes the old base and all old snapshots with their files. Delete the rows of contents and trees that nothing names now, and the files of these contents, in object storage with all their versions. This does not wait 14 days as the collector does. A new content that another running removal of the pool has as a replacement stays: after a restore that removal can still need it.
3. A content that the collector dropped earlier has no row, so the scan did not see it, but its file is still there: it waits for a job `unlink`, or in object storage it is an old version. Delete at once, with all versions, those that hold a literal, are a target or are named to be erased whole: after a split the pool has no row for a file that only the other repository has. With `files` without `rev` delete all of them, because such a file need not hold a literal. Then a backup from before their collection cannot get them back. Every other dropped file keeps its 14 days. A file of a pool that has no row in `pools` any more, as of a deleted fork that was split off, is searched and deleted in the same way. Wait until every waiting `split_pool` job of the pool has deleted its half-filled new pool. A job that has made no new pool is not waited for: it waits for the removal.
4. Exchange the literals and the old git ids in the text columns. The number of an event stays. Git is open again, so a row is written only if it still has the value that was read. Otherwise the column is read again. After five tries the step gives `unavailable`, and the job tries again. Delete the rows of `removal_rewrites`, and empty the new tails in `removal_targets`: one can hold a text that a later removal takes out. In the same transaction set `request` to NULL: it holds the literals, and after `VACUUM` they would stay in the file. Also set `position` to NULL for every removal of the pool that is not `running`, and for those of pools that are gone: a plan can name what this removal takes out, such as an author. The own plan stays, without the author if that changeset is a target.
5. SQLite: `VACUUM`, then `PRAGMA wal_checkpoint(TRUNCATE)`. Without it the deleted text stayed in the file, also with `secure_delete=on` `[P]`. The checkpoint gives no error when a reader is active: the first number in its row is then 1, and the text is still in the WAL. Repeat it until the number is 0 `[P]`. PostgreSQL: see "Snapshots, backups and restore".
6. With a bucket, the job `snapshot` of each copy takes a new snapshot at its next look, within about an hour. `done` does not wait for it. Until then a lost copy is built from the rows.
7. Set `state = 'done'`. Append the event.

One day later a job deletes the prefix of the old removal number again, because a slow snapshot may still have been on its way (`servers.md`). Every server looks once a minute, so it empties its caches of trees and files within a minute after it sees the new number, and again within a minute after the removal is `done`. A file without a row that a crash left behind goes with the weekly sweep.

**Text columns.** Two Go tables name every `TEXT` column with words from callers:

- **Exchanged:** `access_changes.input`, `changes.label`, `changes.target`, `checks.output`, `events.data`, `follows.problem`, `follows.skipped`, `imports.progress`, `imports.report`, `jobs.last_error`, `jobs.payload`, `landed.ref`, `origins.acting_for`, `principals.display`, `ref_moves.acting_for`, `ref_moves.ref`, `ref_moves.request_key`, `removals.last_error`, `removals.reason`, `ssh_keys.label`, `tokens.label`.
- **Only reported in the plan,** because they are names and rules in use. A person renames the branch or changes the rule before the start: `refs.name`, `repos.owner`, `repos.name`, `repos.default_branch`, `checks.name`, `ref_rules.pattern`, `ref_rules.check_name`, `path_rules.pattern` and `path`, `grants.pattern`, `tokens.scope`, `ssh_keys.scope`, `trusts.scope`, `trusts.claims`, `follows.url`, `imports.url`, `principals.name`, `emails.email`, `emails.shown`, `identities.issuer`, `identities.subject`. For the data of an account there is `principal_set` with `erase` (`access.md`).

The texts of accounts, `principals.display`, `ssh_keys.label` and `tokens.label`, are exchanged for every account, not only for those of the pool.

A test reads the schema and fails when a `TEXT` column is in neither table nor in a short list of columns without free text. So a new part cannot forget it.

In a column with JSON the search looks at the decoded strings, because `"` and a line feed are written differently there. `ref_moves.ref`, `ref_moves.request_key`, `landed.ref`, `changes.label` and `changes.target` are parts of keys, and two values could become equal under a mask. There the whole value becomes `erased <token>`, with one token for each different value.

### LFS objects

For a target of kind `lfs` the phases `rewrite`, `copies` and `switch` do nothing. The purge deletes the bytes. The batch API answers error 410 for the object: "removed by the operator (removal 3f2a…)". No git id changes, and git never closes, except between block and scan.

A clone still works when no branch has the pointer in its present files. A checkout of an old commit with the pointer fails, until the user sets `lfs.skipdownloaderrors` `[P]`. If that is not wanted, or if the pointer's hash could reveal a small file by guessing, name the pointer file in `files` as well. Then it is an ordinary removal.

### Following another host

The other host has the secret too, and would send it again. `removal_start` therefore ends the follow: its row becomes `stopped` with the reason `removal`, and `pushed_move` goes to 0, so that a later mirror run compares every ref. A repository in the mode `following`, also one that the scan has opened, goes back to `normal`. The plan says so. Clean the source first. When the source has new ids, start a new follow. The importer refuses commits that are in `retired_git_ids`, so a source that was not cleaned cannot undo the removal. An outgoing mirror stops as well; after the removal it must overwrite the forge once (`events.md`). An import that runs gets a refusal at its next batch, and its job tries again after the removal (`import.md`).

## What clients see

**Fetch.** An old clone fetches the new history as a forced update. A fetch of an old commit id is refused: `upload-pack: not our ref` `[P]`.

**Push from an old clone.** The client has the old commits, and nothing in git stops it from sending them. The server refuses in `pre-receive`, before anything leaves the quarantine. The checks run in this order for everything the push brings, and in one function, `RefuseRemoved`, that the tool API, the uploads, the import and the follow call as well. The API answers `denied` with `details.reason = "removed"`, `removal_id` and the paths:

1. **Commit or tag id** in `retired_git_ids`. This catches a push from an old clone, a merge of old and new history after `git pull`, and an old tag.
2. **Content id or path component** in `removal_targets`. This catches the old file in a new commit. The content id is computed anyway.
3. **Prints.** This catches an *edited* old file that still has the secret, a message, or a name. In a probe without this check such a push was accepted `[P]`.

The tool API can meet one more case: the exact original of an erased changeset. It returns the existing id and stores nothing (`format.md`).

The text names the **newest** old commit in the push. With the oldest one, the advice would replay all the old history:

```
remote: Commit 6f837e978041 was replaced when data was removed from this repository.
remote: Its new id is 757de59b7b23. Keep your own work like this:
remote:   git fetch origin
remote:   git rebase --onto 757de59b7b2385250698732e24a6ec216eb76fae 6f837e978041d000f0feb7e3a444ddb185f0d016 <your branch>
remote: Do not merge the old history. Removal 3f2a91c04d…
```

To find it: `git rev-list --topo-order <new tip> --not --all`, first hit in `retired_git_ids`. If the pushed branch has only old commits, the text says `git reset --hard origin/<branch>` instead. Following the text worked in the rehearsal `[P]`.

```go
// Arriving is what one call brings. A part that it does not have stays empty.
type Arriving struct {
	Git   []GitID // commits and tags, not from the tool API; a push gives them newest first
	Files []File
	Texts [][]byte // messages and author lines: tails of changesets and tags
}
type File struct {
	Path    []byte // nil for an upload
	Content ID
	Open    func() (io.ReadCloser, error) // called only if there are prints to look for
}

// RefuseRemoved returns the ids of the removals that it looked at. The transaction that stores the data
// compares this list under LockPool, and the call runs again if a removal was added.
func (s *Store) RefuseRemoved(ctx context.Context, repo, pool RowID, in Arriving) (seen []RowID, err error)

type RemovedError struct { // the answer 'denied' with details.reason = "removed"
	Removal  RowID
	Old, New GitID    // check 1 only: the first hit in Git, and its present id
	Paths    [][]byte // checks 2 and 3
}
```

**The print check.** `Roll` is a polynomial hash modulo 2^61-1, with a secret base from `key`. It slides over the new bytes once for each different literal length. A match is confirmed with `Mac`.

```go
type Print struct {
	Len  int
	Key  [32]byte
	Roll uint64   // finds candidates fast
	Mac  [32]byte // HMAC-SHA256(Key, literal), confirms one
}
func NewPrint(literal []byte, key [32]byte) Print
func (p *Print) Find(b []byte) int // where the literal begins in b, or -1
```

It is about 60 lines. It agreed with `bytes.Index` in 200,000 random cases and read 44 MB/s on a busy core `[P]`. It costs nothing in a pool without prints. With many prints and long paths it can take seconds. So a new changeset is searched before its write transaction. Inside the transaction only the list of removals with prints is compared, and the search runs again if it has changed. A path that is only deleted is never refused: that is how a team takes the file out.

**Old ids elsewhere.** Issues, deployments and files such as a change log name old commits. The server does not exchange ids in file contents. A product calls `git_id_lookup` with the ids it holds. In a clone:

```
git rev-list --all | tal git-id-lookup acme/shop -    # prints "old new" for each replaced id
```

Only someone who already has an old id learns its new one, and only if that commit is readable in the repository: it may be in a private fork only. The push advice follows the same rule. A `rev` that is an old git id gives `not_found` with the new id.

An honest caller sends only ids that exist or existed. So an id that is neither present nor retired counts. After 1,000 such ids in a day for one account, or for one address without an account, the answer is `rate_limited`. A `rev` with 40 hex digits and an unknown `want` of git use the same counter. It is the limit `unknown_ids_per_day` of `access.md`.

**Submodules.** Another repository may name an old commit in a submodule entry. It breaks and must be updated there. The plan cannot know such repositories outside this server.

**Signatures.** A rewritten commit has no signature, because the old one no longer fits. This includes the signatures of the server. `git verify-commit` shows no signature, and that is the truth. The verified account of each changeset is still in `origins`. Commits before the first affected one keep id and signature.

## Snapshots, backups and restore

- **Snapshots** of git copies and bases carry `repos.removal_no`. A restore uses only one with the present number. Read copies and disk caches on other servers compare the same number and throw their data away (`servers.md`). Until the number rises, the mode and `OpenContent` protect them. The purge waits until no live server has a read copy that the switch marked (`copies.ready = -1`).
- **Backups** keep the secret until they expire. A removal cannot change them. The operator writes down how long backups live. A backup made before the removal also holds old packs. For PostgreSQL the same is true of archived WAL files, and of dead rows in the table files until `VACUUM FULL` or a dump and reload. Only someone with access to the disk can read those. The final answer to a person who asked for erasure is the date when the last old backup expires.
- **Restore of an old backup** brings the secret back into the database. The file `removals/<removal_id>.json` lies in the store of the contents (`Objects` in `servers.md`) and is not part of the database backup. At start, before it answers any request, the server compares these files with the `removals` rows: on SQLite at every start, on PostgreSQL only if no server of another `server_name` had a lease in the last 5 minutes. Else that server has done it, and this one only logs which it would have run. A removal is run again if its row is missing, is `blocked`, or is in a phase before `copies`. A row in a later phase, after an ordinary crash, goes on by itself. If the removal of any file is run again by this rule, the backup is from before that removal, and a row in `copies` or `hold` is run again too: the later removal can have deleted what it still reads.
  1. Take the pool of the repositories in the file. The backup can be from before a split, or from the middle of one, where the pool of the file is only half made. If the backup has none of the repositories, take the pool of the file. Without that pool it has nothing of this removal, and nothing runs for the file.
  2. Block the pool and the repositories that the file names, as in "Step 3: the block", with the rows from the file in place of older ones, the state `running` and the phase `scan`. `removals.request` gets the restore prints in place of the literals. A repository that the backup has closed for this removal gets its mode back first and is then closed again, so that `removing` is never kept as the old mode. A block of this pool that the file lists as taken over is cancelled, also one that another person made: it had ended with the takeover. A later start keeps `started_at`, so that the order stays. The order is that of the first starts: a removal gets a `started_at` that is later than every other one in the database, also where the clock of its server is behind. So it can be later than that clock, by no more than the clocks of two servers differ.

     New values are made when the removal runs, from the edits in the file: so commits get the same git ids. The edits of a tail are applied to the tail without signatures (of a tag only the one at its end) and without `x-duplicate`: they fit only what the removals before it have left, and one of them may have dropped a signature where the first run did not. A backup from before the collector of a split ran can hold in one pool what the files of two rows of one request name. So a removal also takes the edits of every file with its `case_id`, and the names, tails and tags that those files take, its own first. Edits that do not fit a tail are not used. The tail then gets the literals masked, and goes whole only if the file of the edits replaced it whole. Where two rows run in one pool, the second leaves each tail or tag that is a target of the ended first one as that one made it. Where the file of a removal replaces a content whole, the removal also deletes the files without a row that hold what earlier removals made of it, also in pools that are gone. A new content that the server stored, and that an earlier removal has deleted since, is chosen again.
  3. Before the first removal runs again in a pool, the server settles every content of the pool. No mask has run yet, so a text that was erased whole cannot come back masked. Only the files of the removals that run again in this pool say what was erased:
     - A content that one of them replaces whole, or that is a version of a path that one names without `rev`, gets a token at once, whether its file is there or not. So does a content that a mask in these files had turned into such a one.
     - Else a content whose file is not in the list of the files of the pool gets the first of these that a pool still has and that is not erased: its own bytes, what a mask in these files made of it, what a mask in any file of `removals/` made of it. The literals of the removal are masked in it.
     - If nothing is left, or the result is erased, it gets a token. No content gets new bytes that are erased.

     The last of these removals has two warnings: how many contents got a token because nobody has their bytes, and how many got one because a removal erased them in another repository of the pool. Each start keeps the larger of the stored number and the new one, also if somebody has put a lost file back since. A content is not counted in the first if a removal of this pool gave it a token whose file is still there.
  4. Run `removal_run` from the scan ("Step 4"), one file after the other in the order of `started_at`. Every search for a literal uses `Print.Find` with these prints, also the one in `OpenContent` and the exchange in the text columns. What the scan finds in addition becomes a target like any other. A content at an erased path that is already a token stays as it is, unless a file of `removals/` has an edit for it: step 3 put it there, and a new token would give new git ids also in a repository that this removal does not rebuild. A target whose changeset, tag or content the backup does not have stays in the block list, and nothing is rewritten for it. After the scan the job goes on to `rewrite` and does not wait for `removal_start`.

  In a bucket the backup names files that the purge of the first run has deleted. Step 3 gives each of them a content. So in every pool in which a removal of `removals/` has not ended, because it runs again or goes on by itself, `tal restore` counts no fault for a lost file. A damaged file stays a fault. The records do not name every file that was wiped, so a file that was lost by accident is not a fault there either. This holds on a local disk too. The command prints how many files of how many pools it left out. When the removals have ended, a file that `tal verify` reports was lost. A removal that goes on by itself can stop at a lost file that it must read, and does not end until an operator puts the old version of the file back. A removal that runs again erases the files for which no bytes are left. A pool that no file of `removals/` leads to stays as it is, such as that of a fork that left before the backup and was deleted before a later removal took its files: `tal restore` reports them as `content_bytes`. A content whose file is gone can also come after step 3, or during the removal. If it came after the removal started, or up to 180 s before, the scan takes it whole, and it gets a new token. In a bucket the scan does the same with an older one that no path of the pool keeps: no changeset has it, or only at erased paths. An object that only LFS names does not count as such. So a file that is lost by accident in one of these cases is not reported. A content that is replaced whole is not read, so its file may be gone. This holds in the first run too.

  A restore can erase more than the first run did. A file that was only masked gets a token if a removal of the same restored pool erased whole the same bytes, or what the mask makes of them. So does the masked file of another repository in that pool. A lost file gets a token if no pool has a form of it. Three things no rule that reads these files can do. It cannot run a removal whose file is missing. It does not know what was found after the file was written, in `copies` and `hold`. And it cannot tell that a text that was erased whole also stands in another content that no file links to it.

  The scan is needed because the backup can hold **more** than the removal found: another copy of the secret on a branch that was dropped and collected before the removal. The file does not name its content. What the file names gets the same new bytes as before, so its commits get the same git ids. There are exceptions. A tail whose edits do not fit gets the literals masked, or is erased whole where their file replaced it whole. Where two rows run in one pool, as in step 2, what is erased whole gets one token where the first run had two, so git ids can differ. A header `x-duplicate` of the writer's own, with a value that is no number, is lost. A target that was found only after the file was written gets a new token. A content that step 3 erases or takes from another pool can get other bytes than in the first run. A changeset that only the backup has can take a git id first (rule 6 of "Rewriting" in `format.md`), or make a short id in a message fit two commits. And if somebody took a new git id first (step 2 of `switch`), the first run chose another one. A backup from before that push does not have the pushed commit, so the restore chooses the first id.

  If the contents come from an old backup as well, the operator must keep the newest `removals/` directory. The server cannot notice that it is missing. So the directory is copied to a second place each time a file is added to it.

## How long it takes

Measured on git's own repository: 86,839 commits, 427,041 objects, 336 MB packed, 8.1 GB unpacked. The text was in 1,008 versions of a file, from the first commits on, so 81,220 commits got new ids. This is close to the worst case. Four cores were shared with other heavy work (load 40 to 55), so a quiet server should be faster.

| Part | Time | Grows with |
|---|---|---|
| Read everything once and search it | 137 s | Bytes in the pool |
| New trees and commits | 294 s | Affected commits, and the width of their directories |
| Index the new objects | 67 s | the same |
| Final repack | 174 s; 175 s in a second way, which shrank the new copy from 1.6 GB to 311 MB | Objects of the repository |
| Check with `git fsck --connectivity-only` | 72 s | the same |
| Switch, for 200,000 changesets | 40 to 45 s | Affected commits |

On a repository with 10,382 commits and 23 MB it took 15 seconds from start to end. A million commits with a secret near the start would take 2 to 4 hours by simple proportion. That is an estimate. The trees came from git objects here and not from native rows, which is not measured.

Git is closed from the block to the end of `open`. A secret in a recent commit is much cheaper, because only the later commits change. Git still waits for the scan and the repack.

For a very large repository, the operator can block, let `ready` come, and start at night. If the key is changed already, `removal_cancel` and a later try is also a fair choice.

## Example

A repository with 40 commits. Commit 10 added `d/conf` with a key, commit 15 changed another line in it, and commit 30 took the key out. There is a tag on commit 20. The rehearsal gave `[P]`:

- 2 contents are targets. 31 commits (10 to 40) and the tag get new git ids. Commits 1 to 9 keep theirs.
- `d/conf` at commit 12 reads `key=***REMOVED***`. All its other lines are there.
- In native terms (not run) the part `changes` is erased in changesets 10 and 15 only. Changeset 30 names a content without the key, so its list stays. All 40 native ids stay.
- An old clone pushes one own commit: refused, with the text above. After the `rebase` it is accepted, and only the own commit is sent.

## When things fail

| Case | Outcome |
|---|---|
| Crash in `scan`, `rewrite` or `copies` | The job goes on from `position`. Half-built directories have a temporary name. That of a base is deleted at start. That of a repository is deleted when its home builds it again, or in `purge`. Reads stay blocked. |
| Crash in `switch` | The transaction is undone. The job starts it again. |
| Crash in `open` | Repositories that are open stay open. The others go on. |
| Crash in `purge` | Every step can run twice. The state stays `running` until all are done, so nobody believes that it is finished. |
| Object storage is down in `purge` | `last_error` is set and the job tries again. A metric shows the age of the oldest unfinished removal. |
| A new git copy fails its check | The repository stays closed, `last_error` names the check. Before the switch this stops the removal. The operator can still use the tools. |
| Someone lands a draft that itself names a target | `moveRefs` refuses with `unavailable`. The check is part of the mode check, and looks only at the changesets that are new on the branch. Their base may hold the target. |
| Someone uploads the content before the block and uses it after | The list is asked again in the transaction that inserts the changeset. |
| Bytes are searched before a block begins and get their row after it | The bytes are not at hand to search again. The call answers `unavailable`, the file goes with all versions, and the caller sends the bytes again. |
| Two removals in one pool | One runs. `removal_start` of the next gives `conflict`. When the first is done, the scan of the next runs again, because the ids changed. A repository opens only when no removal holds it, and gets the mode that it had before the first one. |
| A removal is cancelled | One transaction gives back the mode of each repository that no other removal holds, sets the rows in `removal_repos` to `open`, deletes targets and prints, sets `request` to NULL, and appends the event `cancelled`. |
| Somebody restores a deleted repository, or starts or ends a follow, during the removal | `unavailable`. Only the removal changes the mode (`events.md`). |
| The home of a repository is lost in `copies` | Another server takes over, finds no usable snapshot, and builds from the old rows, or after the switch from the new ones. The removal waits for it. |
| The disk is too small | The old and the new copy exist together, and a pack without deltas for a while (1.4 GB for the example above). `copies` asks for free space of 6 times the old copy and stops before it writes. |
| Someone restores an old snapshot by hand | Its number is old, and the server refuses it. |

## Security

- **Closing the repository of others.** A `repo_admin` block touches only that repository. Only `server_admin` reaches the pool. Each block makes the server read the whole pool, and one person can own 100 forks in it. So an account without `server_admin` can have one open block for a repository and three in a pool; the next is `rate_limited`. A block always works at once, but the scan of the fourth one in a day waits for the next day.
- **The administrator as an attacker.** A block of a file looks like a fault. `removal_list`, the event and `access_changes` show who did it. A block does not expire. It is visible in `repo_get` as the mode.
- **The secret leaks through the removal itself.** It is not in the command line, the request log, `access_changes`, events, errors or metrics. `removal_get` shows places and never the text. `last_error` from git goes through the literal replacement before it is stored.
- **A block points at the place.** A reader who sees "this file is blocked" knows where to look in an old clone. That is why the key is changed first.
- **The same text in another repository.** Someone with an old clone can push it to a new repository in another pool. Prints work for one pool only. For a changed key this does not matter. For personal data the operator repeats the removal with `all_pools`.
- **Guessing after the removal.** `format.md` lists what remains. A long random key is safe. A name, a short number or a word from a list is not, if everything around it is known. There are three ways:
  - **An old id** in a message, a file, an issue or a CI log is a test without the server. The removal exchanges those in messages and text columns. It cannot reach the others.
  - **`git_id_lookup`** answers whether an id was there. The counter above allows an honest caller and stops a search.
  - **A refused write.** The server must recognise what it keeps out, so a writer can ask by uploading. One refused upload can test millions of guesses: with 8,065,969 candidates in one file of 100 MiB, halving found the text after 24 uploads `[P]`. A limit on refusals does not help: with lists cut in 25 parts, 5 refusals and at most 125 uploads are enough `[P]`. Everyone who can fork the repository can do this. So `keep_out` is for long random text. Each refusal is in the request log with the account.
  Block list, prints and old git ids are never sent to anyone.
- **The prints in a stolen database.** The key is beside them. A long random secret cannot be guessed from them. A short one or a name can. This is one more reason for `keep_out: false` on names. The file for a restore has a print of a name too, but not the key. So the store alone is no test for a guess. With the database it is one, but there the old git ids allow the same.
- **Old bytes on the disk.** Deleting a file does not overwrite a disk. Disk encryption is the answer to that.
- **What stays outside:** clones, forks on other servers, CI logs, package registries, mail, search engines, the caches of agents. The plan ends with this list.

## Left out

| What | Why | What would bring it back |
|---|---|---|
| Regular expressions | Easy to get wrong over a whole history. A scanner finds the text, and the literal removes it. | Many cases with changing text |
| Removal of whole commits | It changes the ids of our own changesets. A mask is enough. | |
| A file name instead of `erased-<token>` | The name must be free in every old tree | |
| Undo | The bytes must be gone | |
| Serving git with the old copy until the new one is ready | It would serve the secret | |
| Approval by two people | A product can put it in front of `removal_start` | A rule of an operator |
| Telling every person who fetched it | The request log has the accounts. A product can send the mail. | |
| Display names without a rewrite | `.mailmap` does it in git. Use it first when the only wish is a new name. | |

## Tests that prove it

1. **Rehearsal.** A repository with a secret in contents, in a message, in an author line, in a tag and in a path. After the removal, `grep` over every table, every file of the store and `git cat-file --batch-all-objects --batch` of each copy and base finds nothing.
2. **Same as git filter-repo.** On a public repository: same literal, same mask, `--preserve-commit-hashes`, and our exchange of ids turned off: all commit and tag ids are equal. The literal must stand in the first commits, because filter-repo also drops signatures before the first affected commit. Then with the exchange: no message of a rewritten commit holds an old id, whole or shortened.
3. **Native ids.** All verify after it, with exactly the expected parts erased.
4. **Refusals.** Push from an old clone; push after a merging `git pull`; the old tag; the old file in a new commit; the edited old file; the same through `changeset_create`, an import, an upload to `…/blobs` and an LFS upload. All refused. The advice in the text, run by a script, then succeeds.
5. **Forks.** Source, fork, a fork with its own commits, and a private split-off. All are clean. No copy names the old base. A `repo_admin` block in the fork leaves the source open. A fork that is half made when the block comes is closed too. A split after the removal: the new pool refuses the old clone as well.
6. **Emergency.** Start a slow clone, then block. The clone ends within 5 seconds, and `file_read` with the old `ETag` gets `unavailable` and never 304.
7. **Merge with the secret.** During the block, change another line of the file on two branches and land both: refused, and the text says why. A land that does not touch the file succeeds.
8. **Crash.** Kill the server at 20 random moments of the job. The end state is byte for byte the one of an undisturbed run.
9. **Lands during the job.** A script lands every second. All lands are in the new copy, no event is missing, and each event names a git id that a clone finds.
10. **Two blocks** hold one repository, in both orders of ending, and a `from`. Git opens only after the last one, with the mode from before the first, also `archived` and `following`.
11. **Leftovers.** Before the removal, let the collector drop a draft with the secret, and leave an upload and an LFS row for the same bytes. After `done` no file of the store has it. With SQLite, a reader is active during the checkpoint.
12. **A flood.** An account creates 600 drafts a minute on an affected parent. The removal still ends, and creates on other parents go on. On PostgreSQL, 20 clients create without a pause: `removal_create` still returns within 2 seconds.
13. **Lookup.** 1,000 random ids pass, the next is `rate_limited`, and old ids from a clone never count.
14. **Restore.** Back up the database, remove, restore the database. The server closes the pool, runs the removal again, and reaches the same git ids. Do it once more with two pools in one request, and with a branch that holds another version of the file, which is dropped and collected between the backup and the removal: test 1 finds nothing in either pool, also for a literal with `keep_out: false`.
15. **Schema guard.** Add a `TEXT` column in a test schema: the test for text columns fails.
16. **Size.** On git's repository: time for each phase, and the size of the new copy at most 1.2 times the old one.

## Checked and not checked

Run on 2026-12-27 with git 2.43.0, git-lfs 3.8.1, git-filter-repo from PyPI, Go 1.27.5, `modernc.org/sqlite` 1.64.0 (SQLite 3.54.1), PostgreSQL 16.16:

- A Go program of about 330 lines that rewrites a bare repository: contents, commit and tag text, path components, with a memory of finished trees. On the public repository of git-lfs (10,382 commits, 203 refs): for a text in 399 contents, where 9,768 commits got new ids, all commit, tag and ref ids were equal to those of git-filter-repo 2.47.0, with the exchange of ids off on both sides, and also with it on in filter-repo's own order. For a path component the trees, dates and subjects of all commits were equal; the ids differ because filter-repo removes all signatures and we keep those before the first affected commit.
- Old ids in messages, on the same repository: in the order of `generation` alone 3 full ids stayed, with filter-repo 2, with the rule of step 5 none of 765. Two refs and 4 commits then differ from filter-repo. In git's own repository a count gave 10,753 ids in messages: 239 later in that order, 53 after a letter or in capitals, 1 that fits two commits. Nothing was rewritten there with the exchange on.
- Guesses: the password of 6 digits from 12 digits of an old id; the search with one file of 8,065,969 candidates, with a function in place of the server; the count of uploads when only 5 may be refused.
- The same program on git's own repository, for the times above. A second build repacked only the 205,967 new objects first (51 s to list them, 89 s for deltas, 74 MB) and then the whole (35 s). Afterwards all 82,206 old ids were missing in the new copy, and `git fsck --connectivity-only` passed.
- The 40-commit example: refusal by commit id and by content id in a shell `pre-receive` hook, the merging pull, the advice, the fetch of an old id, and the edited file that passed without prints.
- A fork that borrowed the secret from a base: new base, new fork copy with 3 own objects, old base deleted, `git fsck --strict` clean, no hit for the secret.
- `Print.Find` against `bytes.Index`, and masking with prints alone against masking with the literals, up to three in one text.
- The tables on both databases, the pass that finds affected changesets, the switch transaction with 200,000 rows, and on PostgreSQL that `FOR UPDATE` waits for an open `FOR KEY SHARE`. The wait of `FOR UPDATE` and of the advisory lock beside 20 and 60 clients that take `FOR KEY SHARE` for 20 or 100 ms each; one small table, not the real transactions. The block beside an open fork, on PostgreSQL: without the lock on the pool the fork stayed `normal`, with it both were `removing`, and a fork that came second waited and read `removing`.
- Deleted text in the SQLite file: still there after an update with WAL, after `secure_delete=on`, and after a truncated WAL; gone after `VACUUM` and `wal_checkpoint(TRUNCATE)`. With an open read transaction the checkpoint returned `1`, and the WAL had all of it; after the reader ended it returned `0`, and nothing was left.
- The two lists of text columns against every `TEXT` column of `schema.sql` and of the tables in the other files.

Read on 2026-12-27: GitHub's page on removing sensitive data, which describes the same effects on ids, signatures, forks and old clones (https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/removing-sensitive-data-from-a-repository).

Not checked: the search inside `OpenContent`; the phase `hold`; two removals at once; the rewrite from native rows, and so its speed; servers on several machines; object storage with versions; stopping running git processes; a restore; more than 87,000 commits. All job phases, the lookup and the text columns are text only. No legal reading was made of what an erasure request demands.

**Built (2026-12-29):** the operations, the job phases, the blocks, the refusals, the lookup, the restore from `removals/`, and `tal verify` with `no_erased_text` and `no_retired`, for one server with its files on a local disk. The tests ran on both databases on one machine, and a process was killed at the fault points. Further tests: a fork that the scan opened and that gets the text before the switch, a damaged copy of a fork that is not affected, a damaged old copy of an affected repository, contents, paths, tags and new versions of an erased path that come after the last round, a tag that an opened fork gets and drops again, a new version of the secret file and a tag with the text that arrive within a round, a cancel during the scan, and a text that changes while it is exchanged. A review compared the ids of 60 random commits with merges and tags with those of `git fast-export`, an edit and `git fast-import`: equal. The list of what was not checked above is of 2026-12-27.

**Built (2026-12-30):** a removal ends when a push takes a new git id first, at each point from the rewrite to the switch, also when the next pushes go on: they are refused. After such a push at the switch the copies and the base are as small as without it. A new `Store` went on after the transaction that dropped the rows; no process was killed there. A fork that had dropped a branch of the base stopped a removal at `copies` with `bad object`; it ends now. Test 2 ran against `git fast-export` and `git fast-import` with the same mask, not against git filter-repo: all commit and tag ids were equal, for a made repository and once for the 253 commits of this repository. Its second part, on messages that hold no old id, ran on a made repository. A tag of a tag is left out of the comparison, because git 2.43 fast-export gives the inner tag the outer name. Test 16 ran on made and on small repositories, not on git's: for the 253 commits it took about 10 seconds and the new copy had 1.01 times the size of the old one. Both tests take another repository from `TAL_TEST_REPO` and `TAL_TEST_LITERAL`.

Not run or not complete: test 2 with git filter-repo and test 16 on git's repository; in test 4 the push after a merging `git pull`, the edited old file and the import; in test 5 the private split-off, the half-made fork and the later split; in test 8 the random moments; in test 11 the draft that the collector dropped; in test 12 more than one writer, and the 20 clients on PostgreSQL; in test 14 the two pools and the dropped branch; a cut mirror push in a test of this part. For several servers see the next paragraphs. Known faults of the code are in `../research/build-notes.md`.

**Built (2026-12-30):** the switch ends while writers go on. Hook tests on both databases bring a harmless changeset after each search, and push a text or a new version of an erased path to a fork that the scan opened; one test stalls a download under the lock of a bucket. Later hook tests, also on both databases: one writer repeats a literal in a file or in an upload only, or a new version of an erased path, and the switch ends at the fourth try. One test takes 300 ms for each GET of the test S3 server, with 80 contents for the scan and twice 80 new ones for the switch. Loops without hooks ran once on the store, not through git: one writer without pause to such a fork after 1,500 commits, 4 writers with pauses of 20 ms, and 8 writers with 2 changesets a second each against the test S3 server with 80 ms for each GET. Each removal ended. No loop ran with large contents or with more than 8 writers. The test S3 server of these loops was one of our own. The tests now use MinIO, and the loops did not run again.

**Built (2026-12-30):** the removal with contents and snapshots in a bucket, for one server, against the MinIO server that the tests start (`internal/taltest`); a run against an S3 service in a cloud is in `servers.md`: no version that the bucket keeps holds the text afterwards. Also against that server: a backup from before the removal, restored over the same bucket, ran it again to the same git ids, and `tal contents copy` run before and after a removal left no text in the target. A removal ended after the files of a base were lost, on a local disk and in a bucket. Later: a restore with two removals in one pool, where one file and one message held both texts, through the commands with the files on a disk and in a bucket; an upload to the test server while a removal ran to its end; and `tal contents copy` from the bucket back to the disk through the commands, with a removal between its two runs.

**Built (2026-12-31):** on both databases a removal ended that takes a lost file whole: by `files` without `rev` on a local disk and against MinIO, also through the git copies on a local disk, and by a literal for an unused upload against MinIO. A restore to before a split erased the masked copy of a file that a second removal had taken whole, also where the pool of the mask did not have the file, and where each pool had masked another text. A file with the bytes of a masked form stayed. A removal that runs again ended whose mask makes the bytes that an earlier one had erased. Also on both databases, a removal that ran again over a data directory that still has `git/` ended: with the real programs after a split and a mask of one file in each pool, and with the git copies where a mask makes erased bytes. A text that was masked in a pool that the repository had left since, and then erased whole, did not come back masked. A file that no removal of its repositories took stayed, though a repository in a pool apart masked another file to the same bytes. Against MinIO, a restore gave a lost file nothing that a repository in a pool apart had made of the same bytes, and brought a dropped file back though such a repository had erased them. A removal whose stored new content was deleted ended after a second start, on a local disk and against MinIO. Against MinIO, a file that was erased whole stayed erased where an earlier removal took the lost file along after a mask of another pool, and files came back that an earlier removal of a pool apart had deleted in a gone pool. With the rule of step 3, all of `internal/store` passed with `-race` on both databases, and so did the removal, restore and backup tests of `internal/gitcopy` and `cmd/tal`. Random timelines of a restore, at least 152 of each kind on SQLite and 40 on PostgreSQL, on a local disk and against MinIO, failed only where a later removal had named whole the bytes that an earlier one had only masked: the restore gave a token. The random tests are not part of the repository.

**Built (2026-12-31), for several servers:** the steps on the home of each repository, the lease check of the removal jobs, the search from 180 s before, and the caches that follow a removal of another server. On both databases, in test programs on one machine: a late write with a time set back 175 s; a fenced transaction longer than a short job lease; a removal across servers; another server's caches after `done`, also with a download that ran over the purge; a restored removal with a late file from a slow clock; a restore of two removals whose `started_at` came from clocks 60 s apart (set with SQL); a `data_dir` that went from a bucket back to the disk.

Not checked for it: a transaction longer than the real job lease; clocks that really differ; two real server processes for the caches; a git copy derived while the purge runs. While a removal is blocked, no log line reports a step that is left. `removal_get` does, in `last_error`, after 2 minutes without a home, and the metric `tal_job_late_seconds` of `removal_repo` grows.
