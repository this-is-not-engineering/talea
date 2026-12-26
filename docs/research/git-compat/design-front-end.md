# Candidate design: front-end

One of three independent designs for the git compatibility layer. Not the chosen shape: see `../git-compat.md` and `review.md`. `[P]` marks a probe the designer ran.

## 1. Thesis
`tal serve` answers the git smart HTTP protocol straight from the native store: git commits and trees are derived data, packs are generated, and a push is parsed into changesets that take the same ref-move path as `land`. There is one store and one policy path; the server holds no git repository, runs no git binary and keeps file contents once.

## 2. Shape
- No new process. Package `gitfe` is an `http.Handler` at `/<org>/<repo>.git/`. Forge callbacks: `Authenticate(basic)` returns a principal; `Admit(principal, repo, ref, action)` returns ok or a refusal text.
- Fetch: `GET …/info/refs?service=git-upload-pack` with `Git-Protocol: version=2` advertises `ls-refs=unborn`, `fetch=shallow wait-for-done filter`, `object-format=sha1`; then `POST …/git-upload-pack` with `command=ls-refs` or `command=fetch`.
- Push: `GET …/info/refs?service=git-receive-pack`, `POST …/git-receive-pack`, protocol v0, `report-status-v2 delete-refs side-band-64k atomic ofs-delta no-thin`.
- 401 carries `WWW-Authenticate: Basic realm="tal"`; the password is the MCP token.
- Read: ref rows, graph rows, `gitcommit` rows, pack writer.
- Write: pack, object parser, changesets by `InsertIfAbsent`, `moveRef()`, `ok` or `ng` lines.

## 3. Identity
Tables in the same key-value store, per repository and redaction epoch, `g/<repo>/<epoch>/…`:
- `b/<sha1>`, `B/<blob id>`: blob both ways, computed in the upload hashing pass.
- `t/<sha1>`: raw git tree. Tree structure is stored twice, blobs once.
- `c/<sha1>`: changeset id. `C/<changeset id>`: commit and root-tree SHA-1.
- `o/<sha1>`: raw annotated tag.

When (eager, never on a read):
- Git-born changeset: rows written at ingest; the pushed SHA is the key.
- Native-born: derived type `gitcommit/v1` on the design §6 interface. `moveRef` derives inline every changeset that becomes reachable from a git-visible ref, O(changed paths × depth), so `ls-refs` never waits. Unreferenced agent drafts are never derived or visible to git.

Stable forever:
1. Inputs are hashed changeset bytes only; hence committer time enters the hash (section 5).
2. `gitcommit/v1` is frozen by golden vectors beside the id vectors; a repository pins its derivation name at creation.
3. Rows are write-once; a derivation that disagrees raises an alarm and overwrites nothing.
4. Rows can be rebuilt from changesets; CI drops `g/`, derives and compares.
5. The one exception is redaction (section 8).

## 4. Fidelity
A git-born changeset holds its commit verbatim in one hashed field, `GitRaw`: the commit object minus its `parent` lines. That keeps the `tree` line, author and committer with time and zone, `encoding`, `gpgsig`, `mergetag`, unknown headers in order, and the message. Output reinserts `parent <sha>` lines from `Parents`; ingest refuses a push whose rebuilt bytes do not hash to the pushed SHA-1.

Also kept: `Parents` in order; `Changes` as the tree diff against the first parent; byte paths; mode `Gitlink` (160000) with the 20-byte commit id as blob content; raw annotated tags, their SHA on the ref row.

When `GitRaw` is set, typed `Author`, `Committer`, times and `Message` are empty and accessors parse `GitRaw`, so the two cannot disagree. Only ingest sets it.

Non-canonical objects are kept, never normalised:
- Commit oddities live in `GitRaw`.
- Tree oddities (modes `100664`, `100744`, zero padding): the raw tree is served as pushed and flagged `primary` (backed up, not cache); native `Mode` follows git's owner-execute rule.
- A later native changeset touching that directory emits it canonically, as `git write-tree` would; untouched subtrees keep their SHA.

Import is `git push --mirror`; `tal git import <dir>` feeds `git pack-objects --revs` slices to the same ingest function.

