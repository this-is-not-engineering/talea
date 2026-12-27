# The fallback: plain git repositories

This part is the way back that `../proposal.md` names: if the native store fails at the decision point after step 3, the same MCP tools and the same `/v1` operations run over plain git repositories. **The fallback is stock git behind our own Go process.** Gitaly and git-ai were built, run and measured for this file. Neither becomes the base. Nothing here says that the project should switch: the owner chose the native store, and this file is the plan for the case that it fails.

Nothing here is built. `[P]` marks what a run showed; see the last section.

## Decisions

| Decision | Why | Refused |
|---|---|---|
| The base is git 2.43 or newer, started by `tal serve`. | It needs nothing new: the server already runs git. It was the fastest of the three for reads, commits and lands `[P]`. | Gitaly and git-ai, for the reasons under "The three candidates". |
| SQL stays the truth for refs, moves, events, rights, checks and drafts. The git directory is the truth only for objects. | Then access, events, landing and homes stay as designed. The order "objects first, then the row, then the git ref" stays too. | Git's refs as the truth. Every right, event and check would then need a second mechanism. |
| A changeset id is the git commit id. A tag id is the id of the tag object. | One id for people, agents and CI. No mapping. | Keeping a second id beside the git id. |
| Our Go code reads trees and writes objects. Git stores, checks, repacks and serves them. | One process answers thousands of reads. One git process for each read takes 2.6 ms instead of 0.12 ms `[P]`. | go-git, or a new process for each call. |
| `combine` of [merging.md](merging.md) stays the merge. | Same results and same conflict answers as before the switch. `git merge-tree` was not clearly faster `[P]`, and it guesses renames. | `git merge-tree`. |
| Drafts are protected by SQL through `gc.recentObjectsHook`. | One list, no extra refs that a clone could show `[P]`. | One hidden ref for each draft. |
| No data moves at the switch. Repositories are imported again. | Until step 3 every store is disposable, and the old host still has the history. | A program that translates ids in all tables. |

## The three candidates

Both servers were read at their newest commit on 2026-12-27.

| | Gitaly | git-ai | Stock git behind our process |
|---|---|---|---|
| What it is | The git service of GitLab | A public fork of Gitaly for agents, with its own storage core ("Graft") | `git` and our code |
| Licence | MIT. The directory `ee/` needs a paid GitLab licence in production. | MIT. It has no `ee/`. | GPL-2.0, run as separate programs |
| Language and size | Go, 188,000 lines without tests, generated code included | The same, plus 48,000 lines of its own | Go, our own |
| Depends on | About 200 modules; git 2.47 or newer, normally three bundled builds of git, one of them a changed git; PostgreSQL for the cluster | About 200 modules; bundled builds of git 2.56; cgo for SQLite | The git that the server has already |
| Runs alone? | Not as it is. It **refuses to start** without the address of a GitLab. It asks that GitLab for every write `[P]`. | Yes, with `standalone = true` `[P]` | Yes |
| Reads without a clone | File, tree, history, blame, search, diff over gRPC | The same, and objects by id and stored history | [reading.md](reading.md) |
| Commits without a clone | `UserCommitFiles`. It always moves a branch. | The same, and change proposals | `changeset_create` |
| Landing | No single call. Rebase and fast-forward are two calls. | `UserLand`, with retry and batches | `land` |
| Drafts, path rules, checks, events, MCP, HTTP with JSON | None | Proposals, reviews and a change log. Rights are in a configuration file. No path rules, no MCP, no HTTP with JSON. | All, as designed |
| Replication | Praefect: a proxy that writes to several servers with a vote. It needs PostgreSQL, and normally three git servers. A new method keeps the data in a bucket, but the code for the bucket is in `ee/`. | Refs in SQLite or PostgreSQL, packs in a bucket, git directories as a cache. Its own list of limits says that several machines were not tested. | Homes and snapshots of [servers.md](servers.md) |
| Activity | 676 commits by 52 addresses in three months; last one today | First commit 2026-10-15, last one 2026-11-05. Nearly all by one person. | Git itself |

**Why not Gitaly.** It is solid, but it is a part of GitLab. We would run a stand-in for GitLab's internal API, or carry a fork. We would still write our own drafts, landing, rights and events. All we would get is an object store, and git is one already.

