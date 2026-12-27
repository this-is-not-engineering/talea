# Git compatibility layer

[`docs/design/`](../design/README.md) wins where it differs from this file.

The shape chosen on 2026-12-26 for the git face of the native store. Three independent designs were written (`git-compat/design-*.md`) and two reviewers tried to break them (`git-compat/review.md`). Both reviewers chose the same shape. Nothing here is built. Small probes ran with git 2.43 and Go 1.27; the reviewers' fixes are text; only the path-rule fix was tried, in an emulation.

Where this document and `design.md` differ, this one is newer and wins.

## Decision

The native store stays the only primary. For each repository the server also keeps an ordinary bare git repository, and the stock `git upload-pack` and `git receive-pack` programs serve it. That copy holds nothing the native rows cannot rebuild. The server writes no negotiation, delta, shallow-clone or partial-clone code: git's own code does that. It does read the wanted ids of each fetch request, speak git's packet format in the push hooks, and write simple packs without deltas.

The other two shapes lost for these reasons:

- **Own protocol implementation, no git copy.** One store and no lag, which is the best structure on paper. It needs about 6,700 lines of new protocol, pack and negotiation code that faces hostile input, and the reviewers found holes in it. It stays as the measured replacement for the read path if the git copy proves too costly; switching changes no id.
- **Client-side remote helper.** Every client must install a program. Hosted CI checkouts, JGit, libgit2 and go-git cannot, so it fails the requirement that people keep their tools. It stays as an optional later client for lazy checkouts of very large repositories.

## Identity

- A git commit id is permanent once any client has seen it. The one exception is the removal of a secret (see Security). The id of every changeset's commit and root tree is derived when the changeset is created, written once, and never derived a second way.
- The mapping tables between native ids and git ids are primary data and are backed up. An insert that would bind one git id to two native ids fails.
- Imported and pushed commits keep their ids. The git trees of pushed commits are stored as received and never derived again, because git accepts trees that are not in canonical form.
- The git id is not inside the bytes that the native id hashes. Removing a secret can then change git ids without changing native ids.

## Changes to the permanent changeset format

To settle before the encoding is frozen:

1. One hashed field, `Tail`, replaces `Author`, `AuthorTime`, `Committer`, `Message` and `Extra`. It holds the raw commit bytes from the author line to the end of the message. The server writes it for native calls. A git commit is then the tree line, the parent lines and `Tail`, so no formatting code has to stay frozen for ever.
2. The committer line is inside the id and is a claim for pushed commits. The verified identity (who, through which interface, when) moves to a row outside the hash and onto the ref row. Rules and audits read those rows, never the committer line. This replaces the rule in `design.md` that the committer is stamped from the token inside the id.
3. Committer time is hashed. A caller passes a time within a bounded skew of the server clock, so a retry gives the same id.
4. A file mode for submodule entries, holding the other repository's commit id inline.
5. An optional hashed root git tree id, present only when the canonical tree does not reproduce the pushed one.
6. Valid changesets include empty ones, several roots, and any number of parents kept as written.
7. One validator for the native API and for pushes: git's path rules (no `.git` component in any spelling), ident bytes, ref names.
8. A blob id is the SHA-256 of the raw content. The git blob id is computed in the same pass.
9. An id kind reserved for annotated tags.

## Reads

Clone, fetch, shallow clone, partial clone and fetch by commit id are stock git. Before it starts git, the handler checks the token, compares the git copy's refs with the native ref rows, and refuses requested ids that no ref reaches. When the copy is behind it waits up to two seconds and then refuses, as described below.

## Keeping the git copy current

Revised on 2026-12-27, after a check of three suggestions (`assessment.md`, last section). It replaces "an exporter updates the copy after each branch move, and a fetch gets 503 when the copy is behind". It is text; nothing is built.

A branch move updates the copy in two phases:

1. Before the ref row commits, the git objects of the new changesets are written into the copy. A push has usually put them there; this step checks. An id mismatch fails the move, for a push and for a land.
2. The ref row commits.
3. The copy's ref is updated with `git update-ref <ref> <new> <old>`, in the order of the ref rows.
4. The branch row gets its event number, from a counter row updated in the same transaction, so that events commit in order. A PostgreSQL sequence does not guarantee that, and a probe lost an event with one.
5. The caller gets its answer.

What this gives:

- While the copy is served, a ref row never reaches a changeset whose git objects are missing from it.
- The push result, the `land` result and the event all come after the ref update, so a clone started from any of them finds the commit by name and by id.
- The copy's ref is behind only after a crash between steps 2 and 3. The server then marks the repository behind and reconciles in the background. A crash between steps 3 and 4 leaves a branch row with no event number; at start the server fills those, in branch order. No prune runs while the copy is behind.

When the copy is behind:

