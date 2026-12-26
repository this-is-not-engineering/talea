# Review of the three candidate designs

Two reviewers scored the designs in `candidates/` from 1 to 10 and tried to break them. Flaws come from the design texts; nothing was built.

## Lens: correctness

Winner: **scale-first**

| design | correctness | scalability | simplicity | fidelity |
|---|---|---|---|---|
| mvp-first | 7 | 3 | 9 | 5 |
| scale-first | 6 | 9 | 4 | 9 |
| api-first | 6 | 6 | 5 | 7 |

- **mvp-first**: Best write-path invariant: changeset, graph row and validated tree commit in one Batch, so no changeset exists without a tree and Changes are minimal and canonical. Only design with a racy-mtime rule. Honest about limits. Loses on: directory-to-file unrepresentable, server-stamped time breaks retry idempotency, UpdateRef bypasses path rules, dirty-file skip silently reverts merged content, purge never reaches caches. Scalability low: one bbolt node, global log sequence, no daemon or cache tier, so nothing isolates failures. Fidelity: no tiers, no snapshot, no directory read permission.
- **scale-first**: Soundest distributed core: every write is an idempotent insert or a dense-sequence insert, which is a true single-row CAS and needs no transaction, leader or global sequence. Only design with real failure isolation (singleflight, upstream cap, snapshot warm-up, no daemon-to-server path), group landing, history-independent sharded trees and a linearizability check. Flaws sit at the edges and fix locally: drafts accepted without tree validation, realm key and blob-reference hole, first-parent-only skip pointers sold as O(log n) ancestry, no redaction, overlay semantics missing. Cost: 38k lines, six binaries, two unproven backends.
- **api-first**: Strong data-model checks: client timestamps give retry-stable ids, tree and graph rows commit together, landed-as row makes Land idempotent, byte paths, real ChangesetEdges, git SHA-1 round trip as oracle. Only design with MCP. Flaws are architectural: log body split across object store and KV, path-witness ACL forces mutable ACL and tree walks into every cache and still leaks, land loop starves at its own 1,000-agent demo, workspace snapshots mint permanent changesets, cache tier has no stampede control, git mirror is a materialized copy that redaction cannot reach.

### Flaws

- **major** (mvp-first): Directory replaced by file is unrepresentable. Path rule allows a prefix only when the prefix is a deleted file; apply rejects file/directory collisions; no implicit delete. Scenario: git commit turns vendor/foo/ into symlink vendor/foo. Changes [add vendor/foo] is rejected as collision; [add vendor/foo, delete vendor/foo/x] breaks the prefix rule. Import halts; a native commit must be split in two.
  - Fix: Adopt Bonsai fully: a non-delete change at P where the parent holds a directory implicitly deletes that directory; explicit deletes under P stay forbidden. Conflict check compares the entry at P including the directory id, so concurrent additions inside are caught.
- **major** (mvp-first): Checkout 'never overwrites dirty files' yet advances base. Scenario: sync commits F (edit 1), server rebase merges main's change into F, agent writes edit 2 before checkout. Checkout skips dirty F, base moves to rebased head. Next commit sends F = edit1+edit2 without main's change; parent already contains that change, so no conflict fires. Main's change is silently reverted.
  - Fix: Index already stores a blob id per path: keep it as the per-path base when a dirty path is skipped, send that base with the next commit, server does three-way merge (base, new head, local) or returns conflict. Write files by temp, re-stat, rename.
- **major** (mvp-first): Path write rules checked only in Land; UpdateRef is a separate fast-forward. Scenario 1: token limited to docs/ creates a changeset touching secret/, calls UpdateRef(main, head, cs): IsAncestor passes, rules never run. Scenario 2: Merge(ours=feature, theirs=main) then UpdateRef: IsAncestor(old,new) holds through the second parent, so main's first-parent chain becomes the feature branch; first-parent history, blame, Depth and Skip now misattribute every change landed since the fork to one merge.
  - Fix: One authorizeRefMove used by Land and UpdateRef: old must sit on new's first-parent chain (jump Skip to Depth(old), compare; O(log n)); check path rules against Changes of every changeset in old..new.
- **major** (mvp-first): purge tombstones the server only. Scenario: secret blob X purged; every ~/.cache/vcs store, every Tier and any HTTP cache honouring Cache-Control: immutable keeps answering X by id with no revalidation. A later PUT of the same bytes also revives it.
  - Fix: Monotonic tombstone list served by the server; each tier polls it (or reads an epoch on every upstream reply) and evicts; PUT and CreateChangeset reject tombstoned ids.
- **major** (mvp-first): No daemon or cache tier, one bbolt server. Scenario: 1,000 CI jobs start cold; N processes per node each fetch the same missing objects (shared directory gives no in-flight dedupe) straight from the only server; server stalls or dies and every read, commit and land stops. Nothing isolates the failure.
  - Fix: Keep the three object endpoints, add scale-first's daemon and regional cache with singleflight, fixed upstream cap and snapshot start; daemons never dial servers.
