# Candidate design: mvp-first

One of three independent designs. Not the chosen design: see `../design.md` and `review.md`.

## 1. Thesis
All six principles are properties of the data model and protocol, not of a fleet, so one static Go server on bbolt plus local disk honours them now. Scale later is a backend swap behind two small interfaces (KV, blobs) plus extra processes speaking the same object endpoints; ids, wire format and client stay.

## 2. Data model
```go
type ID [33]byte // [0] = Kind; [1:] = SHA-256(Kind || canonical bytes)
type Kind byte   // high nibble: hash algorithm; low nibble: type
const KChangeset, KTree, KBlob, KHist Kind = 0x11, 0x12, 0x13, 0x14

type Changeset struct {
	Parents []ID         // ordered; [0] = first parent
	Author  string       // set by server from token
	Time    int64        // Unix seconds
	Message string
	Changes []FileChange // full diff against Parents[0]; sorted by Path
	Extra   map[string]string // encoded sorted; e.g. git-sha
}
type FileChange struct {
	Path string  // UTF-8, '/'-separated
	Mode Mode    // Deleted, Regular, Executable, Symlink
	Blob BlobRef // zero when Deleted
}
type BlobRef struct { ID ID; Size uint64 } // uncompressed size
type Tree struct{ Entries []TreeEntry }    // sorted by Name
type TreeEntry struct { Name string; Mode Mode; Ref BlobRef } // Dir: Ref.ID is a tree
type Ref struct { Name string; Target ID; Seq uint64 }
```
- Hash: stdlib `crypto/sha256` (survey: 1.2-1.6 GB/s). Kind byte = algorithm tag, domain separation, storage router.
- Canonical encoding: hand-written, ~200 lines on `binary.AppendUvarint`: version byte, fields in struct order, minimal varints, length-prefixed strings and lists. Parser rejects input that does not re-encode identically. Reason: protobuf's deterministic marshalling promises no stability; ids are permanent.
- Blob = raw file content, whole; no chunks or deltas.
- Stored = served = cached form: one zstd frame of the canonical bytes (`klauspost/compress`). No tier recompresses.
- Trees are derived: their format can change without changing changeset ids.
- No copy field: the article adds copy detection later as a derived index.
- Path rule (Bonsai): no changed path prefixes another, except a deleted file replaced by a directory.

## 3. Storage
Metadata: `go.etcd.io/bbolt`, one file, behind:
```go
type KV interface {
	Get(ctx context.Context, key []byte) ([]byte, error)
	Scan(ctx context.Context, start, end []byte, yield func(k, v []byte) bool) error
	Batch(ctx context.Context, ops []Op) error // atomic; ErrConflict if an Op.If fails
}
type Op struct { Key, Value []byte; If Cond; Old []byte; Seq bool }
// Cond: Any, Absent, Equals (Old). Seq: backend appends a monotonic uint64 to Key.
```
Keyspace (first segment = bucket):
- `o/<id>`: changesets, trees, history nodes, blobs up to 16 KiB compressed (tiny source files as separate files waste inodes and S3 round trips).
- `log/<seq:be64>` → changeset id.
- `ref/<name>` → target, seq; `reflog/<name>/<seq:be64>` → old, new, actor, time.
- `d/<type>/<id>` → derived value; `cur/<type>` → backfill cursor.

Larger blobs: `BlobStore{Put, Get, Stat}`; local backend on `os.Root` (`ab/cd/<hex>`, temp, fsync, rename); S3 (`aws-sdk-go-v2`) in milestone 8.

Write-ahead log: changeset record in `o/` plus `log/<seq>` (`Bucket.NextSequence`). Parents must exist first, so log order is topological. Source of truth = changesets, blobs, refs, reflog; `d/`, trees and history nodes are rebuildable by replay.

Transactional:
- Changeset creation: one `Batch` = changeset (`Absent`), log entry, graph row, root-tree mapping. Duplicate id: success, nothing written.
- Ref move: one `Batch` = ref (`Equals`) + reflog entry.

Not transactional: blob uploads, derived objects, lazy mappings; all idempotent puts of immutable data. Write order (blob, objects, changeset, ref) leaves no dangling pointer, only orphans.

Lock-free, honestly: bbolt has one physical writer, but changeset creation has no contended precondition. Upgrade: `pgx` on `kv(key bytea primary key, value bytea)` plus a sequence, shared by N stateless `vcsd`; then YugabyteDB, or Spanner (commit timestamps as `Seq`).

## 4. Protocol and API
Transport: stdlib `net/http`, HTTP/2 over TLS, JSON at `POST /v1/<Method>`, hex ids. No protobuf: agents use curl; file content never travels in JSON. Upgrade: Connect on the same mux.

