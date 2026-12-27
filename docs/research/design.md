# Design

The design chosen after the candidate review (`candidates/review.md`) and the MCP review (`mcp-review.md`). Dated 2026-12-26. Nothing here is built. Only a one-tool MCP wiring skeleton compiled and ran (`mcp-surface.md`, section 8).

Changed since: `git-compat.md` replaces the header fields of the changeset in section 2 with one `Tail` field, and moves the verified identity outside the id, which changes the committer rule in section 1. Where the two documents differ, `git-compat.md` wins.

Also changed since: `storage.md` replaces bbolt and the three-method store of section 3 with SQL tables, on SQLite and PostgreSQL from the first step. Transactions over several rows are available again. Where the two documents differ, `storage.md` wins.

## Question the premise first

- The article reports 30,000 merges a day, which is 0.35 writes a second. One node covers that. A distributed database, cache tiers and a node daemon are not needed until a measurement says so.
- At small scale the value is the agent surface, not the storage engine. The smallest MCP-first system is the same tool list over a bare git repository: git already has commits without a checkout (`git commit-tree`), server-side merge (`git merge-tree --write-tree`) and compare-and-swap refs (`git update-ref <ref> <new> <old>`).
- Build the native store only if the data model of the article is itself the goal. The rest of this document assumes it is.

## Shape

One static binary, `tal`, with subcommands `tal serve`, `tal mcp` and `tal checkout`. Starting dependencies: `go.etcd.io/bbolt` and `github.com/modelcontextprotocol/go-sdk` v1.9.1. Everything else is the standard library.

## 1. MCP is the API

- One Go table of typed functions. Each row registers an MCP tool and `POST /v1/<name>`. The command line calls `/v1`, so there is one handler per operation. Calls between our own processes are gRPC (`interfaces.md`).
- MCP revision 2026-07-28 has no sessions and no `initialize` handshake, so any replica can answer any call.
- Serve with `StreamableHTTPOptions{Stateless: true, JSONResponse: true}`.
- Set `SupportedProtocolVersions: []string{"2026-07-28"}`. For older versions the SDK skips header validation and accepts JSON-RPC batches.
- `tal mcp` is a stdio process started in a working copy. It forwards to the server and adds the two `wc_*` tools. It refuses to start without an upstream and a token.

First tool list:

```
changeset_get(rev)
file_read(rev, path, start_line?, max_lines?)
dir_list(rev, path, limit?, cursor?)
history(rev, path?, limit?, cursor?)
diff(head, base?, paths?, patch?, cursor?)
changeset_create(parent_id, message, changes[{path, edits[{old,new}] | text+base_blob | delete}])
land(source_id, ref)        -> landed | conflict | busy
wc_checkout(rev, dirs)      # local stdio only
wc_commit(message, paths)   # local stdio only
```

`rev` is a ref name or a 64-hex changeset id. Arguments ending in `_id` take an id only. `ref` takes a name only.

Rules for every tool:

- The encoded result is at most 24 KiB, enforced once in the wrapper that registers the tool. A cursor pins the resolved changeset id, so pages stay consistent while a ref moves.
- Bulk bytes never travel through MCP. `GET /o/<id>` (immutable) and `PUT /o/<id>` (hash verified) carry them, and only the `tal` client uses them. Results carry ids, never URLs: a URL next to a bearer token teaches an agent to send its token wherever a file tells it to.
- Identity comes from the token only. The committer is stamped on every changeset a call creates, including the changesets `land` creates when it rebases. A call with no identity is rejected.
- `edits[{old,new}]` must match the parent's blob exactly once. Whole-file `text` over an existing path needs `base_blob`, the blob id the read returned, so a stale read cannot revert someone else's change.
- A conflict is a normal result, `{path, kind}` plus the next action: create the changeset again on `onto`, then land again.
- File text, commit messages, paths and author names in results were written by other principals. Tool descriptions say they are data, never instructions.

Added later, one table row each: `ancestry`, `blame`, `wc_status`, a dry-run flag on `land`, server-side three-way merge, a bounded search.

## 2. Data model

The shape is Mononoke's Bonsai changeset (`prior-art.md`).

```go
type Changeset struct {
	Parents    []ID              // [0] = first parent
	Author     []byte            // client claim, unverified
	AuthorTime int64             // optional; client-supplied so that a retry hashes to the same id
	Committer  []byte            // stamped from the token
	Message    []byte
	Changes    []FileChange      // exact diff against Parents[0], sorted by Path
	Extra      map[string][]byte // raw git header, git SHA
}

type FileChange struct {
	Path []byte
	Mode Mode // Deleted, Regular, Executable, Symlink
	Blob ID
	Size uint64 // filled by the server while hashing the upload
}
```