- **minor** (mvp-first): Server stamps Time; CreateChangeset takes no timestamp. Scenario: reply lost, client retries two seconds later, gets a second id for identical content, so 'duplicate id: success' never triggers. Same class in Land: reply lost after CAS, retry rebases head onto its own landed copy; three-way merge yields no change, so the call fails on the no-op rule or lands an empty duplicate.
  - Fix: Client supplies the timestamp (server bounds skew) so retries hash the same. Write landed/<ref>/<source id> in the ref Batch; Land checks it before rebasing.
- **minor** (mvp-first): Global log/<seq>. On the planned pgx upgrade a sequence value is taken before commit: txn A takes 5, B takes 6, B commits first, backfill cursor reads 6 and moves on, 5 is never backfilled. Also one hot sequence every writer shares, which the article avoids.
  - Fix: Drop the global sequence. Replay order from graph generation; tail per-ref dense history for eager work.
- **minor** (mvp-first): Off-mainline negative IsAncestor is O(distance). Rebase walks the stack asking IsAncestor(draft, onto); each draft misses the Skip test and falls back to a frontier walk down to its generation. Scenario: stack of 3 on a base 50,000 changesets behind main costs about 150,000 row reads per Land attempt, times up to 100 retries. Cheap on bbolt, not on a network store.
  - Fix: Take api-first's ChangesetEdges skip tree, or find the stack base by first-parent depth: jump onto's chain to Depth(x) and compare.
- **major** (scale-first): Tree is lazy for drafts, so Create (O(changes), no parent tree) cannot validate Changes. Scenario: Create with Delete x/y where x/y is absent, or add a/b where a is a file in the parent. Insert succeeds; nothing is ever deleted, so the log holds a permanent entry whose tree cannot be derived. Agent stacks 50 changesets on it and hands ids to review; all fail at Land. If the deriver is lenient instead, tree semantics depend on deriver version.
  - Fix: Derive graph and tree inline for every changeset (same O(changes x depth) the others pay), insert derived rows first and the changeset row last. Changeset row then implies a validated tree, still with single-row inserts only.
- **blocker** (scale-first): Blocks the realm milestone. (a) objects key is (repo, id) with realm as a column, yet objects are meant to be '(realm, id)'. Scenario: empty __init__.py first stored under secret/ gets realm R; the same id under a public directory hits ON CONFLICT DO NOTHING; public GetObjects(public, id) misses and checkouts break. (b) Reference injection: GetChangesets is unfiltered, so a caller without R reads blob id X for secret/key.pem, then creates a changeset with public/x -> X. The blob check is existence only, X gets a public tag, caller fetches the secret.
  - Fix: Key (repo, realm, id). Accept a blob reference at path P only if the caller uploaded the bytes or X already carries a realm the caller's token lists. Filter Changes entries by realm in GetChangesets, Diff, Log. No negative caching of (realm, id) misses.
- **major** (scale-first): graph stores first-parent depth and skew-binary skip pointers only, yet claims O(log n) ancestry and merge base. Scenario: Merge(p1=main, p2=fix) lands; IsAncestor(fix, main) by skip jump compares against the first-parent chain and answers false; 'has this landed' tools are wrong and MergeBase returns an older base, so the next merge replays merged changes as conflicts. A correct fallback walk is O(distance), not O(log n).
  - Fix: Use Mononoke ChangesetEdges as api-first does: generation, skip-tree parent and merge ancestor over the DAG, frontier lowering.
- **major** (scale-first): No delete path at all: 'nothing is deleted', no redact or purge. Scenario: API key committed in a draft; it stays in S3, YugabyteDB, every regional cache, every daemon and the next snapshot segments, fetchable by id for good.
  - Fix: Tombstone row by InsertIfAbsent plus blob body delete; tombstone feed polled by caches and daemons; snapshot builder skips tombstoned ids; upload and Create refuse them. Create's 'no check-then-use race' claim then needs the rule that a tombstoned reference reads as redacted.
- **major** (scale-first): Virtual checkout overlay has no stated base or delete semantics. Scenario: F copied to overlay, scn commit, scn rebase, goto new head. If the overlay copy stays it shadows the merged F and the next commit reverts main's change; if commit clears it, an edit made during commit is lost. Deleted files need whiteouts or 'list the overlay' misses them and the delete is never committed.
  - Fix: Each overlay entry records its base blob id and a whiteout flag. Commit clears an entry only when its current hash equals what was committed. goto with a stale-base entry sends base plus content to the server for three-way merge.
- **minor** (scale-first): Changeset insert then graph insert are two statements. Crash between them leaves a changeset with no graph row; a retry that stops at 'already exists' never repairs it, and the Manager walks back through graph rows. Land after a lost CAS reply rebases the stack onto its own landed copy and lands an empty duplicate.
  - Fix: Derived rows before the changeset row (see above). RefEntry lists the source ids it landed; on a lost race Land scans rows from expectSeq forward for its own source and returns that result.