- A read waits up to two seconds, then is refused at `GET info/refs` with `Retry-After`. The status is 429 for a transient state, because git 2.54 and later can retry it, and 503 while a secret is removed.
- A push is refused at the advertisement, never on the later POST. A push that loses the compare-and-swap waits up to two seconds for the copy to hold the winning commit and answers `ng <ref> fetch first`; after that it answers `ng <ref> git copy is behind, retry`.
- A copy that is absent, importing or being rebuilt is not served. Lands go on; the copy takes them in before it is served again, and their events are numbered then.
- The age of the oldest ref row not yet in the copy is a metric with an alarm.

One git copy per repository serves clients. Two servers that each keep their own copy can disagree.

Not measured: the cost of writing git objects inside a land. Step 2 of the proposal measures it. If the copy turns out to lag in normal operation, the option is to serve the older position by branch name for a bounded time, about 30 seconds, and to keep refusing fetches by id that the copy lacks.

## Writes

- `git push origin <branch>` is a compare-and-swap that keeps the pushed commit ids and never rebases.
- A protected branch accepts only a new tip whose first-parent chain contains the old tip. This is stricter than git's fast-forward: after `git pull` made a merge, the old tip is an ancestor but not on that chain, and the push is refused. The refusal names `git pull --rebase`. That merge cannot go to `refs/for/<branch>` either, because merge commits are refused there. `design.md` states the same rule.
- `git push origin HEAD:refs/for/<branch>` asks the server to land. The server may rebase, so ids change. A probe showed that `git pull --rebase` then drops the local commit.
- A push and an agent's `land` call one ref-move function under one lock. Path write rules run there for both.
- Path write rules and merges. Checked on each changeset against its first parent, the rules refuse a token limited to some paths when it pushes a branch that merged main, because the merge carries main's changes. The reviewers' fix: check the first-parent chain from the old tip to the new one, on refs that carry rules; in a merge, a path whose entry equals the entry in another parent that is already an ancestor of a protected ref is exempt. A probe broke this fix: a token limited to `docs/` pushed a hand-made merge whose second parent was an older main commit, and so restored an old source file. One more condition refused it in an emulation: the first parent's entry must also equal the entry at the merge base of the two parents (`dev-styles.md`).
- A merge commit pushed to `refs/for/<branch>` is refused.
- Conversion and admission run in git's `pre-receive` hook, inside git's quarantine, so a push refused there leaves no git objects behind. From step 5, one refused only for missing checks leaves its changesets as drafts in the native store. The branch moves in `proc-receive`, when git has moved the objects into the copy. A push that loses the compare-and-swap there leaves objects until the next prune; they are not served, because no ref reaches them.

## Security

- The pusher is the token's principal. By default the committer email of a new commit must belong to the pusher.
- Read permission through git is for the whole repository. A repository with per-directory read rules has no git face.
- Removing a secret: mark the blob, answer 503 on that repository's git endpoint, rebuild the git copy with new ids, publish the list of old and new ids. Clones made before keep the secret.

## Not supported on purpose

`git push --atomic` and signed pushes; rebase inside a plain push; non-canonical objects on push (git's own check refuses them); SHA-256 repositories; user-supplied server hooks. Submodules and LFS wait for later steps.

## Order

| Step | Content | Shown with a stock git client |
|---|---|---|
| G0, inside step 1 of `design.md` | Format changes above, validator, id derivation with test vectors checked by `git hash-object` and `git mktree` | Vectors pass |
| G1, after step 2 | Git copy kept at each ref move; read-only serving | An agent lands over MCP; `git clone`, `git pull`, `git clone --depth 1`, `git fsck --strict` |
| G2, step 4 | Import of existing repositories | A rebuild from native rows gives the same refs and ids as the source |
| G3 | Push | Push from an editor, an agent lands on top, `git pull`; a protected path is refused |
| G4 | `refs/for/<branch>` | Two clones push at once and both land |
| G5 | Maintenance, snapshots, measurement on a large repository | Partial clone of a repository with a million objects |
| G6 | Removing a secret | Old ids are refused, the list of new ids is served |
| G7 | LFS, Go module fetch. SSH moved to G3, together with push (`interfaces.md`) | |

The designer's estimate for the whole layer is about 2,950 lines of Go. It is an estimate, not a measurement.

## Not checked

Tree derivation from real changesets (the probes copied git objects), SSH, concurrent pushes, repositories above 12 MiB, clients other than git 2.43 and go-git v5, and the cost of updating the git copy inside every ref move. A probe exported the git objects of one 12 MiB repository at 105 to 238 commits a second, which is 1.2 to 2.6 hours for a million commits. It copied git objects and did not derive trees from changesets, so the speed of a real rebuild is not measured.

## Later additions

Forks, who may read which id, and which server holds the git copy are designed in `repositories.md` (2026-12-27). It adds two rules to this file: git copies never borrow objects from each other, only from a frozen base; and a wanted id that is a tree or a file is checked as well, not only commits.
