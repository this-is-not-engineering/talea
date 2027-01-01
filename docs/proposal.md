# Proposal: a source-control server for people and agents

Name: Talea (command `tal`). Draft for discussion, 2026-12-26, revised on 2026-12-27.

Why the name: *talea* is Latin for a cutting used to grow a new plant, which is also what a scion is, and this design grows from Scion. It is also the root of *tally*, the notched stick that was split so that each side kept a matching record. The name `scion` itself was already taken by other Go projects.

Steps 0 to 5 of the plan are written, except `v1` of the protocol, which waits for a program outside this project. Step 5 has required checks and their runner, forks and repository operations, merge, squash, cherry-pick and revert, names of changes, LFS, the outgoing mirror, sign-in and removal of secrets. The Go package `client` is written too. The tests ran on one machine. Of step 6, object storage, several servers and the pack cache are written; read copies and the checkout client are not. The storage tests run against a MinIO server on the same machine, and most of them passed once against an S3 service in a cloud. No team has used it yet, nothing is measured under real load, and no real identity provider, forge, LFS server or container isolation was tried. The design and this proposal were each reviewed several times by agents; the reviews are in `research/`. The detailed design, one file per part, is in `design/`, and its `README.md` is the index. Tests before a land have a short proposal of their own, `proposal-ci.md`, with two more decisions to take now.

## Summary

This document proposes building an open source-control server, written in Go, for teams where people and AI agents work in the same repositories.

The server keeps history in its own format: changesets as rows, with trees, history and blame computed from them. An operation is a call to the server and needs no local clone: read a file at a revision, list history, diff, commit, land a change on a branch. Over that one store it offers two interfaces:

- the git protocol, so that people, editors and CI systems keep working with a stock `git`;
- a tool API over MCP (Model Context Protocol, the protocol AI agents use to call tools), for agents and for products built on the server.

The aim is a base that forge products can be built on, as GitHub and GitLab were built on git. The design follows Scion, the system Anthropic described in October 2026 and has not released. It adds git compatibility and an open protocol, and it treats branches as ordinary, where Scion discourages them.

This proposes the full product, not a first version. All steps of the plan are in scope; they are the order of work.

Go and an MCP-first API are requirements set by the project owner. The six decisions at the end were taken by the author at the owner's request; the group is asked to challenge them.

Terms: a *changeset* is one commit, stored as the files it changed. To *land* is to have the server put a change on a branch. A *path rule* says who may change which paths. A *protected branch* follows the stricter push rule listed under the limits of the git interface; a branch is protected when any branch rule or path rule names it. A *draft* is a changeset on no branch. The *tip* of a branch is its newest changeset. A *forge* is a site such as GitHub or GitLab, with reviews, issues and web pages around git. *LFS* (Large File Storage) is git's extension that keeps large files outside the history.

## Two common questions

**Is `tal` for people too?** Yes, as an extra. Git stays the default. `tal` covers what git cannot do:

- `tal log`, `tal cat`, `tal diff` and `tal land` without a clone;
- `tal import`;
- `tal login`, one login that also covers git;
- perhaps later, `tal checkout`, if measurements ask for it. For a large repository git's own shallow, partial and sparse clone is enough so far: in a test it brought 1,100 files of a repository with 100,000 in 0.8 seconds.

It does not copy git's own commands.

**Keep git compatibility, or go all in on Talea?** Keep it. Without it, every person, editor and CI system needs a new client, and that stops adoption. We would not build our own git engine yet: Mononoke's is about 17,000 lines of Rust, while Gitea and GitLab run the git binary. If the git copy becomes the bottleneck, our own engine can replace it without changing any commit id or URL.

## Why

> **Missing:** our own numbers: repositories and their sizes, agent sessions and clones a day, CI checkout time, forge API limits we hit. Without them the case rests on the goal, not on a load problem of ours.

- **The goal is a base for forge products**: operations a product can call on the server, and code in and out with the tools users have.
- **Git has almost no way to read or commit on a server without a clone.** Each forge adds its own API for that. It differs per vendor and is rate-limited.
- **The largest users are replacing stock git servers.** Anthropic reports about 25 million CI checkouts a day, and growth from 2,500 to over 30,000 merged changes a day between May and September 2026.
- **None of the systems below can be adopted as an open base today.** The base needs two jobs: serve git clients, and offer server-side operations without a clone. Two open git servers that keep plain git, Gitaly and git-ai, were run and measured, and neither is that base (see alternatives).