**Why not git-ai.** Its ideas are the nearest to ours, and it has the storage that we want for several servers. But one person wrote it in three weeks, and it has been silent for seven weeks. It needs cgo, and we want one static binary. Whoever adopts it must maintain a quarter of a million lines. **We take one idea from it:** a pack goes to the bucket before its row is written.

### Measured

All on one machine with 4 cores and a load of 4 to 12 from other work, on git's own repository: 86,839 commits, 4,881 files, 328 MiB. Each run began with a fresh copy, with a commit-graph and changed-path filters. Times are p50 / p95 in ms. Gitaly and git-ai answered over a local socket and used git 2.56; stock git was 2.43.0.

| Call | Stock git, Go process | Gitaly | git-ai |
|---|---|---|---|
| Read a file, 1 caller | 0.12 / 0.27 | 3.8 / 7.3 | 4.2 / 8.1 |
| Read a file, 16 callers | 23,800/s | 645/s | 446/s |
| List a directory, names | 0.04 / 0.14 | 6.0 / 7.7 | 6.3 / 8.2 |
| History of a path, 20 entries, 1 caller | 58 / 167 | 40 / 134 | 41 / 133 |
| The same, 8 callers | 215 / 644 | 115 / 348 | 113 / 361 |
| Commit one file, 1 caller | 29 / 46 | 52 / 70 | 71 / 108 |
| The same, 16 callers | 91 to 174/s | 49/s | 43/s |
| Land with a rebase, 1 caller | 26 / 34 | 107 / 125 | 86 / 143 |

- **The stock column is the floor, not a server.** It has no SQL, no rights and no network. Its commit moves no branch, theirs does.
- The stand-in for GitLab answered "yes" at once, so Gitaly's writes look better than in real use.
- Gitaly's history is faster. We did not find out why. The newer git is one possible reason.
- git-ai also has a call `PathHistory`. It took 3.6 s in the default configuration.
- With its database and bucket as the truth, git-ai's `UserLand` took 108 / 131 ms, and 32 lands a second with 16 callers. The first call after the import failed, because indexing the 338 MB pack took longer than the limit of 10 s. With 60 s it worked.

## What stays, what goes

| File | In the fallback |
|---|---|
| [access.md](access.md) | Stays. A path rule compares trees instead of reading `changeset_files`. |
| [events.md](events.md) | Stays, with the living beside another forge. |
| [import.md](import.md) | An import is a fetch and a check, without conversion. |
| [git-side.md](git-side.md) | Clone, fetch and the two hooks stay. A push is not converted. The object writer becomes `Write`. |
| [merging.md](merging.md) | Stays. Its reader of trees and its writer of objects change. |
| [reading.md](reading.md) | Paths, limits, cursors, tools, search and diff stay. The graph is filled from git. History of a path and blame use git. |
| [writing.md](writing.md) | The rules for the input, the edits and the uploads stay. Its last steps write git objects in place of rows. |
| [checks.md](checks.md), [../proposal-ci.md](../proposal-ci.md) | Stay. The tar comes from `git archive`. |
| [quality.md](quality.md) | Stays. The rules about native rows go. `git fsck` takes their place. |
| [servers.md](servers.md) | Stays for one server. With several servers see "Several servers". |
| [large-files.md](large-files.md) | Stays. `contents`, `uploads` and `lfs_objects` stay, for uploads and LFS objects only. |
| [removal.md](removal.md) | The pause, the block list, the scan and the lookup by old id stay. The new native values are dropped. All ids change. |
| [checkout.md](checkout.md) | `tal mcp` stays. The checkout client does not: its lists come from native trees. Partial clone and sparse checkout take its place. |
| [format.md](format.md), [storage.md](storage.md) | Dropped, except accounts, repositories, refs, moves, drafts, uploads, jobs and backup. |

### Data

These tables and views go: `changesets`, `changeset_parents`, `changeset_files`, `trees`, `changeset_trees`, `git_trees`, `tags`, `git_ids`, `reached`, `erased`, `removal_rewrites`. In all other tables a `changeset_id`, `tag_id` or `git_id` holds the 20 bytes of the git id, and the foreign keys to the dropped tables go. `lfs_pointers.content_id` holds the git id of the pointer file.

A foreign key was also a guard. Two rules take its place:

- The job `expire` deletes the rows in `origins`, `checks`, `rewrites` and `change_versions` for a draft that no branch reaches.
- Every write that uses a changeset checks **under the lock of the repository row** that it is a draft or is reached by a ref. The job takes the same lock.

