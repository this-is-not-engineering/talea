# How other systems put a git face on a store that is not git

Research report written by an agent on 2026-12-26, lightly cleaned. `scratch/` paths were temporary.

Read 2026-12-26. `S` = `https://github.com/facebook/sapling/blob/9a6e12f152d6debc0b91c953c54fbdee21ed183c/eden/mononoke` (read from a clone). "Inferred" marks my reasoning, not a source.

## 1. Mononoke and Sapling

- Shape: protocol front end. An HTTP smart-protocol server; Bonsai stays canonical; git commits, trees and delta manifests are derived data. S/docs/5.1-git-support.md
- Mapping: SQL table `bonsai_git_mapping` (changeset id ↔ SHA-1), `bonsai_tag_mapping` (annotated tags), `git_ref_content_mapping` (refs that point at trees or blobs). Same doc.
- The two directions differ. A commit that arrives from git keeps its raw commit, tree and tag bytes, and its mapping row is written "instead of deriving git commits ... roundtrip from git to bonsai and back is not guaranteed". S/git/import_tools/src/git_uploader.rs. A changeset born in Mononoke gets a derived commit with no `encoding`, no extra headers, and an empty signature when it has no committer. S/git/git_types/src/derive_commit.rs
- Round-trip fields: `git_extra_headers` (byte keys and values, `gpgsig` included); `git_annotated_tag` (a changeset that stands for a tag object); `git_tree_hash` is "Not used (deprecated)". File type `GitSubmodule` stores the submodule commit id as file content. `git_lfs` marks a file stored in full and served as a pointer; a non-canonical pointer keeps its own bytes. S/mononoke_types/serialization/bonsai.thrift, S/docs/2.1-bonsai-data-model.md
- Packfiles: `GitDeltaManifestV2/V3` lists per commit each object that differs from all parents, with delta bases; a compacted form spans many commits; clones can use precomputed bundles (bundle-uri). S/docs/5.1-git-support.md, S/git/protocol/src/generator.rs
- Advertised: `fetch=shallow wait-for-done filter`, `ref-in-want`, `object-format=sha1`; receive-pack `report-status atomic delete-refs quiet ofs-delta`. No SHA-256, no push options. S/servers/git/git_server/src/read/capability_advertisement.rs
- Push: the pack is parsed under a size cap, objects become Bonsai, then each ref is a bookmark create, move or delete with the old value checked. S/servers/git/git_server/src/write/receive_pack.rs, S/servers/git/git_server/src/service/bookmark_mover.rs
- Pushrebase: the doc says git uses "the Git pushrebase tool provided by Mononoke" and that git clients "do not have a built-in way to track the relationship between original and rebased commits". S/docs/4.1-pushrebase.md. The open receive-pack path never calls pushrebase; internal builds divert branch pushes of configured repositories to a land service. Tool source: not found. A Meta git client writes `predecessor` headers that the server reads. S/git/git_types/src/mutation.rs
- Lossy or refused: copy data never reaches git; a branch name that is a path prefix of another is refused; production repositories hold mode `100744` trees and a test covers them. S/servers/git/git_server/src/service/bookmark_mover.rs, S/tests/integration/mononoke_git_server/test-mononoke-git-server-clone-with-744-filemode.t

## 2. Jujutsu

- Git is the commit store, so the commit id is the git id. Outside git objects: change id and predecessors in `.jj/repo/store/extra/`, the operation log, and `refs/jj/keep/*` to stop garbage collection. Two commits that differ only in change id collide. https://docs.jj-vcs.dev/latest/technical/architecture/
- A conflicted commit is a non-standard `jj:trees` header plus `.jjconflict-*` directories. The `change-id` header "is not preserved through a rebase" by git. Paths are assumed UTF-8. https://docs.jj-vcs.dev/latest/git-compatibility/
- Colocated: `.jj` and `.git` share a working copy; every `jj` command imports and exports refs. Documented costs: divergent change ids when an IDE runs `git fetch`, slow commands with many refs, detached HEAD. Same page.
- Unsupported: submodules, LFS, partial clones, `.gitattributes`, hooks, creating annotated tags. Same page.

## 3. Gerrit

- `git push origin HEAD:refs/for/master` creates a change, not a branch update; each patch set is kept at `refs/changes/CD/ABCD/N`. https://gerrit-review.googlesource.com/Documentation/concept-refs-for-namespace.html
- Stable identity is a `Change-Id:` footer, "independent of the commit id", written by a client `commit-msg` hook; a push without it is rejected by default. https://gerrit-review.googlesource.com/Documentation/user-changeid.html
- The server lands. `rebase always` and `cherry pick` create a new commit and add `Reviewed-on` footers; the reviewed commit does "not become part of the target branch's history". The fast-forward and merge actions keep the reviewed commit. A merge is rebased on its first parent. https://gerrit-review.googlesource.com/Documentation/config-project-config.html
- Options ride on the ref name (`%submit`, `%m=`). https://gerrit-review.googlesource.com/Documentation/user-upload.html
- How the local branch drops the old commit after submit: not found. Inferred: `git pull --rebase` skips patch-equivalent commits.

## 4. Client-side bridges