## 5. Consequences for the changeset format
Must decide before the encoding is frozen:
1. Add hashed `GitRaw []byte`, exclusive with the typed header fields. `Extra` loses its git uses.
2. Add hashed `CommitterTime int64`, `CommitterTZ`, `AuthorTZ int16`; otherwise the derived SHA depends on unhashed rows. `changeset_create` takes an optional `time` (within ±10 minutes of the server clock), so a retry hashes equal.
3. Committer rule. Native-born: stamped from the token, inside the id, unchanged. Git-born: the committer is a client claim inside `GitRaw`; the authenticated principal is recorded unhashed in `recv/<changeset id>` and on each ref-move row (`pusher`, `via`). Push admission: committer email must belong to the pusher unless the token holds `forge-committer`. Path rules and audit read the pusher, never the committer line.
4. Native `Author` and `Committer` must match `name <email>`, so the derived commit parses.
5. Reserve `Mode` `Gitlink`; reject unknown modes.
6. Validity: file replaced by directory and the reverse; empty `Changes`; root changesets; any number of parents.
7. A blob id hashes raw content with no header; a git-LFS `oid sha256` is then the blob hash and LFS is a view of the blob store.

Can be added later (unhashed): ref-row fields, `g/` tables, epochs, filters, pack cache, `packfile-uris`, SSH, LFS, v0 fetch, SHA-256 object ids.

## 6. Reads
- `ls-refs`: prefix `Scan` over ref rows; `HEAD` is a symref to the default branch.
- Negotiation: `ACK` each `have` found in `c/`; `ready` once known haves cut off every want.
- Object set: commits in the want closure minus the have closure. Per commit: the commit, the git trees on changed paths, the blobs in `Changes`. The changeset already is the delta manifest Mononoke derives separately: cost is O(changes in range), not O(repository).
- Pack writer: streaming zlib. First no deltas, which git accepts (probe e). Then the delta base is the previous blob at the same path; the changeset names it, so no window search.
- Large monorepo, borrowed from the pack-store shape (Pando): immutable range packs per first-parent range, `gp/<repo>/<ref>/<fromSeq>-<toSeq>`. A clone stitches their bodies under a new header and SHA-1 trailer, then generates the tail. They are cache: deleting one changes no result.
- Shallow: `deepen`, `deepen-since`, wants by SHA; depth 1 walks the tip tree.
- Partial: `filter=blob:none`, `blob:limit=<n>`, `tree:0`. Lazy wants are point lookups in `b/` and `t/`: the native object-by-object fetch, seen through git. Native sparse checkout corresponds to `git clone --filter=blob:none --sparse` plus `git sparse-checkout set <dirs>`.

## 7. Writes
`moveRef(repo, ref, expectOld, new, principal, via)` is the only way a ref moves: per-ref mutex, rules, insert `(name, seq+1)`. `git push` and `land` both end there.