One table is new, and only for shape C (several servers):

```sql
-- [fallback.md] packs that are in the bucket and perhaps in no snapshot yet
CREATE TABLE git_packs (
  repo_id    BYTEA  NOT NULL REFERENCES repos (repo_id),
  pack_no    BIGINT NOT NULL,            -- 1 + the highest one, under the lock of the repository row
  sha256     BYTEA  NOT NULL CHECK (length(sha256) = 32),
  bytes      BIGINT NOT NULL,
  created_at BIGINT NOT NULL,
  PRIMARY KEY (repo_id, pack_no)
) /*sqlite STRICT */;
```

This table is **not** in [schema.sql](schema.sql). It enters with the switch.

## How each call works

### Reading objects

```go
// Objects reads and writes the objects of one git directory.
type Objects struct {
	dir  string
	read chan *batch // idle `git cat-file --batch-command` processes, at most 4
}

// Get returns one object. size limits what is read; a larger object gives ErrTooLarge.
func (o *Objects) Get(ctx context.Context, id [20]byte, size int64) (kind string, data []byte, err error)

// Write stores new objects as one pack. After it returns, they survive a crash.
func (o *Objects) Write(ctx context.Context, objs []Object) error
```

1. Resolve `rev` as in `reading.md`. The full id has 40 hex digits.
2. Check that this repository may show it: a row in `drafts`, or `reached` in the graph. This comes before any object is read.
3. Read the commit, then one tree for each part of the path. **Go compares the names. Neither a path nor a revision from a caller is sent to `cat-file`, only ids that we computed.**
4. Parsed trees stay in memory (64 MiB, least used first). A tree never changes under its id.

A server keeps at most 64 of these processes for all repositories and ends the ones that were unused for the longest time. `dir_list` with sizes sends one `info` line for each file.

A `content_id` in an answer is the git id of the file. An upload still answers with a SHA-256. They differ in length, so `changeset_create` accepts both.

### The graph

The type of `reading.md` stays, with ids of 20 bytes and a mark `reached` for each entry.

1. Load with `git log --all --topo-order --reverse --format='%H %ct %P'`. For 86,839 commits this took 1.6 s and 6 MiB `[P]`. The native store needs 0.4 to 0.5 s.
2. Mark all that the `refs` rows reach, in one pass from the newest to the oldest. With 1,031 tips this took 0.6 ms, and the count for one branch was equal to git's `[P]`.
3. After each move forward, mark from the new tip down to the first marked entry. After a delete or a forced move, do step 2 again.

So the table `reached` and its chains are not needed. The price: this check works only on a server that holds the git directory.

### History and blame

- **Without a path:** the graph.
- **With a path:** `git --literal-pathspecs log --format=%H -n <limit> --skip=<n> <id> -- <path>`. The cursor holds the commit id and `n`. The program runs as a child with the time limit of `reading.md`.
- **Blame:** `git blame --porcelain <id> -- <path>`.
- `git commit-graph write --reachable --changed-paths` runs after each repack. Without it, the history of a path reads every tree.

### Creating a draft

1. Check that each parent is readable. Sort the changes, and drop each one that changes nothing.
2. Compute the new blobs, trees and the commit in Go. We write the commit bytes, so the server's signature of [access.md](access.md) works as designed.
3. `Write`: build one pack in memory (above 32 MiB in a file) and give it to `git index-pack --stdin --strict`. Git computes every id again. It refuses a badly formed object and a missing link `[P]`, and it is built to refuse a SHA-1 collision (not tried).
4. In shape C, `Put` the same pack into the bucket.
5. In one transaction: the check under the repository lock, `origins`, `drafts`, and in shape C `git_packs`.

Write each new object even if git has it already. The old one may be waiting for its expiry (rule in `servers.md`).

`git fast-import` was a little faster (20 / 31 ms) `[P]`. But it writes the commit itself, and the signature needs a header that we write.

### Landing

The steps of `merging.md` stay. Step 7 there becomes `Write`. `moveRefs` and `syncCopy` stay unchanged. The native store writes the same git objects at this point, **and** its own rows. So a land in the fallback cannot be slower than a native one (inference).

### Pushing and importing

A push keeps the two hooks of `git-side.md`. The server reads the new commits for rights, path rules, authors and sizes. It converts nothing.