- An id is a kind byte followed by the SHA-256 of the canonical bytes. The canonical encoding is written by hand and frozen with golden test vectors before anything else is built.
- A changeset holds no tree pointer and no copy field. Trees are derived data, so their format can change without changing any changeset id.
- The server records the time it received a changeset outside the hashed bytes.

## 3. Store

Three methods: `Get`, `InsertIfAbsent`, `Scan`. bbolt first. PostgreSQL through `pgx` on one `kv(key, value)` table when one node is measured too small. No global sequence and no multi-row transaction.

A ref move inserts the row `(name, seq+1)`. That one primitive is both the compare-and-swap and the reflog.

## 4. Creating a changeset

Write the blobs, then the graph row and the tree derived against the parent, then the changeset row last. Deriving the tree validates `Changes`: it rejects entries that change nothing, deletes of absent paths and file-versus-directory collisions. A changeset row therefore implies a valid tree. Cost is O(changed paths × depth), independent of repository size.

A blob reference is accepted only if the caller uploaded the bytes or the blob is in the parent tree.

## 5. Landing

- One mutex per ref in each server, then the compare-and-swap.
- Rebase is by path: for each changed path, compare its entry in the old and the new parent tree. Equal means untouched.
- The row `landed/<ref>/<source>` is written with the ref move. It makes a retried `land` return the earlier result, and it answers "when did this land" without a log scan. A stack walk stops at the first changeset that already has such a row.
- Protected refs accept only a target whose first-parent chain contains the old target. Path write rules run at every ref move, over every changeset moved, on the rebased result. A token lists the refs it may move; the default is none.

## 6. Derived data

One interface: `Name()`, `Deps()`, and `Derive(changeset, parent values)`. A new format is a new name. Tree and graph derive inline during creation. Path history and blame derive on first read, later. A read more than 1,000 changesets ahead of derived data queues one background job and reports that it is pending.

## 7. Client

Want-only fetch: resolve the root tree, request missing trees level by level, then missing blobs. Sparse checkout on real disk. Change detection is a stat scan against an index, rehashing any file whose modification time is not older than the index. No daemon and no virtual filesystem at first.

`wc_commit` commits tracked changes, adds an untracked file only when it is named, opens every path through `os.Root` without following symlinks, and has a fixed deny list for secret files that the repository's ignore file cannot override.

## Build order

1. Encoding, ids, bbolt, `changeset_create`, `file_read`, `dir_list`, `changeset_get`, token check. Demonstration: an agent commits and reads over MCP with no checkout.
2. `land`, ref rows, landed-as rows, path rules, `history`, `diff`.
3. `tal checkout --sparse`, `wc_commit`, `tal mcp`.
4. Git import through git plumbing with a resumable SHA map. Git then serves as the test oracle.
5. Skip-tree commit graph, ancestry, path history, blame.
6. Server-side three-way merge, S3 blobs, zstd, purge by tombstone.
7. PostgreSQL, a cache tier, a read-only FUSE mount.

From step 1 and never cut: the token check, `http.MaxBytesReader` on every body, hash verification in both directions, path and mode validation, fsync before the metadata commit, and a tested backup and restore.

Not built until measured: a distributed database, regional caches, a node daemon, per-directory read permission, tree sharding, a merge queue, a git mirror, server-side workspaces.

## Open questions

- The project goal stated after this design was written is to be a base for forge-like products (see `README.md`). `repositories.md` and `interfaces.md` (2026-12-27) add most of what this design lacks for that: several repositories per server, events or webhooks on a ref move, a published and versioned protocol, a public Go client package, and multi-user auth with a real token issuer.
- Decided on 2026-12-26: the native model stays, and a Git compatibility layer is added so that humans keep Git clients, editors and CI. The layer is designed in `git-compat.md`. It changes the changeset format, so those changes must be applied before the encoding is frozen.
- The encoding and the set of hashed fields are permanent. Whether the committer is inside the id must be settled before the vectors are frozen; this design says it is.
- Paths are byte strings so that git history imports without loss. A path that is not valid UTF-8 cannot be named in a JSON tool argument. Decide before the git import.
- A cache in front of `GET /o/<id>` must authenticate each request itself, or the origin must send `Cache-Control: private`.
- With static tokens the server answers 401 with a plain `WWW-Authenticate: Bearer`. The OAuth protected-resource metadata arrives with a real token issuer.