- Unprotected `refs/heads/*`, `refs/tags/*`: compare-and-swap on the old id the client sent; create, force, delete by token scope. Pushed ids are stored ids.
- Protected ref: the old tip must lie on the new tip's first-parent chain (design §5). A `git pull` merge gets `ng refs/heads/main foxtrot merge: run git pull --rebase`; a moved ref gets `ng … fetch first`. A plain push never rebases: the client would set `origin/main` to an id the server lacks.
- `refs/for/<ref>` (Gerrit's convention) means land: ingest, then `land(source, ref)` with the path rebase. Results are native-born: committer is the pusher, author kept, `gpgsig` gone. Side-band: `remote: landed as 3f2a91c on main (2 rebased)`; on conflict, `ng refs/for/main conflict: src/x.go changed on main`. `landed/<ref>/<source>` records what each commit became. A path rebase leaves patches unchanged, so `git pull --rebase` drops the local copies (inferred).
- Refs: git-visible branches are ordinary ref rows under quotas. The v0 push advertisement is capped at 10,000 refs, protected and the pusher's own first; an unadvertised existing ref accepts only a fast-forward. `refs/pull/*` and `refs/tal/*` answer `ng <ref> server-owned namespace`.
- Meeting point: an agent lands A on `main`; `moveRef` derives A's SHA. A human one behind pushes, gets `fetch first`, pulls A as an ordinary commit, then pushes H, a git-born changeset with parent A, which the agent's next `changeset_create(parent_id=H)` builds on.

## 8. Security
- Identity: author and committer are claims; the pusher is authenticated and recorded. Signatures stay byte-exact in `GitRaw`; the forge verifies them.
- Path write rules run in `moveRef` over every changeset newly reachable from the ref, against the pusher, on the rebased result for `refs/for/*`: the same code as native `land`.
- Per-directory read: git read means whole-repository read. A path-scoped principal gets 403 `path-scoped access: use tal`.
- Wants by id: a commit must be an ancestor of a readable ref; a lazy blob or tree must be in this repository's tables and not tombstoned.
- Redaction: the tombstone keeps changeset ids, but git cannot omit a blob from a full clone. The repository moves to epoch n+1: placeholder blob, SHAs derived again from the introducing commit forward, `gpgsig` stripped there, old SHAs refused as wants, `GET …/info/rewrites?epoch=n` listing `old new`. Users see a forced update; forge records keyed by changeset id survive.

## 9. Unsupported on purpose
- Dumb HTTP, `git://`, `git archive --remote`, SHA-256 repositories: not served.
- `git push --signed`, push options: not advertised; the client refuses.
- Refs to trees or blobs, nested tags, duplicate parents, duplicate tree entries, `.git` entries: `ng <ref> rejected <sha>: <reason>`.
- Shallow push when the server lacks a parent: `ng <ref> missing parent <sha>`. Git 2.43 sends a `shallow` line unasked (probed); it is ignored.
- v0 fetch until G7: `ERR tal needs protocol v2`.

## 10. Go building blocks
- pkt-line, v2 commands, negotiation, object codecs, pack writer, delta encoder: own code on `net/http`, `compress/zlib`, `crypto/sha1`, `compress/gzip`.
- Pack reader: own streaming parser with size, count and depth caps. With `no-thin`, git 2.43 sent a self-contained pack (probed), so no external delta bases.
- go-git: not used (v6 beta, no `filter`, 8 times slower at 580 MB).
- git binary: tests, and `tal git import` on the importing machine.
- Later: `golang.org/x/crypto/ssh`; perhaps `github.com/pjbgf/sha1cd`.

## 11. Milestones
Each: demo; lines of Go; slot in design.md.
- G0: `gitcommit/v1` vectors; derived loose objects pass `git fsck --strict`. 500. Inside step 1.
- G1: an agent lands over MCP; `git clone`, `git pull`. 900. After step 2.
- G2: `--depth 1`, fetch by SHA, `--filter=blob:none --sparse`, tags, Basic auth. 700. After step 3.
- G3: `git push`; `git push --mirror` of a real repository, clone back, equal SHAs. 1,500. Replaces step 4.
- G4: `refs/for/main` lands with rebase; `Admit`; ref-move events with SHAs. 600. After step 4.
- G5: deltas, range packs, capped advertisement, measured on a large repository. 900. With step 5.
- G6: redaction epochs. 400. With step 6.
- G7: SSH, LFS batch, v0 fetch, `?go-get=1`. 1,200. After step 6.

## 12. Testing
- Vectors: derived bytes against `git hash-object -t commit`, `git mktree`, `git commit-tree`.
- Round trip: `git push --mirror` in, `git clone --mirror` out; `git for-each-ref` and `git rev-list --all --objects` equal; `git fsck --strict`. Corpus: signed commits, octopus merges, empty commits, submodules, mode `100664`, non-UTF-8 paths.
- Differential: one scenario table against `git http-backend` and against `tal`, under git 2.43, 2.98, JGit, go-git v5; compare the client repositories.
- Native-born: the same history built with `git fast-import` must give equal SHAs.
- Pack parser: `go test -fuzz` seeded from `git pack-objects`; objects checked against `git index-pack`.

## 13. Top five risks
1. A bug in `gitcommit/v1` found after SHAs are public is permanent.
2. Pack cost without git's delta search: the probe saw 150 MiB against 11 MiB. Path deltas and range packs are unmeasured.
3. The protocol becomes our code; every Go forge instead runs the git binary.
4. Git baggage enters the permanent format, and hostile packs meet our parser, not git's.
5. Redaction breaks the stable-id promise at O(descendants) cost; `refs/for` and voided signatures surprise git users.

Not checked: nothing built except two push probes in `scratch/frontend-probe/`. Inferred: git's `tree` and `parent` line grammar, go-git v5 lacking v2, pack stitching.
