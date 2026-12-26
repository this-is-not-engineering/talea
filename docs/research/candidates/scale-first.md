# Candidate design: scale-first

One of three independent designs. Not the chosen design: see `../design.md` and `review.md`.

## 1. Thesis

Make every write either an idempotent insert of an immutable, content-addressed row or a single-row compare-and-swap, so the server fleet needs no locks, no leader and no multi-row transactions, and any tier may cache any object forever. Everything else (trees, commit graph, history, blame) is deterministic derived data recomputable from the changeset log, so races and crashes cost duplicate work, never correctness.

## 2. Data model

```go
type ID [33]byte // [0] algorithm (1 = SHA-256), [1:] digest

type Changeset struct {
	Parents                []ID // [0] is the first parent
	Author, Committer      string
	AuthorTime, CommitTime int64 // Unix ms
	Message                string
	Extra                  []KV
	Changes                []FileChange // sorted by Path; diff against Parents[0], merges too
}

type FileChange struct {
	Path     string
	Kind     FileKind // Deleted, Regular, Executable, Symlink
	Blob     BlobRef  // zero when Deleted
	CopyFrom *CopySrc // {Parent uint8; Path string}
}

type BlobRef struct {
	ID   ID
	Size uint64 // uncompressed
}

type TreeNode struct {
	Shard   bool        // Entries are trie children
	Entries []TreeEntry // sorted by Name
}

type TreeEntry struct {
	Name        string
	Kind        EntryKind // File, Exec, Symlink, Dir
	ID          ID
	Size, Files uint64 // recursive totals
}

type RefEntry struct { // one row per move
	Repo, Name, Actor string
	Seq               uint64
	Target            ID
	Time              int64
}
```

- Id = `algo || SHA-256(domain || canonical bytes)`, stdlib `crypto/sha256`; the algorithm byte allows migration. Domain `"scion:changeset\n"`, `"scion:tree\n"` or `"scion:blob\n"` gives an id one kind. Blob ids hash uncompressed content.
- Canonical encoding: hand-written binary codec (protobuf promises no canonical bytes): version byte, fixed field order, uvarint lengths, sorted lists. Decoding rejects non-canonical input.
- Paths follow Bonsai's prefix rule.
- Large directories: above 512 entries a directory becomes a byte-trie of shard nodes; subtries of at most 512 entries collapse to one node. Shape depends on content only, so ids are history-independent and an edit rewrites O(log n) small nodes.

## 3. Storage

Metadata: **YugabyteDB** (core Apache-2.0, hash-sharded, PostgreSQL wire) through `pgx/v5`; PostgreSQL 19 for development. Rejected: CockroachDB (licence), FoundationDB and TiKV (cgo or untagged Go clients).

Tables, hash-partitioned (content-addressed keys leave no hot shard):

- `changesets((repo, id) HASH)`: body. The write-ahead log, insert-only.
- `objects((repo, id) HASH, realm)`: kind, size, body. Tree nodes and blobs up to 16 KiB compressed, inline; larger blobs have NULL body.
- `derived((repo, cs) HASH, type, ver)`: value.
- `refs((repo, name) HASH, seq DESC)`: target, actor, time. Append-only.
- `leases(key)`: advisory.
- `realms(repo, prefix)`, `grants(realm, principal)`.

Blob store: S3 API through `aws-sdk-go-v2/service/s3`; stand-in **SeaweedFS** (Apache-2.0). Key `b/<repo>/<hex id>`, whole file, zstd (`klauspost/compress`).

The log is the `changesets` table. It has no global sequence, which would be state every writer must agree on. Its order is the DAG: a row is inserted only after its parents and blobs exist; `graph` generations give a replay order. Everything except `changesets`, `refs` and blob bytes can be rebuilt.

Transactional: single statements only. `INSERT ... ON CONFLICT DO NOTHING` for changesets, objects, derived rows; insert-if-absent of `(name, seq+1)` for a ref move. Not transactional: blobs versus changeset (blobs first), changeset versus derived rows (readers derive on a miss), several refs at once. `meta.Store` is therefore Get, InsertIfAbsent, Scan.

## 4. Protocol and API

Transport: `connectrpc.com/connect/v2` on stdlib HTTP/2; Unix socket from `scn` to the daemon. Objects travel as frames (id, kind, length, zstd payload), also the storage format of daemon and cache, so tiers copy bytes unchanged.

Object plane, identical on `scion-daemon`, `scion-cache`, `scion-server`:
- `GetObjects(realm, ids)`: stream of frames.
- `GetSnapshot(repo)`: changeset and segment URLs.