An import fetches into staging, runs the checks of `import.md`, moves the directory into place, and writes `refs` and `ref_moves`. All ids are the ids of the source by construction.

### Repack without losing drafts

No git ref names a draft. A repack would delete it after a day. So every `repack` and `prune` gets `-c gc.recentObjectsHook=<data_dir>/hooks/keep-objects`, again a link to `tal`. It asks the server over `run/hook.sock` and prints, one id on each line:

- `changeset_id` and `tag_id` of all rows in `refs`;
- `changeset_id` of all rows in `drafts`.

Git then keeps these objects and all that they reach, whatever their age. `[P]`: a stack of two drafts and their files stayed through repack, geometric repack and prune, and a commit in no list went. When the hook failed, git stopped with an error and deleted nothing. On the large repository a full repack with the hook took 14 s, without it 10 s.

A new pack without a row yet is safe, because its objects are younger than one day.

### Example

An agent changes `docs/a.md` and lands it.

1. `changeset_create` makes one blob, two trees and one commit, in one pack. Then the rows are written. In the answer `changeset_id` and `git_id` are both `5f3a…`, 40 digits.
2. `land` finds that `main` moved. `combine` gives a new root tree. A second pack holds the new commit `91cc…` and its trees. `moveRefs` writes the move and the event. `syncCopy` runs `git update-ref`. Then the event is shown.
3. `git fetch` shows `91cc…`, the same id as in the answer of `land`.

## Several servers

Only the rebuild below ran. The rest is design.

- One server is the home of a repository, as designed. The table "Which server does what" changes in one point: **all calls for a repository run on its home**, reads and creates too. The others forward them. `git clone` and `git fetch` can still use read copies.
- `git_packs` and the snapshots together hold every object. So the git directory can be lost, and the sentence "the database and the bucket hold everything" stays true.
- **Snapshot:** note the highest `pack_no` first, then list the files. In the transaction that inserts the row in `snapshots`, delete the rows of `git_packs` up to that number.
- **A new home:** take the newest snapshot, then index each remaining pack of `git_packs` in order, then set the refs from SQL. 200 packs of one commit took 1.1 s after the copy of the snapshot, and the new directory had the same 415,012 objects `[P]`.
- A push gives its quarantine pack to the bucket before `moveRefs`. An import makes a snapshot before the repository is shown.

What stays lost: only the home answers tool calls, so one machine limits a repository.

## What a user loses and gains

| Lost | How much |
|---|---|
| Ids that stay after a removal | The ids of all later changesets change for the tools too, not only for git. The lookup by old id helps. |
| Fast history and blame | History of a path 58 / 167 ms instead of a median of 4 ms. Blame 280 to 590 ms instead of 14 to 43 ms. |
| Every server answers every call | See above. |
| Fast creation of drafts | About 33 a second for one caller, before SQL. The native one does 166 to 231, before its git copy. |
| A content hash that is not SHA-1 | Git's collision check protects, as on every git host today. |

| Gained | How much |
|---|---|
| Disk | One store. The native one takes 4.5 to 6 times `.git`, and the git copy comes on top. |
| No lag and no rebuild | There is no second copy to derive. |
| No format of our own | Nothing permanent to get wrong. Every git tool can repair a repository. |
| CI can fetch a draft with git | Protocol 2 gives any commit by its id `[P]`. |

## When to switch

Run these at the decision point, on one of our real repositories and on one public repository with at least 80,000 commits. `$SRC` is the old host, `$DST` is our server. Use the same machine and network for both.

**One of these is enough to switch:**

| # | Measure | Command | Switch if |
|---|---|---|---|
| 1 | Same ids after a rebuild from the rows | Stop the server. Remove `git/<repo>/` and the rows of the repository in `snapshots`. Start it. Then: `diff <(git ls-remote $SRC 'refs/heads/*' 'refs/tags/*') <(git ls-remote $DST 'refs/heads/*' 'refs/tags/*')`, then `git -C <copy> fsck --connectivity-only` | Any difference or fault that is still there after one week of work |
| 2 | Clone time | `time git clone -q --bare $SRC x.git` and the same with `$DST`, five times each in turn | The median is more than twice that of `$SRC` |
| 3 | An agent works without a clone | The scenario test of step 2: read, commit, land | It fails |
| 4 | Time box | The calendar | Steps 0 to 3 need more than ten weeks |

Equal tips prove equal history, because each id covers all its ancestors.