| System | What it is | Availability |
|---|---|---|
| Scion (Anthropic) | Its own format, protocol and client. Git tools do not work with it. | Closed. No release planned. |
| Pando (OpenAI) | A new server behind the unchanged git protocol. | Closed. OpenAI is "exploring ways to share" it. |
| GitLab next-generation SCM | Keeps the git protocol and adds "agent-native interfaces" for files and history without a clone. The closest to this proposal. | Private beta of a product. |
| Code Storage (Pierre) | Hosted git for products, with SDKs, webhooks, search over files and sync with GitHub. | Closed service, also in a customer's own cloud. OpenAI announced on 2026-11-04 that it will buy the company. |
| Mononoke (Meta) | The data model Scion follows. It serves git clients. | Open source in Rust under GPL-2.0, "not yet supported for external usage". The open build leaves out its service API. |
| Open reimplementations of Scion | More than 20, mostly in Rust. | The most complete one rules out the git protocol. |

## What would be built

One server binary, plus an installed git (2.43 or newer) for the git interface, the merge of file contents and the import:

1. **A native store**: changesets as SQL rows, file contents by hash.
2. **Two interfaces, one source of truth.** The git side reads from a copy in git's format, which the server keeps and can rebuild.
3. **Many repositories, large ones included.** From step 1 every row of history belongs to a repository, or to a repository and its forks together; forks share storage, and several servers follow in step 6. See Repositories and forks.
4. **Ordinary branches and tags.**
5. **The same checks on every write**, push or land.
6. **Identity inside the tool.** Every write records the verified account behind the caller's token or SSH key. Rights belong to accounts, and a token can only narrow them. An agent works in one of two ways: as `ana.claude`, with at most Ana's rights, or under a shared identity for a role, such as `acme.reviewer`, which has rights of its own. An administrator says who may start a run under a shared identity, and every changeset and every move of a branch or tag records both the identity and who started it. The first account is made by the operator; in step 5 the server accepts signed identities from an outside identity provider or a CI system and exchanges them for its own short tokens.
7. **Growth by replacing the storage underneath**: SQLite, then PostgreSQL; local disk, then object storage. The git copy stays on a local disk, because git's own programs read repositories only from one. It is disposable: a server rebuilds it, or restores a snapshot from object storage.
8. **Open.** A published, versioned protocol and a Go client package, both generated from one table of operations. See Interfaces for programs and people.

It is not a forge. Review, issues, CI and a web interface are products to build on it. From step 5 the server holds the results that tests report, and a branch rule can require them before a land.

```
 people, editors, CI                    agents, forge products,
                                        people with tal (optional)
        │ git over HTTPS and SSH                │ MCP and HTTP
        ▼                                       ▼
 ┌────────────────────────┐              ┌────────────┐
 │ git's server programs  │              │  tool API  │
 └─────┬────────────┬─────┘              └─────┬──────┘
       │ reads      │ pushes                   │ writes
       ▼            ▼                          ▼
 ┌──────────┐   ┌──────────────────────────────────────┐
 │ git copy │◄──│ one write path: checks, branch move  │
 └──────────┘   └──────────────────┬───────────────────┘
                                   ▼
        SQL tables: changesets, branches, rules, id maps
        file contents by hash: local disk, later object storage
```

## How it works

**Store.** A changeset records its parents, the author, committer and message of the commit, and the files that changed against the first parent. Its id is the SHA-256 of a short record: the ids of the parents, and a salted hash of each other part. So a part can be erased later and the id stays. File contents are stored once under their SHA-256. The cost of a commit follows the size of the change, not of the repository.

Ids make the history a Merkle graph, and the directory trees computed from it are Merkle trees, so unchanged directories are shared and compared by id. One limit: a changeset id does not cover its directory tree, so a client of the tool API must trust the server for the tree id or replay the history. Git's commit id does cover it (`research/merkle.md`).

Metadata sits in SQL tables: changesets, branches and their log, rules, and the map between native and git ids. SQLite is embedded through `modernc.org/sqlite`, a pure-Go port, so the server stays one static binary. PostgreSQL holds the same tables under the same test suite, which starts a private PostgreSQL from the installed programs. The native store has no packfiles; the git copy has them.

