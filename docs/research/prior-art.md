# Prior-art facts for a Scion-style design

Read 2026-12-26. `S` = `https://github.com/facebook/sapling/blob/9a6e12f152d6debc0b91c953c54fbdee21ed183c/eden` (Sapling HEAD of 2026-12-25). bonsai.thrift was also read at the article's pinned commit 79071c2; struct fields are the same in both. Nothing here came from memory.

## 1. Bonsai changeset
- Fields, in hash order: `parents` (ordered list), `author`, `author_date?`, `committer?`, `committer_date?`, `message`, `hg_extra`, `file_changes` (sorted map path → change), `snapshot_state?`, `git_extra_headers?`, `git_tree_hash?`, `git_annotated_tag?`, `subtree_changes?`. Reordering fields changes hashes. S/mononoke/mononoke_types/serialization/bonsai.thrift
- `FileChange`: `content_id`, `file_type` (Regular, Executable, Symlink, GitSubmodule), `size`, `copy_from?`, `git_lfs?`. Add and modify are not distinguished. Deletion = map entry with every field absent. Copy = `CopyInfo{file, cs_id}`; `cs_id` must be a parent. Same file.
- Path rule: a deleted path may be a prefix of changed paths (file replaced by directory). No other prefix overlap allowed. Same file.
- Subtree changes: at the pinned commit a shallow `SubtreeCopy` reused the source manifest. HEAD removed it: "Subtree changes never alter the manifest"; file changes carry everything. Same file, both versions.
- A merge changeset must carry a change for every path that differs between its parents; identical entries are inherited. This is not a diff against the first parent (Scion's footnote 1 differs). S/mononoke/manifest/src/derive.rs, S/mononoke/scs/if/source_control.thrift
- Id = Blake2b-256 keyed with `"changeset"` over the Thrift compact serialization. `ContentId` = Blake2b keyed `"content"`. Large files are chunked. S/mononoke/mononoke_types/src/typed_hash.rs, S/mononoke/mononoke_types/src/hash.rs, S/mononoke/docs/2.1-bonsai-data-model.md

## 2. Manifests from changes
- Generic `derive_manifest(parent manifests, changes)`: recurses only along changed paths; identical parent entries are reused; `None` removes leaves; `Some(leaf)` replaces trees at that path; file/dir mix across parents without a change is an error. S/mononoke/manifest/src/derive.rs
- Fsnodes: content-addressed tree. File entry: `content_id`, type, size, sha1, sha256. Directory entry: child id + summary (child and descendant counts, sizes, hashes). Unsharded. S/mononoke/mononoke_types/serialization/fsnodes.thrift
- Unodes: tree with history. `FileUnode{parents, content_id, file_type, path_hash, linknode}`, `ManifestUnode{parents, subentries, linknode}`. S/mononoke/mononoke_types/serialization/unodes.thrift
- Skeleton manifest: names only + summary (counts, max path length, case-conflict flags); id changes only when files are added or removed. V2 is sharded. S/mononoke/mononoke_types/serialization/skeleton_manifest.thrift
- Deleted manifest V2: node `{linknode?, subentries}`. Linknode set = path deleted in that changeset. Derived from parent deleted manifests + unodes + changeset; unchanged single-parent subtrees reused. S/mononoke/derived_data/deleted_manifest/derive.rs
- Sharded maps bound node size for huge directories. S/mononoke/docs/2.3-derived-data.md

## 3. Derived data framework
- Trait `BonsaiDerivable`: `derive_single(ctx, derivation_ctx, bonsai, parents: Vec<Self>, known)`, `derive_batch(bonsais)` (topological order, default sequential, optional gap size), `store_mapping`, `fetch`, `fetch_batch`, associated type `Dependencies`. Blobs must be persisted before `derive_single` returns; mapping is written after. S/mononoke/derived_data/manager/derivable.rs
- Dependencies: BlameV2, Fastlog, DeletedManifests → Unodes. BSSM v3 → SkeletonManifests. Fsnodes, Unodes, SkeletonManifests, ChangesetInfo → none. S/mononoke/mononoke_types/src/derivable_type.rs
- Write path stores only changeset, blobs, VCS mapping, commit-graph row. Lazy: derive on first read, dependencies first. Eager: background workers plus a "warm bookmark cache" keep public bookmarks derived. S/mononoke/docs/2.3-derived-data.md
- Backfill: topological, or slice the graph, derive slice boundaries from a predecessor type (`unsafe_derive_untopologically`), then run slices in parallel. Same doc, derivable.rs.
- Remote derivation service: `derive` returns a token, `poll` checks it; dependency-aware queue; duplicate requests coalesce. Same doc.
- New version = new type. Rederivation uses a mapping-key prefix. Same doc.
- Per-type eager/lazy configuration switch: not found.

## 4. Commit graph
- Row per changeset, `ChangesetEdges`: node `{cs_id, generation, skip_tree_depth, p1_linear_depth}`, `parents`, `merge_ancestor_or_root`, `skip_tree_parent`, `skip_tree_skew_ancestor`, `p1_linear_skew_ancestor`. S/mononoke/repo_attributes/commit_graph/commit_graph_types/src/edges.rs
- generation = max parent generation + 1; roots = 1. `skip_tree_parent` = skip-tree lowest common ancestor of all parents. Skew ancestor = parent, or the parent's skew ancestor's skew ancestor when the two depth gaps are equal. O(log n) jumps is my inference. S/mononoke/repo_attributes/commit_graph/commit_graph/src/core.rs
- `is_ancestor(a, d)`: start frontier {d}, lower it to generation(a) through skip-tree edges, test membership. `common_base(u, v)`: lower both frontiers, jump by skew ancestor while they stay disjoint, return the highest-generation intersection. S/mononoke/repo_attributes/commit_graph/commit_graph/src/lib.rs
- Separate first-parent-linear graph (`p1_linear_graph`) for mainline-only queries. Same file.
- Sapling client: segmented changelog (`IdDag` + `IdMap`). Commits get topologically sorted integer ids. Segment = `(level, low, high, parents)`; level 0 is a linear run; a higher segment covers up to 16 lower ones; max level 4. S/scm/lib/dag/src/iddag.rs
- Sapling states the graph fits in "a few megabytes" and queries cost O(number of merges). https://github.com/facebook/sapling/blob/9a6e12f152d6debc0b91c953c54fbdee21ed183c/website/docs/scale/axes.md
- Segment query algorithms (slides PDF): not opened.

## 5. Blame and path history
- Blame V2 is stored per file unode. `BlameDataV2`: `ranges[{length, csid_index, path_index, origin_offset, parent_offset?, parent_length?, renamed_from_path_index?, parent_index?}]`, `csids` index map (stable along first parents), `paths`. Alternative: `rejected` (TooBig, Binary). S/mononoke/mononoke_types/serialization/blame.thrift
- Built from parent file blames. A copy source replaces the parents. A merge takes each line from the first parent that blames it. The diff step is my inference. S/mononoke/derived_data/blame/derive_v2.rs, S/mononoke/mononoke_types/src/blame_v2.rs
- Fastlog: per unode (file or directory), `FastlogBatch{latest, previous_batches}` of `(cs_id, parent_offsets)` in BFS order. 10 entries in `latest`, 10 previous batches, 110 entries per node. Single-parent update prepends one entry. Deletions are not recorded; history stops at a delete. S/mononoke/mononoke_types/serialization/fastlog.thrift, S/mononoke/mononoke_types/src/fastlog_batch.rs, S/mononoke/derived_data/fastlog/lib.rs

## 6. Lazy checkout
- EdenFS: FUSE on Linux, NFSv3 server on macOS, ProjFS on Windows. S/fs/docs/Overview.md, S/fs/docs/macOS.md
- Non-materialized inode holds only a source-control object id; content is fetched through `ObjectStore`/`BackingStore` on access. Loading a tree gives child names; child inodes are created on access. S/fs/docs/Inodes.md
- Modified file: id dropped, content stored in the per-checkout overlay (`.eden/clients/NAME/local`); parent directories materialize too. Inode numbers are allocated lazily and saved in the overlay. Checkout is O(changes). S/fs/docs/Inodes.md, S/fs/docs/Glossary.md, S/fs/docs/InodeStorage.md
- Tree entries from Mononoke carry size and content hashes, so stat needs no blob. S/fs/docs/Data_Model.md
- ProjFS addresses files by path. First open writes a placeholder, first read hydrates it to NTFS, later reads bypass EdenFS. S/fs/docs/Windows.md
- SLAPI (formerly EdenAPI): HTTP/2, CBOR or JSON. `trees(keys, attributes{manifest_blob, parents, child_metadata, augmented_trees})`, `files(reqs[{key, attrs{content, aux_data}}])`, `history`, `blame`, `commit_graph_segments`, `upload_bonsai_changeset`, `land_stack`. HTTP paths: not opened. S/scm/lib/edenapi/trait/src/api.rs, S/scm/lib/edenapi/types/src/tree.rs, S/mononoke/docs/5.2-mercurial-sapling-support.md
- Git partial clone: `filter` capability; missing objects are fetched from a promisor remote one at a time ("slow"); checkout batch-prefetches blobs; a missing-object fetch sends hashes with no negotiation and receives a packfile; several promisor remotes can act as caches. https://git-scm.com/docs/partial-clone

## 7. Server-side commits and pushrebase
- SCS `repo_create_commit`: `info`, `parents`, `changes: map<path, changed{type?, content, copy_info{path, parent_index}} | deleted>`. `repo_land_stack(bookmark, head, base)`. S/mononoke/scs/if/source_control.thrift
- Pushrebase conflict test: changed paths of the rebased set against changed paths of root..bookmark. Conflict when a path is equal to, or a prefix of, a path on the other side. No file content is compared. Then rewrite changesets with new parents, run hooks, move the bookmark in one transaction, retry if it moved (typically 100 tries). S/mononoke/docs/4.1-pushrebase.md, S/mononoke/features/pushrebase/src/lib.rs
- Current source also has an optional server-side 3-way merge for overlapping files, behind a knob with conflict-count and file-size limits. The doc does not mention it. Same lib.rs.

## 8. Piper/CitC and Jujutsu
- Piper: one repository on Spanner (earlier Bigtable), 10 data centers, Paxos; file-level ACLs; reads and writes logged; commits in one serial order. CitC: cloud workspace + Linux FUSE; only modified files stored (average workspace under 10 files); every write is a snapshot that can be named and restored; build, test and review tools read workspaces. https://cacm.acm.org/research/why-google-stores-billions-of-lines-of-code-in-a-single-repository/
- Piper data model and conflict detection: not found in the paper.
- Jujutsu operation log: each operation points to parent operations and a "view" (heads, bookmarks, working-copy commit per workspace). Content-addressed, written without locks. Divergent heads are 3-way merged on next load. Gives undo and `--at-op`. https://docs.jj-vcs.dev/latest/technical/concurrency/, https://docs.jj-vcs.dev/latest/operation-log/
- First-class conflicts: a commit holds an odd list of trees, A+(C-B)+…, resolved on demand per subtree; rebasing a conflicted commit simplifies algebraically. https://docs.jj-vcs.dev/latest/technical/conflicts/
- Working copy as commit: each command snapshots it first, then updates it; staleness is detected from the recorded operation id. https://docs.jj-vcs.dev/latest/working-copy/

Not checked: segmented-changelog slides, SLAPI HTTP paths, EdenFS source code (docs only), sharded-map internals, Mononoke blobstore and SQL schemas.