**Two of these are enough to switch.** The numbers are proposals of this file. The group should set them before the measurement, not after it.

| # | Measure | Command | Counts if |
|---|---|---|---|
| 5 | Rebuild of the git copy | The start in row 1: time until `git ls-remote $DST` answers | More than 8 hours for our largest repository |
| 6 | Disk | `du -sb contents git/<repo>`, plus the size of the database, against `du -sb` of a fresh bare clone | More than 10 times |
| 7 | Reading | `tools/load -fixed`, one caller | p95 of `file_read` above 10 ms, or p95 of `history` with a path above 160 ms. The second means: not better than git. |
| 8 | Writing | The same | p95 above 100 ms for a create, or above 150 ms for a land |
| 9 | Need | Ask: does a repository need more than one server within a year? Must ids stay after a removal? | Both answers are no |

`tools/load` is the program under "The load test" in [quality.md](quality.md). It speaks only `/v1` and knows nothing about storage, so it measures the fallback too. `quality.md` also says how each number is made, and its gates use the same limits. If one changes here, it changes there.

Row 9 is the most important. If all other rows pass and both answers are no, the native store works but nobody needs it.

## What the switch costs

**Three rules of the design keep the switch cheap.** They cost little today and much later.

1. **Ids are opaque in the protocol.** A client compares an id only for equality and does not test its length (`reading.md`). So it survives the switch.
2. **Only the package `store` names the tables** `changesets`, `changeset_parents`, `changeset_files`, `contents`, `trees`, `changeset_trees`, `git_trees`, `tags`, `git_ids` and `reached`. Other packages call its functions. One test searches the source for the names. No interface is needed: the fallback replaces the package.
3. **The tests of the tools speak only `/v1` and MCP.** They then judge both stores.

**At the switch:**

| Work | Size |
|---|---|
| New: `Objects`, the edit of trees, the pack writer, the graph from git | The benchmark for this file has 371 lines and holds simple forms of the first three. |
| New: history and blame with git, the hook, rules in place of the foreign keys | small |
| Changed: `moveRefs` for path rules, the push without conversion, import, backup, removal | medium |
| Deleted: the format, chains, tree rows, conversion, rebuild | |
| Together | About 2,000 lines of new Go with tests. **This is a guess**, not an estimate. |

**The data.** After step 3 nobody works on the server yet, so:

1. Stop `tal serve` and keep a backup.
2. Start the fallback with an empty database. Enter accounts, grants and rules again, or copy these tables: they hold no changeset ids.
3. Import each repository from its old host. For a repository that lives only here, use its git copy as the source: it is a complete git repository.
4. Drafts are lost. Land them before, or create them again.

If the group moves the decision after step 4, people have pushed by then. The same steps work, because every landed commit is in the git copy. The list of old moves and events starts again, and the old database stays as a file for questions.

## When things fail

| What | What happens |
|---|---|
| A `cat-file` process dies or gives a wrong header | End it, start a new one, try the read once more. Then `unavailable`. |
| Crash between the pack and the row | The objects belong to no draft. A repack deletes them after a day. The caller sends the call again. |
| Crash between the row and the git ref | `syncCopy` sets the ref at the next start, as designed. The hook keeps the objects, because it reads the refs from SQL. |
| The hook cannot reach the server | The repack fails and deletes nothing `[P]`. The metric for failed jobs shows it. |
| An object is missing or damaged | **There are no rows to derive it from.** The call gives `unavailable`. Fetch the object from a snapshot, a backup or a clone. This is the largest new risk, so `git fsck --connectivity-only` runs once a week (6 s for the large repository `[P]`). |
| The disk is lost in shape A or B | Everything since the last backup is lost. The native store has the same loss there. |
| Many small packs | A geometric repack above 50 packs, as in `servers.md`. It looks after each create too, not only after each move. |

**Backup** in shapes A and B: copy the database first, then the git directories, under the maintenance lock of each repository. Then every row has its objects. A restore sets the git refs from SQL.

## Security