**Git ids.** The commit header is kept as the bytes git uses, signatures included, so a git commit can be written out again exactly.

**Branches and landing.** Moving a branch compares and replaces one row and appends one row to a log that is never changed, in one transaction. The log is the audit trail. To land, the server rebases the change onto the tip. Then it checks the path rules and moves the branch, in one transaction. If the tip moved meanwhile, it rebases again.

When both sides changed the same file, the server merges the contents with git's own `git merge-file`, from step 2. A real conflict is refused with the lines that collide, and the caller answers with a new draft; the server never lands a resolution that nobody could read first. Merge commits, squash, cherry-pick and revert through the tool API come in step 5 (`design/merging.md`). Required checks, such as tests, also come in step 5: tests write a result for a changeset, and a land on a branch that requires it is refused until it passes. A result counts after a rebase only if every changed file is still the same; a merged file needs a new test. Other files may have changed below it, unless the rule asks for a test of the exact result (`proposal-ci.md`, `design/checks.md`).

**Tool API.** `changeset_get`, `file_read`, `dir_list`, `history`, `diff`, `blame` and `search` read, and `repo_list` and `ref_list` say what there is. `changeset_create` makes a changeset from edits with no checkout, and `land` puts it on a branch. The whole set stays at about fifteen tools and 2,500 tokens, because each tool costs an agent context. An agent that fixes a typo calls `file_read`, `changeset_create`, then `land`.

By default a tool result is cut at 24 KiB, with a cursor for the rest, because it lands in a model's context and is paid for on every following turn. Claude Code warns above 10,000 tokens and stops at 25,000. For `file_read` and `diff` a caller can ask for up to 256 KiB. Over the HTTP API one page has up to 4 MiB. Text goes through the tools. Large and binary content travels over HTTP by revision and path. The HTTP API calls the same handlers. Every tool takes the repository as `owner/name`. A tool to create, move and delete branches, and to create tags, comes in step 4 together with `git push`; until then the first `land` makes the default branch.

**Git interface.** For each repository the server keeps a copy in git's format, updated at every branch move, and git's own server programs answer clone, fetch and push from it. The server therefore writes no negotiation, delta or shallow-clone code. It does read each fetch request and checks every id that the client names, because it must refuse ids that no branch, tag or draft of this repository reaches. So it also reads and writes git's packet format, in fetches and in the push hooks.

The git objects of a change go into the copy before its branch moves, and the branch in the copy is updated right after; then the event, which was recorded with the move, is shown to readers and the caller gets the answer. By design a landed commit can then be fetched at once, and the copy falls behind only after a fault. A fetch then waits up to two seconds and, if the copy is still behind, is refused with a request to retry. What this adds to the time of a land is not measured; step 2 measures it.

- A git commit id does not change once a client has seen it, except when a leaked secret is removed. Imported history keeps its ids.
- `git push origin <branch>` keeps the pushed commits, never rebases, and passes the same checks as a land.
- `git push origin HEAD:refs/for/<branch>` asks the server to land. The ref name is Gerrit's; here the push lands at once. From step 5, on a branch with required checks, the first push is refused and starts them; once they pass, a second one lands.

**Why git's own programs and not an engine of our own.** Mononoke wrote its own git server, about 17,000 lines of Rust. It gets one store and no copy that can lag. The price is a parser and negotiator that faces hostile input and every git client in use. Gitea, Forgejo, soft-serve and GitLab's Gitaly all run the git binary for this. The proposal starts there too and measures. The own engine is the planned replacement if the copy becomes the bottleneck: it changes no id and no URL, so waiting closes no door.

### Interfaces for programs and people

**The API** is remote calls over HTTP with JSON, `POST /v1/<operation>`, from the same table as the MCP tools. It is not REST, because the operations are verbs such as `land`. It is not GraphQL, because the cost of a free query is hard to bound and HTTP caches do not see it. It is not gRPC either, because MCP needs the JSON form in any case, and agents, scripts and browsers can call it directly. MCP itself also stays on its two standard transports, stdio and HTTP. Google has proposed gRPC as a third, but it is not part of the standard, and there is no Go version that we could find. If the clients our users have start to support it, it is one more listener on the same table.

