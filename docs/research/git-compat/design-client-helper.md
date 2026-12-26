# Candidate design: client-helper

One of three independent designs for the git compatibility layer. Not the chosen shape: see `../git-compat.md` and `review.md`. `[P]` marks a probe the designer ran.

**[P]** = probed today on git 2.43.0 with a 60-line helper over a bare repository standing in for the server. **[I]** = inferred. Nothing native was built.

## 1. Thesis

Compatibility is a translator on the client: `git-remote-tal` turns changesets, derived trees and blobs into git objects inside the user's own `.git`, and pushed commits back into changesets, so the server never speaks the git protocol or parses a pack. The server adds one thing, borrowed from the protocol-front-end shape: git object ids as write-once derived data that it verifies itself, so every client sees the same SHA forever and lazy fetch needs no blob contents.

## 2. Shape

- **Client.** `tal`, symlinked as `git-remote-tal`. Stock git starts it for `tal::https://host/org/repo` and talks to it on stdin and stdout. Capabilities: `fetch`, `push`, `option`; not `import`/`export`, whose stream regenerates commits and loses signatures.
- **No second store.** The user's `.git` is the only local state; `$GIT_DIR/tal/` holds a 5-second ref-list cache.
- **Setup.** `tal git-setup https://host` writes `url."tal::https://host/".insteadOf=https://host/` and `protocol.tal.allow=always`. Plain `https://host/...` URLs then reach the helper [P], so any tool that executes the real git works unchanged. Token: `git credential fill`, sent as `Bearer`.
- **Server, bulk plane beside `/o/<id>`:**
  - `POST /g/<repo>/refs {prefixes}`: name, SHA, peeled SHA, `HEAD` symref.
  - `POST /g/<repo>/pull {want[], have[], depth, trees}`: per changeset, the raw commit, the trees on its changed paths, and `blobref{sha1, blob_id, size, path}`.
  - `POST /g/<repo>/objects {sha1[], closure?, stat?}`: raw commits, trees, tags; blobrefs; 410 when redacted.
  - `POST /g/<repo>/commits`: batch of `{git_raw, changes[], raw_trees[]}`.
- **Tool table.** `land` gains `mode: ff_only|rebase`; new row `ref_set(ref, expect, target_id, force)`. `rev` accepts a 40-hex git SHA and `changeset_get` returns `git_sha`, so humans and agents name one commit either way.

## 3. Identity

Keys (`1` = SHA-1 object format):

- `gitid/1/c/<changeset>` = commit SHA, root tree SHA, derive version.
- `gitsha/1/<sha1>` = kind and native id (changeset, tree, blob, tag).
- `blobsha/1/<blob>` = SHA-1 of `blob <size>\0<bytes>`, computed while hashing the upload.
- `gitraw/<sha1>` = raw bytes of a non-canonical tree.
- Tree nodes (derived, new name `tree2`) carry each entry's git SHA, so a git tree is a pure function of one node.

When: inline at changeset creation, before the changeset row, so the row implies its SHA. A repository that turns git on later is backfilled.

Stable forever:

- Git-born commit: SHA-1 of the stored raw bytes, never re-derived.
- Native-born commit: `gitobj.v1`, frozen with golden vectors; the row is `InsertIfAbsent`. On serve, recomputed bytes must hash to the row, else the server refuses.
- The tables are primary data: backed up, never rebuilt as a cache.
- An insert at `gitsha/` that meets a different native id is rejected (SHA-1 collision).

## 4. Fidelity

Import is `git push --mirror tal::...` from an existing clone; no separate importer.

A git-born changeset keeps:

- `GitRaw`: the whole commit body: `tree` and `parent` lines, author and committer with time and zone as written, `encoding`, `gpgsig`, `mergetag`, unknown headers in order with their folding, and the message bytes untouched.
- `Parents`, checked against the raw `parent` lines.
- `Changes` against the first parent: path bytes, mode (Regular, Executable, Symlink, Gitlink, Deleted), blob id or gitlink SHA.

The server derives the root tree and requires its SHA to equal the raw `tree` line. So an untrusted helper cannot make the git view and the native view diverge.

Not canonical:

- Commits (bad zone, missing email, non-UTF-8): kept raw; API fields are parsed best-effort.
- Trees (mode `100664` or `100744`, zero-padded modes, odd order): the helper sends the raw bytes; the server checks that they parse to the native tree's entries and stores `gitraw/<sha1>`. Untouched, the SHA is reused. Touched, the tree is rewritten canonically, as git does.
- Duplicate entries, `.git` names, null ids: refused.
- Annotated tags: raw bytes in a native `Tag` object. Tags of trees or blobs: refused.

## 5. Consequences for the permanent changeset format in design.md

Must decide before the encoding is frozen:

1. The header is a union: `Native{Author, AuthorTime, AuthorTZ, Committer, CommitterTime, Message, GitExtra []KV}` or `GitRaw []byte`. `Extra map` goes: it cannot hold ordered headers.
2. Committer rule. `Native`: stamped from the token. `GitRaw`: a claim inside the raw bytes. A landing rebase turns `GitRaw` into `Native` and stamps the lander. The committer stays in the id; it is verified only for `Native`, and `changeset_get` says which.
3. `CommitterTime`, hashed and required: passed by the caller for retry-stable ids, the server clock at land. The committer zone renders as `+0000`.
4. Mode `Gitlink`, and an id kind that holds 20 bytes.
5. Id kind `Tag`.
6. Empty `Changes` is valid; Bonsai implicit delete for directory-to-file.
7. Bytes are never normalised.
8. Golden vectors include `gitobj.v1` output.

Can be added later (unhashed or derived): `created/<id>`, the actor on the ref row, `tree2`, every mapping table, `gitraw/`, SHA-256 under `/2/`, tombstones. Never: copy data, LFS markers.

## 6. Reads

- `list` calls `/g/refs`. `fetch <sha> <ref>` calls `/g/pull` with local tips as `have`; the helper writes one undeltified pack through `git index-pack --stdin`. Server cost is O(changed paths x depth) per changeset, read from `Changes`: no pack, no delta, no negotiation.
- Monorepo: `git clone --filter=blob:none --sparse`, then `git sparse-checkout set dir`. Git passes `option filter` and marks the remote promisor [P]. Checkout asks for missing blobs as `fetch <oid> <oid>` [P]; the helper resolves them through `/g/objects` and `GET /o/<id>`, so any HTTP cache serves them.
- `--filter=tree:0` works [P]; on a tree miss the helper requests the subtree closure in one call.
- Shallow: `option depth 1`; the helper writes `$GIT_DIR/shallow` [P]. `--unshallow` arrives as depth 2147483647 [P]. Fetch by commit SHA works [P].
- Costs: each lazy batch starts a helper process and one `list` [P]; `git log -p` and blame crawl on a blobless clone; a full clone is large on disk until `git gc`.

## 7. Writes

The helper lists new commits with `git log --raw -z --no-renames --diff-merges=first-parent`, uploads missing blobs with `PUT /o/<id>`, posts `/g/commits`, then moves the ref.

- `git push origin x`: `land(mode=ff_only)`, expecting the value `list for-push` saw. If the ref moved: `error refs/heads/x fetch first`. A plain push never changes an id.
- Landing: `git push origin HEAD:refs/for/main` or `git push -o land origin main` [P]. The server rebases by path and creates `Native` changesets. The helper fetches them and answers `ok`, `option refname refs/heads/main`, `option new-oid <sha>`; git moves `origin/main` to the landed commit [P]. The local branch shows ahead 1, behind 1, and `git pull --rebase` drops the patch-equivalent commit [P].
- Conflict: `error refs/for/main conflict: <path>`. A stack with a merge is not rebased: merge locally, push fast-forward.
- Refs: local branches are free. Server refs are rows; tokens grant patterns, by default `refs/heads/u/<login>/*`. `list` sends only configured prefixes (main, release, tags, own namespace), because git gives a helper no ref filter [P].
- Create, delete, force: `ref_set` on unprotected refs. Protected: `error ... first-parent fast-forward only`. Tags are create-only.
- Meeting point: a push and an agent's `land` call one ref-move function under the per-ref mutex. A human fetches an agent's draft by SHA; an agent lands a pushed commit by id.

## 8. Security