Read plane, server:
- `ResolveRef(name)`: seq and changeset; the only mutable read.
- `GetChangesets(ids)`.
- `GetRoot(cs)`: tree id; derives if needed.
- `Lookup(cs, path)`: one tree entry.
- `Diff(a, b, prefix)`: stream of changed entries.
- `IsAncestor(a, b)`.
- `MergeBase(a, b)`.
- `Log(cs, path, cursor)`.
- `Blame(cs, path)`.

Write plane, server:
- `PutBlobs(stream)`: blobs over 16 KiB; the server computes ids.
- `CreateChangeset(parents, meta, changes)`: small blobs inline.
- `Rebase(stack, onto)`: new ids or conflicts.
- `Merge(p1, p2, resolutions)`: id or conflicts.
- `MoveRef(name, expectSeq, target)`.
- `Land(ref, head)`: rebase plus MoveRef retry loop.

Fetch negotiation: wants only. `ResolveRef`, `GetRoot`, then breadth-first: per tree level, drop ids already local and paths outside the sparse profile, request the rest in batches of 4,096 on 8 streams; repeat for blobs. Each frame is durable on arrival, so a broken fetch resumes by rerunning.

Auth: mTLS between tiers; certificates name the tier, so servers serve objects only to caches, caches only to daemons. Principals carry OIDC JWTs. Directory permissions: a protected prefix is a realm; objects are stored and cached as `(realm, id)` and served only when the token lists that realm. Knowing a hash is not a capability.

## 5. Derived data

```go
type Derivable interface {
	Name() string
	Version() uint16
	Deps() []string
	// Deterministic; persists its objects before returning.
	Derive(ctx context.Context, env Env, id ID, cs *Changeset, parents [][]byte) ([]byte, error)
}

type Manager interface {
	Get(ctx context.Context, typ string, cs ID) ([]byte, error)
}
```

On a miss the Manager walks back through `graph` rows, batch-probing `derived`, to the derived frontier; then derives forward, objects first, mapping row last. Duplicate derivation across servers is harmless because output is deterministic; `singleflight` and a lease row only trim waste. A gap above 1,000 changesets returns `Unavailable` with a poll token and queues a job.

Types:
- `graph`, inline in `CreateChangeset`: generation, first-parent depth, skew-binary skip pointers; O(log n) ancestry and merge base.
- `tree`, inline before a ref may point at a changeset, lazy for drafts.
- `hist`, async on main: per file or directory, the last 32 changesets touching it and a pointer 32 versions back. First parents only.
- `blame`, lazy: line ranges per file version, from the first parent's blame plus `znkr.io/diff`. Depends on `hist`.

Mode per `(repo, type)`: `inline`, `async` (stateless workers poll `refs`, call `Get`), `lazy`. Backfill: `scion-derive` walks the first-parent chain in 1,000-changeset slices through an optional `DeriveRun` method, sequential per type. A new version is a new `ver`; reads flip when it catches up.

## 6. Server operations

- Create: check path ACLs, blobs, parents (nothing is ever deleted, so no check-then-use race); insert changeset, then `graph`. O(changes).
- Ref CAS: confirm row `expectSeq` exists, insert `expectSeq+1`; a key conflict loses the race. Sequences are dense, so one single-row insert is a true CAS. Inline types are derived first, so refs never point at underived trees.
- Conflict detection: for each path the stack touches, compare `Lookup(base, path)` with `Lookup(onto, path)`; `Lookup` also reports a file blocking a prefix. O(paths x depth) whatever landed between; Mononoke's changed-path scan of `base..onto` is O(distance).
- Rebase: no conflict: re-parent with the same `Changes`. Files changed on both sides get a three-way merge (`diferenco`, copied in), text up to 1 MiB; failures return conflicts.
- Merge: `MergeBase`, diff base to p2 pruned on equal ids, applied onto p1; same conflict rules.
- Land: rebase, derive tree, CAS; on a lost race, recheck against the new head only. Each server folds its waiting landings into one CAS: contention grows with servers, not requests.
- Garbage collection: none. Nothing is deleted or repacked; orphans stay.

## 7. Client

CLI `scn`: `clone [--sparse dir] [--virtual]`, `sparse`, `goto`, `status`, `diff`, `commit`, `rebase`, `land`, `log`, `blame`, `cat`. No local branches: `.scn/state` (bbolt) records base changeset and draft heads.