- **minor** (scale-first): Sizes in BlobRef come from the client in Create and the check is unstated. Scenario: client sends Size smaller than the blob; id is permanent; FUSE stat answers from TreeEntry.Size, kernel truncates reads there, builds in virtual checkouts compile a truncated file while sparse checkouts get the full one. Also the index has no racy-clean rule: same-size edit in the same timestamp tick is missed by scn commit.
  - Fix: Server records the uncompressed size while hashing at upload and fills Size itself before encoding. Rehash any entry whose mtime is not older than the index write, as mvp-first does.
- **minor** (scale-first): Daemons fail over to another region's cache. Scenario: region A's cache dies, all A daemons hit region B, B saturates and fails, both fleets move to C: the cascade the strict tiering was meant to stop, one tier down.
  - Fix: Caches admit home-region daemons first and shed foreign load; a daemon that is shed serves from its local store and snapshot and backs off.
- **blocker** (api-first): Blocks the read-ACL milestone. Restricted tokens fetch with a (root tree, path, id) witness. Scenario: caller reads blob id X for a restricted path from a changeset body (the design admits bodies name them), calls CreateChangeset or Workspace.Write with X at a path it may write; 'check blobs exist' passes; the server derives a tree; caller fetches (its own root, its own path, X) and the path check passes. Also every cache and the shared daemon need the mutable a/ rules and an O(depth) tree walk per object; a revoked rule stays live in stale tiers.
  - Fix: Replace the witness with scale-first's realm tag: objects keyed (realm, id), realm claims in the token, O(1) check at every tier with no ACL table. Accept a blob reference only with uploaded bytes or an existing tag in a realm the caller holds. Filter changeset bodies by path.
- **major** (api-first): The log is split: changeset body in the object store, g/ row in the KV. Local backend is temp file then rename, no fsync stated. Scenario: CreateChangeset acknowledged, power lost before the page cache flushes; bbolt kept the g/ row, the body is empty or gone. The body is the source of truth, so the changeset and its descendants are unrecoverable.
  - Fix: Store changeset bodies in the KV inside the same Commit as the g/ row (mvp-first does), or fsync file and directory before the Commit.
- **major** (api-first): Land is an optimistic loop capped at 100 tries with a pluggable LandCheck inside it. Scenario: the milestone-3 demo, 1,000 agents landing at once. Any landing during an attempt voids it, so about one lander wins per attempt duration; each loser burns a try per attempt; after 100 attempts roughly 100 to 200 have landed and the rest fail with retries exhausted. LandCheck latency widens the window.
  - Fix: scale-first's fold: each server queues landings, rebases them in sequence, moves the ref once per batch; on a lost race recheck only old head against new head. Run LandCheck on the stack before entering the loop.
- **major** (api-first): Redact does not reach caches or the git mirror. Scenario: leaked key redacted in the object store; rkd and rk-cache keep serving it by id; rk-gitmirror already wrote it as a loose object and any stock git server keeps serving it. Removing it from the mirror rewrites the SHA-1s the design promises to keep. The mirror is also a fully materialized copy that needs git gc at 30,000 commits a day.
  - Fix: Tombstone feed polled by every tier. Treat the mirror as optional and rebuildable: on redaction rebuild it and publish the changed SHA-1s; or drop the mirror and keep only the import direction.
- **major** (api-first): Each workspace write replaces Head with a new cumulative changeset, and snap runs before every other command. Scenario: an agent refactors 5,000 files and runs rk status after each edit: 5,000 changesets averaging thousands of entries, each with a g/ row and synchronously derived tree nodes, about 12 million entries of permanent orphans for one task. No garbage collection exists.
  - Fix: Keep workspace state as mutable delta rows (path -> blob ref, version); mint an immutable changeset only on commit, land or an explicit request for an id.
- **major** (api-first): rk-cache is 'otter plus disk' with no singleflight, upstream cap or snapshot. Scenario: a regional cache restarts cold, or a new node pool boots, while thousands of rkd request the same hot trees; every miss goes to the servers at once. This is the overload the article's tiering exists to prevent.
  - Fix: scale-first's cache: singleflight per id, fixed upstream concurrency cap, warm from a periodic snapshot, daemons start from the same snapshot.
- **minor** (api-first): Working copy races. Index holds size, mtime, mode with no racy-clean rule: a same-size edit in the same timestamp tick after snap is never uploaded, and the landed code lacks it. After Sync, overlay or on-disk files based on the old Base have no recorded base, so a local edit made during Sync later overwrites merged content. Workspace.Write is not idempotent: a retry after a lost reply fails on expect_version.
  - Fix: Rehash entries whose mtime is not older than the index write. Record a base blob id per path and send it on write for server three-way merge. On version mismatch read the workspace and treat matching blob ids as success.