**Inside the server it is gRPC, from day one.** Every call between our own processes uses gRPC; only git's own bytes pass from one server to another over HTTP. The definition and its generated code are in the source. The first call is `land` in step 2: the server calls it in its own process, and the tests also run it over a real connection, so the later split changes no interface. The first separate process is the git push hook in step 4. In step 6 one server forwards a land or a branch move to the server that holds the repository. The hook has its own socket and the servers have their own port, never the public one. These calls can change with every release.

**The protocol** is `v1beta` from step 1 and `v1` at the end of step 5, once a program outside this project has used it. Within `v1` changes only add. The OpenAPI description, the Go client package and the `tal` commands come from the same table.

**`tal` for people.** Git stays the default, and nobody has to install anything else. The same binary also gives people what git cannot do: `tal log`, `tal cat`, `tal diff` and `tal land` without a clone, `tal import`, and `tal login`, which hands its token to git as well. A `tal checkout` is designed but is built only if measurements ask for it (`design/checkout.md`). It does not copy git's own commands.

### Repositories and forks

- **A repository and its forks share storage.** A fork copies only small rows: for the repository, for each branch and tag, and for each line of history. Changesets and file contents are kept once. Unrelated repositories share nothing.
- **A repository shows only what its own branches, tags and drafts reach**, through the tools and through git. File contents are read by revision and path; knowing a hash is not enough.
- **A change moves from a fork to its source with `land`**, by a caller who may read the fork and land on that branch of the source.
- **On the git side** the source and its forks borrow from a frozen base copy, never from each other. The obvious design, borrowing from the source, leaked in a probe: someone who could read only the fork fetched a private file of the source.
- **With several servers**, each repository has one server, its home, that holds its git copy and moves its branches and tags. Any server answers reads through the tools and creates drafts.

The detail is in `research/repositories.md` and, for the tables, in `design/storage.md`.

### Import

| Way | For | Step |
|---|---|---|
| `tal import <git url>` | Most cases. It can be repeated and adds only what is new. | 3 |
| `tal import <directory or bundle>` | A repository the server cannot reach | 3 |
| `tal import --follow <git url>` | Living beside the current forge: it keeps writing, the server follows, until the switch | 3 |
| `git push --mirror` into an empty repository | People who have only git. Stricter: old malformed commits are refused. | 4 |

**Kept, with the same commit ids:** every commit that a branch or tag reaches, with author, dates, message and signature; merges; branches; tags, signed ones included; file modes, symbolic links, submodule entries, LFS pointer files. **Not kept:** issues, merge requests, reviews, releases, permissions, hooks and CI settings, which belong to the old host; LFS contents until step 5; notes, reflogs, stashes, tags that name a file or a directory, and commits that nothing reaches. The import report names what it skipped. Shallow clones and SHA-256 repositories are refused.

## Ways of working

The server fits trunk-based work best. Styles built on long-lived branches work through `git push`, so from step 4. The rules were tried in an emulation on git 2.43 (`research/dev-styles.md`).

| Way of working | How it would work | What is missing |
|---|---|---|
| Trunk-based, by agents or people | `changeset_create` then `land` from step 2; `refs/for/main` from step 4. Tests before the land and a revert in step 5 | Nothing known |
| Feature branches with merge requests | Push a branch. The forge product merges by landing it (rebase), as a merge or squash through the tool API from step 5, or pushes a merge commit made in a clone. An approval is a required check that the forge product reports | The review itself, which is the product's |
| Release and hotfix branches | Ordinary branches; cherry-picks and merge-backs in a clone, or through the tool API from step 5 | Nothing known |
| Stacked changes | A chain of changesets; `land` takes the whole chain or its lower part. A change keeps a name through its edits, also the `Change-Id` of Gerrit and the change id of Jujutsu (step 5) | Review of a stack, which is the product's |
| Ownership by path | Path rules on who may write where. "An owner must approve" is a required check that a product reports | Who counts as an owner is the product's decision |
| Forks | `repo_fork`, then `git push` or `changeset_create` in the fork, then `land` into the source | Built in step 5, with the sign-in; the tables allow it from step 1 |

## Alternatives

