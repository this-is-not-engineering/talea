# Candidate design: api-first

One of three independent designs. Not the chosen design: see `../design.md` and `review.md`.

## 1. Thesis

Build the service before the client: every operation an agent needs (read, commit, rebase, merge, land, diff, blame, history) is one RPC over immutable content-addressed data, and a checkout is only a cache of that API. Storage is whatever keeps those RPCs at O(change): changes-only changesets, trees and indexes derived per changeset, one compare-and-swap row per ref.

## 2. Data model

```go
type ID [33]byte // [0]=algorithm (1=SHA-256), [1:]=digest

type Changeset struct {
	Parents                []ID
	Author, Committer      []byte
	AuthorTime, CommitTime Time
	Message                []byte
	Changes                []FileChange // relative to Parents[0]; sorted by Path
	Extra                  []KV         // raw git headers
}
type FileChange struct {
	Path     []byte  // '/'-separated bytes
	Delete   bool
	Blob     BlobRef
	Mode     uint32  // git mode: 0100644, 0100755, 0120000, 0160000
	CopyFrom []byte  // optional
}
type BlobRef struct{ ID ID; Size uint64 }
type Tree struct{ Entries []TreeEntry }
type TreeEntry struct{ Name []byte; Mode uint32; ID ID; Size uint64 } // 040000 = subtree
type Ref struct{ Name string; Target ID; Version uint64 }
type Workspace struct{ Owner, Name string; Base, Head ID; View []string; Version uint64 }
```