- **minor** (api-first): Ref and import edges. UpdateRef states no ancestry policy, so a token that may move main can point it at any changeset, including a merge that swaps the first-parent chain. Mode 0160000 (gitlink) carries a commit SHA-1, not a blob: 'check blobs exist' fails or checkout requests a blob that does not exist. Import stops for good at the first commit whose SHA-1 cannot be reproduced, for example a tree with legacy mode 100664.
  - Fix: Protected refs accept only first-parent fast-forwards. Gitlink is its own entry kind with an inline SHA-1, exempt from blob checks and fetch. On SHA-1 mismatch keep the raw git object and the m/ mapping, flag the commit, continue.

### Ideas to graft

- From mvp-first: Derive and validate the tree inside every CreateChangeset: reject no-op entries, absent deletes and blocked prefixes, so Changes is exactly the diff against the first parent. Rebase conflict detection is only sound on such changesets.
- From mvp-first: Racy-clean rule in change detection: rehash any file whose mtime is not older than the index.
- From mvp-first: Build order: one static binary on bbolt plus local files behind the store interface, same object endpoints on every later tier, about 10k lines before any fleet. Run scale-first's three-method store on bbolt first.
- From mvp-first: No copy field in the changeset. The article adds copy detection as a derived index, so keeping it out of the hashed bytes avoids a permanent format choice.
- From mvp-first: fsck plus kill -9 crash test: log, parents, blobs and rederivation must agree after restart; per derived type, incremental result equals from-scratch rebuild.
- From mvp-first: purge as a tombstone, extended with a feed that every tier polls.
- From api-first: Client-supplied timestamps so a retried CreateChangeset yields the same id.
- From api-first: Landed-as record (source id to landed id per ref) written with the ref move. Makes Land idempotent and answers 'when did this merge' without a log scan, the anti-pattern the article names. In an insert-only store, carry the source ids inside the ref row.
- From api-first: Mononoke ChangesetEdges for the graph instead of first-parent-only skip pointers.
- From api-first: Service before client, every RPC also JSON, and the same methods exposed as MCP tools. Serve MCP from the server, not only as a CLI bridge.
- From api-first: Git as oracle: import through git plumbing, require each imported commit to reproduce its SHA-1, resumable mapping so the service can follow a live git repository before migration. Keep it as a check and an import path; skip the outbound mirror.
- From api-first: Byte-string paths, author and message, so non-UTF-8 git history imports without loss.
- From api-first: History and blame keyed by path-history node, not by changeset (mvp-first has it too); hermetic test that a daemon never dials a server.

### Synthesis

Build scale-first's invariants, in mvp-first's order, behind api-first's surface.

Store: Get, InsertIfAbsent, Scan; blobs Put/Get/Delete. Backends: bbolt plus local files (fsync before ack) first, PostgreSQL next, YugabyteDB or Spanner only after a measured ceiling. No global sequence, no multi-row transaction.

Changeset: ordered parents, byte-string paths/author/message, client timestamps, Changes against first parent. Server normalizes Changes to exactly the differing paths: drops no-ops, rejects absent deletes and blocked prefixes, applies Bonsai implicit delete for directory-to-file, fills blob sizes itself. No CopyFrom, no tree pointer.

Create: blobs, then graph (Mononoke ChangesetEdges) and tree derived against the parent, then the changeset row last. Row exists implies validated tree exists.

Refs: dense-sequence rows; move = insert seq+1. Protected refs accept only a target whose first-parent chain holds the old target; path write rules cover every changeset moved. Each row lists the source ids it landed, so a Land retry returns the earlier result. Each server folds waiting landings into one insert.

Rebase and merge: per changeset, compare the entry at each changed path in old and new parent trees; differing text gets server diff3; conflicts returned, never stored.

Derived data: one Manager; inline, async or lazy per type; version in key; gap over 1,000 returns Unavailable and queues a job. History and blame keyed by path-history node.

Surface: Connect with JSON plus the same methods as server-hosted MCP tools; read, write and land need no checkout. Only api-first had MCP (a stated requirement).

Tiers, later: daemon, regional cache, server share one object RPC; cache has singleflight, upstream cap, snapshot warm-up; daemons never dial servers. Tombstone feed: tiers poll and evict; upload and create refuse tombstoned ids.

Client: sparse checkout, racy-clean index holding each path's base blob; a dirty path skipped at update goes to the server with its base for three-way merge. FUSE later: overlay entries carry base id and whiteouts.

Directory read permission last: objects keyed (realm, id), realm claims in token, blob reference accepted only with uploaded bytes or a tag in a realm the caller holds, changeset bodies filtered by path.

Tests: git oracle (imported commits reproduce SHA-1; mismatch recorded, not fatal), simulation crashing between any two inserts, porcupine on ref history, incremental equals rebuild.