Staying on a forge's API costs no work, but the APIs differ per vendor, are rate-limited, and are no base of our own. Waiting for GitLab or Pando, buying Code Storage, running Mononoke and extending a Scion reimplementation are ruled out by the table under Why; Mononoke and the most complete reimplementation are also in Rust, against the Go requirement.

| Alternative | For | Against |
|---|---|---|
| The same tool API over plain git repositories | The smallest build. One store: no second copy and no lag. Every git tool works, and content merge comes from git on the first day. | The primary data stays in git repositories on a server's disk, which is what the large users are leaving. History of a path and blame are slower: about 60 ms and 280 to 590 ms, against 4 ms and 14 to 43 ms in the native store. |
| An open git server with an MCP adapter: Gitaly, or git-ai, a public fork of it | They exist, in Go. git-ai is MIT, and Gitaly is MIT outside its `ee/` directory. GitLab runs on Gitaly. git-ai adds landing and computed history over git repositories. | Both were run and measured (`design/fallback.md`). Gitaly does not start without GitLab's internal API, and has no drafts, no single land call and no path rules. git-ai is nearly one person's work, needs cgo, and its last commit was on 2026-11-05. Both answered a file read in about 4 ms, against 0.1 ms for stock git called from a small Go program without rights, SQL or a network. |

The first row is the fallback, designed in `design/fallback.md`, and the research behind this proposal first recommended it: at small scale the value is the tool API and not the storage engine, and git is already right for small repositories (`research/assessment.md`). The owner of this proposal prefers the Scion model and chose the native store. Decision 1 records that choice.

- **Only the native store gives:** any server answers any read and creates drafts, without a git copy; ids that stay the same after a secret is removed; fast history and blame without an extra index. Branch moves and identities in SQL, and a git directory that can be thrown away, are possible with the fallback too. None of this helps git users or CI before step 6; until then the fallback serves them equally well.
- **It costs:** a permanent format of our own, a second copy of each repository for git, and the import and push work of steps 3 and 4.
- **The fallback is not a dead end:** its repositories can enter a native store later, through an importer like that of step 3.

## Plan

| Step | Built | Shown working |
|---|---|---|
| 0 | The format as a draft: encoding, ids, the mapping to git ids, test vectors checked with git. The repository model of `research/repositories.md`, as tables and tests of who can read what. | The vectors pass |
| 1 | Store on SQLite and PostgreSQL, the tools that create and read, each with a repository argument, the same as `tal` commands, `v1beta`, the definition of the internal gRPC service, token check, backup and restore | An agent commits and reads over MCP with no checkout |
| 2 | Branches, landing with content merge, path rules, history, diff, blame, search, the log of events; the git copy, served read-only | An agent lands a change; `git clone`, `git pull` and `git clone --depth 1` show it |
| 3 | Import of existing git repositories, once or following the old host, with annotated tags and submodule entries | The criteria below. **Decision point.** The format is frozen after this step. |
| 4 | `git push` and `refs/for/<branch>`, over HTTPS and SSH; a tool to create, move and delete branches and to create tags; repack and prune timers for the git copy | A push from an editor and an agent's change land on one branch |
| 5 | What a forge needs: required checks, repository management and forks, a mirror to the old host, sign-in, merge, squash, cherry-pick and revert, LFS, removal of leaked secrets, `v1` of the protocol and the client package | An outside program creates a repository, receives the events, and refuses a push |
| 6 | Object storage with several servers, and snapshots of the git copy. Then, each only if its own measurement asks for it: a pack cache and read copies for many equal clones, the checkout client, and packs generated from the native store in place of the git copy | Two servers answer the tool API over one store; one is killed and git works again on the other |

Step numbers are this plan's own. `research/design.md`, the tables in `research/git-compat.md` and the reviews of 2026-12-26 use an older numbering, in which the import is step 4.

**Decision point: the end of step 3.** Proposed criteria to continue:

- one of our real repositories and one large public one import, and a rebuild of its git copy gives every branch, tag and commit id of the source;
- `git clone` from the server takes at most twice as long as from the current server;
- an agent reads, commits and lands on that repository without a clone.

And one question: does a repository need more than one server within a year, or must ids stay after a removal? If both answers are no, the native store works but nobody needs it. `design/fallback.md` has the exact measurements with their commands and limits.