- `git-remote-<name>` is a child process driven over stdin. `import`/`export` exchange fast-import streams with marks files; `fetch`/`push` write objects directly; `connect` tunnels the native protocol. https://git-scm.com/docs/gitremote-helpers
- git-cinnabar (Mercurial, no local hg clone): "push is limited to non-merge commits"; version 0.7 changed some SHA-1s against older clones; metadata can corrupt and needs `git cinnabar fsck`; a server-side bundle of pregenerated metadata is offered for large clones. https://github.com/glandium/git-cinnabar/blob/master/README.md
- git-remote-hg: no octopus merges; `dev` and `dev/feature` cannot both exist; ids match hg-git only with a config switch. https://github.com/felipec/git-remote-hg/blob/master/doc/git-remote-hg.txt
- fast-export limits: commit signatures are stripped by default; tags of trees cannot be exported; a commit with an `encoding` header aborts by default. https://git-scm.com/docs/git-fast-export

## 5. Other stores with a git face

- Perforce Helix4Git (2020 guide): a Git Connector serves HTTPS and SSH and stores repositories in a separate depot type, `graph`, without file-level `p4 protect`. External git servers are mirrored one way. Classic depot files are not served as git (inferred from the "hybrid" workspace). LFS not over SSH. https://ftp.perforce.com/perforce/r20.1/doc/manuals/helix-for-git.pdf
- Plastic GitServer (protocol front end): no shallow clone, no SSH, no deltas in pushed packs, permissions not enforced, annotated tags come back lightweight, content stored twice, and a rebuilt mapping "might not match the old" SHAs. https://docs.unity.com/en-us/unity-version-control/gitserver/gitserver-limitations
- Plastic GitSync (two-way sync): avoid rebase, fast-forward merge and anything that rewrites history. https://docs.unity.com/en-us/unity-version-control/migrating-from-git
- Piper: "limited interoperability with Git"; mechanism not found. https://cacm.acm.org/research/why-google-stores-billions-of-lines-of-code-in-a-single-repository/
- HugeSCM (Go): one-way migration (`zeta-mc`) and git-like commands; git protocol not found (README only). https://github.com/antgroup/hugescm
- CarterT27/scion: one-way importer with Git-to-Scion mappings; "Git protocol compatibility, and two-way Git sync are out of scope". https://github.com/CarterT27/scion
- feder-cr/git-ai: built on Gitaly, so git stays the format ("normal Git repositories underneath"); in `authoritative` mode a database compare-and-swap decides each ref update. https://github.com/feder-cr/git-ai/blob/HEAD/doc/graft/STORAGE.md

## 6. Traps

- Identifier stability: a derived SHA-1 is permanent once handed out. Cinnabar and Plastic both changed ids by changing the derivation or rebuilding the map.
- Non-canonical objects: `git fsck` lists legacy forms such as `zeroPaddedFilemode`, `badTimezone`, `missingEmail`. https://git-scm.com/docs/git-fsck. Mononoke keeps raw bytes instead of re-deriving.
- Merges: cinnabar cannot push them, remote-hg cannot take octopus merges, Gerrit rebases only the first parent.
- Submodules: Mononoke stores the commit id as content; jj hides them; Plastic maps them to Xlinks and the push can fail (search excerpt only). https://docs.unity.com/en-us/unity-version-control/gitserver/gitserver-submodules
- LFS: Mononoke stores content and regenerates pointers; a pointer without content rejects the push. S/servers/git/git_server/src/write/receive_pack.rs
- Signed commits: a signature covers the commit bytes, so a server rebase voids it (inferred). Mononoke keeps `gpgsig` only on git-born commits.
- History rewriting: git has no rewrite record; Gerrit adds a footer, Meta a header, jj a side table.
- Large repositories: Mononoke needed delta manifests, bundles and a pack size cap; Plastic has no shallow clone.

## What this implies for our design

- Build a protocol front end on derived data, as Mononoke did. A mirror doubles storage (Plastic, `candidates/review.md`); a remote helper must be installed on every laptop, editor and CI runner (inferred).
- Treat the SHA map as stored data, not a cache. Freeze the changeset-to-commit derivation with golden vectors, like the id encoding.
- Git-born commits keep raw commit and tag bytes plus a mapping row. `Extra map[string][]byte` cannot hold ordered or repeated headers (inferred).
- Before freezing the encoding, add: a gitlink entry kind with an inline SHA, an LFS marker, an annotated-tag record, the timezone, and non-UTF-8 paths.
- A stamped committer changes the SHA of a pushed commit. Record the authenticated pusher outside the hashed bytes for git pushes.
- Map a plain push to `land` only as a fast-forward compare-and-swap. Offer rebasing land through a `refs/for/<ref>` ref with a stable change id in a footer, and tell users to fetch.
- Serve `filter` and shallow fetch from the start: Mononoke tests "shallow-ci-patterns" and Plastic lists the gap; plan delta manifests or precomputed bundles before large repositories.
- State the cuts: SHA-1 only, no merge rebase, signatures void after a server rebase, a redaction changes derived SHAs.

Not checked: Mononoke's SSH path, pack parsing internals, `git pushrebase` client; Gerrit and Plastic source; Helix4Git after 2020. Risk: the Mononoke push finding comes from open-source code, and internal builds differ.