- Identity: `created/<id>` and the ref row record the verified principal. At a ref move, a git-born changeset's committer email must belong to the pusher unless the token has `forge-committer`.
- Path write rules: unchanged. They run in the ref-move function over `Changes`; a merge's diff against its first parent covers all it brings in.
- Read: repository-wide; objects are served by id to repository readers, drafts included. Path-restricted principals get 403 on `/g/`. Later: withhold denied subtrees as promisor objects; commit ids stay equal for everyone, but names and entry SHAs leak [I].
- Redaction: tombstone the blob; `/o/` and `/g/objects` answer 410. No changeset id and no git SHA changes. The helper marks the pack promisor and sets `remote.<name>.promisor`: clone, fsck, gc and a sparse checkout around the path pass, and checkout of an affected commit fails with our message [P]. Existing clones and mirrors keep the secret: rotate it. A secret in a message or path has no remedy without new ids.

## 9. Unsupported on purpose

- Git without the helper: `info/refs` answers one `ERR install git-remote-tal` packet [I]. No smart HTTP, SSH or `git://`.
- Cannot run a helper: JGit (Jenkins JGit mode), libgit2 (cargo default), go-git (Flux), GitHub Actions and GitLab CI checkout, hosted pullers (Vercel, Read the Docs), and `go get` or pip without `insteadOf` [I]. Answer: a cron `git clone --mirror tal::...` plus `git push --mirror` to any git host, same SHAs; later a `go-import mod` endpoint.
- LFS API: not served; set `lfs.url`.
- Submodules: gitlinks round-trip; without `protocol.tal.allow`, recursion fails: `fatal: transport 'tal' not allowed` [P].
- Signatures: kept on fast-forward, void after a landing rebase; the helper warns.
- `--signed`, `--atomic`, SHA-256 repositories, other filters: the helper answers `unsupported`.

## 10. Go building blocks

- `gitobj` (canonical commit, tree, tag; parser; ids): own code on `crypto/sha1`, about 400 lines, shared by server and helper.
- Pack writer: own, `compress/zlib`, undeltified.
- Local objects: the git binary that started us: `index-pack --stdin [--promisor]`, `cat-file --batch[-check]`, `log --raw`, `credential fill`.
- Server: no git binary, no go-git, no pack code.

## 11. Milestones

Sizes in lines of Go.

- G0, 500, in step 1 before the freeze: `gitobj` SHA equals `git hash-object -t commit`.
- G1, 1,400, after step 2: an agent commits over MCP; `git clone tal::...`; `git fsck --strict`.
- G2, 500, with step 3: `--filter=blob:none --sparse` and `--depth 1`; count `/o/` requests.
- G3, 1,300, replaces step 4: `git push` a branch and read it with `file_read`; `push --mirror`, clone back, equal SHAs.
- G4, 300: an agent lands, a human pushes `HEAD:refs/for/main`, `pull --rebase` is clean.
- G5, 300: `tal git-setup`; pip and `go get` through `insteadOf`; mirror recipe.
- G6, 150, with step 6: redact a blob; clone, fsck and gc pass.

## 12. Testing

- Vectors: random changesets; `gitobj` output equals `git mktree` and `git hash-object`.
- Round trip: git scripts random repositories (octopus merges, signatures, `encoding`, non-UTF-8 paths, tags); push, clone back; `git rev-list --objects --all | sort` is equal and `fsck --strict` is clean.
- Differential: each scenario against the helper and against a `file://` remote; compare refs, exit codes and `git status -sb`.
- Views: `file_read` equals `git show sha:path`; `dir_list` equals `git ls-tree`.
- Run on git 2.43, 2.47 and current.

## 13. Top five risks

1. Reach: every laptop, image and runner needs the binary; hosted integrations cannot take it. Escape hatch: the same tables and `gitobj` can feed a server front end later with no id change.
2. Speed: no deltas on the wire, a process per lazy batch, a slow first full clone.
3. The `fetch` helper path is little used: the helper-written shallow file, promisor marking and `new-oid` rest on behaviour probed on 2.43 only; Git 3.0 may differ.
4. A `gitobj.v1` bug found after ids are public must be kept forever.
5. Old helpers stay in the wild; `/g/` needs a version from day one.

Not checked: a native server behind the helper, Windows, macOS, JGit, libgit2, the `ERR` packet, other git versions, concurrency, large repositories.