If a criterion fails, the fallback takes over: the tool API and its tests stay; the store, the format and the conversion of git commits go. The import stays, as a fetch with checks. Push is not tested by then. If the group wants it proven first, the decision point moves to step 4.

**Budget, proposed for discussion:** a time box of six to ten weeks for steps 0 to 3, for one or two engineers working with coding agents. It is not an estimate: it was written before any code, and the only size figure for this plan is a guess of about 3,000 lines of Go for the git layer. Steps 4 to 6 get their budget at the decision point, from what steps 0 to 3 cost.

## Risks and open questions

| Risk | What is known | Answer so far |
|---|---|---|
| Two interfaces on one store | The hardest part. Scion has no git interface and Pando has no native store. Mononoke does both, with its own git protocol server and not with a git copy. We do not copy that at first; see Git interface. | Git's own programs serve the git side. Steps 2 to 4 test it. |
| The format is permanent | Ids last for ever, and the commit header is stored in git's own syntax. | Every store is disposable until step 3 passes on real repositories. |
| Several repositories on one server | Designed on 2026-12-27 and built. Forks that share storage are where one repository can leak into another; two such leaks were found in review. | Every read is checked against the repository's own branches, tags and drafts. The git copies share only a frozen base. Tests of steps 0 and 5 cover both rules, on one machine. |
| Read permission | Permission by directory conflicts with `git clone` and with fetching by hash. No design reviewed solved it. | Per repository only, checked on every read by id. Permission by directory is refused for good (`design/access.md`). |
| Removing a leaked secret | It changes the git id of every later commit. Old clones keep the secret, as with git today. | Two calls: one blocks the secret at once, one rewrites. The tool API goes on; git pauses for the rebuild. Native ids stay. The server answers with the new git id when asked for an old one, but publishes no list, because an old id is a hash over the removed text and would let a reader test guesses. An old clone cannot push the secret back (`design/removal.md`). |
| The git copy | A second copy of each repository, on local disk. It is an ordinary git repository and needs repack and prune on a timer. A probe exported the git objects of one 12 MiB repository at 105 to 238 commits a second: 1.2 to 2.6 hours for a million commits. A real rebuild also derives trees, which was not measured. | Seed new servers from snapshots. The replacement, if measurements call for it, generates packs from the native store: about 6,700 lines in a design whose review found holes. It changes no id. |
| Scale and availability | Unmeasured. At Anthropic's figures writes are light (0.35 merges a second) and reads are the load (about 290 checkouts a second). CI keeps using git. One server alone has no failover, like a plain Gitea: one binary, a SQL database for metadata, bare repositories on disk, and the git binary for clone and push. Several servers over one PostgreSQL and a bucket take over from each other (step 6, written, and run on one machine only). Several Gitea servers need a shared disk for the repositories, which cannot go to object storage. | Git reads scale as git does today. CI load on git falls only when CI takes its files from the server's archive route, or when many equal clones share the pack cache of step 6. PostgreSQL with object storage (step 6) lets several servers answer the tool API. A land always runs on the server that holds the repository's git copy. |
| Path rules and git merges | A path rule that lets a merge from main through can be used to restore an old version of any file. Two forms of such an exception were tried, and both were broken in a test. | There is no exception. Path rules hold for protected branches only, so merging main into a feature branch still works; only the land or push onto the protected branch is checked (`design/access.md`). |

**Limits of the git interface**, for decision 2:

- A push to `refs/for/<branch>` may rebase: ids change and commit signatures are lost; the server signs what it writes. A merge commit pushed there lands as a merge.
- A protected branch accepts only a new tip whose first-parent chain contains the old tip. This is stricter than git's fast-forward: a push after a merging pull (`git pull --no-rebase`) is refused, and the user runs `git pull --rebase`. That merge can go to `refs/for/<branch>`, where it lands as a merge.
- The committer line of a pushed commit is a claim, and the verified pusher is recorded beside it. By default the committer email of each new commit must belong to the pusher. Pushing a colleague's commits, or a fork synced from upstream, needs a token with that right.
- One git server per repository at first. The endpoint refuses, with a request to retry, when the copy is behind after a fault, and answers 503 during the removal of a secret.
- Not supported on purpose: signed pushes, SHA-256 repositories, server hooks supplied by users.
- Proposed for branches that are not protected: force push and deletion are allowed to everyone who may land on the branch; the default branch cannot be deleted. Proposed for tags: they can be created and not moved, and only an administrator of the repository deletes one.
- The email addresses of an account come from its sign-in or from an administrator, and one address belongs to one account.