Skip until measured: server-side workspaces, git mirror, sharded trees.

Not checked: nothing run; flaws come from design texts. Bonsai rule read from pinned thrift.

## Lens: pragmatism

Winner: **mvp-first**

| design | correctness | scalability | simplicity | fidelity |
|---|---|---|---|---|
| mvp-first | 7 | 5 | 9 | 6 |
| scale-first | 6 | 9 | 2 | 9 |
| api-first | 5 | 7 | 5 | 7 |

- **mvp-first**: Closest to code-never-written: one binary, stdlib net/http + JSON + flag + os.Root, about 10k lines, no daemon, no cache process, honest 'no per-directory read ACL'. Week test: M1 (1.2k lines) fits easily but its demo (put/get by id) proves nothing from the article; M1+M2 (2.7k lines, commit and read by curl) is the real first demo and fits one week with agents. Still overbuilt: global log/<seq> + Op.Seq + cur/ cursors (Manager.Get already orders derivation by parents); kvmem second backend (bbolt in t.TempDir does the job); size-routed inline blobs plus blobfs in M1; skip pointers before any ancestry query exists. Dependencies: bbolt earns its place (a crash-safe KV is not worth writing). klauspost zstd is not needed before a large import (checked: Go 1.27.5 has no compress/zstd in std, so it is a real dependency; defer it). znkr.io/diff, aws-sdk, go-fuse are correctly late. Loses points for auth at M8, a path-rule bypass through UpdateRef, non-idempotent Land, no backup story on a single node, and no tiers built (fidelity).
- **scale-first**: Most faithful to the article's fleet (three tiers, identical object RPCs, snapshot, Spanner-like store) and the most careful on protocol details (insert-only writes, Lookup reports a file blocking a prefix, refs never point at underived trees). Fails the lens: 38k lines, 6 binaries, YugabyteDB + SeaweedFS + connect/v2 + protobuf codegen + mTLS tier certificates + OIDC + otter + porcupine + leases + segment store + snapshot builder + byte-trie tree sharding + land folding. The article's own write rate is 30,000 merges/day = 0.35/s; one node covers it, so the distributed database solves a problem the builder does not have. Stdlib would do: streaming response body on net/http; an immutable GET /o/<id> lets nginx or a CDN be scion-cache with zero code, but the object plane here is a streaming POST, so the cache must be written. Client state in bbolt where a JSON file works. Week test: M1 is 6k lines with memdb + PostgreSQL + Connect toolchain; not reliably one week, and lazy fetch is not shown until M3 (17k lines in). Realms are invented, under-specified, and leak or break checkouts as written. No redaction path at all.
- **api-first**: Right instinct (service before client, checkout is a cache of the API, JSON on every RPC, plain GET for objects, LandedAs, MCP command, git plumbing importer with resumable SHA map). Overbuilt: WorkspaceService (per-agent mutable rows, the state the article says to avoid), git mirror + gitsha SHA-1 reproduction (not in the article), Mononoke skip-tree graph in M1, rk-cache with otter where a stock HTTP cache would do, pluggable LandCheck, per-directory read ACL evaluated in cache tiers, multi-repo keys, Revert, id-prefix resolve. Dependencies not needed early: connect/v2 (its own risk list says under three months old), otter, bbolt for the client index. Stdlib used well for the mirror (compress/zlib, crypto/sha1), but the mirror itself should not exist yet. Week test: M1 is 5k lines; demoable in a week only if graph is cut to generation numbers and Connect is replaced by JSON handlers. Correctness is the weakest: auto-snap uploads untracked secrets, read ACL is bypassable, raw git modes unvalidated, no fsync, M3 demo exceeds its own retry cap.

### Flaws

- **major** (mvp-first): Path write rules are checked only inside Land, but UpdateRef is a separate RPC. A token with writable prefix docs/ and movable ref main creates a changeset that edits secrets/key (no check at create), then calls UpdateRef(main, old, new) as a fast-forward. The protected path lands.
  - Fix: Enforce path rules in the one shared ref-move function, over every changeset on the first-parent chain old..new. O(change). Land and UpdateRef both call it.
- **major** (mvp-first): Auth arrives in M8, but the M3 demo is a sparse checkout from a second machine. From M3 to M8 any host on the network can PUT blobs until the disk is full, create changesets, and move main.
  - Fix: Static bearer-token check and http.MaxBytesReader on every body in M2 (about 60 lines). Stamp Committer from the token. Refuse a non-loopback bind without TLS unless --insecure.
- **major** (mvp-first): Local blob write is 'temp, fsync, rename' with no fsync of the parent directory. Power loss after the bbolt Batch commits can drop the rename. Result: a durable, acknowledged changeset that points to a blob that does not exist.
  - Fix: fsync the parent directory before the metadata Batch. Simpler for week 1: keep all objects in bbolt and add blobfs later.