Objects (all a cache tier needs):
- `GET /o/<id>`: stored frame, `Cache-Control: immutable`.
- `POST /o/batch`: ids in; stream of `id, length, frame` records out.
- `PUT /o/<id>`: blob upload; hash verified.

Writes:
- `MissingObjects(ids)`: blobs to upload.
- `CreateChangeset(parents, message, changes)` → id.
- `UpdateRef(name, old, new)`: compare-and-swap.
- `Rebase(head, onto)` → new head or conflicts.
- `Merge(ours, theirs, message)` → id or conflicts.
- `Land(ref, head)` → landed head or conflicts.

Reads:
- `GetChangeset`, `GetRef`, `ListRefs`.
- `ResolveRoot(cs)` → root tree id.
- `IsAncestor(a, b)`, `MergeBase(a, b)`.
- `Diff(a, b, paths, text)`: changed paths, optional hunks.
- `Log(cs, path, limit, cursor)`: changesets touching a path.
- `Blame(cs, path)`: line ranges → changeset.
- `ListDir(cs, path)`, `ReadFile(cs, path)`: no checkout.

Fetch negotiation, want-only: `ResolveRoot`, then breadth-first. Per tree level: wanted tree ids inside the sparse prefixes, minus the local store → one `/o/batch`. Then blobs likewise, 256 per batch, 8 in parallel. Server only looks up keys. Records stand alone, so a broken transfer resumes by re-asking.

Auth: bearer token. Token file maps SHA-256(token) → user, read/write, writable path prefixes, movable refs. Path rules are checked against `Changes` at `Land`: O(change).

## 5. Derived data
```go
type Deriver interface {
	Name() string   // "tree.v1"; a new format is a new name
	Deps() []string
	// Value for cs from the values for cs.Parents, in order. Deterministic.
	Derive(ctx context.Context, env Env, id ID, cs *Changeset, parents [][]byte) ([]byte, error)
}
func (m *Manager) Get(ctx context.Context, name string, cs ID) ([]byte, error)
func (m *Manager) Backfill(ctx context.Context, name string, fromSeq uint64) error
```
`Env` = object `Get`/`Put` plus `Dep(name, cs)`. `Manager.Get` reads `d/<name>/<cs>`. On a miss it walks parents (explicit stack) to the derived frontier, derives forward, writes each mapping with `Absent`. `x/sync/singleflight` dedupes in-process; determinism makes concurrent derivation across servers harmless.

Types shipped:
- `graph.v1`, eager: `{Gen, Depth, Parents, Skip}`. `Skip` = Mononoke's skew-binary jump pointer on the first-parent chain.
- `tree.v1`, eager: root tree id. Applies `Changes` to the first parent's tree, rewriting only touched directories.
- `history.v1`, lazy: root of a parallel tree of `HistNode{Changeset, Prev, Entries}`, one per path. `Log` follows `Prev`.
- `blame.v1`, lazy: keyed by history node, not changeset. Previous node's blame plus a `znkr.io/diff` Myers diff. Binary or over 10 MiB: rejected.

Eager = computed inside `CreateChangeset`, mapping in the commit `Batch`; deriving the tree also validates `Changes`. Lazy = first read pays. Per-type switch: `--eager=`.

Backfill: `vcsd derive --type T` replays `log/` from `cur/T`, sequentially.

## 6. Server operations
- Commit creation: check parents; apply `Changes` to the parent tree (rejects no-op changes, absent deletes, file/directory collisions); `Stat` each blob; one `Batch`. O(changed paths × depth).
- Ref compare-and-swap: one row; fast-forward only unless the token may force.
- Conflict detection: changeset c, old parent p, new parent p′. For each changed path P compare the entries at P in tree(p) and tree(p′). Equal = untouched. O(paths × depth), independent of how far main moved; Mononoke needs the changed paths of everything landed between.
- Rebase: walk head's first-parent chain to an ancestor of `onto`; refuse merges and stacks over 1,000. Per changeset: all entries equal → same `Changes`, new parent. An entry differs → three-way merge (base tree(p)[P], ours tree(p′)[P], theirs c[P]) with own diff3 over `znkr.io/diff` (milestone 6; earlier, a conflict). Clean → new blob. Else return `{path, base, ours, theirs}`; no server-side conflict state.
- Merge: paths from `Diff(MergeBase, theirs)`, same per-path function; two parents, `Changes` against `ours`.
- Land: read ref, `Rebase`, compare-and-swap; up to 100 tries.
- Ancestry: `IsAncestor` jumps `Skip` pointers to `Depth(a)`, O(log n) on the mainline; otherwise a frontier walk bounded by `Gen`. `MergeBase`: two frontiers in a heap by `Gen`, O(distance).
- Garbage collection: none, on purpose. With refs discouraged, every changeset stays addressable by id, so reachability is undefined. No packfiles, no maintenance. `purge <blob>` tombstones leaked secrets.