**Designed since the first draft.** The first draft left these subjects open. Each now has a file in `design/`, with tables, operations, failure cases and tests. They were tried in small probes and reviewed by agents before any code. The status at the top says what is built now.

| Subject | Decision in one line | File |
|---|---|---|
| Erasing a secret or personal data from a file, message, author line or path | The id covers salted hashes of the parts, so a part can go and every native id stays valid. Git ids change. | `format.md`, `removal.md` |
| Living beside the current forge | One writer at a time: first the forge writes and this server follows, then the reverse. | `events.md` |
| Order and replay of events | Events have numbers without gaps, written in the same transaction as the move, and shown once git can serve them. Programs read them with a call; the server sends no webhooks. | `events.md` |
| Drafts and limits | A draft on no branch expires after 14 days. Every account has limits on calls, uploads and drafts. | `storage.md`, `access.md` |
| Finding code without a clone | A bounded `search`, and several paths in one `file_read`. | `reading.md` |
| Sign-in and rights | Accounts, flat groups and grants. Agents borrow their owner's rights or take on a shared identity with its own. No callback to outside programs. | `access.md` |
| LFS, submodules, file names that collide | LFS objects live in the normal content store. Submodule entries are kept, not followed. | `large-files.md` |
| Creating a change | One call with edits, new texts or uploaded files; it refuses to overwrite a file that changed meanwhile. | `writing.md` |
| Merge, squash, cherry-pick, revert, stacks | One operation makes a draft; `land` moves the branch. | `merging.md` |
| Import and the git interface in detail | One conversion for import, push and follow. | `import.md`, `git-side.md` |
| Checks and runners in detail | As in `proposal-ci.md`. | `checks.md` |
| Several servers, backup, first start | One home for each repository, chosen by a lease in PostgreSQL. | `servers.md`, `storage.md` |
| A client that checks out without git | Designed, with a measured condition for building it. | `checkout.md` |
| The way back to plain git | Stock git behind our own Go process. | `fallback.md` |
| Tests, gates, releases | One list of rules for the crash tests and for `tal verify` in production. | `quality.md` |

Two points in these files change something that this proposal said before, and the group should confirm them: no list of old and new git ids is published after a removal, and native ids differ between two servers that import the same repository, because the salts come from a secret key that each new repository gets and shares only with its forks. Two separate imports on one server differ too. Git ids are the same everywhere.

## Decisions

Taken on 2026-12-27, at the owner's request. Each can be reopened in the discussion.

1. **The native store**, with the tool API over plain git as the way back. Everything else depends on this. The goal is a base that several servers can share, and a git directory on one disk is the part the large users are leaving. It is a bet, and the decision point at step 3 limits it.
2. **The git interface stays, served by git's own programs**, with the limits listed above. Without it every person, editor and CI system needs a new client, which is the cost that stops a new system from being adopted.
3. **Git users are first invited after step 4**, with clone, fetch, shallow clone and fetch by commit id, push to branches and tags, over HTTPS and SSH. Partial clone works too. LFS follows in step 5, so the first repositories must not need it.
4. **Apache-2.0, public from the first commit.** A permissive licence with a patent grant suits a base that products are built on. The server runs git's programs as separate processes, as Gitea and Gitaly do; a licence review should confirm this. The name `talea` is free on the package registries checked, except PyPI; trademarks were not searched (`research/naming.md`).
5. **What a removal must be able to erase is in the format from the start**, and the other parts in `design/` are built at the step named there. The format is the only part that cannot change later.
6. **First use: this project's own repository**, then one large public repository for size, then one of ours. The thresholds are the criteria under Plan.

Only the group can fill in three things: our own load numbers, which of our repositories comes first, and who maintains the code and runs the server.

## More detail

The detailed design is in `docs/design/`. Sources and reviews are in `docs/research/`. Each directory has a `README.md` as its index. `research/proposal-review.md` lists the objections that have no answer yet.
