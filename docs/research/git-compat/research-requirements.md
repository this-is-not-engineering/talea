# What git compatibility has to cover

Research report written by an agent on 2026-12-26, lightly cleaned. `scratch/` paths were temporary.

Read 2026-12-26. **[P]** local probe, git 2.43.0. **[S]** installed source (Go 1.27.5, npm 10.9.9, pip 24.0). **[I]** inferred. Git docs: https://github.com/git/git/tree/master/Documentation (`gitprotocol-v2`, `gitprotocol-http`, `githooks`, `BreakingChanges`).

## 1. Integration points

- **git CLI.** `GET <repo>/info/refs?service=git-upload-pack`, `POST <repo>/git-upload-pack`. Protocol v2: `ls-refs` (`peel`, `symrefs`, `unborn`, `ref-prefix`) and `fetch` [P]. Push is still v0 `git-receive-pack`: full ref advertisement, `report-status-v2 delete-refs side-band-64k atomic ofs-delta` [P]. `HEAD` must be a symref to the default branch, or clone checks out nothing [P]. Auth: HTTP Basic.
- **Editors.** VS Code and IntelliJ run the installed git executable (https://github.com/microsoft/vscode-docs/blob/main/docs/sourcecontrol/overview.md, https://www.jetbrains.com/help/idea/set-up-a-git-repository.html). Same surface as the CLI.
- **CI.** actions/checkout: `fetch-depth: 1`; `submodules`, `lfs`, `fetch-tags` off; fetches `+<sha>:refs/remotes/origin/<branch>` or `+refs/heads/*:refs/remotes/origin/*` (https://github.com/actions/checkout, `action.yml`, `src/ref-helper.ts`). GitLab runner: `git fetch origin $REFSPECS --depth 20`; submodules default `none`; `git lfs pull` (https://docs.gitlab.com/ci/runners/configure_runners/). Jenkins: git CLI or JGit, `+refs/heads/*:refs/remotes/NAME/*` (https://github.com/jenkinsci/git-plugin). Shallow is mandatory: otherwise the client dies, "Server does not support shallow requests" [P, binary string]. Fetch of a non-tip SHA works on stock v2, fails on v0 [P].
- **Review tools.** Read `refs/pull/N/head`, `refs/merge-requests/N/head`. Gerrit and Gitea AGit write with `git push origin HEAD:refs/for/main -o topic=x` (https://github.com/GerritCodeReview/gerrit/blob/master/Documentation/user-upload.txt); git's `proc-receive` hook serves this.
- **Go.** `GET https://host/path?go-get=1` returns `<meta name="go-import" content="root git url">`; then `git ls-remote -q`, `git -c protocol.version=2 fetch -f --depth=1 <remote> <refspec>`, fallback `refs/heads/*:refs/heads/* refs/tags/*:refs/tags/*`, `--unshallow` [S]. Needs semver tags; pseudo-versions embed 12 hex of the commit id and the commit time. `go-import` with vcs `mod` serves the GOPROXY protocol with no git (https://go.dev/ref/mod).
- **npm.** `git ls-remote`, `git clone --recurse-submodules`; `--depth=1` only for github, gitlab, bitbucket hosts [S].
- **pip.** `git clone --filter=blob:none`, `fetch -q --tags`, `submodule update --init --recursive` [S]; falls back when the filter is not advertised (https://pip.pypa.io/en/stable/topics/vcs-support/).
- **GitOps.** Flux: `go-git` v5, shallow branch clone, optional commit or tag signature check; Basic, Bearer or SSH (https://fluxcd.io/flux/components/source/gitrepositories/). Argo CD: `git ls-remote` every 3 minutes, then fetch; webhooks only in GitHub, GitLab, Bitbucket, Azure DevOps or Gogs payload shapes (https://github.com/argoproj/argo-cd/tree/master/docs/operator-manual, `high_availability.md`, `webhook.md`).
- **Mirroring out.** Cron with stock `git clone --mirror`, `git push --mirror` needs only read from us [I].

## 2. Read or write

- **Read only:** CI checkout, Go, npm, pip, Flux and Argo sync, mirroring out, review bots.
- **Write:** CLI and editors (create, update, delete, force; branches and tags); `refs/for/*` pushes; Flux image automation, which commits and pushes a branch (https://github.com/fluxcd/image-automation-controller/blob/main/docs/spec/v1/imageupdateautomations.md); release jobs pushing tags [I].
- Machines mostly read; humans write.

## 3. What a forge needs

From the compatibility layer:
- A mountable `http.Handler` for `/<org>/<repo>.git/...` with two callbacks: credential to principal; (principal, repo, ref, read|create|update|force|delete) to allow or denial text, shown as `ng <ref> <reason>` and sideband `remote:` lines.
- Push converts the pack to changesets, then takes the same ref-move path as `land`, so rules run once [I].
- Server-owned ref namespaces (`refs/pull/*`, `refs/merge-requests/*`, CI keep-alive refs): written through the native API, refused on push.
- An interception point for `refs/for/*`.
- Annotated tag objects, stored and peeled.
- Git SHA to changeset id lookup, both ways. Mononoke: `BonsaiGitMapping`, `BonsaiTagMapping` (https://github.com/facebook/sapling/blob/main/eden/mononoke/docs/5.1-git-support.md).

From the native API: ref-move event feed with old and new ids and git SHAs (webhook payloads are forge code); protected-branch and path rules; land; diff, blame, history; archives from trees.

## 4. Hard features

| Feature | Problem here | Dependency |
|---|---|---|
| Stable commit ids | SHA covers tree, parents, author, committer with time and zone, message, extra headers. Needs byte-exact round trip, write-once mapping. Design gaps: no committer time in hashed bytes; `Committer` stamped from the token cannot hold a pushed committer line | Universal: CI, Go pseudo-versions, deploy pins |
| Rebase on land | New SHA, as with GitHub rebase merge. Never rebase inside `git push`: fast-forward or reject [I] | Accepted practice [I] |
| Force-push | Ref rows allow it; deny on protected refs | Common on feature branches [I] |
| Arbitrary branches, tags | Design assumes few refs; v0 push advertises all (Pando advertises trunk only) | Every git user; tags mandatory for Go |
| Offline commits, local rewrite | Client-side. Server must accept merges, new roots, empty commits [I] | Universal |
| Signed commits, tags | `gpgsig` survives the round trip; a server rebase drops it (https://github.com/github/docs/blob/main/data/reusables/pull_requests/rebase_and_merge_verification.md) | Minority; Flux verify breaks [I] |
| Submodules | Mode 160000 holds a commit id, not a blob; design has no such mode | Moderate in multi-repo teams [I] |
| LFS | Separate API, `POST <repo>.git/info/lfs/objects/batch` (https://github.com/git-lfs/git-lfs/blob/main/docs/api/batch.md); pointers are ordinary blobs | Imported repos only |
| Shallow, partial | Shallow mandatory. Partial optional: "filtering not recognized by server, ignoring" [P] | CI default; pip, Argo option |
| Notes | Ordinary refs, `refs/notes/*` | Rare |
| Replace refs | Client-side | Never |
| Hooks | Client hooks are local. Server hooks become the admission callback and event feed | Forges |
| SHA-256 objects | Git 3.0 will default new repositories to sha256; no release date; sha1 not deprecated | Key the mapping by object format [I] |

## 5. Security changes

- **Per-directory read.** A tree SHA covers every entry, so hiding a directory changes ids [I]. Rule: git read means whole-repository read; repositories with path read rules are not served over git. Gerrit's `Read` is per project and ref (https://github.com/GerritCodeReview/gerrit/blob/master/Documentation/access-control.txt).
- **Wants by id.** Stock v2 serves unadvertised commits [P]. Serve only commits reachable from refs the principal may read.
- **Redaction.** A tombstone keeps changeset ids, but git cannot omit a blob from a full clone. Redaction must re-derive git SHAs for the introducing commit and every descendant, then publish the old-to-new map. GitHub lists the same costs: changed hashes, lost signatures, broken pull request diffs, clones keep the secret (https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/removing-sensitive-data-from-a-repository). Promise: git SHAs are stable except across a redaction.
- **Identity.** Author and committer are claims. Record the authenticated pusher on the ref-move row, outside the changeset id. Admission policy: committer email must belong to the pusher. GitLab ("Reject unverified users") and Gerrit ("Forge Committer" bypass) do this; only signatures prove identity (https://docs.gitlab.com/user/project/repository/push_rules/).
- **HTTPS tokens.** Basic, token as password: same token and scopes as MCP. Git endpoints must challenge `WWW-Authenticate: Basic`; the design sends `Bearer` [I]. actions/checkout persists the token by default.
- **SSH keys.** Second listener, host keys, key-to-principal registry, no scope or expiry in the key, `golang.org/x/crypto/ssh` dependency [I].

## 6. Tiers

**Tier 1, day one**
- Smart HTTP v2 `ls-refs`, `fetch` with `shallow`/`deepen`, wants by id, `HEAD` symref, lightweight and annotated tags: covers every read-only consumer.
- Deterministic write-once SHA mapping, raw-header round trip: everything pins SHAs; no retrofit after ids freeze.
- v0 `git-receive-pack` over HTTPS for `refs/heads/*`, `refs/tags/*`; force and delete on unprotected refs, fast-forward only on protected: the only human write path.
- Basic token auth, reachable-only wants, whole-repository read, pusher on the ref row: must not weaken native rules.
- Reject what cannot round-trip (gitlinks, odd modes): refusal beats SHA drift.

**Tier 2, before a forge**
- Multi-repository routing, auth and admission callbacks: forge owns users and policy.
- Server-owned ref namespaces, `refs/for/*` interception: pull requests.
- Ref-move events with git SHAs: webhooks, CI triggers.
- SSH: developers, deploy keys.
- Gitlink mode, LFS batch endpoint: importing real repositories.
- `filter` (`blob:none`, `tree:0`), scalable ref advertisement: monorepo clone cost.
- Redaction with SHA regeneration: before hosting others' code.
- `?go-get=1` response: forge-level, small.

**Tier 3, later or never**
- Server commit signing: forge feature.
- `packfile-uris`, `bundle-uri`: when measured.
- SHA-256 objects: wait for Git 3.0 and hosts.
- Per-directory filtered views: SHAs differ per viewer.
- Never: dumb HTTP, `git://`, replace refs, push certificates, rebase inside `git push`. Notes work once arbitrary refs exist.

Not checked: GitLab and GitHub pages for `refs/merge-requests`, `refs/pull` (429, 404; names taken from Flux doc and actions/checkout source). GitLab CI keep-alive ref name: not found. Probes ran over `file://` only, not HTTP. [I] frequencies have no data.
Risk: before ids freeze, the design must hold committer line and time as client claims inside the hash, and reserve a gitlink mode.