## 7. Client
Commands (stdlib `flag`):
- Workspace: `init <url> --sparse a,b`, `checkout <cs|ref>`, `sparse add|rm`, `status`, `commit -m`, `amend`, `sync` (commit, server `Rebase`, checkout result), `land`.
- No workspace: `log`, `blame`, `diff`, `show`, `cat`, `ref`.

Daemon and cache tiers: none built. Every invocation uses one shared store directory (`~/.cache/vcs/o/ab/<hex>`, temp + rename), so jobs on a node share objects without a daemon. One type, `Tier{local, upstream}`, reads through and verifies hashes. Bound: evict oldest by access time above `--cache-max`. Upgrade: `vcs daemon` and `vcsd --upstream` wrap `Tier` around the same three endpoints.

Sparse checkout: `.vcs/state.json` holds server, base changeset, root tree, prefixes. Checkout walks old and new roots inside the prefixes, skips equal ids, writes only differences, never overwrites dirty files. The client never merges: `sync` routes local edits through the server.

Change detection: `filepath.WalkDir` over the prefixes against `.vcs/index` (path → size, mtime, mode, blob id). Rehash on mismatch, or when mtime is not older than the index.

Virtual checkout: milestone 9, read-only, Linux, `go-fuse/v2` over `Tier`. Covers CI, most checkouts.

## 8. Package layout
Placeholder names: `vcsd` server, `vcs` client.
```
cmd/vcsd  cmd/vcs
api/               wire structs, Go client (public)
internal/obj       ids, structs, encoding, path rules
internal/kv        kvbolt, kvmem
internal/blob      blobfs, blobs3
internal/objstore  routing, Tier, /o handlers
internal/derive    Manager
internal/graph     graph.v1, ancestry
internal/tree      tree.v1, apply, diff
internal/history   history.v1, blame.v1
internal/merge     diff3, rebase, merge, land
internal/server    handlers, auth, fsck
internal/wc        index, scan, checkout
internal/gitimport
internal/sim       fault-injecting KV, reference model
```

## 9. Milestones
About 10,000 non-test lines.
1. Objects and stores (1,200). Demo: put/get by id; test vectors frozen.
2. Write path (1,500): `CreateChangeset`, graph, trees, object endpoints. Demo: commit and read files with curl.
3. Client (1,800). Demo: sparse checkout on a second machine; `commit`.
4. Refs, path-level rebase, land (900). Demo: 50 concurrent clients land on `main`.
5. Queries (1,500): diff, ancestry, history, backfill, `fsck`. Demo: diff against merge base with no repository.
6. Content merge, `Merge`, blame (1,200).
7. Git import from `git fast-export` (600). Demo: a real repository.
8. Auth, path rules, S3, cache bound (800).
9. Stretch: read-only FUSE mount (500).

## 10. Testing strategy
- Fuzz (`go test -fuzz`): encoding round trip, path rules, diff3.
- Oracle per derived type: incremental result equals a from-scratch rebuild.
- Model: random create, rebase, merge, land against an in-memory reference.
- Against real git: import generated repositories, compare with `git ls-tree -r`, `merge-base`, `log --first-parent -- path`, `merge-file`.
- Concurrency: parallel `Land` under `-race` with injected `Batch` failures; invariant: linear reflog, no lost change. `testing/synctest` for retries, timeouts.
- Crash: kill -9 during writes, restart, `fsck` (log, parents, blobs, rederivation agree).

## 11. Top five risks and open questions
1. Encoding and hash are permanent; a mistake rewrites every id. Freeze vectors in milestone 1.
2. One node: no availability, one writer. Where bbolt degrades is unmeasured.
3. Cold lazy derivation is O(history); `MergeBase` and off-mainline `IsAncestor` are O(distance). Needs budgets, then Mononoke's skip tree as `graph.v2`.
4. Reads by id bypass paths: no per-directory read permission. Open: how to add it to a content-addressed protocol.
5. First-parent `Changes` hide a merge's second-parent history. Open: does the importer keep merges or linearize? Own diff3 quality against git is untested.

## 12. Deliberately left out
Daemon, cache processes. Writable virtual filesystem. Postgres, Spanner backends. Multi-repository servers. Chunking, deltas. Copy tracking. Deleted-path history. Fastlog batching. Skip-tree graph. Parallel backfill. First-class conflicts. Operation log, undo. Hooks. Merge queue. Code review, search. Read permissions. Submodules. Git wire protocol. Windows, macOS. Signatures. Garbage collection. Protobuf, gRPC, HTTP/3.

Not checked: nothing built; only the Go definitions above were compiled, with stub bodies (Go 1.27.5). `znkr.io/diff` and `go-fuse` APIs come from the survey.