- **major** (mvp-first): Single node, and clients hold no history by design. Milestones contain no backup or restore. One disk failure loses the repository; sparse checkouts cannot rebuild it (git clones could).
  - Fix: Ship 'vcsd backup' (bbolt Tx.WriteTo plus blob directory copy) before the first real user, and test restore with fsck. Document replicated block storage as the minimum.
- **major** (mvp-first): Land is not idempotent. Server moves the ref to rebased c', reply is lost, client retries Land(ref, c). Rebase of c onto c' finds every path changed: before M6 it returns a false conflict; after M6 the three-way merge is clean but empty, so it lands an empty duplicate or fails as a no-op change.
  - Fix: Record landed/<ref>/<source id> = landed id with the ref move (api-first's x/ row). Land checks it first and returns the earlier result.
- **major** (mvp-first): Changeset has one Author set from the token and one Time in seconds. The git importer cannot set original authors, and committer, committer time and timezone are lost. Ids are permanent, so fixing this later rewrites every id.
  - Fix: Before freezing vectors: Author and AuthorTime with timezone are client-supplied; Committer is stamped from the token unless the token has import permission; importer keeps the raw git header and SHA in Extra.
- **major** (mvp-first): Checkout is not crash-safe. If state.json records the new base and the process dies mid-write, files still at the old version look like local edits. The next sync or land commits them and silently reverts other people's changes.
  - Fix: Write a {from, to} journal entry to state.json before touching files. status, commit and sync refuse to run until checkout is rerun; checkout is already idempotent.
- **major** (mvp-first): No ignore rules. commit and sync upload everything under the sparse prefixes. An agent runs 'vcs sync' with an untracked .env and node_modules: the secret and 200k files are stored permanently (no garbage collection).
  - Fix: Ignore file with path.Match globs (stdlib) read before any scan; purge stays as the repair path. Sync must not commit untracked files without an explicit flag.
- **minor** (mvp-first): Global log/<seq> through Op.Seq. On the planned pgx backend, sequence values commit out of order: seq 6 commits, the backfill cursor moves to 6, then seq 5 commits and is never backfilled. It also adds the shared counter the article avoids.
  - Fix: Delete log/, Op.Seq and cur/. Backfill scans changesets in any order and calls Manager.Get, which already walks parents to the derived frontier.
- **minor** (mvp-first): Conflict check compares only the entry at path P. Changeset adds x/y; upstream added a file named x. Both lookups return 'absent', so they compare equal. Rebase proceeds, tree derivation rejects a file/directory collision, and the caller gets an opaque error (or 100 retries) instead of a conflict.
  - Fix: Lookup returns 'blocked by file at prefix' as a distinct result (scale-first does this); treat it as a conflict.
- **minor** (mvp-first): Cold lazy derivation has no budget. First Log or Blame after a 1M-commit import holds one HTTP request for O(history) derivations, each its own bbolt write transaction with fsync.
  - Fix: Gap above 1,000 changesets returns 503 with Retry-After and starts one singleflight background backfill that batches 1,000 mappings per transaction.
- **minor** (mvp-first): No MCP surface. MCP-first is a stated requirement; agents would need a separate adapter with its own drift.
  - Fix: Define methods once in a table; the same table registers POST /v1/<Method> and the MCP tool list and call handler.
- **major** (scale-first): Realms are under-specified where it matters. A changeset that touches public and protected paths has no stated realm: GetChangesets either returns protected paths and blob ids to a public token or hides the changeset and leaves holes in Log. A file moved from a protected to a public directory keeps its blob only under the old realm, so public checkouts get a missing object. Moving a boundary re-tags objects across all history.
  - Fix: Cut realms. Version 1: repository-level read, path-prefix write and land rules. Add per-directory read only with a designed proof-of-possession rule.
- **major** (scale-first): No redaction path. 'Nothing is deleted' and every tier caches forever. A committed credential stays served by servers, regional caches and every node daemon with no way to remove it.
  - Fix: Admin Redact RPC that tombstones the id on the server, plus a denylist of ids that every tier checks before serving.
- **major** (scale-first): MoveRef(name, expectSeq, target) has no fast-forward rule. An agent passes the current seq with a target based on week-old main. Main rewinds; later landings rebase onto it; a week of landed work is off main until someone repairs it by hand.
  - Fix: Fast-forward only by default (IsAncestor on graph rows); non-fast-forward needs an admin permission. Append-only ref rows stay as the recovery log.
- **major** (scale-first): Author and Committer are client-supplied and nothing is stamped from the JWT. Any token creates changesets as another person; blame and path-rule audits then lie.
  - Fix: Server sets Committer from the authenticated principal. Author stays free text.
- **major** (scale-first): Schedule. M1 is 6k lines with memdb, PostgreSQL and Connect code generation; the first client is M3, after 17k lines; M5 stands up YugabyteDB and SeaweedFS to reach 100 landings/s when the article reports 30,000 merges/day (0.35/s). Week 1 ends with no demonstration of lazy fetch.
  - Fix: M1: one embedded store, JSON on net/http, a 400-line fetch client. PostgreSQL when one node is measured too small. YugabyteDB and SeaweedFS not until a measured need.
- **major** (scale-first): Object plane exists only as a streaming Connect POST, GetObjects(realm, ids). No stock HTTP cache can answer a POST, so scion-cache, the segment store and mTLS must all be written before any caching exists.
  - Fix: Add immutable GET /o/<id>. nginx, Varnish or a CDN is then cache tier zero. Keep the batch call as an optimisation.
- **minor** (scale-first): Daemon store is 256 MiB segments with an in-memory index. After a daemon restart the index must be rebuilt by scanning every segment (400 segments for 100 GB) before the node can serve checkouts.
  - Fix: Files named by hash; the filesystem is the index. Move to segments only when inode or small-file cost is measured.
- **minor** (scale-first): Land folding. One conflicting stack inside a folded batch forces the server to unfold and redo the others; a second code path with no measured need.
  - Fix: One sync.Mutex per ref in each server around read, rebase, CAS. Contention across servers is still bounded by the server count; CAS keeps correctness.
- **minor** (scale-first): Byte-trie directory sharding is in the first tree format. A bug in the 512-entry collapse rule makes tree ids depend on history: two servers produce different ids for the same directory, caches hold both, and the lazy/inline identity test fails.
  - Fix: Ship flat trees. Add sharding as tree version 2 when a real directory shows up in profiles; trees are derived, so no changeset id changes.
- **minor** (scale-first): CopyFrom is part of the permanent changeset encoding. The same content committed with and without a copy hint gets two ids, so retries and deduplication break; the git importer has no copy records to fill it. The article adds copy detection later as derived data.
  - Fix: Remove the field; compute copies as a derived type when needed.
- **major** (api-first): snap runs before every command and there are no ignore rules. 'rk log' in a checkout with an untracked .env uploads the secret. It stays forever (no garbage collection) and any unrestricted-read token can fetch it by id.
  - Fix: Upload only on an explicit commit. Add an ignore file. Remove auto-snap.
- **major** (api-first): Per-directory read ACL is bypassable. A restricted token reads a changeset object, which lists the blob id of secret/key.pem. It creates a changeset on a path it may write that references that id ('blob exists' passes), then calls ReadFile there. Also, cache tiers must evaluate mutable ACL rows, so they can no longer answer from immutable data alone and serve revoked access until refresh.
  - Fix: No per-directory read in version 1. When added: a changeset may reference a blob only if the caller uploaded it or it sits at a path the caller can read in the parent tree.
- **major** (api-first): M3 demo is 1,000 concurrent landers on an optimistic loop capped at 100 tries. Only one CAS wins per round. With about 1,000 contenders the chance of losing 100 times in a row is roughly 0.999^100 = 0.90 (estimate), so most landers fail and the server does O(n^2) rebases.
  - Fix: One in-process mutex per ref around read, rebase, CAS. On one server there are no lost races; across servers the CAS still decides.
- **major** (api-first): Mode is a raw uint32 git mode from the client. A FileChange with Mode 040000 and a blob id produces a derived tree whose directory entry points at a non-tree. After it lands, every ListDir and checkout of that directory fails.
  - Fix: Closed mode set checked in the canonical decoder; reject Delete with a non-zero Blob; reject empty, '.', '..' and NUL path components.
- **major** (api-first): Local object store is 'temp file then rename' with no fsync. Power loss after the g/ row commits leaves an empty or partial blob under its final name: an acknowledged changeset with lost content.
  - Fix: fsync the file and its directory before the metadata Commit.
- **major** (api-first): UpdateRef(expect_version) has no fast-forward rule and no stated permission. A stale agent moves main to an old-based draft with the correct version number; landed work drops off main.
  - Fix: Fast-forward only by default; force requires admin. Keep rh/ as the recovery record.
- **minor** (api-first): Import stops when gitsha cannot reproduce a commit's SHA-1. One old tree with mode 100664 or one non-canonical header blocks the M2 demo on a real repository. The mirror also forces git modes, byte paths and raw headers into the permanent format for a feature the article does not have.
  - Fix: Store the original SHA and raw header in Extra; verify trees against 'git ls-tree -r' in tests; warn and continue on mismatch. Cut the mirror and gitsha from the plan.
- **minor** (api-first): WorkspaceService gives each agent a mutable CAS row and makes a new cumulative changeset on every Write. A thousand agents with a thousand writes each leave a million orphan changesets and trees; the design itself asks whether drafts expire.
  - Fix: Cut it. A draft is a changeset id the caller holds; CreateChangeset plus Land covers checkout-less writes.
- **minor** (api-first): M1 includes Mononoke ChangesetEdges (skip tree, skew ancestors, frontier lowering) and Connect code generation. The curl demo needs neither; the hardest algorithm in the project sits in week 1.
  - Fix: M1 stores generation and parents only. Add skip pointers as a derived type when ancestry queries arrive; that also proves backfill.

### Ideas to graft

- From api-first: Row landed/<ref>/<source changeset> = landed changeset, written with the ref move. Gives idempotent Land retries and a LandedAs query, which is the exact lookup the article says agents kept brute-forcing from the log.
- From api-first: MCP surface over the same RPC set. Build it as one method table that registers both POST /v1/<Method> and MCP tools, so there is one handler per operation.
- From api-first: Blob id = SHA-256 of raw content. Checkable with sha256sum and usable as the S3 upload checksum, so the object store can verify uploads without server code. Requires kind-qualified lookups, which mvp-first's kind byte already gives.
- From api-first: Codec byte in front of the stored payload. Week 1 stores raw bytes (no zstd dependency); zstd becomes codec 1 later with no id or key change.
- From api-first: Importer drives git plumbing and keeps a git-SHA to changeset map, so it is resumable and can follow a live git repository. That is the article's first stage: answer metadata queries before anyone migrates. Keep raw git headers in Extra so a mirror stays possible without building it.
- From api-first: Client-supplied author timestamps so a retried CreateChangeset returns the same id.
- From scale-first: Ref as append-only rows (name, seq): a move is insert-if-absent of seq+1 carrying target, source head, actor and time. One primitive gives compare-and-swap and the reflog, and shrinks the store interface to Get, InsertIfAbsent, Scan (no conditional multi-key Batch, no Op.Seq).
- From scale-first: Lookup reports 'file blocks this prefix' so path-level conflict detection catches file/directory collisions.
- From scale-first: Derivation budget: a gap above 1,000 changesets returns Unavailable with a retry hint and derives in the background.
- From scale-first: Derive inline types before the ref move, so a ref never points at a changeset without a tree.
- From scale-first: Serialise landings per server, reduced to its smallest form: one mutex per ref. Folding only if measured.
- From scale-first: Tests: whole stack in one testing/synctest bubble with crash-between-any-two-writes faults, and the metamorphic check that lazy and eager derivation give identical ids. Add when a second tier exists.
- From scale-first: Tiering rule kept as configuration, not mTLS: a lower tier has exactly one upstream and never falls back to the servers.

### Synthesis

Build mvp-first, trimmed further.

Week 1 (about 2.5k lines; only dependency: bbolt). One binary, `vcsd`. Frozen canonical encoding with golden vectors. Changeset = changes against first parent; Author and AuthorTime with timezone from the client, Committer stamped from the bearer token, `Extra` for raw git headers. Blob id = SHA-256 of raw bytes. Stored form = codec byte + payload (raw now, zstd later). All objects in bbolt at first, blob size capped. stdlib `net/http` + JSON: `PUT /o/<id>`, `GET /o/<id>` (immutable), `CreateChangeset` (eager tree, O(changes x depth)), `ReadFile`, `ListDir`, `GetRef`, `UpdateRef` (compare-and-swap, fast-forward only). One method table serves `/v1/<Method>` and MCP tools. Client: `vcs checkout --sparse`, want-only breadth-first fetch, writes through `os.Root`.

Demo: commit and read by curl with no checkout; a second commit writes depth+2 objects; sparse checkout requests only wanted trees; a rerun requests nothing.

Never cut, from day one: token check; `http.MaxBytesReader`; hash verification in both directions; path and mode validation (no `..`, closed mode set); fsync before metadata commit; never overwrite dirty files; tested backup and restore.

Then, in order:
1. Land: path-level rebase, per-ref in-process mutex plus compare-and-swap, refs as append-only `(name, seq)` rows, `landed/<ref>/<source>` for idempotent retries, path-write rules enforced at every ref move.
2. Git import (plumbing, SHA map, resumable). Add `graph` as a derived type after data exists, which proves backfill. Diff, MergeBase, IsAncestor, with git as oracle.
3. Client status, commit, sync, with ignore file and checkout journal.
4. History and blame; derivation budget (503 + Retry-After past 1,000 changesets).
5. diff3 content merge, Merge.
6. File and S3 blob store, zstd, purge with tombstones, cache bound.
7. Cache tier: a stock HTTP cache in front of `GET /o/<id>` first; `vcsd --upstream` only if that is not enough.
8. Postgres store when one node is measured too small (article rate: 30,000 merges/day = 0.35/s).
9. Read-only FUSE.

Not built until measured: realms, per-directory read ACL, tree sharding, land folding, snapshot segments, YugabyteDB, SeaweedFS, Connect, workspaces, git mirror, global log sequence.

Not checked: nothing built or run except Go 1.27.5 stdlib lookups (no `compress/zstd`; `os.Root`, `testing/synctest`, `http.Protocols` present). MCP Go library not surveyed. The lander-failure figure is an estimate.