- Blob id = stdlib `crypto/sha256` of raw content (`sha256sum` verifies it). Tree and changeset id = SHA-256(kind byte ‖ canonical bytes).
- Canonical encoding: hand-written (about 200 lines): version byte, fixed field order, uvarint lengths, sorted lists; the decoder rejects non-canonical input. Protobuf is wire only, so no hash depends on a library's serializer.
- No tree pointer in the changeset: the tree format can change without rehashing history.
- A merge lists every path that differs from `Parents[0]` (article footnote 1, not Bonsai's rule).
- Workspace = server-side draft: `Head` is a changeset on `Base` holding the cumulative edits; each write replaces it.

## 3. Storage

Metadata: one ordered key-value interface: `Get`, `Scan`, `Commit(conditions, puts)`, atomic, with conditions "key absent" or "key equals value". Backends: `go.etcd.io/bbolt` first, then PostgreSQL through `pgx/v5` on `kv(key bytea primary key, value bytea)`.

Keys:
- `g/<repo>/<cs>`: generation, parents, skip pointers. Insert once; parent rows must exist.
- `d/<repo>/<type>.<version>/<cs>`: derived value. Insert once.
- `r/<repo>/<ref>`: target, version. Compare-and-swap.
- `rh/<repo>/<ref>/<version>`: ref history. `x/<repo>/<ref>/<source cs>`: landed changeset. Written with the ref.
- `w/<repo>/<owner>/<name>`: workspace. Compare-and-swap.
- `m/<repo>/git/<sha1>`: changeset. `a/<repo>/<path prefix>`: ACL rules.

Objects (blobs, trees, changesets, derived nodes): own interface, `Put`, `Get`, `Stat` by `(kind, id)`. Local backend: `os.Root`, temp file then rename, `objects/<kind>/<aa>/<hex>`; later `aws-sdk-go-v2/service/s3`. Stored bytes = codec byte ‖ zstd frame (`klauspost/compress`); wire and caches use the same bytes.

Write-ahead log: changeset objects plus `g/` rows. A changeset exists when its `g/` row exists. Write order: blobs, changeset object, tree objects, then `g/` and tree `d/` rows in one `Commit`. No global sequence number: it would be the hot row the article avoids. Ordered logs exist per ref (`rh/`); eager derivation and the git mirror tail them.

Transactional: changeset insert, ref move with its `rh/` and `x/` rows, workspace update. Not transactional: object writes (idempotent; a crash leaves harmless unreferenced objects).

## 4. Protocol and API

Transport: `connectrpc.com/connect/v2` on stdlib `net/http` HTTP/2; every RPC also accepts a JSON POST, so `curl` is a client. Immutable objects are also `GET /o/<repo>/<kind>/<id>` for plain HTTP caches.

Auth: OIDC bearer JWT (CI and agent workload identity). Directory ACL: longest matching prefix wins; permissions `read`, `write`, `land`, `admin`; stored in metadata, not the tree, so an edit needs no commit and rederives nothing.

ObjectService, identical on server, cache and daemon:
- `GetObjects(stream wants) → stream objects`: stored bytes, batched.
- `HasObjects(ids) → missing`. `PutBlobs(stream)`: server verifies each hash.

RepoService:
- `Resolve(rev)`: ref, id prefix, git SHA-1 or `ref~n` → changeset id, root tree id.
- `GetChangeset`, `Log(range)`.
- `CreateChangeset(parent, changes, message)`: commit with no checkout.
- `Rebase(stack, onto)`, `Merge(ours, theirs, resolutions)`, `Revert(cs)`.
- `Land(ref, head)`: rebase, move the ref.
- `GetRef`, `ListRefs`, `UpdateRef(expect_version)`.
- `LandedAs(cs, ref)`: where a change landed, no log scan.

WorkspaceService: `Create(base, view)`, `Get`, `Write(changes, expect_version)`, `Sync(onto)`, `Land(ref)`, `Delete`.

QueryService: `ReadFile(rev, path, range)`, `ListDir`, `Diff(a, b, paths, format)`, `MergeBase`, `IsAncestor`, `History(rev, path)`, `Blame(rev, path, lines)`.

AdminService: `SetACL`, `Derive(type, range)`, `Redact(blob)`.

Fetch negotiation: want-only. The client resolves the root tree id, requests trees missing from its store (one `GetObjects` batch per depth), skips subtrees outside its view, then requests missing blobs. Unchanged subtrees are already local, so an update costs O(change). No "have" set, no server session, resumable per object.

Read ACL on fetch: unrestricted-read tokens fetch by id. Other tokens send `(root tree, path, id)`; the tier walks cached trees and checks the path.

## 5. Derived data

```go
type Deriver interface {
	Name() string
	Version() int
	Deps() []string
	Derive(ctx context.Context, env Env, cs *Changeset, parents []Value) (Value, error)
}
type Value []byte // object id or small inline value
```

`Env`: object store plus dependency values. `Manager.Get(type, cs)` reads `d/`; on a miss it walks back to derived ancestors, derives in topological order, inserts. `x/sync/singleflight` deduplicates in process; duplicates across servers are harmless because derivation is deterministic.

Modes, per type: sync (inside the write path), eager (workers tail `rh/`), lazy (first read).

- `graph`, sync: Mononoke `ChangesetEdges` (generation, skip-tree parent, skew ancestors); ancestry and merge-base by frontier lowering.
- `tree`, sync: content tree; cost O(changes × depth).
- `ptree`, eager on `main`, else lazy: unode-like; each node holds a `linknode` and parent nodes. Path history follows parent nodes, one read per entry.
- `blame`, lazy: keyed by `ptree` file node; parent node's blame plus `znkr.io/diff`; Blame V2 ranges; rejects binary and huge files.
- `gitsha`, eager when the mirror is on: git tree and commit SHA-1.

Backfill: `Derive` runs one topological pass with a parent cache and batched writes. New version = new key prefix.

## 6. Server operations

- Commit: validate paths, check `write` per changed path, check blobs exist, derive the tree from the parent's, insert. With client-supplied timestamps a retry yields the same id.
- Ref move: `Commit` conditioned on the old `r/` value.
- Rebase (linear stacks): base = merge-base. For each path the stack changes, walk `tree(base)` and `tree(onto)` down that path; equal ids mean no conflict. Cost: O(stack paths × depth), independent of how many commits landed. No conflict: copy `Changes` unchanged onto the new parent. Both sides changed one text file under 1 MiB: diff3 (from `hugescm/modules/diferenco`). Otherwise return `Conflict{path, base, ours, theirs}`.
- Land: loop: read ref, rebase onto its target, run checks (`land` ACL, pluggable `LandCheck`), compare-and-swap; on a lost race retry against the new target, at most 100 times. No queue, no lock.
- Merge: three-way over a tree diff that prunes equal subtree ids; parents `[ours, theirs]`, `Changes` against ours.
- Conflicts are returned, never stored (trees stay plain); the caller resends with `resolutions`.
- Garbage collection: none; unreferenced drafts stay. `Redact` tombstones a leaked secret.
- Git import: `rk import git` drives git plumbing. `git log --topo-order --reverse --root --raw -z --no-abbrev --no-renames --diff-merges=first-parent` gives each commit's changes against its first parent (checked on git 2.43); `git cat-file --batch` gives blobs and raw commits (headers go to `Extra`). Each commit must reproduce its original SHA-1 through `gitsha`, or the import stops. `m/` rows make it resumable and incremental, so the service can follow a live git repository before anyone migrates.
- Git mirror: yes, read-only. `rk-gitmirror` tails `rh/main`, derives `gitsha`, writes loose objects (stdlib `compress/zlib`, `crypto/sha1`) into a bare repository and moves its ref; any stock git server serves it. Imported history keeps its SHA-1s. Reason: CI, IDEs and deploy tools speak git.

## 7. Client

CLI `rk` (stdlib `flag`): `clone`, `view add|rm`, `status`, `diff`, `snap`, `sync`, `land`, `log`, `blame`, `cat`, `ls`, `ws`, `import git`, `admin`, `mcp` (the same RPCs as MCP tools).

- `snap` uploads changed files into the workspace; other commands run it first.
- Daemon `rkd` (Unix socket): node-wide object store, files named by hash in stored format, size-bounded eviction. Its only upstream is a regional `rk-cache` (`otter/v2` plus disk), whose only upstream is the server. Without a daemon, `rk` links the store in process.
- Sparse checkout: the view is a list of directory prefixes, written to real disk.
- Change detection: `filepath.WalkDir` stat scan against a bbolt index of size, mtime, mode; rehash on mismatch.
- Virtual checkout: Linux only, `hanwen/go-fuse/v2` inside `rkd`. Inodes load lazily from trees; entries carry sizes, so `stat` needs no blob; edits go to an overlay directory. No server change.

## 8. Package layout

```
rootstock/            # working name: a scion is grafted onto rootstock
  cmd/{rk,rkd,rk-server,rk-cache,rk-gitmirror}
  proto/rootstock/v1/
  types/
  meta/{bolt,pg}
  objects/{fs,s3}
  graph/
  derive/{tree,ptree,blame,gitsha}
  ops/                # commit, rebase, merge, land
  merge3/
  acl/  auth/
  server/
  fetch/
  workcopy/
  vfs/
  gitio/
  internal/sim/
```

## 9. Milestones

1. Core, 5k lines: types, stores, `graph`, `tree`, `CreateChangeset`, `ReadFile`, refs. Demo: commit and read with `curl`, no checkout.
2. Git import and queries, 4k: `gitio`, `gitsha`, `Diff`, `MergeBase`, `Log`. Demo: import a real repository; answers match git; rerun follows new commits.
3. Landing, 5k: rebase, merge, land, workspaces, ACL. Demo: 1,000 concurrent agents land on `main`.
4. Derived framework, 4k: `ptree`, `blame`, backfill. Demo: `Blame` matches `git blame`.
5. Client, 6k: `rk`, `rkd`, `rk-cache`, sparse checkout. Demo: sparse clone in seconds; kill the cache mid-fetch, resume.
6. Scale-out and mirror, 4k: `meta/pg`, `objects/s3`, `rk-gitmirror`. Demo: three servers; stock `git clone` of the mirror, source SHA-1s.
7. Virtual checkout, 4k: `vfs`. Demo: mount the whole repository; only opened files download.

## 10. Testing strategy

- Encoding: fuzz round trips; golden id vectors, so hashes never drift.
- Git as oracle: script random repositories with git (merges, mode changes, non-UTF-8 paths), import, and compare `ListDir`, `Diff`, `MergeBase`, `Blame` and mirror SHA-1s with git's answers.
- Model: `go test -fuzz` decodes bytes into commit, rebase, merge and land sequences; a naive full-map model must agree with the server.
- Landing: N goroutines land; `rh/` must be one linear chain and each change lands exactly once.
- Faults: `internal/sim` stores fail, delay, crash between object write and insert. Invariant: every `g/` row has its parents, changeset object and tree.
- Hermetic stack: client, daemon, cache and server in one `testing/synctest` bubble on connect's in-process transport; kill tiers, check a daemon never dials the server.
- Determinism: lazy, eager and backfill orders give byte-identical values.

## 11. Top five risks and open questions

1. Read ACL against content addressing: a hash acts as a capability, changeset objects name restricted paths, a shared daemon must check each caller.
2. Hot ref: thousands of concurrent landers can cause retry storms on one row; candidate fix: group landing (one swap, many stacks). Semantic conflicts land unseen; post-merge CI is out of scope.
3. Size cliffs: unsharded trees in huge directories, changesets with millions of changes, whole-file blobs for large binaries.
4. Git fidelity: commits whose SHA-1 cannot be reproduced, submodules, LFS. History and blame ignore second parents by design.
5. Merge and blame quality against git is untested; PostgreSQL is a single-primary stand-in for Spanner; `connect/v2` is under three months old.

Open: do drafts ever expire?

## 12. Deliberately left out

Code review, CI, code search, merge queue, offline work, git push into the system, packfiles and delta compression, LFS, garbage collection, stored conflicts, rebasing merge changesets, sharded trees, history across deletes, multi-region replication, web UI.

Not checked: nothing compiled or run except the git probe (`scratch/gitprobe`); JWT and MCP libraries not surveyed; `rootstock` and `rk` name collisions not searched.