Tiers:
- `scion-daemon`, one per node: bounded store of 256 MiB append-only segments plus in-memory index; eviction drops the oldest segment after re-appending recently read objects. Boots from the snapshot: prebuilt segments holding the public tree of a recent main head and the hottest blobs. Verifies hashes on ingest.
- `scion-cache`, regional, stateless: memory (`otter/v2`) over NVMe segments; `singleflight` and a fixed upstream concurrency cap on misses. Warms from the snapshot, so restarts cannot stampede servers. Daemons fail over to another region's cache, never to servers.
- `scion-server`: authoritative; sheds load per caller.

Sparse checkout: a list of directory prefixes; `scn` never requests other trees. Virtual checkout: `go-fuse/v2` in the daemon, Linux only: inodes hold an id, `stat` answers from `TreeEntry.Size`, reads fault blobs in, writes go to a per-checkout overlay.

Change detection: sparse checkouts stat-scan (`filepath.WalkDir`) against an index of size, mtime and id; virtual checkouts list the overlay, O(changes).

## 8. Package layout

```
cmd/{scn,scion-daemon,scion-cache,scion-server,scion-derive,scion-ingest}
proto/scion/v1/
internal/core/      ids, codec, types, path rules
internal/meta/      Store; memdb, pg
internal/blob/      Store; fs, s3
internal/objstore/  frames, segments, eviction
internal/tier/      object plane, shared by all tiers
internal/graph/     ancestry, merge base
internal/tree/      apply, lookup, diff, sharding
internal/derive/    Manager, leases, backfill; hist/, blame/
internal/ops/       create, rebase, merge, land, merge3
internal/authz/     tokens, realms, rate limits
internal/server/    Connect handlers
internal/wc/        index, scan, materialize, sparse
internal/vfs/       FUSE
internal/gitimport/
internal/sim/       fault-injecting fakes
```

## 9. Milestones

1. Core service (6k lines): codec, memdb and PostgreSQL, fs blobs, create, `graph`, `tree`, refs. Demo: write and read a file through the API, no checkout.
2. Git ingest and metadata queries (5k), the article's first stage. Demo: 1,000 random diff, merge-base and ancestry answers match git.
3. `scn` sparse checkout, commit, land (6k). Demo: 100 concurrent landers, no lost update.
4. Three tiers and snapshot (5k). Demo: 99% hit rate per tier over 1,000 checkouts; kill a cache region, server load stays flat.
5. YugabyteDB and SeaweedFS backends, N servers (4k). Demo: kill servers under load; target 100 landings/s on one ref.
6. `hist`, `blame`, async workers, backfill (5k). Demo: blame matches `git blame --first-parent`.
7. FUSE checkout (4k). Demo: build one directory of a million-file repository.
8. Realms and rate limits (3k).

About 38k lines plus tests.

## 10. Testing strategy

- Codec: `go test -fuzz` round trips, golden id vectors.
- Model check: random changeset DAGs against a naive model that materializes every tree, and imported repositories against git; compare lookup, diff, merge base, log, blame.
- Deterministic simulation: client, daemon, cache, servers, memdb and fake blobs in one `testing/synctest` bubble on Connect's in-process transport. Faults: delay, error, crash between any two writes, lost CAS reply. Invariants: ref history linearizable (`porcupine`); refs point only at derived trees; no acknowledged changeset lacks a blob; derived values equal recomputation from the log.
- Metamorphic: the same operations under different interleavings and inline or lazy modes give identical ids.

## 11. Top five risks and open questions

1. One ref row serializes all landings. Per-server folding helps; the ceiling on YugabyteDB is unmeasured.
2. Realms are my invention for directory permissions behind shared caches; the article gives no mechanism. Moving a boundary re-tags a subtree's objects across history.
3. YugabyteDB as Spanner: point-read tail latency and hundreds of GB of inline objects are untested; the three-method store interface keeps the exit cheap.
4. Tree sharding and the frame format are baked into ids and disks; a mistake costs a full rederivation.
5. First blame on a cold, deep history waits on a sequential backfill. Snapshot contents and refresh period are guesses.

## 12. Deliberately left out

Offline work; delta compression and packs; garbage collection; git wire compatibility; code review, CI, code search, merge queue, hooks; conflict objects; content-defined chunking; macOS and Windows virtual filesystems; atomic multi-ref moves; copy-detection and path-search indexes; rename following; the project name.

Not checked: nothing was built or benchmarked; YugabyteDB and SeaweedFS are unproven at this scale (only licences read today).
