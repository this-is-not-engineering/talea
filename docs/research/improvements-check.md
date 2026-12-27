# Check of three suggested improvements

On 2026-12-26 the last section of `assessment.md` suggested three improvements taken from Mononoke: write a commit-graph row with each changeset, serve the git copy as it is when it is behind instead of answering 503, and keep the replacement of the git copy as a later step. On 2026-12-27 three agents checked them. None saw the others' work. The quotes are from the text they read (commit `3ec5585`), not from the current one.

| Reviewer | Task | Verdicts on suggestions 1, 2, 3 | Findings |
|---|---|---|---|
| Mononoke's source | Read Mononoke's source and say whether each suggestion has a real precedent there | change, change, keep | 3 major, 9 minor |
| Git behaviour | Run stock git 2.43.0 against stand-in servers and measure what each suggestion does to a client | change, change, keep | 4 major, 7 minor |
| Case against | Argue that the three suggestions add work for little, and look for what removes work instead | change, change, drop | 2 major, 8 minor |

## What was done with it

- The section in `assessment.md` was rewritten. It now states the corrections and the outcome for each suggestion.
- Suggestion 1 became a note on the schema: the graph row that `design.md` already writes gets generation, first parent and first-parent depth.
- Suggestion 2 was replaced by a two-phase update of the git copy, recorded in `git-compat.md` under "Keeping the git copy current" and in `../proposal.md`. The three reviewers gave three variants; the one adopted takes the two phases from the git reviewer (git objects before the branch row, the ref right after) and the refusal when behind from the reviewer arguing against. A later review corrected details (`proposal-ci-review.md`).
- Suggestion 3 was dropped as an improvement. It changed nothing.
- Not adopted, kept as options: serving the older position for a bounded time, a `wait_git` flag on `land`, and content merge through `git merge-file`.

## Mononoke's source

### Suggestion 1: change

Precedent is real and transfers: it does not depend on how git is served. But the premise is half wrong. design.md already writes a graph row when a changeset is created; only its content is unspecified and the skip-tree is late. In Mononoke the row is core data, not derived data. A depth number alone does not answer the protected-branch question.

Proposed change:

Say what is in the graph row that design.md section 4 already writes with each changeset: generation, first-parent depth and first parent, as columns of the changeset row, with the other parents of a merge in a second table (Mononoke's `commit_graph_edges` is the template). In Mononoke this row is core data written before the branch moves; here it can also be rebuilt from the changeset rows. The protected-branch check then walks first parents from the new tip down to the old tip's depth, which costs the size of the push. The skew-ancestor columns that make ancestry O(log n) stay in step 5, or are written now for two more row reads.

Evidence:

S = https://github.com/facebook/sapling/blob/43c10c9e1f8ecf586a5c03823fac8185d491b6c3/eden/mononoke (HEAD of 2026-12-26, read from a clone). (a) Write path: S/features/changesets_creation/src/lib.rs:36-136 `save_changesets` puts the changeset blobs, then calls `commit_graph_writer().add_many` in topological order (:133); parents are checked with `commit_graph.exists` (:69), so the row is also the existence index. S/docs/2.3-derived-data.md:23-27 lists 'Commit graph index' under Core Data 'written synchronously'; :45 'Add to commit graph' is step 5 of the write path. Stored per changeset: table `commit_graph_edges`, S/repo_attributes/commit_graph/sql_commit_graph_storage/schemas/sqlite-commit-graph.sql:8-28: cs_id, gen, subtree_source_gen, skip_tree_depth, p1_linear_depth, subtree_source_depth, parent_count, subtree_source_count, p1_parent, merge_ancestor, skip_tree_parent, skip_tree_skew_ancestor, p1_linear_skew_ancestor, subtree_or_merge_ancestor, subtree_source_parent, subtree_source_skew_ancestor; plus `commit_graph_merge_parents` (:30-36) and `commit_graph_subtree_sources` (:38-44). First-parent graph: not separate storage. `p1_linear_graph()` returns the same storage with another edge type (S/repo_attributes/commit_graph/commit_graph/src/lib.rs:148-153; edge type at commit_graph_types/src/edges.rs:644-672). p1_linear_depth = first parent's depth + 1, root = 0 (commit_graph/src/core.rs:50,84). Skew ancestor costs two row reads at write (core.rs:175-216). Users: `commit_linear_history` and `linear_depth` in the service API (S/scs/if/source_control.thrift:289-293; S/mononoke_api/src/changeset.rs:1011-1036), pushrebase (S/features/pushrebase/src/lib.rs:2525-2535). Talea side: design.md:89 'Write the blobs, then the graph row and the tree derived against the parent, then the changeset row last'; :102 'Tree and graph derive inline during creation'; :116 step 5 'Skip-tree commit graph, ancestry'. Inference: 'is the old tip on the new tip's first-parent chain' is a level-ancestor query; with depth and first parent only it is a walk of length depth(new) - depth(old), which is the size of the push; a land builds the chain itself, so the rule holds there by construction.

### Suggestion 2: change

Precedent is real and closer than the text says: Mononoke's own git server reads refs through the warm bookmarks cache scoped to git data, and reads the database for pushes. It transfers only in part. With stock git and git ids handed out before export, a fetch by id fails on a stale copy; a copy per replica breaks consistency; and the suggestion reverses the review's fix (synchronous export) without saying so.

Proposed change:

Treat the git copy as Mononoke's git server treats git data. (1) A git push updates the copy inside the push: its objects are already there, only the ref update remains. (2) A land through the tool API exports after the branch move. While that export is pending, a fetch by branch or tag name is served from the copy as it is: an older, consistent position. (3) A fetch that asks for an id the server knows but the copy does not yet hold waits a short time, then gets 429 with Retry-After (not a stale answer, which would be `not our ref`). (4) A push is advertised only from a copy that is current, as now. (5) The branch-move event is sent after the export, so a CI clone by name gets the commit the event names. (6) Export lag per repository is a metric with an alarm; past a limit, reads get 429 instead of stale data. (7) `land` can wait for the export on request. Condition: one git copy per repository (shared storage), or replicas disagree. Decide this together with review.md's synchronous-export fix and correct proposal.md:87 to match.

Evidence:

(b) S/docs/2.4-storage-architecture.md:319: warm = 'derived data has been derived for the commit that the bookmark points to. This has the effect of delaying visibility of bookmark updates until after data derivation has happened. This delay is typically small (a few seconds)'. Code, S/repo_attributes/bookmarks/warm_bookmarks_cache/src: polling.rs:19 poll every 5 s in the open build (test knob 1000 ms, S/common/mononoke_macros/test_just_knobs/just_knobs.json:231); polling.rs:83-159 for each publishing bookmark whose database position differs from the cached one, run all warmers, then replace the cached position; on failure keep the old position and retry (:139-147). Warmers derive, they do not only wait (warmers.rs:37-39, priority HIGH). Readers get the cached position (lib.rs:851-864). Staleness metric `max_staleness_secs` (lib.rs:147; polling.rs:38-57). At start it rewinds through the bookmark log to the newest warm entry, up to 10,000 entries (lib.rs:1395), else returns the current unwarmed value (lib.rs:1324); a new bookmark with no warm entry is not listed. Types waited for: all enabled types not excluded (lib.rs:394-402, :459), or hg set (:404-419), or git set = MappedGitCommitId + RootGitDeltaManifestV2Id + public phase (:421-435); GitDeltaManifestsV3 has no warmer (:569). Git: S/servers/git/git_server/src/main.rs:297-300 `derived_data: BookmarkCacheDerivedData::GitOnly, // Although derivation is already done at push time, commits landed through SCS still need WBC`; mapping to git warmers at S/repo_factory/src/lib.rs:1914-1916. ls-refs and fetch use `RefsSource::WarmBookmarksCache` by default, 'these bookmarks can be stale' (S/git/protocol/src/types.rs:262-275; S/servers/git/git_server/src/command/ls_refs.rs:94-98; command/fetch.rs:360-363); header `x-git-bypass-bookmark-cache` reads a database follower (model/pushvars.rs:17). Push advertisement uses `DatabaseMaster`: 'For write advertisement, we need to use the latest state of refs' (types.rs:373-381). A push waits for the cache only on request: header `x-git-read-after-write-consistency` (pushvars.rs:13,56-60; service/bookmark_mover.rs:416-419; S/git/protocol/src/bookmarks_provider.rs:137-150). A git push derives delta manifests inside the push (service/uploader.rs:445-448), although S/docs/5.1-git-support.md:128 says asynchronously. Commit not ready at fetch: derived inline, request waits, no error (S/git/protocol/src/mapping.rs:185-200; S/git/git_types/src/delta_manifest_ops.rs:34-46,63-80). Talea side: git-compat/review.md:24 a fetch for a commit the copy lacks answers `ERR upload-pack: not our ref`; :49 git id derived at changeset creation; :115 and :169 fix = export inside the ref move, delete the 2 s gate; ../proposal.md:87 still describes an exporter after the move, 2 s wait, then 503. Git client: retries are off by default and cover 429 only (https://raw.githubusercontent.com/git/git/master/Documentation/config/http.adoc, `http.maxRetries`, `http.retryStatusCodes`; added in 2.54, https://raw.githubusercontent.com/git/git/master/Documentation/RelNotes/2.54.0.adoc:107).

### Suggestion 3: keep

Precedent is real: Mononoke serves git from its one blobstore with its own server and no git process. It supports the suggestion's caution more than the text says: Mononoke's equivalent is about 17,000 lines of Rust on top of library crates, against 6,700 estimated here. Keeping the mirror replaceable only needs ids that do not depend on the copy, which git-compat.md already requires.

Evidence:

(c) S/docs/5.1-git-support.md:20-30 own server at `servers/git/git_server/` with `git/protocol/`, `git/packfile/`, `git/packetline/`; no second repository and no git process: a search for `Command::new` in servers/git and git/{protocol,packfile,git_types} finds none. Protocol v2 by default with `ls-refs=unborn`, `fetch=shallow wait-for-done filter`, `ref-in-want`; v1 behind a switch; receive-pack advertises `report-status atomic delete-refs quiet ofs-delta` (S/servers/git/git_server/src/read/capability_advertisement.rs:44-67). Packs: stream of stored git objects plus precomputed delta entries (S/git/protocol/src/generator.rs:487-721, :966); deltas are derived data per changeset, each changed object against the object at the same path in a parent tree, computed with git's own `diff-delta.c` vendored through FFI and kept only if smaller than the zlib-compressed object (S/git/git_types/src/derive_delta_manifest_v2.rs:235-360; S/third_party/git_delta/original_sources/diff-delta.c). No delta search at fetch time. Full clones can use pre-built bundles (docs/5.1:130-132). Git commit and tree objects are stored in the blobstore, as pushed or derived (S/git/git_types/src/derive_commit.rs:116-191, `extra_headers: Vec::new()` at :187; S/git/git_types/src/store.rs:33-35); file contents are shared (docs/5.1:85). Size, counted with wc on the checkout, files named *test* and trailing `mod tests` blocks left out: git_server 7,346; git/protocol 4,094; git/packfile 539; git/packetline 224; git/git_types 4,975; sum 17,178. Around it: git/import_tools 3,788 (used by push), repo_attributes/bonsai_git_mapping 1,630, git/bundle_uri 599, diff-delta.c 496. All .rs under servers/git and git, tests included: 34,583. Not counted: gix-object, gix-pack, gix-hash, gix-packetline, gix-transport crates it depends on (Cargo.toml files of those directories). Talea side: git-compat.md:13 'about 6,700 lines ... switching changes no id'; git-compat/design-front-end.md:64 same delta idea (previous blob at the same path), :119 probe 150 MiB against 11 MiB without git's delta search. Inference: the 6,700-line estimate is low by a factor of two or more.

### Findings

- **major**: "`design.md` puts the commit graph in a late step. (short form: "The design leaves it to a late step.")"
  - Problem: design.md already writes a graph row when a changeset is created. Only the skip-tree and the `ancestry` tool are late. What is missing is the content of the row; storage.md's list of tables has no graph table either.
  - Evidence: design.md:89 'Write the blobs, then the graph row and the tree derived against the parent, then the changeset row last.'; :102 'Tree and graph derive inline during creation.'; :116 '5. Skip-tree commit graph, ancestry, path history, blame.'; storage.md:9 table list.
  - Fix: design.md already writes a graph row with each changeset but does not say what it holds. Fix its content now, as Mononoke does: generation, first-parent depth, first parent. The skip-tree columns can stay in step 5.
- **major**: "So the refusal in version 1 when both sides changed one file is what Mononoke does in production, and content merge is not a gap against it."
  - Problem: Not supported by the source. Mononoke's land path has a server-side three-way text merge for paths changed on both sides, behind a per-repository switch with a per-request override. The production value of the switch is not published. prior-art.md:56 records the merge; the assessment drops it.
  - Evidence: S/features/pushrebase/src/lib.rs:154-156 (`three_way_merge` imports), :2186-2204 (switch `scm/mononoke:pushrebase_enable_merge_resolution`, limits `pushrebase_max_merge_conflicts`, `pushrebase_max_merge_file_size`); S/scs/if/source_control.thrift:1423-1430 ('the repo's `pushrebase_enable_merge_resolution` knob, the same one that governs merge resolution at land time'), :2880-2883 `merged_paths`; test defaults S/common/mononoke_macros/test_just_knobs/just_knobs.json:103 false, :300-301 10 conflicts and 10485760 bytes. Documented rule: S/docs/4.1-pushrebase.md:92. prior-art.md:56.
  - Fix: Mononoke's documented rule is the same refusal: a path changed on both sides is a conflict and contents are not compared. Its current source also has a server-side three-way merge for such paths behind a per-repository switch (off in its test defaults; the production setting is not published). Version 1 equals Mononoke with the switch off. Content merge is something Mononoke has since built, so it remains a gap.
- **major**: "When the copy is behind, serve it as it is instead of answering 503 ... A git client accepts a branch that is a second old and does not accept an error."
  - Problem: True for a fetch by branch or tag name only. Talea gives out the git id when the changeset is created, so CI can ask for an id the copy does not hold yet; stock upload-pack then answers `not our ref`, an error with no retry hint. Mononoke cannot hit this case: a git id exists only after derivation, and a fetch that needs missing git data derives it inline. The text also does not say that it reverses the review's fix (export inside the ref move), and it needs one copy per repository.
  - Evidence: git-compat/review.md:24, :49, :115, :169; ../proposal.md:87. S/git/protocol/src/mapping.rs:185-200; S/git/git_types/src/delta_manifest_ops.rs:34-46,63-80.
  - Fix: When an export is pending, serve a fetch by name from the copy as it is. A fetch that names an id the server knows but the copy lacks waits briefly, then gets 429 with Retry-After. See the corrected design under suggestion 2.
- **minor**: "Mononoke keeps its public bookmarks derived with a "warm bookmark cache", which is the same idea."
  - Problem: Right, but imprecise and understated. The cache does not only keep bookmarks derived: it hides a bookmark move from readers until the data for the new position exists, so readers see the older position. Mononoke's git server reads its refs through it, scoped to git data. Pushes read the database, not the cache.
  - Evidence: S/docs/2.4-storage-architecture.md:319; S/servers/git/git_server/src/main.rs:297-300; S/git/protocol/src/types.rs:262-275, :373-381; S/repo_attributes/bookmarks/warm_bookmarks_cache/src/polling.rs:83-159.
  - Fix: Mononoke's "warm bookmarks cache" shows readers a branch move only after the derived data for the new position exists; until then they see the older position. Its git server lists refs from that cache, scoped to git commits and delta manifests, and reads the database for pushes. This is the same idea.
- **minor**: "with the position on the first-parent line (its `p1_linear_graph`)"
  - Problem: `p1_linear_graph` is not a stored graph. It is a view over the same rows; the stored position is the column `p1_linear_depth`, with `p1_linear_skew_ancestor` for jumps. prior-art.md:34 says 'Separate first-parent-linear graph', which is the same overstatement.
  - Evidence: S/repo_attributes/commit_graph/commit_graph/src/lib.rs:148-153; S/repo_attributes/commit_graph/commit_graph_types/src/edges.rs:644-672; schema sqlite-commit-graph.sql:15,23.
  - Fix: with the depth on the first-parent line (the column `p1_linear_depth`, read through the view `p1_linear_graph`)
- **minor**: "One row per changeset at write time is cheap, and it is derived data that can be rebuilt."
  - Problem: In Mononoke the commit-graph row is core data, written synchronously, and it is the record that a changeset exists in the repository. Calling it derived data weakens the precedent. It can be rebuilt in Talea because the changeset rows hold the parents.
  - Evidence: S/docs/2.3-derived-data.md:23-27; S/features/changesets_creation/src/lib.rs:69,133.
  - Fix: One row per changeset at write time is cheap. Mononoke treats it as core data; here it can also be rebuilt from the changeset rows.
- **minor**: "The rule for protected branches and the `history` tool ask exactly that question."
  - Problem: Overstated. A depth alone does not say whether the old tip is on the new tip's first-parent chain: that needs a walk down to the old tip's depth, or skew pointers. `history` is a first-parent log and needs only the first parent of each changeset, unless pages are addressed by offset.
  - Evidence: S/repo_attributes/commit_graph/commit_graph/src/core.rs:219-230 (level ancestor by depth); S/scs/if/source_control.thrift:289-293 (`linear_depth` used as `skip` for `commit_linear_history`); mcp-surface.md:39 ('first-parent log').
  - Fix: The protected-branch rule needs the first-parent depth plus a walk of first parents (the size of the push). The `history` tool needs it only to jump to a page by offset, as Mononoke's `commit_linear_history` does.
- **minor**: "A Mononoke merge changeset carries every path that differs between its parents."
  - Problem: Too wide. A path present in only one parent is inherited without a change. A change is required only where the parents that have the path disagree.
  - Evidence: S/scs/if/source_control.thrift:1237-1241 ('1. All files that are present in at least one parent are in the pre-changes merge 2. Paths which differ between the parents they are present in are conflicted'); S/manifest/src/derive.rs:233-236.
  - Fix: A Mononoke merge changeset carries a change for every path on which the parents that have it disagree; a path present in one parent only is inherited.
- **minor**: "Mononoke serves git clients with its own protocol server, from the one store. Talea keeps a git copy and lets stock git serve it: far less code, one more copy."
  - Problem: Correct on the server and the single blobstore. But Mononoke also stores git-format data there: commit and tree objects (as pushed, or derived), delta manifests, optional pack items. Only file contents are shared. So Talea's copy adds a second copy of file contents and a second place for refs, not the only git-format data.
  - Evidence: S/docs/5.1-git-support.md:54-64, :85, :116-126; S/git/git_types/src/derive_commit.rs:180-191; S/git/git_types/src/store.rs:33-35, :230-232.
  - Fix: Mononoke serves git clients with its own protocol server (about 17,000 lines of Rust) from its one blobstore, where it also keeps git commits, trees and precomputed deltas as derived data. Talea keeps a full git copy, file contents included, and lets stock git serve it: far less code, a second copy of contents and of refs.
- **minor**: "Not checked: Mononoke's blobstore and SQL schemas, and how its git server handles a bookmark whose derived data is not ready."
  - Problem: The second item is now checked, and the commit-graph SQL schema was read.
  - Evidence: S/servers/git/git_server/src/main.rs:297-300; S/git/protocol/src/types.rs:262-275; S/git/protocol/src/mapping.rs:185-200; S/repo_attributes/commit_graph/sql_commit_graph_storage/schemas/sqlite-commit-graph.sql.
  - Fix: Checked: the git server lists a ref at the last position whose git commit and delta manifest exist (warm bookmarks cache, git scope); a new ref is not listed until then; a fetch that meets a commit without git data derives it inline. Still not checked: the blobstore and the other SQL schemas.
- **minor**: "`changeset_create` and `land` match its `repo_create_commit` and `repo_land_stack`."
  - Problem: They correspond; they are not the same shape. `repo_create_commit` takes the whole new content of each path (bytes or a content id), a file type that defaults to the parent's, and copy information; it has no edit list. `repo_land_stack` takes bookmark, head and base (the merge base, required) and reports a conflict as an exception. The API also has `repo_create_stack`, `repo_rebase_stack` and `repo_check_rebase_conflicts`.
  - Evidence: S/scs/if/source_control.thrift:1124-1175, :1229-1263, :1389-1420, :4249-4358.
  - Fix: `changeset_create` and `land` correspond to its `repo_create_commit` (whole file contents, no edit list) and `repo_land_stack` (bookmark, head, base).
- **minor**: "Taken from Mononoke / Different on purpose: the bullets not listed in other findings"
  - Problem: No problem found. Confirmed: Bonsai shape; trees, history and blame as derived data; conflict = same path or one path a prefix of the other, no content compared in the documented rule; branch move by compare-and-swap in one transaction, 100 attempts; ids Blake2b over Thrift compact; own git server.
  - Evidence: S/docs/2.3-derived-data.md:29-33; S/docs/4.1-pushrebase.md:48-51, :86, :92; S/mononoke_types/src/path.rs:1168 `find_path_conflicts`; S/features/pushrebase/src/lib.rs:177 (`MAX_REBASE_ATTEMPTS = 100`), :4821-4858 (`txn.update(bookmark, new_value, old_value, ...)`); S/docs/2.1-bonsai-data-model.md:88-93. Bonsai fields taken from prior-art.md:6-7, not read again.
  - Fix: None.

### Improvements the reviewer says were missed

- Split by door, as Mononoke does: synchronous on the git door, asynchronous with stale reads for the other door. A git push has already put its objects in the copy, so only the ref update remains inside the push. A land through the tool API exports after the move.
  - Why: It removes the conflict between the review's fix (export inside every ref move) and suggestion 2 (async, stale reads). Lands by agents do not pay the export cost; git users never see their own push missing.
  - Evidence: S/servers/git/git_server/src/main.rs:299 'Although derivation is already done at push time, commits landed through SCS still need WBC'; S/servers/git/git_server/src/service/uploader.rs:445-448. git-compat/review.md:115.
- Where an error answer remains (id not exported yet, lag past the limit, secret removal), answer 429 with Retry-After, not 503.
  - Why: Stock git can be told to retry 429 on info/refs and upload-pack requests and honours Retry-After; 503 is not in its default list. Retries are off by default, and git 2.43 (the probed client) has none, so this helps newer clients only.
  - Evidence: https://raw.githubusercontent.com/git/git/master/Documentation/config/http.adoc: `http.maxRetries` default 0, 'Retries apply to HTTP GET requests and read-only smart-HTTP POST requests (`git-upload-pack` ...)', `http.retryStatusCodes` 'Defaults to `429`', 'Service providers are expected to return HTTP 429 when rate-limiting or overloaded'. https://raw.githubusercontent.com/git/git/master/Documentation/RelNotes/2.54.0.adoc:107.
- Add an opt-in read-after-write wait and a bypass, both taken from Mononoke: `land(..., wait_git: true)` returns after the export; a request flag reads the native refs and fails if the copy is behind.
  - Why: An agent that lands and then runs `git pull`, or CI that must see the newest commit, needs a way to ask for freshness without making every land wait.
  - Evidence: S/servers/git/git_server/src/model/pushvars.rs:13 `x-git-read-after-write-consistency`, :17 `x-git-bypass-bookmark-cache`; S/servers/git/git_server/src/service/bookmark_mover.rs:416-419; S/git/protocol/src/bookmarks_provider.rs:137-150.
- Export lag per repository as a metric with an alarm and a hard limit.
  - Why: Mononoke serves the old position for as long as warming fails and only reports it. review.md:115 names the same risk here: a stopped exporter lets the git view drift without limit.
  - Evidence: S/repo_attributes/bookmarks/warm_bookmarks_cache/src/lib.rs:147 `max_staleness_secs`; polling.rs:38-57, :139-147.
- Shape the planned dry-run of `land` on `repo_check_rebase_conflicts`: the conflict is a normal result, the status is CLEAN, CONFLICT or ALREADY_LANDED, and the result carries the resolved target id to reuse in the real call.
  - Why: design.md:52 lists a dry-run flag on `land` with no result shape. The Mononoke comment states the limit: 'Advisory only: the target may move between the check and the land.'
  - Evidence: S/scs/if/source_control.thrift:1463-1488, :2903-2920, :4345-4358.
- If the own protocol server is ever built, cost it against Mononoke's parts: protocol v2 only, deltas precomputed per changeset against the same path in the parent, bundles for full clones. Mononoke calls git's C `diff-delta.c` through FFI; Talea builds with CGO_ENABLED=0, so the delta encoder must be ported to Go.
  - Why: The 6,700-line estimate contains a delta encoder and no bundle path. Mononoke needed about 17,000 lines plus libraries for the same job.
  - Evidence: S/third_party/git_delta/ffi/bridge.c, original_sources/diff-delta.c (496 lines); S/git/git_types/src/derive_delta_manifest_v2.rs:334-360; S/docs/5.1-git-support.md:130-132; storage.md:10 (CGO_ENABLED=0); git-compat/design-front-end.md:64, :93.
- The changeset id covers parents and file changes; trees are derived data outside that hash.
  - Why: The same holds for the Talea design: the id hashes parents and changes, and trees are derived (design.md:78-79).
  - Evidence: S/docs/2.1-bonsai-data-model.md:13, :19, :88-93.

### Not checked

- S in this report = https://github.com/facebook/sapling/blob/43c10c9e1f8ecf586a5c03823fac8185d491b6c3/eden/mononoke. Read from a shallow blobless clone at scratch/mononoke-check/src/sapling, not from prior-art.md's commit 9a6e12f (one day older).
- Nothing was built or run. No Mononoke test, no git client probe. The `not our ref` behaviour of stock upload-pack is taken from review.md:24, not reproduced.
- Production values of Mononoke's runtime switches: merge resolution at land, cache poll interval inside Meta, protocol v1. Only the test defaults file was read.
- Meta-internal code that the open tree lacks: the bookmark service, the event-router mode of the warm bookmarks cache (files under `facebook/`).
- Whether Mononoke sends its branch-move events before or after derivation (`repo_event_publisher` was not read). The 'event after export' part of suggestion 2 has no checked Mononoke precedent.
- Line counts of the gix crates Mononoke uses and of the smaller git facets (git_symbolic_refs, bonsai_tag_mapping, bonsai_blob_mapping, git_ref_content_mapping, git_source_of_truth). The 17,178 figure leaves them out and cuts test modules with a simple awk rule.
- Git over SSH in Mononoke.
- The claim 'not supported outside Meta' (assessment.md:103): the README read here says only that the GitHub version omits functions, including Thrift APIs.
- bonsai.thrift was not read again; Bonsai fields come from prior-art.md.
- Callers of the first-parent graph outside the directories checked out (docs, git, servers/git, commit_graph, bookmarks, pushrebase, changesets_creation, mononoke_api/src, manifest/src, scs/if).
- Git release notes 2.63 and 2.82 could not be fetched (rate limit); only 2.54 was found to mention 429. The version that added `http.retryStatusCodes` is not checked.

## Git behaviour

### Suggestion 1: change

Row at write time is right. Three corrections. (a) Premise half wrong: design.md already writes a graph row inline at creation; only the skip-tree graph is late; proposal.md plan names no graph row at all. So the work is to specify the row, not to move it. (b) Two integers are enough now: gen and p1_depth. Skip pointers are not needed by the protected-branch rule and not by history paging. They are derived, not hashed, so a later backfill changes no id. (c) Without p1_depth a refused push (diverged or forced) walks to the root; that is the case the row must fix, and a walk limited to the pushed commits does not cover it.

Proposed change:

Row, derived, rebuildable, keyed by changeset id (a function of the graph only, so forks share it: inference), written in the changeset's transaction:
cs_graph(cs_id BLOB PRIMARY KEY, gen INTEGER NOT NULL /* 1+max(gen of parents), root 1 */, p1 BLOB /* first parent, if not already a column */, p1_depth INTEGER NOT NULL /* 1+p1_depth(p1), root 1 */). Later by backfill: p1_skip BLOB, p1_skip_depth INTEGER (Mononoke's rule: skip = parent, or parent.skip.skip when the two depth gaps are equal).
Protected-branch rule: if p1_depth(new) < p1_depth(old) refuse, O(1). Else follow p1 from new for p1_depth(new)-p1_depth(old) steps in one recursive query and compare with old. Cost = first-parent commits pushed. Run it before taking the ref lock.
No check needed for a rebasing land: the new tip is built on the old tip (inference).
A walk limited to the pushed commits is not enough: `git push origin feature:main` moves main to an existing commit with zero new commits, and a forced or diverged push leaves the pushed set at once.
Cost per changeset: parents' rows are read anyway to validate; plus two integers. Import of 1M commits: parents-first order (the importer already uses rev-list --reverse --topo-order, design-mirror.md:25), about 27 s and 9 MB extra against 1.2-2.6 h of export (git-compat.md:78).
Callers that need gen from day one: any full-graph is_ancestor, first the path-rule fix 'another parent that is already an ancestor of a protected ref' (git-compat.md:47). Callers that need skip pointers, all later: `ancestry` (design.md:52), merge base for content merge, ahead/behind and 'which branches contain X' in a forge, the n-th mainline commit for bisect or auto-revert, deep page jumps in history.
`history` without a path is a linear walk of `limit` rows from the cursor and needs no index; with a path it needs path history, not this row (inference).

Evidence:

Docs: design.md:89 ('then the graph row and the tree'), :102 ('Tree and graph derive inline during creation'), :116 (step 5 'Skip-tree commit graph'); ../proposal.md:118 (step 6 'indexes for blame and history', no graph row). Mononoke row, opened now: https://raw.githubusercontent.com/facebook/sapling/9a6e12f152d6debc0b91c953c54fbdee21ed183c/eden/mononoke/repo_attributes/commit_graph/commit_graph_types/src/edges.rs :23-39 (generation, skip_tree_depth, p1_linear_depth), :148-166 (merge_ancestor_or_root, skip_tree_parent, skip_tree_skew_ancestor, p1_linear_skew_ancestor); .../commit_graph/src/core.rs:130 (generation = max parent + 1), :181-214 (skew rule); its git push writes the graph before the ref: .../docs/5.1-git-support.md:226-228. Git, opened now: merge-base has --is-ancestor only, no first-parent form (https://raw.githubusercontent.com/git/git/master/Documentation/git-merge-base.adoc:14,55; installed `git merge-base -h`); --first-parent is a walk option (.../rev-list-options.adoc:133-135); commit-graph stores per commit root tree, date, parents, generation (topological level v1, corrected commit date v2), optional changed-path Bloom filters; generation only proves 'cannot reach' (.../technical/commit-graph.adoc:41-44, :69-79; .../gitformat-commit-graph.adoc:96-103). No first-parent position, no skip pointers. Probes, git 2.43.0, 1M linear commits (scratch/s12-git-behaviour/big.git): rev-list --first-parent --count 4.6 s, 1.7 s with commit-graph (60 MB, 8.7 s to write); is-ancestor(root, tip) 4.9 s / 1.76 s; negative is-ancestor 4.9 s / 0.005 s; stock-git form of the rule (`git rev-list --first-parent OLD..NEW | tail -1`, then its ^1 == OLD; correct on ordinary, merge-with-p1=old, foxtrot, diverged in scratch/s12-git-behaviour/fox) costs 5.1 s / 1.4 s on a push diverged at the root. SQL probe (scratch/s12-git-behaviour/bin/graph_probe.py, C SQLite via Python, 1M rows, 833k on the first-parent line): build 27 s = 27 us/row including <=3 point reads; 132 B/row with skip columns, 89 B/row with gen+p1_depth, 80 B/row for id+p1 alone, so gen+p1_depth cost 9 B/row and the skip pointer 43 B/row. Walk in one recursive query: 100 steps 0.38 ms, 10k 26 ms, 100k 256 ms, 833k 2.2 s (2.6 us/step); skip pointers <=36 hops, <=0.25 ms. modernc SQLite is 1.3-2.0x slower (storage.md:10); PostgreSQL not measured.

### Suggestion 2: change

Core claim holds: within a bound a stale ref is harmless and a 503 is a hard failure. As written it is unsafe in four ways. (1) 'Pushes wait for catch-up' does not close the refusal loop. (2) Stale has no meaning for a request by commit id: the client gets a fatal error, and common CI fetches by id. (3) No bound: a stopped exporter serves an old tree for ever, silently. (4) The Mononoke parallel is partial: its git server derives git objects at read time from the one store; a stock upload-pack copy cannot. Also the baseline is unsettled: the docs disagree whether export is asynchronous or inside the ref move; if objects and ref are both written inside the move, lag is milliseconds and every remaining 'behind' state is a fault where 503 is right.

Proposed change:

Update the copy in two phases and serve stale refs only inside stated limits.
Write path, git-enabled repository: (1) write the git objects of the new changesets into the copy before the ref row commits (idempotent; a push already put them there); (2) commit the ref row; (3) `git update-ref <ref> <new> <old>` in ref-row order; (4) then reply, then send the event with seq and git_sha. If (3) fails or the process dies, mark the repository behind and reconcile in the background.
Invariants:
I1 Objects before names: a ref row never reaches a changeset whose git objects are not in the copy. A fetch by id of a landed commit then always works, even while the ref lags.
I2 Refs monotone: only the exporter writes copy refs, in sequence order with the old value; one serving copy per repository; a rebuilt or seeded copy is not served until it equals the rows.
I3 Announce after the ref is exported: push `ok`, push `ng <ref> fetch first`, the land result, the branch-move event.
I4 Every git-door move is a compare-and-swap on the old id the client sent, force and delete included. A stale advertisement makes that id outdated more often.
I5 Bounded and visible: lag = age of the oldest ref row not yet in the copy; export it as a metric.
I6 Removal is never served stale.
Read handler: copy equals rows: serve. Behind: wait up to W = 2 s (already in proposal.md:87). Still behind: serve stale if the exporter is running and lag <= L; otherwise refuse.
Push: gate at GET info/refs?service=git-receive-pack, wait up to W, then refuse there. Never refuse on the POST. In proc-receive, on a lost compare-and-swap, wait until the copy holds the winner, then `ng <ref> fetch first`; on timeout `ng <ref> git copy is behind, retry` (not 'fetch first'). The gate alone leaves the race between advertisement and compare-and-swap; the wait in the hook is what closes the loop.
Read-your-writes: land runs phase 3 inline and returns `git_ref_exported: true|false` after a bounded wait; with I1 and I3 an immediate `git fetch` and a CI job started from the event both find the commit, by name and by id.
Refuse (503 or 429, with Retry-After and a text/plain body, at info/refs) when: a secret is being removed (and the old directory is gone, not only hidden); the exporter stopped on an id mismatch; lag > L, with 'far' measured in time, not commits, L about 30 s to start and set from the step-2 export measurement (inference: above p99 export time, inside the 20-40 s retry span of actions/checkout); the copy is absent, importing, rebuilding or never fully exported (an empty copy would clone as an empty repository, exit 0); a wanted id exists natively but not in the copy after W (only if I1 is broken).
Event after export ties event delivery to the exporter; the L alarm is what keeps that from stalling silently.

Evidence:

Probes, git 2.43.0, bare repo behind git http-backend (scratch/s12-git-behaviour/bin/srv.py, hook stand-in scratch/s12-git-behaviour/bin/proc-receive).
503 on GET info/refs, clone, fetch and push alike: `remote: <text/plain body>` then `fatal: unable to access '<url>': The requested URL returned error: 503`, exit 128, one request in the server log, Retry-After ignored. 429 gives the same on 2.43.
503 on POST git-upload-pack: `error: RPC failed; HTTP 503 curl 22 ...` then `fatal: expected flush after ref listing` (v2) or `fatal: the remote end hung up unexpectedly` (v0), exit 128, body not shown.
503 on POST git-receive-pack: `error: RPC failed; HTTP 503 ...`, `send-pack: unexpected disconnect while reading sideband packet`, `fatal: the remote end hung up unexpectedly`, then `Everything up-to-date`, exit 1; server ref did not move.
Retries: git master has http.maxRetries (default 0 = off), http.retryAfter, http.retryStatusCodes (default 429 only), for GET and upload-pack POST only (https://raw.githubusercontent.com/git/git/master/Documentation/config/http.adoc:338-402; added in 2.54.0, .../RelNotes/2.54.0.adoc:107). actions/checkout 7.0.1 wraps fetch in 3 attempts with a random 10-20 s wait and fetches `+<commit>:refs/remotes/origin/<branch>` with protocol v2 (https://raw.githubusercontent.com/actions/checkout/main/src/retry-helper.ts:3-5, .../git-command-manager.ts:285-317, .../ref-helper.ts:98-101). GitLab Runner: GET_SOURCES_ATTEMPTS, 'The default is one single attempt' (https://gitlab.com/gitlab-org/gitlab/-/raw/master/doc/ci/runners/configure_runners.md:1072-1076).
Served tip one commit behind: clone gets A, exit 0; after catch-up `git pull` prints `43be8a3..3b0d58f main -> origin/main`, fast-forward. Clean.
Rewind (client already holds B, copy serves A): `+ 3b0d58f...43be8a3 main -> origin/main (forced update)`, status `[ahead 1]`, pull `Already up to date.`
Fetch by id the copy lacks: `fatal: remote error: upload-pack: not our ref <id>`, exit 128 (HTTP 200); v0 client: `error: Server does not allow request for unadvertised object <id>`, exit 128. Depth-1 fetch by branch name: exit 0 with the old commit, silently.
Objects present, ref still behind: `git fetch --depth=1 origin +<B>:refs/remotes/origin/main` succeeds (v2) while ls-remote still shows A.
Loop L1 (copy=A, native=B, client pushes C on A, hook loses the compare-and-swap and answers at once): `! [rejected] main -> main (fetch first)`; `git pull --rebase`: `Current branch main is up to date.`; push: same refusal. With the design's reason string `stale` (design-mirror.md:52): `! [remote rejected] main -> main (stale)`, no hint. Loop L2 (fresh receive-pack advertisement, stale upload-pack): same loop, refused in the client, no POST sent. Fix L3 (hook waits until the copy holds the winner, then answers `ng <ref> fetch first`): pull --rebase gets B, second push `3b0d58f..7ccbf5d main -> main`.
A handler that holds info/refs 4 s: git waits, exit 0; git has no default low-speed abort (http.adoc:312-316).
Mononoke, opened now: cache get: 'The requested changeset is guaranteed to have the necessary derived data available', scope GitOnly exists, `sync` 'Awaits the completion of any ongoing update' (https://raw.githubusercontent.com/facebook/sapling/9a6e12f152d6debc0b91c953c54fbdee21ed183c/eden/mononoke/repo_attributes/bookmarks/bookmarks_cache/src/lib.rs:34-35, :45-46, :56-58); metric max_staleness_secs and init mode 'Rewind each bookmark until a warm changeset is found' (.../warm_bookmarks_cache/src/lib.rs:147, :336); git commits are derived data computed 'asynchronously off the critical write path', push is confirmed before derivation is queued, clone derives at read time (.../docs/5.1-git-support.md:54, :128, :211, :228-229).
Docs disagree on export timing: asynchronous in git-compat/design-mirror.md:13, :22 and ../proposal.md:87; inside the ref move in git-compat/review.md:115, :173; git-compat.md:66 says 'kept at each ref move' and :78 lists that cost as not checked.

### Suggestion 3: keep

No probe argues for replacing the copy now. One cost of the copy did show: stock upload-pack cannot derive at read time, so a lagging copy fails fetch-by-id where Mononoke's one-store git server would derive on demand. Invariant I1 (objects before names) covers that without new protocol code. Stock upload-pack v2 serving any object in the directory by id is what makes I1 work, and it is also why the want check must stay.

Evidence:

Probe: copy ref at A, object B present, `git fetch --depth=1 origin +<B>:refs/remotes/origin/main` succeeded (git 2.43.0, protocol v2). Mononoke clone path derives git commits and trees at read time: https://raw.githubusercontent.com/facebook/sapling/9a6e12f152d6debc0b91c953c54fbdee21ed183c/eden/mononoke/docs/5.1-git-support.md:211-212. Want check: git-compat.md:39.

### Findings

- **major**: "Pushes still wait for catch-up."
  - Problem: Does not close the refusal loop. With copy=A and native=B, a push built on A loses the compare-and-swap; the client is told to fetch; the fetch returns A; the next push is refused again. A wait before receive-pack only narrows the window: a land between advertisement and compare-and-swap reopens it. With a stopped exporter the loop never ends.
  - Evidence: Probe L1 (git 2.43.0, scratch/s12-git-behaviour/bin/proc-receive): push `! [rejected] main -> main (fetch first)`, `git pull --rebase` `Current branch main is up to date.`, push refused again. Probe L3: hook waits for the copy to hold the winner before `ng`, then pull --rebase and push succeed. Same loop described, not run, in git-compat/review.md:23.
  - Fix: Wait in two places: at GET info/refs for receive-pack (bounded, refuse there on timeout) and in proc-receive after a lost compare-and-swap, before `ng <ref> fetch first`. On timeout answer a busy reason, never 'fetch first'. design-mirror.md:56 has the wait only for the success reply.
- **major**: "When the copy is behind, serve it as it is instead of answering 503"
  - Problem: Covers refs only. A request by commit id for an object the copy lacks is not served stale: it fails, with exit 128. Event-driven CI fetches by id. A job that fetches by branch name gets the old commit with exit 0 and can report on the wrong commit.
  - Evidence: Probe: `fatal: remote error: upload-pack: not our ref 3b0d58f...`, exit 128; depth-1 fetch of refs/heads/main returned A, exit 0. actions/checkout fetches `+${commit}:refs/remotes/origin/${branch}`: https://raw.githubusercontent.com/actions/checkout/main/src/ref-helper.ts:98-101.
  - Fix: Invariant I1: git objects into the copy before the ref row commits. Probe shows fetch by id then works while the ref is still behind. Event only after the ref is exported.
- **major**: "Treat the git copy as one more kind of derived data."
  - Problem: No bound on staleness. When the exporter stops on an id mismatch, native lands continue and git readers get an ever older tree with exit 0 and no signal. 503 is loud; stale is silent.
  - Evidence: git-compat/review.md:115 ('the git view drifts without limit'); git-compat/design-mirror.md:21 (exporter stops the repository on mismatch), :99 (risk 2). Mononoke measures it: max_staleness_secs, https://raw.githubusercontent.com/facebook/sapling/9a6e12f152d6debc0b91c953c54fbdee21ed183c/eden/mononoke/repo_attributes/bookmarks/warm_bookmarks_cache/src/lib.rs:147.
  - Fix: Serve stale only while the exporter runs and the oldest unexported ref move is younger than L (time, about 30 s to start). Otherwise refuse with Retry-After. Export the lag as a metric.
- **major**: "serve what is there ... A push still waits for the copy to catch up"
  - Problem: Judged against a baseline the documents do not agree on. If the copy is updated inside the ref move (objects before the row, update-ref right after), lag is milliseconds, the 2 s wait covers it, and every other 'behind' state is a fault where refusing is right. Stale serving then buys little. It matters only with an asynchronous exporter.
  - Evidence: Asynchronous: git-compat/design-mirror.md:13, :22; ../proposal.md:87. Inside the move: git-compat/review.md:115, :173, :184 ('export before acknowledging'). Unclear: git-compat.md:39, :66, :78.
  - Fix: Settle it first. Recommended: objects synchronous before the ref row, ref update after it (may lag), stale refs within L. Cost of the synchronous object write is unmeasured (git-compat.md:78).
- **minor**: "Mononoke keeps its public bookmarks derived with a "warm bookmark cache", which is the same idea."
  - Problem: True for the advertised position only. Mononoke's git server reads the one store and derives git commits and trees at read time, so a stale bookmark there never makes a commit id unfetchable. The cache also has a `sync` call for callers that need the fresh value and a staleness metric; the suggestion carries neither.
  - Evidence: https://raw.githubusercontent.com/facebook/sapling/9a6e12f152d6debc0b91c953c54fbdee21ed183c/eden/mononoke/repo_attributes/bookmarks/bookmarks_cache/src/lib.rs:34-35, :56-58; .../docs/5.1-git-support.md:211-212, :228-229.
  - Fix: Say: same idea for which tip is advertised; objects need I1 because the copy cannot derive on demand. Add the land-side wait and the metric.
- **minor**: "`design.md` puts the commit graph in a late step."
  - Problem: Half wrong. design.md writes a graph row inline at creation; only the skip-tree graph is step 5. The row's content is not specified anywhere, and proposal.md's plan does not mention it.
  - Evidence: design.md:89, :102, :116; ../proposal.md:118.
  - Fix: Reword: 'specify the graph row design.md already writes: gen and p1_depth at creation; skip pointers later by backfill'.
- **minor**: "The rule for protected branches and the `history` tool ask exactly that question."
  - Problem: The protected-branch rule needs p1_depth and a walk of the pushed length, not skip pointers. History paging without a path is a linear walk of `limit` rows; with a path it needs path history. Inference from the tool signature, not tested.
  - Evidence: design.md:33 (`history(rev, path?, limit?, cursor?)`), :45 (cursor pins the changeset id). SQL probe: 100 steps 0.38 ms, 10k steps 26 ms.
  - Fix: Name the real first callers: protected-branch rule (p1_depth) and the path-rule merge exemption (gen, git-compat.md:47).
- **minor**: "Serve the git copy stale, not 503"
  - Problem: Safe only if served refs never go back. A client that already holds B and is then served A rewinds its remote-tracking ref and shows 'ahead 1'; the next push resends B.
  - Evidence: Probe: `+ 3b0d58f...43be8a3 main -> origin/main (forced update)`, `## main...origin/main [ahead 1]`. Same seen in git-compat/review.md:115.
  - Fix: Invariant I2: one serving copy per repository, refs written in ref-row order, acknowledgements after export. Two replicas each serving its own stale copy break it (review.md:117).
- **minor**: "answers 503 when the copy is behind"
  - Problem: Where the refusal lands changes what the user sees. On POST git-receive-pack git prints `Everything up-to-date` after the error, exit 1. On POST git-upload-pack the body is not shown. Only at GET info/refs does git print the body as `remote:` and fail cleanly. In protocol v2 a fetch is several stateless requests, so a copy that falls behind between them refuses on a POST.
  - Evidence: Probes P1, P2b, P3b, git 2.43.0 (outputs in the verdict for suggestion 2).
  - Fix: Decide at info/refs. For reads, stale-within-L removes the mid-fetch refusal. For pushes, refuse only at the advertisement.
- **minor**: "a lost race returns `ng <ref> stale`"
  - Problem: The reason string decides the client's help text. `fetch first` gives git's standard '! [rejected] (fetch first)' with the pull hint; `stale` gives '! [remote rejected] (stale)' with no hint.
  - Evidence: Probes L1 and L1' with the proc-receive stand-in; git-compat/design-mirror.md:52.
  - Fix: Answer `ng <ref> fetch first` for a lost compare-and-swap, after the copy holds the winner.
- **minor**: "fetch by commit id are stock git"
  - Problem: A protocol v0 client is refused by its own check when it asks for an id the server did not advertise. review.md says go-git v5 has no v2. Only the refusal was observed; the fix was not verified in a clean client.
  - Evidence: Probe: `git -c protocol.version=0 fetch origin <id>` printed `error: Server does not allow request for unadvertised object <id>`, exit 128. git-compat.md:39; git-compat/review.md:122.
  - Fix: Pass `-c uploadpack.allowAnySHA1InWant=true` on the upload-pack command line; the handler's want check stays the guard. Test with go-git.

### Improvements the reviewer says were missed

- Two-phase copy update: git objects before the ref row commits, ref update after. Refs may lag; ids never do.
  - Why: Removes 'not our ref' for landed commits, lets an event carry a git_sha that is fetchable at once, and shrinks the stale window to one update-ref.
  - Evidence: Probe: ref at A, object B present, fetch by id of B succeeded (git 2.43.0, v2). Mononoke orders its push the same way for its own index: graph, then ref, then confirm (https://raw.githubusercontent.com/facebook/sapling/9a6e12f152d6debc0b91c953c54fbdee21ed183c/eden/mononoke/docs/5.1-git-support.md:226-228).
- For a transient refusal answer 429 with Retry-After, not 503. Keep 503 for removal of a secret and a stopped exporter.
  - Why: Git 2.54 and later can retry 429 by itself when the client sets http.maxRetries (default 0). 503 is retried only if the client also lists it in http.retryStatusCodes, which git's own docs call a temporary workaround. Git 2.43 treats both the same.
  - Evidence: https://raw.githubusercontent.com/git/git/master/Documentation/config/http.adoc:338-402; https://raw.githubusercontent.com/git/git/master/Documentation/RelNotes/2.54.0.adoc:107; probe on 2.43.0: 429 and 503 both exit 128 after one request. Not tested on a git with the retry code.
- Run the protected-branch check outside the per-ref lock and refuse on depth first.
  - Why: With p1_depth the common refusal is O(1). Without it a refused push walks the whole first-parent line under the lock: 2.2 s per 833k commits in SQL, 1.4-5.1 s per 1M in stock git.
  - Evidence: scratch/s12-git-behaviour/bin/graph_probe.py output; git timings on scratch/s12-git-behaviour/big.git.
- `land` returns `git_ref_exported` and the event is sent after the ref export; publish the lag as a metric.
  - Why: An agent that lands and then runs git needs to know whether the copy has the tip. Mononoke's cache has both a `sync` call and a staleness metric.
  - Evidence: https://raw.githubusercontent.com/facebook/sapling/9a6e12f152d6debc0b91c953c54fbdee21ed183c/eden/mononoke/repo_attributes/bookmarks/bookmarks_cache/src/lib.rs:34-35; .../warm_bookmarks_cache/src/lib.rs:147.
- Do not serve an absent, importing or half-built copy.
  - Why: An empty bare repository clones as an empty repository with exit 0, which is worse than an error.
  - Evidence: Inference from stock git behaviour; git-compat/review.md:116 (import into a staging directory).
- State the CI consequence of each choice in the proposal: with a refusal, GitLab jobs fail on the first one; actions/checkout survives about 20-40 s.
  - Why: It sets L and shows why a short stale window is cheaper than a refusal for readers.
  - Evidence: https://gitlab.com/gitlab-org/gitlab/-/raw/master/doc/ci/runners/configure_runners.md:1072-1076; https://raw.githubusercontent.com/actions/checkout/main/src/retry-helper.ts:3-5.

### Not checked

- Only git 2.43.0 was run. The retry options of git 2.54+ were read in docs, not run.
- CI docs read: actions/checkout 7.0.1 source and the GitLab Runner settings page. Jenkins, Buildkite, CircleCI, go-git, JGit and libgit2 behaviour on 503 or a stale ref: not read, not run.
- The proc-receive hook was a 30-line stand-in with a file as the native tip. pre-receive conversion, the quarantine, a real native compare-and-swap and concurrent pushes were not exercised.
- Cost of writing git objects into the copy before the ref row commits (invariant I1): not measured. Nothing native exists to measure.
- SQL figures are C SQLite through Python on random 32-byte keys, one writer. Not run on modernc.org/sqlite or PostgreSQL.
- L = 30 s and W = 2 s are starting values by inference, not measured.
- Whether Mononoke's git push path waits for its bookmark cache: not found in the three git-server files opened (receive_pack.rs, upload_pack.rs, util.rs).
- Protocol v0 fetch by id with uploadpack.allowAnySHA1InWant: the positive case was not verified in a clean client.
- SSH transport, multi-replica serving, and `git push --force-with-lease` against a stale advertisement: not probed.
- Repository left unchanged (git status: 0 lines). Probe files are under scratch/s12-git-behaviour; the probe servers I started are stopped.

## Case against

### Suggestion 1: change

Mostly a restatement. The design already writes a graph row before each changeset row and derives the graph inline; the first review fixed the timing as 'generation and parents at step 1, skip pointers when ancestry queries arrive'. Only the skip-tree index is late. New content is one integer column (first-parent depth). The stated need is overstated: land rebases onto the tip, so the protected-branch rule holds by construction; `history` is a first-parent log paged at 100, served by following parent[0]. Depth helps only a plain push or a move to an existing changeset, to bound the failing walk. The rules that need a graph answer are general ancestry (merge exemption 'another parent already an ancestor of a protected ref', wants 'no ref reaches'), which need generation, not first-parent depth; reviewers already flagged first-parent-only structures as giving wrong ancestry. Cost: one or two integer columns in a schema not yet written; it is derived, so it can be backfilled at any time. So there is nothing urgent and it is not the most valuable item. Risk if taken literally: pulling Mononoke's full ChangesetEdges into step 1, which the review called 'the hardest algorithm in the project in week 1'.

Proposed change:

The design already writes a graph row before each changeset row (design.md:89). When the schema is written, that row holds parents, generation and first-parent depth. Skip pointers stay a later step. A plain push or a move to an existing changeset uses the depth to bound the protected-branch check; land and `history` do not need it. Not ranked first.

Evidence:

design.md:89 'then the graph row and the tree derived against the parent, then the changeset row last'; design.md:102 'Tree and graph derive inline during creation'; design.md:116 step 5 'Skip-tree commit graph'; candidates/review.md:94 (synthesis: graph at create), :192-193 ('M1 stores generation and parents only. Add skip pointers ... when ancestry queries arrive'), :41 (first-parent-only graph gives wrong IsAncestor); design.md:95-98 (land rebases; protected rule); mcp-surface.md:39 (history = first-parent log, 100 per page); git-compat.md:47 and :39 (rules needing ancestry and reach); storage.md:27 ('The schema is not written yet'). Mononoke fields confirmed today: https://raw.githubusercontent.com/facebook/sapling/9a6e12f152d6debc0b91c953c54fbdee21ed183c/eden/mononoke/repo_attributes/commit_graph/commit_graph_types/src/edges.rs lines 23-39 (generation, skip_tree_depth, p1_linear_depth); .../docs/2.3-derived-data.md lines 39-45 (write path step 5 'Add to commit graph').

### Suggestion 2: change

The only real behaviour change, and it reverses a reviewed fix with an unreviewed opinion. The 503 came from a checked flaw: a stale copy served as current made CI report green for the wrong commit and put pushers in an `ng stale` loop. The second reviewer's fix is different and removes the problem at its source: export inside the ref move, delete the two-second wait, 'export before acknowledging' never cut. The design's own rule for lagging derived data is 'pending', not stale. The label 'derived data' also blurs a line the reviewers drew: the copy is disposable, the git ids and mapping rows are primary and written once. What stale serving does not fix or adds: (a) fetch by commit id, the hosted-CI default, still fails with `not our ref` on a copy that lacks the commit; (b) the exporter stops a repository on an id mismatch, so staleness is unbounded and invisible, which forces a staleness limit and keeps the 503 path; (c) push advertisement and secret removal still need 503, so there are two code paths per service; (d) a caller that acts on the `land` result, not on the event, still clones the old tip; (e) inference: a deleted or force-moved branch stays advertised while the copy is behind. Cost: an event outbox ordered after export, a staleness limit and metric, a handler split by service, more tests; events are step 5 and not designed. In its favour, and new: Mononoke's git server does split this way (checked today), so the Mononoke claim holds. The half worth keeping is 'event after export'. The plan already measures export time at step 2, so this pre-empts a scheduled measurement.

Proposed change:

Export inside the ref move, before the ref row is inserted (review.md:115), and delete the two-second wait. The `land` result, the push reply and the branch-move event then all follow the export. The copy is behind only after a crash or when the exporter has stopped a repository; answer 503 with Retry-After in those cases and during secret removal. Step 2 measures the added land latency. Only if that is too high, choose between stale reads with a time limit and 503. Say 'the git copy is a disposable cache of objects; git ids and mapping rows stay primary', not 'one more kind of derived data'.

Evidence:

review.md:23 (flaw and fix: 503 with Retry-After; 'Never build a receive-pack advertisement from a mirror that is behind'), :82, :24 (`ERR upload-pack: not our ref`), :115 ('Export inside refMove, before the ref-row insert ... Delete the 2 s gate'; exporter stopped means 'the git view drifts without limit'), :118 (503 for secret removal), :184 ('export before acknowledging'), :51 (mapping tables primary); git-compat.md:18-19, :39; proposal.md:87, :150; design.md:102 ('reports that it is pending'); design-mirror.md:21 (exporter stops the repository on mismatch); research-requirements.md:11 (actions/checkout fetches `+<sha>:...`). Mononoke, pinned commit 9a6e12f: .../eden/mononoke/git/protocol/src/types.rs lines 262-275 (default refs source is the warm bookmarks cache, 'these bookmarks can be stale'), 320-321 ('Packfile generation should always use the latest state of refs'), 377-380 (write advertisement from the database master); .../git/protocol/src/mapping.rs line 53 ('Git read path and we are fine with some staleness'); .../git/protocol/src/bookmarks_provider.rs lines 136-149 (`wait_for_bookmark_move`). Stock git does not retry by default: https://raw.githubusercontent.com/git/git/master/Documentation/config/http.adoc (`http.maxRetries` default 0, retryable codes default 429 only). Hosted checkout does retry: https://raw.githubusercontent.com/actions/checkout/main/src/retry-helper.ts lines 3-5 (3 attempts, 10 to 20 s) and src/git-command-manager.ts lines 315-317.

### Suggestion 3: drop

A restatement with no design change, so not an improvement. The replacement is already recorded as the measured later step in the decision, in both reviewers' syntheses, in plan step 6 and in the risk table. 'Mononoke shows' repeats a use of Mononoke that the case-against reviewer already rejected: Mononoke uses a protocol front end on derived data (the shape that lost here), does not guarantee the git round trip, and needed delta manifests, bundles and a pack size cap. If the sentence became code, it would be an abstraction for a second git back end that nothing builds before a measurement, against 'not built until measured'. What keeps the copy replaceable is already decided: ids derived at creation and primary mapping rows. One real gap sits under it and is worth one line elsewhere: the documents do not agree on where the git trees of pushed commits live. If they live only in the copy, the copy is not disposable and the step 3 rebuild criterion cannot pass for non-canonical trees.

Evidence:

git-compat.md:13 ('stays as the measured replacement for the read path ... switching changes no id'); review.md:59, :95, :143, :182; proposal.md:118 (step 6 'packs generated from the native store'), :141; proposal-review.md:275-277; research-bridges.md:11 ('roundtrip from git to bonsai and back is not guaranteed'), :60; design.md:122. Gap: git-compat.md:20 ('stored as received', no place given) against design-mirror.md:18 ('Git trees exist only in the mirror') and review.md:22, :55 ('in native rows'); git-compat.md:9 ('holds nothing the native rows cannot rebuild'); proposal.md:124.

### Findings

- **major**: "`design.md` puts the commit graph in a late step."
  - Problem: False for the row. design.md writes the graph row at creation and derives the graph inline. Only the skip-tree index and the `ancestry` tool are late. This is the premise of suggestion 1.
  - Evidence: design.md:89, :102, :116; candidates/review.md:94, :193.
  - Fix: 'design.md writes a graph row with each changeset and leaves the skip-tree index to a late step. The row should also hold generation and first-parent depth.'
- **major**: "So the refusal in version 1 when both sides changed one file is what Mononoke does in production, and content merge is not a gap against it."
  - Problem: Contradicts the project's own prior-art file. Mononoke's documentation describes path-level conflicts only, but its current source has server-side three-way merge for overlapping files behind a switch with limits. Whether the switch is on in production is not knowable from the source. The sentence dismisses a limit that two proposal reviewers rated major.
  - Evidence: prior-art.md:56. Source at pinned commit 9a6e12f: .../eden/mononoke/features/pushrebase/src/lib.rs lines 154-156 (`three_way_merge::merge_text`), 443 ('resolved via server-side 3-way merge'), 2187-2201 (`pushrebase_enable_merge_resolution`, `pushrebase_max_merge_conflicts`, `pushrebase_max_merge_file_size`); .../docs/4.1-pushrebase.md lines 90-92. proposal.md:81; proposal-review.md:133-136, :258-261.
  - Fix: 'This is what Mononoke's documentation describes. Its current source also has optional three-way merge behind a switch, so content merge is a gap against that source; its production state is unknown.'
- **minor**: "A conflict is a path changed on both sides, file contents are not compared, and the branch moves by compare-and-swap."
  - Problem: The mechanism differs. Talea compares the tree entry at each changed path in the old and the new parent tree ('equal means untouched'), which is a comparison of content hashes and treats a change that was reverted on the branch as no conflict. Mononoke intersects changed-path sets with a prefix rule and reads no tree. Mononoke retries the move about 100 times; Talea uses one lock per branch and returns `busy`.
  - Evidence: design.md:95-96, :36; prior-art.md:55; .../docs/4.1-pushrebase.md lines 41-51, 86.
  - Fix: 'Landing follows pushrebase: rebase by path, refuse when both sides touched a path, move by compare-and-swap. Talea tests tree entries; Mononoke tests changed-path sets.'
- **minor**: "`changeset_create` and `land` match its `repo_create_commit` and `repo_land_stack`."
  - Problem: 'Match' overstates. `repo_create_commit` takes a list of parents and copy information, so it can create a merge; `changeset_create` takes one `parent_id` and has no copy field. `repo_land_stack` takes bookmark, head and base; `land` takes source and ref.
  - Evidence: design.md:35-36, :78; proposal.md:81 ('merge commits through the tool API come later'); .../eden/mononoke/scs/if/source_control.thrift lines 1228-1246 and 1389-1399 at the pinned commit.
  - Fix: 'correspond to ..., with one parent, no copy information and no base argument.'
- **minor**: "Ids are SHA-256 over a fixed encoding (Blake2b over Thrift there), and the git commit bytes are kept raw."
  - Problem: Only `Tail` (author line to end of message) is kept raw; the tree and parent lines are derived. Raw bytes are also not a difference from Mononoke for commits that arrive from git: it keeps their raw commit, tree and tag bytes. The real difference is that the raw tail is inside the hashed native changeset for every changeset.
  - Evidence: git-compat.md:27; design-mirror.md:20; research-bridges.md:11.
  - Fix: '... and the commit bytes after the parent lines are hashed raw for every changeset, native ones included.'
- **minor**: "Treat the git copy as one more kind of derived data."
  - Problem: Two conflicts with the record. Derived data in design.md answers lag with 'pending', and a new format is a new name; git ids cannot have a second version. The reviewers made ids and mapping rows primary and only the objects disposable.
  - Evidence: design.md:102; git-compat.md:18-19; review.md:51, :78.
  - Fix: 'The git copy is a disposable cache of objects. Git ids and mapping rows stay primary.'
- **minor**: "Not checked: Mononoke's blobstore and SQL schemas, and how its git server handles a bookmark whose derived data is not ready."
  - Problem: The second item is now checked and supports the 'same idea' claim: the git read path lists refs from the warm bookmarks cache and accepts staleness; write advertisement and pack generation read the database master; a helper waits for the cache after a bookmark update.
  - Evidence: .../eden/mononoke/git/protocol/src/types.rs lines 262-275, 320-321, 361-381; mapping.rs line 53; bookmarks_provider.rs lines 136-149 (pinned commit 9a6e12f).
  - Fix: Move the second item out of 'Not checked' and cite the three files. Add that the callers of `wait_for_bookmark_move` were not read.
- **minor**: "The rule for protected branches and the `history` tool ask exactly that question."
  - Problem: `history` asks for the next first parent, which the parents column answers. Land satisfies the protected-branch rule by construction. Only a plain push or a move to an existing changeset asks 'is the old tip on the new tip's first-parent line'.
  - Evidence: mcp-surface.md:39; design.md:95-98; git-compat.md:44.
  - Fix: 'A plain push to a protected branch asks that question; depth bounds the walk when the answer is no.'
- **minor**: "Different on purpose: ... The interface is MCP and HTTP tools, and storage is SQL on SQLite or PostgreSQL."
  - Problem: The list is incomplete and one contrast was not checked. Missing differences: no copy field (Bonsai has `copy_from`); the tree and the git ids are derived inline at creation and block the write, where Mononoke derives them off the write path. 'Storage is SQL' is not a clean contrast: Mononoke keeps at least its git mapping in a SQL table. The difference is changesets as SQL rows.
  - Evidence: design.md:78, :89; git-compat.md:18; prior-art.md:7, :24; .../docs/2.3-derived-data.md lines 39-48; .../docs/5.1-git-support.md lines 91, 128; assessment.md:125.
  - Fix: Add two bullets (no copy information; tree and git ids derived at creation). Change the last to 'changesets themselves are SQL rows; Mononoke keeps them in a blob store and uses SQL for mappings'.
- **minor**: "What would improve it, most valuable first"
  - Problem: The ranking is wrong. Item 3 changes nothing. Item 1 adds one column to a row the design already writes. Item 2 is the only behaviour change and reverses a reviewed fix. The open decision under item 2 (export inside the ref move or after it) is not named.
  - Evidence: See the three verdicts; review.md:115 against review.md:23; proposal.md:87.
  - Fix: Order: export timing first, as a decision between the two reviewers' fixes; the column note second; drop the third.

### Improvements the reviewer says were missed

- Decide that the export runs inside the ref move, before the ref row is inserted, and delete the two-second wait. Add one criterion at step 2 or 3: land latency with the export included.
  - Why: Removes work and removes the question behind suggestion 2. No wait logic, no catch-up in the push hook, no event ordering, and no stale-or-503 choice in normal operation. The two reviewers gave different fixes for the lag; the proposal kept the asynchronous one plus 503, and the lag is recorded as not measured. Since ids are now derived at creation, the export at the ref move only writes objects. The probed export rate is far above the landing rate.
  - Evidence: review.md:115, :140, :173, :184; review.md:49 ('moveRef and the exporter derive nothing'); proposal.md:87; proposal-review.md:153 (question 10), :265 (proposed latency criterion), :314 ('Not measured: how long the git copy lags after a land'); git-compat.md:78.
- Tool API over plain git first (the proposal's fallback, decision 1).
  - Why: It removes the most work, and it is the best-supported position in the documents. All three suggestions patch costs that exist only with the native store plus a git copy: lag, a second copy, a graph row. With one git store, suggestions 2 and 3 have no subject and suggestion 1 is git's own commit-graph file. The proposal itself says the native store helps no git user or CI before step 6.
  - Evidence: proposal-review.md:316 (cold reader would vote for plain git first), :231-233; design.md:12-13; proposal.md:102-106; pando.md:51 as quoted in proposal-review.md:232.
- Bring content merge for one file into `land` with the installed git: `git merge-file -p <current> <base> <other>` on three temporary files, with a size limit and a conflict-count limit. Inference, not probed.
  - Why: Adds a little work and removes the choice and upkeep of a diff3 library in step 6. It closes a limit two proposal reviewers rated major (a lock file is 'refused often'), and the first review's synthesis already put server diff3 in the landing path. The assessment's claim that this is no gap against Mononoke is wrong (see findings). git 2.29 or newer is already a server dependency.
  - Evidence: proposal.md:81; candidates/review.md:98; proposal-review.md:133-136, :258-261; prior-art.md:56; design.md:117; mcp-review.md:149; candidates/api-first.md:117 (a diff3 library was planned). https://raw.githubusercontent.com/git/git/master/Documentation/git-merge-file.adoc lines 20-23 and 48-50 (exit value is the number of conflicts, 0 when clean). Mononoke's limits for the same feature: pushrebase lib.rs lines 2196-2201.

### Not checked

- Nothing was run or measured. The cost of a synchronous export, the size of storing raw git trees for every pushed commit, and `git merge-file` on large or binary files are unknown.
- Mononoke: read only at pinned commit 9a6e12f, and only edges.rs, commit_graph lib.rs (search), docs 2.3, 4.1 and 5.1, pushrebase lib.rs (search), two structs of source_control.thrift, and git/protocol types.rs, mapping.rs, bookmarks_provider.rs. Not read: the callers of `wait_for_bookmark_move`, whether a fetch by id newer than the warm cache succeeds, whether the merge switch is on in production.
- Git retry settings were read from the master branch documentation; the 2.54.0 release notes say the HTTP transport 'learned to react to 429'. The release that added `http.retryStatusCodes` was not pinned. GitLab runner and Jenkins retry behaviour were not opened.
- Project files searched but not read in full: candidates/*.md designs, mcp-review.md, mcp-surface.md, design-front-end.md, design-client-helper.md, research-bridges.md, research-requirements.md, status.md, pando.md, naming.md, go-ecosystem.md.
- The claim that a deleted or force-moved branch stays advertised while the copy is behind is my inference; the documents do not state what an unprotected branch accepts (proposal.md:152).
- Memory: only the index titles were read. They agree with assessment.md:53 and storage.md:3 (native model with git compatibility, SQL storage, MCP first in Go). No note asked for an action.
- Downloaded public source files are in scratch/against/src/. No file under /home/user/scion was changed.
