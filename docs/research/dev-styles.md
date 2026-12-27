# How the design handles different ways of working

Asked by the project owner on 2026-12-26: trunk-based, feature branches and the rest. One agent answered on 2026-12-27 from the research files, with the rules emulated on git 2.43.0. Nothing native exists. Step numbers are those of `../proposal.md`.

## Short answer

The design is built for trunk-based landing by agents, which works at step 2 (`changeset_create` then `land`); every branch-shaped style works only through `git push` at step 4. Merge commits exist only when made in a git clone and plain-pushed: the tool API and `refs/for/<branch>` cannot merge, and no tool creates a branch or tag. Probes on git 2.43.0 show the protected-branch rule accepts linear pushes, `--no-ff` merges, squash, cherry-pick and revert, and refuses a merging pull, a force push, and three fast-forwards git allows (main to a feature or release tip that had merged main; release to main after it was merged in). Land's same-file rule refuses changes that stock `git rebase` applies cleanly (different lines of one file, identical edits, rename versus edit). Merge queue, review of a stack before landing, owner approval, automatic revert and forks are not designed; forks have no route at any step.

## Summary

| Way of working | Works from |
|---|---|
| Trunk-based, direct landing on main, tests after the merge, automatic revert (Scion's model) | Step 2: land over the tool API, polling, read-only git checkout for CI. Step 4: `refs/for/main` and a git-based revert bot. Step 5: event on every branch move (listed as not designed). Revert tool: not designed. |
| Trunk-based with short-lived branches and a merge queue | Step 4 (outside bot over git). Server-enforced required checks: step 5 (callback, not designed). A queue inside the server: not designed. |
| Feature branches with pull or merge requests | Step 4. Approvals and required checks: step 5 (not designed). Merge commit through the tool API: step 6 (content merge), no earlier step. |
| Release, hotfix and long-lived branches with backports and cherry-picks (git-flow and similar) | Step 4. Merge-backs through the tool API: step 6 at the earliest. |
| Forks, as in open-source contribution | not designed (model decided in step 0; nothing usable before step 5) |
| Stacked changes (Gerrit, Phabricator, Graphite) | Step 2 (agents, landing only). Step 4 (git). Review of a stack before it lands: not designed. |
| Monorepo with ownership by path | Step 2 (land) and step 4 (push). Owner approval: step 5 (admission callback, not designed). Large repositories: listed as not designed; checkout client in step 6. |
| Many AI agents at once on short-lived changes | Step 1 (commit and read), step 2 (land). Agents that work in git clones: step 4 through `refs/for/<branch>`. |
| Release tags and signed tags | Step 3 (imported tags served to git readers). Step 4 (push of tags). Tag through the tool API: not designed. |

## The three gaps that matter most

- **The tool API has no branch or tag operations, and `land` always rebases. No call creates, deletes or moves a branch or tag, none writes `refs/pull/*`, and none moves a branch to exactly a tested commit with an expected old tip. What unprotected branches and tags accept (force, delete) is not stated.**
  - Affects: Merge queue; feature branches with pull requests; release and long-lived branches; stacked review; release tags; forks (pull refs).
  - Smallest fix: Adopt the two rows the git review already wrote (git-compat/review.md:52,146): `ref_set(ref, expect, target_id, force)` and `land(mode: ff_only|rebase)`. Both call the existing single branch-move function, so they fit in step 2. Add one paragraph of rules: unprotected branches take force and delete if the token allows; tags are create-only.
- **No merge through the server. `changeset_create` takes one parent, `refs/for/<branch>` refuses merge commits, and `land` refuses when both sides changed one file. A merge commit can only come from a git clone by plain push, and three fast-forwards git allows are refused on protected branches (probe cases 05, 20, 21).**
  - Affects: Feature branches merged with a merge commit; git-flow release and hotfix merge-backs; long-lived branches; agents on shared files; signed commits (a rebase drops signatures, a merge would keep them).
  - Smallest fix: `land(mode: merge)`: run the same path conflict test as today, then write one changeset with two parents instead of rebased copies. The format already allows any number of parents (git-compat.md:32) and the blobs are in the second parent's tree, so no content merge is needed; content merge stays in step 6. Make the refusal text for the three fast-forward cases name `git merge --no-ff`.
- **Nothing gates or follows a branch move before step 5, and path rules test only the token that moves the branch. No required-check or approval hook, no event, no revert. The untested fix for path rules on merges has a bypass (probe P4).**
  - Affects: Scion-style trunk (tests after merge, automatic revert); merge queue; pull-request approvals; monorepo ownership by path; forks.
  - Smallest fix: Three primitives, no queue or CI in the server. (1) Move one synchronous admission callback from step 5 into the branch-move function at step 4, with arguments (principal, ref, old, new, changed paths). (2) A read tool `ref_log(ref, after_seq)` over the branch-log rows that already exist, so CI polls instead of waiting for events. (3) `revert(changeset_id, ref)` that restores the first-parent entry of each changed path under the same path rule. For the bypass: exempt a merged path only if the first parent's entry also equals the entry at the merge base of the two parents; the probe shows that refuses P4.

Applied to the proposal on 2026-12-27: a table of the ways of working, a tool to create, move and delete branches and to create tags in step 4, and a proposed rule for unprotected branches and tags. Not applied: `land(mode: merge)`, `land(mode: ff_only)`, a revert tool and an admission callback at step 4. They are choices for the group.

## Each way of working

### Trunk-based, direct landing on main, tests after the merge, automatic revert (Scion's model)

Works from: Step 2: land over the tool API, polling, read-only git checkout for CI. Step 4: `refs/for/main` and a git-based revert bot. Step 5: event on every branch move (listed as not designed). Revert tool: not designed.

Land: agent calls `file_read`, `changeset_create(parent_id, ...)`, `land(source_id, "main")`. Server rebases by path, checks path rules, moves the branch in one transaction; result is landed, conflict or busy. Git user: `git push origin HEAD:refs/for/main` (lands at once, ids change). Plain `git push origin main` is a compare-and-swap and loses races on a busy trunk. Tests after merge: no event exists, so CI polls `history(rev=main)` or `git ls-remote`, and checks out with `git clone --depth 1`. Revert: no tool. A bot with a clone runs `git revert <sha>` then `git push origin HEAD:main`; probe: accepted by the protected rule, also for `git revert -m 1` of a merge. A revert sent through `refs/for/main` or built with `changeset_create` on a stale parent is refused when the file changed again since (probe L); accepted when other files changed (probe M).

Missing: No revert tool: rollback is operator command line. No event on a branch move before step 5. `ancestry` (for bisect) is a later tool. Revert of a hot file races the same-file rule. CI fetch gets 503 while the git copy is behind; export time is unmeasured. Binary files cannot be reverted through the API before step 6. Scion itself reports post-merge and pre-deploy testing plus automated bisect and revert pipelines; none of that pipeline is in this design.

Evidence: ../proposal.md:79,81,83,87,91,114,116,117; design.md:36,49,95-98; mcp-surface.md:164; mcp-review.md:29; git-compat/design-mirror.md:102; assessment.md:24,49; status.md:34; https://www.anthropic.com/research/redesigning-source-control (opened 2026-12-26: 'automated bisect and revert pipelines'; 'invested in post-merge and pre-deploy automated testing'). Probes: scratch/styles/probe/protected2.sh cases 12, 13; scratch/styles/probe/land.sh cases L, M.

### Trunk-based with short-lived branches and a merge queue

Works from: Step 4 (outside bot over git). Server-enforced required checks: step 5 (callback, not designed). A queue inside the server: not designed.

Branch: `git push origin HEAD:refs/heads/topic`; no tool creates a branch. Without a branch the short-lived unit is a draft changeset named by id. The server has no queue (listed under 'not built until measured'). An outside queue bot is possible over git: only the bot's token lists main among the refs it may move; the bot rebases or `--no-ff` merges a candidate, pushes it to a `queue/*` branch so CI can fetch it (drafts on no ref are never exported to git), then plain-pushes the tested commit to main. A plain push keeps ids and never rebases, so the tested commit is the landed commit. Probe: linear push, rebase then ff, and `--no-ff` merge are all accepted.

Missing: The tool API cannot land the tested commit: `land` always rebases onto the current tip. `land(mode: ff_only|rebase)` and `ref_set(ref, expect, target_id, force)` were proposed in review and not adopted. No tool creates or deletes a branch. What an unprotected branch accepts (force push, delete) is not stated. Path rules test the bot, not the author. A bot that pushes other people's new commits needs the committer right. Dry-run on `land` is a later item.

Evidence: design.md:52,98,122; ../proposal.md:81,85,90,117,149,152; git-compat/design-mirror.md:13,55; git-compat/review.md:146; proposal-review.md:196; mcp-review.md:15. Probe: scratch/styles/probe/protected2.sh cases 01, 02, 15.

### Feature branches with pull or merge requests

Works from: Step 4. Approvals and required checks: step 5 (not designed). Merge commit through the tool API: step 6 (content merge), no earlier step.

`git push origin feature` (plain push, compare-and-swap, same checks as land). The pull request, review and UI are a forge product on top. Merge button, three routes. (a) Rebase: `land(source_id=<branch tip>, ref="main")` or `git push origin feature:refs/for/main`; linear stack only, ids change, commit signatures are lost. (b) Merge commit: only from a git clone, `git merge --no-ff feature && git push origin main`; probe: accepted, also a true merge into a diverged main. (c) Squash: no tool; `git merge --squash` and push (accepted), or the forge rebuilds one changeset with `diff`, `file_read`, `changeset_create`. Refused by probe: main fast-forwarded to a feature tip that had merged main ('update branch' then ff), a push after `git pull --no-rebase`, and a branch containing a merge sent to `refs/for/main`.

Missing: No merge through the tool API: `changeset_create` takes one `parent_id`. `refs/pull/*` is described as written natively and refused on push, but no tool writes refs. No approval gate before step 5. Force push of a rebased feature branch: not stated. A path-limited token is refused when its branch merged main; the fix is untested text.

Evidence: ../proposal.md:52,81,90,143,147,148,152; design.md:35; git-compat.md:44,47,48; git-compat/design-mirror.md:54; proposal-review.md:200. Probes: scratch/styles/probe/protected2.sh cases 02, 03, 05, 06, 07, 14; scratch/styles/probe/land.sh case F.

### Release, hotfix and long-lived branches with backports and cherry-picks (git-flow and similar)

Works from: Step 4. Merge-backs through the tool API: step 6 at the earliest.

A branch is an ordinary row; create it with `git push origin main:refs/heads/release/1.0`. Backport: `git cherry-pick -x <sha>` then `git push origin release/1.0` (probe: accepted) or `HEAD:refs/for/release/1.0`. Through the API: build the change again with `changeset_create(parent_id=<release tip>)`, then `land(..., "release/1.0")`. Merge-backs work only as plain pushes from a clone. Accepted by probe: `--no-ff` release into main, true merge of release into a diverged main, hotfix `--no-ff` into main and into develop, main merged into a protected release, main merged into develop. Refused by probe: main fast-forwarded to a release tip that had merged main; release fast-forwarded to main after release was merged in; develop tip pushed as main; moving a branch back by reset.

Missing: No cherry-pick or backport tool. `land` onto another branch would rebase the whole chain since the common ancestor, so it is not a cherry-pick (my inference from the stack walk; the design is silent). No merge through the tool API or `refs/for`, so an agent without a clone cannot merge back. How a branch becomes protected, and who sets it, is not designed. `release` and `release/1.0` cannot both exist (probe: git refuses; the review asks for a validator). Path-limited tokens are refused on merges. Delete of a protected branch: not stated.

Evidence: ../proposal.md:46,81,85,116,143,147,148; design.md:97,98; git-compat/review.md:45; storage.md:9; proposal-review.md:124. Probe: scratch/styles/probe/protected2.sh cases 11, 16, 18, 19, 20, 21, 22, 23, 24, 25, 26.

### Forks, as in open-source contribution

Works from: not designed (model decided in step 0; nothing usable before step 5)

Not designed. Step 0 is to decide the repository model, including 'how a fork works'; repository management is step 5; tools take no repository argument. The documents give only limits: pushing a fork synced from upstream needs a token allowed to push other people's commits; read permission is per repository; who may fetch an object by hash across repositories is open; what a fork costs on the git side is open. Possible route once two repositories exist (my inference): the maintainer fetches the fork and pushes `pr:refs/for/main`, and the land rewrites the committer line to the lander.

Missing: Repository model and fork creation. A writer for cross-repository pull refs (`refs/pull/*`). Sign-in for outside contributors: version 1 has static tokens set by the operator. A namespace a contributor may write. Whether the committer-email check refuses a `refs/for` push of a contributor's commits before the land rewrites the committer is not stated.

Evidence: ../proposal.md:45,48,85,112,117,138,139,149; design.md:126; mcp-surface.md:165; git-compat/design-mirror.md:53,54; git-compat/review.md:175.

### Stacked changes (Gerrit, Phabricator, Graphite)

Works from: Step 2 (agents, landing only). Step 4 (git). Review of a stack before it lands: not designed.

Native: each `changeset_create(parent_id=<previous draft>)` adds a layer, with no branch. `land(source_id, ref)` lands the chain below that id in one transaction; the walk stops at the first changeset already landed, so landing bottom-first works; landed rows map each source to its landed id. Git: `git push origin HEAD~2:refs/for/main` lands the bottom, `git push origin HEAD:refs/for/main` lands all. Probe: after the server-side rebase, `git rebase --update-refs origin/main` prints 'skipped previously applied commit' and keeps the upper two; their ids change, so their remote branches need a forced update.

Missing: `refs/for/<branch>` lands at once; in Gerrit the same push opens a change for review and keeps each patch set under `refs/changes/`. No identity of a change across amendments (changesets are immutable; `rebased_from` is only a review fix). The `rebase(source, onto)` restack tool was in the first tool draft and is absent from design.md. Drafts are not exported to git and there are no review refs, so a reviewer with git cannot fetch a layer. One conflicting layer refuses the whole stack; the bottom alone is accepted (probe G, G'). No tool lists drafts. Forced update of upper branches: not stated.

Evidence: design.md:29-39,52,97; storage.md:18; mcp-surface.md:44; mcp-review.md:12,128,150; git-compat/design-mirror.md:13,53; ../proposal.md:91,152; git-compat/research-bridges.md:28-29; https://gerrit-review.googlesource.com/Documentation/concept-refs-for-namespace.html (opened 2026-12-26). Probes: scratch/styles/probe/after.sh; scratch/styles/probe/land.sh cases G, G'.

### Monorepo with ownership by path

Works from: Step 2 (land) and step 4 (push). Owner approval: step 5 (admission callback, not designed). Large repositories: listed as not designed; checkout client in step 6.

A path rule says who may change which paths. A token carries write prefixes and the list of refs it may move (default none). The rules run in the one branch-move function, for `land` and for `git push`, on the rebased result. An owner's token lands directly inside its own paths. Sparse reading of a large repository on the git side is stock git: `git clone --filter=blob:none --sparse`.

Missing: It is a write permission on the acting token, not ownership: there is no 'an owner must approve' and the check tests only the lander; the proposed `Admit(principal, repo, ref, action)` carries no paths. Rules sit on operator-set static tokens: no owners file in the repository, no API. A queue bot or forge token that lands for others bypasses author-based rules. A path-limited token that merged main is refused (probe P1). The reviewers' fix is untested, and probe P4 breaks it: a hand-made merge whose second parent is an older main commit passes the fix and the protected-branch rule, and a docs-only token reverts `src/x.go` on main. No read permission by directory. Shared files (lock files, build manifests) are refused often.

Evidence: ../proposal.md:20,45,47,48,81,139,143; design.md:98; mcp-surface.md:81,83; mcp-review.md:15,16; git-compat.md:47; git-compat/review.md:44,60; git-compat/design-mirror.md:47. Probes: scratch/styles/probe/paths.sh cases P1 to P4; scratch/styles/probe/land.sh cases B, D.

### Many AI agents at once on short-lived changes

Works from: Step 1 (commit and read), step 2 (land). Agents that work in git clones: step 4 through `refs/for/<branch>`.

`file_read`, `changeset_create`, `land`; no clone and no branch. Each agent has its own token and every write records the verified principal. One lock per branch, then compare-and-swap; after about 10 s the answer is `busy`. A retried `land` returns the earlier result. A conflict is a normal result: create the changeset again on `onto`, then land again. `edits` must match the parent's content exactly once, and whole-file text needs `base_blob`, so a stale read cannot overwrite another agent's change.

Missing: Same-file refusal. Probe: refused for edits at lines 3 and 35 of one file, for identical edits on both sides, for two appends to a lock file, and for a rename on the branch against an edit; stock `git rebase` applies three of these four cleanly. No test gate before landing until step 5. Limits per principal were not applied. Text only until step 6. No repository argument. Drafts are readable by any id; no listing or expiry is stated. One node with no failover. Lag of the git copy after each land is unmeasured, and a fetch gets 503 while it is behind. Batch landing for a busy branch was suggested in the candidate review and not adopted.

Evidence: ../proposal.md:48,81,83,85,87,114,142; design.md:36,47-49,95-97; mcp-surface.md:89; mcp-review.md:23,27; proposal-review.md:22,314; candidates/review.md:58. Probe: scratch/styles/probe/land.sh cases B, D, E, O.

### Release tags and signed tags

Works from: Step 3 (imported tags served to git readers). Step 4 (push of tags). Tag through the tool API: not designed.

A tag is an ordinary ref row. `git tag -a v1.0 <landed sha>` or `git tag -s ...`, then `git push origin v1.0`. An annotated tag is a native object `Tag{Target, Tail}` that keeps the raw bytes, so a signed tag is meant to verify after a round trip; import keeps annotated tags. Signed commits survive a plain push. Probe with stock git: signed commit and signed tag verify on the server after a plain push; after a land-style rebase (new committer line) the `gpgsig` header count goes from 1 to 0; a tag made before landing points at the pre-rebase commit, which is not on main. So: tag after landing, on the landed id.

Missing: No tool creates or moves a tag, so an agent cannot cut a release without git. Tag immutability is not stated (create-only is a review idea). Force and delete rules for tags are not stated. Tags of trees or blobs are refused. `git push --atomic` of branch plus tag and signed pushes are unsupported on purpose. No server-side signing of landed commits (the requirements research files it as a forge feature, last tier), so a 'signed commits only' policy excludes everything landed by rebase. Removing a secret changes ids and kills signatures.

Evidence: ../proposal.md:46,85,115,147,151,152,158; git-compat.md:35; git-compat/design-mirror.md:28,53,59,63,69; git-compat/review.md:52,71; git-compat/research-requirements.md:46,84. Probe: scratch/styles/probe/sign.sh (gpg ed25519 key, git 2.43.0).

## Not checked

- Nothing native exists. All rules were emulated on git 2.43.0 only: the protected-branch rule with a real `update` hook on a bare repository, the land rules and path rules with git plumbing. The real `proc-receive` door, native `land` and rebase by path are untested.
- Design is silent on three points, so my readings are inference: deleting a protected branch; native `land` of a stack that contains a merge (only `refs/for` states the refusal); `land` onto a branch that is not an ancestor (backport).
- Whether the committer-email check runs before a `refs/for` land rewrites the committer line (decides fork contributions): not stated in any document.
- Probe P4 (bypass of the reviewers' path-rule fix) tests the rule text of git-compat.md:47 as I emulated it. No second reviewer has checked it. Risk: if the fix ships as written, a path-limited token can revert any path to an older version.
- Graphite and Phabricator documentation were not opened. The branch-per-pull-request stack shape comes from search excerpts of GitHub Docs (https://docs.github.com/en/pull-requests/get-started/about-stacked-prs) and Gitea docs only. The Gerrit page and the Scion article were opened in full.
- Read in full: proposal.md, design.md, storage.md, git-compat.md, design-mirror.md, review.md, assessment.md, status.md, prior-art.md, proposal-review.md, research-requirements.md, README.md. Only searched by keyword: candidates/*.md, mcp-review.md (selected lines read), design-front-end.md, design-client-helper.md, research-bridges.md, pando.md, naming.md, go-ecosystem.md.
- Not probed: land throughput and git-copy lag with many agents; SSH signing (ssh-keygen is not installed, gpg was used); newer git releases.
- Probe scripts: scratch/styles/probe/protected2.sh, scratch/styles/probe/land.sh, scratch/styles/probe/after.sh, scratch/styles/probe/paths.sh, scratch/styles/probe/sign.sh. sign.sh is a saved copy of commands run inline once; the saved file itself was not re-run. The repository under /home/user/scion was not changed.