- **Drafts are now in the git directory.** With protocol 2, git gives any object to a client that knows the id, also one that no branch reaches `[P]`. Whoever can read the repository can read its drafts through the tools too, so this opens nothing between accounts. But an expired draft can be fetched until the repack deletes it.
- **Forks** share only a frozen base with objects that the source's refs reached. Drafts never enter a base. Otherwise a fork could fetch a private draft of its source.
- **An upload stays out of git** until its owner uses it in a changeset. So nobody can fetch the upload of another account.
- Paths go to git only in `log`, `blame` and `check-attr`, after `--` and with `--literal-pathspecs`. No shell runs.
- The settings, the environment and the limits for git programs are those of `servers.md`.
- `index-pack --strict` checks also what our own code wrote. A bug in our tree writer then gives an error and not a broken repository.

## Left out

| What | Why | What brings it back |
|---|---|---|
| Gitaly or git-ai as a base | See above | git-ai: a second maintainer, and a year of releases |
| An index for history and blame beside git | It would rebuild half of the native store | Users wait for `history` |
| Reads through the tools from read copies | A read copy does not have the drafts, and the forward is simple | One home is too slow for reads |
| Translation of old native ids | Nobody holds one after step 3 | The decision comes after step 4 |

## Tests that prove it

1. All tests of the tools and of `/v1` pass with no change in the tests.
2. 500 random creates and 500 lands from 16 callers, with a kill of the server in between. Then `git fsck --strict` finds nothing, every answered create is a readable draft, and the git refs are equal to `refs`.
3. A draft lives through every repack for 14 days (with a changed clock) and is gone after it. A land of a draft during a repack never loses an object.
4. A fork cannot read a draft of its source, by the tools or by git.
5. The graph's answers are equal to `git merge-base` and `git rev-list` for 1,000 random pairs.
6. Shape C: delete the git directory after 1,000 writes. The new home has the same refs and the same drafts, and `git fsck` is silent.
7. The measures 7 and 8 under "When to switch", through `/v1`.

## Needs from other parts

- **quality:** the test that searches the source for the table names.

## Conflicts

1. `proposal.md` says that **only** the native store gives a disposable git copy, a backup of database and bucket alone, and branch moves and verified identity as rows. That is too strong. With `git_packs` the fallback has all of these. What only the native store gives: any server answers any read and creates drafts, ids stay after a removal, and history and blame are fast.
2. `proposal.md` says that Gitaly and git-ai were not evaluated, and plans some days for it in step 0. This file did it, so step 0 does not need them.

## Checked and not checked

All on 2026-12-27, Linux, 4 cores, Go 1.27.5. Load 4 to 12 from other work, so single times can be wrong by a factor of two. For example, 16 callers made 91 creates a second in one run and 174 in another.

**Ran:**

- **Stock git** 2.43.0 from a Go program: reads, lists, history, four ways to create, two ways to land, each on a fresh copy. After an earlier run with all of them on one copy, `git fsck --connectivity-only` found no fault.
- **Gitaly** at `485f5215` (19.7.0-rc3), built without cgo, with a git built from its own pinned source (2.56) through a variable that exists for its tests. Without a GitLab address it did not start. For the measures a small HTTP server played GitLab.
- **git-ai** at `a17ad0f7` (0.4.2). Without cgo the build failed. It ran alone, first with local storage, then with SQLite and a directory as the bucket.
- **`index-pack --strict`**: it refused a commit whose file was missing and an unsorted tree, and added no object. A temporary file stayed; the repack job deletes such files.
- **The keep hook** on a small repository, also with the exact weekly command of `servers.md`, and its cost on the large one with a shorter command. **The graph** from `git log`. **A rebuild** from a base and 200 kept packs. **A fetch** of an unreachable commit: refused by protocol 0, given by protocol 2. **The table** above on SQLite and PostgreSQL 16.

**Read:** source and documents of [Gitaly](https://gitlab.com/gitlab-org/gitaly), with its decision records for the new storage; GitLab on [Gitaly](https://docs.gitlab.com/administration/gitaly/) and on [Praefect](https://docs.gitlab.com/administration/gitaly/praefect/); source and `doc/graft/` of [git-ai](https://github.com/feder-cr/git-ai).

**From other files:** all numbers of the native store. They come from other probes with other loads, and none includes the git copy or the events. So the comparison with the native store is rough.

**Not checked:** a real server of this design, so no number with SQL, rights and HTTP; the exact weekly repack of `servers.md` with the hook on a large repository; Praefect; git-ai with PostgreSQL, a real bucket or several machines; several servers in the fallback; the hook over a socket; an import or a push; repositories above 100,000 commits; slow disks, where each `fsync` counts; the reason why Gitaly's file read takes 4 ms.
