# Proposal: a source-control server for people and agents

Name: Talea (command `tal`). Draft for discussion, 2026-12-26, revised on 2026-12-27.

Why the name: *talea* is Latin for a cutting used to grow a new plant, which is also what a scion is, and this design grows from Scion. It is also the root of *tally*, the notched stick that was split so that each side kept a matching record. The name `scion` itself was already taken by other Go projects.

Nothing is built. The design and this proposal were each reviewed several times by agents; the reviews are in `research/`. Tests before a land have a short proposal of their own, `proposal-ci.md`, with two more decisions to take now.

## Summary

This document proposes building an open source-control server, written in Go, for teams where people and AI agents work in the same repositories.

The server keeps history in its own format: changesets as rows, with trees, history and blame computed from them. An operation is a call to the server and needs no local clone: read a file at a revision, list history, diff, commit, land a change on a branch. Over that one store it offers two interfaces:

- the git protocol, so that people, editors and CI systems keep working with a stock `git`;
- a tool API over MCP (Model Context Protocol, the protocol AI agents use to call tools), for agents and for products built on the server.

The aim is a base that forge products can be built on, as GitHub and GitLab were built on git. The design follows Scion, the system Anthropic described in October 2026 and has not released. It adds git compatibility and an open protocol, and it treats branches as ordinary, where Scion discourages them.

This proposes the full product, not a first version. All steps of the plan are in scope; they are the order of work.

Go and an MCP-first API are requirements set by the project owner. The six decisions at the end were taken by the author at the owner's request; the group is asked to challenge them.

Terms: a *changeset* is one commit, stored as the files it changed. To *land* is to have the server put a change on a branch. A *path rule* says who may change which paths. A *protected branch* follows the stricter push rule listed under the limits of the git interface; how a branch is marked protected is not designed yet. A *draft* is a changeset on no branch.

## Two common questions

**Is `tal` for people too?** Yes, as an extra. Git stays the default. `tal` covers what git cannot do:

- `tal log`, `tal cat`, `tal diff` and `tal land` without a clone;
- `tal import`;
- `tal login`, one login that also covers git;
- later, `tal checkout` for repositories too large to clone.

It does not copy git's own commands.

**Keep git compatibility, or go all in on Talea?** Keep it. Without it, every person, editor and CI system needs a new client, and that stops adoption. We would not build our own git engine yet: Mononoke's is about 17,000 lines of Rust, while Gitea and GitLab run the git binary. If the git copy becomes the bottleneck, our own engine can replace it without changing any commit id or URL.

## Why

> **Missing:** our own numbers: repositories and their sizes, agent sessions and clones a day, CI checkout time, forge API limits we hit. Without them the case rests on the goal, not on a load problem of ours.

- **The goal is a base for forge products**: operations a product can call on the server, and code in and out with the tools users have.
- **Git has almost no way to read or commit on a server without a clone.** Each forge adds its own API for that. It differs per vendor and is rate-limited.
- **The largest users are replacing stock git servers.** Anthropic reports about 25 million CI checkouts a day, and growth from 2,500 to over 30,000 merged changes a day between May and September 2026.
- **None of the systems below can be adopted as an open base today.** The base needs two jobs: serve git clients, and offer server-side operations without a clone. Two open git servers that keep plain git, Gitaly and git-ai, were not evaluated (see alternatives).

| System | What it is | Availability |
|---|---|---|
| Scion (Anthropic) | Its own format, protocol and client. Git tools do not work with it. | Closed. No release planned. |
| Pando (OpenAI) | A new server behind the unchanged git protocol. | Closed. OpenAI is "exploring ways to share" it. |
| GitLab next-generation SCM | Keeps the git protocol and adds "agent-native interfaces" for files and history without a clone. The closest to this proposal. | Private beta of a product. |
| Code Storage (Pierre) | Hosted git for products, with SDKs, webhooks, search over files and sync with GitHub. | Closed service, also in a customer's own cloud. OpenAI announced on 2026-11-04 that it will buy the company. |
| Mononoke (Meta) | The data model Scion follows. It serves git clients. | Open source in Rust under GPL-2.0, "not yet supported for external usage". The open build leaves out its service API. |
| Open reimplementations of Scion | More than 20, mostly in Rust. | The most complete one rules out the git protocol. |

## What would be built

One server binary, plus an installed git (2.29 or newer) for the git interface:

1. **A native store**: changesets as SQL rows, file contents by hash.
2. **Two interfaces, one source of truth.** The git side reads from a copy in git's format, which the server keeps and can rebuild.
3. **Many repositories, large ones included.** Every row carries its repository from step 1, forks share storage, and several servers follow in step 6. See Repositories and forks.
4. **Ordinary branches and tags.**
5. **The same checks on every write**, push or land.
6. **Identity inside the tool.** Every write records a verified principal from the caller's token. Tokens set by the operator come first; sign-in follows in step 5.
7. **Growth by replacing the storage underneath**: SQLite, then PostgreSQL; local disk, then object storage. The git copy stays on a local disk, because git's own programs read repositories only from one. It is disposable: a server rebuilds it, or restores a snapshot from object storage.
8. **Open.** A published, versioned protocol and a Go client package, both generated from one table of operations. See Interfaces for programs and people.

It is not a forge. Review, issues, CI and a web interface are products to build on it. From step 5 the server holds the results that tests report, and a branch rule can require them before a land.

```
 people, editors, CI                    agents, forge products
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

**Store.** A changeset records its parents, the commit header, and the files that changed against the first parent. Its id is the SHA-256 of a fixed encoding of those fields, and file contents are stored once under their SHA-256. The cost of a commit follows the size of the change, not of the repository.

Ids make the history a Merkle graph, and the directory trees computed from it are Merkle trees, so unchanged directories are shared and compared by id. One limit: a changeset id does not cover its directory tree, so a client of the tool API must trust the server for the tree id or replay the history. Git's commit id does cover it (`research/merkle.md`).

Metadata sits in SQL tables: changesets, branches and their log, rules, and the map between native and git ids. SQLite is embedded through `modernc.org/sqlite`, a pure-Go port, so the server stays one static binary. PostgreSQL holds the same tables under the same test suite, which starts a real PostgreSQL through `embedded-postgres`. That library is for tests: in production it would make our server download and manage a second program and its data directory. The native store has no packfiles; the git copy has them.

**Git ids.** The commit header is kept as the bytes git uses, signatures included, so a git commit can be written out again exactly.

**Branches and landing.** Moving a branch appends a row `(name, sequence + 1)`. That insert is the compare-and-swap and the audit log. To land, the server rebases the change onto the tip, checks the path rules and moves the branch, in one transaction.

When both sides changed the same file, the server merges the contents. That comes in step 6, with merge commits through the tool API. Until then such a land is refused and the caller creates the change again on the new tip, so a file that many changes touch, such as a lock file, is refused often. Required checks, such as tests, come in step 5: tests write a result for a changeset, and a land on a branch that requires it is refused until it passes. The land may still rebase, so the exact result on the branch may be untested (`proposal-ci.md`).

**Tool API.** Seven server tools first. `changeset_get`, `file_read`, `dir_list`, `history` and `diff` read. `changeset_create` makes a changeset from edits with no checkout, and `land` puts it on a branch. An agent that fixes a typo calls `file_read`, `changeset_create`, then `land`.

By default a tool result is cut at 24 KiB, with a cursor for the rest, because it lands in a model's context and is paid for on every following turn. Claude Code warns above 10,000 tokens and stops at 25,000. A caller can ask for up to 256 KiB, and HTTP has no such cap. Text goes through the tools. Large and binary content travels over HTTP by revision and path, and the `tal` checkout client that uses that path comes in step 6; until then agents work with text. The HTTP API calls the same handlers. Every tool takes the repository as `owner/name`. A tool to create, move and delete branches, and to create tags, comes in step 4 together with `git push`; until then only the operator can.

**Git interface.** For each repository the server keeps a copy in git's format, updated at every branch move, and git's own server programs answer clone, fetch and push from it. The server therefore writes no negotiation, delta or shallow-clone code. It does read the wanted ids of each fetch, to refuse ids that no branch or tag reaches, and it speaks git's packet format in the push hooks.

The git objects of a change go into the copy before its branch moves, and the branch in the copy is updated right after; then the event is recorded and the caller gets the answer. By design a landed commit can then be fetched at once, and the copy falls behind only after a fault. A fetch then waits up to two seconds and, if the copy is still behind, is refused with a request to retry. What this adds to the time of a land is not measured; step 2 measures it.

- A git commit id does not change once a client has seen it, except when a leaked secret is removed. Imported history keeps its ids.
- `git push origin <branch>` keeps the pushed commits, never rebases, and passes the same checks as a land.
- `git push origin HEAD:refs/for/<branch>` asks the server to land. The ref name is Gerrit's; here the push lands at once. From step 5, on a branch with required checks, the first push is refused and starts them; once they pass, a second one lands.

**Why git's own programs and not an engine of our own.** Mononoke wrote its own git server, about 17,000 lines of Rust. It gets one store and no copy that can lag. The price is a parser and negotiator that faces hostile input and every git client in use. Gitea, Forgejo, soft-serve and GitLab's Gitaly all run the git binary for this. The proposal starts there too and measures. The own engine is the planned replacement if the copy becomes the bottleneck: it changes no id and no URL, so waiting closes no door.

### Interfaces for programs and people

**The API** is remote calls over HTTP with JSON, `POST /v1/<operation>`, from the same table as the MCP tools. It is not REST, because the operations are verbs such as `land`. It is not GraphQL, because the cost of a free query is hard to bound and HTTP caches do not see it. It is not gRPC either, because MCP needs the JSON form in any case, and agents, scripts and browsers can call it directly. MCP itself also stays on its two standard transports, stdio and HTTP. Google has proposed gRPC as a third, but it is not part of the standard, and there is no Go version that we could find. If the clients our users have start to support it, it is one more listener on the same table.

**Inside the server it is gRPC, from step 1.** Everything that crosses from one of our own processes to another uses one internal gRPC service. Its first caller is the git push hook in step 4, which runs as a separate process; the second is a server that forwards a write to a repository's home in step 6. Until step 4 the server calls the service in its own process, and the tests also run it over a real connection, so the later split changes no interface. It has its own socket or port, never the public one, and can change with every release.

**The protocol** is `v1beta` from step 1 and `v1` at the end of step 5, once a program outside this project has used it. Within `v1` changes only add. The OpenAPI description, the Go client package and the `tal` commands come from the same table.

**`tal` for people.** Git stays the default, and nobody has to install anything else. The same binary also gives people what git cannot do: `tal log`, `tal cat`, `tal diff` and `tal land` without a clone, `tal import`, and `tal login`, which hands its token to git as well. In step 6 it adds `tal checkout`, for repositories too large to clone. It does not copy git's own commands.

### Repositories and forks

- **A repository and its forks share storage.** A fork is one row and one row per branch; changesets and file contents are kept once. Unrelated repositories share nothing.
- **A repository shows only what its own branches, tags and drafts reach**, through the tools and through git. File contents are read by revision and path; knowing a hash is not enough.
- **A change moves from a fork to its source with `land`**, by a caller who may read the one and write the other.
- **On the git side** the source and its forks borrow from a frozen base copy, never from each other. The obvious design, borrowing from the source, leaked in a probe: someone who could read only the fork fetched a private file of the source.
- **With several servers**, each repository has one home that holds its git copy and does all its writes. Any server answers reads through the tools.

The detail is in `research/repositories.md`. The review of its first draft found three blockers; the fixes are in and were not reviewed again.

### Import

| Way | For | Step |
|---|---|---|
| `tal import <git url>` | Most cases. It can be repeated and adds only what is new. | 3 |
| `tal import <directory or bundle>` | A repository the server cannot reach | 3 |
| `tal import --follow <git url>` | Living beside the current forge: it keeps writing, the server follows, until the switch | 3 |
| `git push --mirror` into an empty repository | People who have only git. Stricter: old malformed commits are refused. | 4 |

**Kept, with the same commit ids:** every commit that a branch or tag reaches, with author, dates, message and signature; merges; branches; tags, signed ones included; file modes, symbolic links, submodule entries, LFS pointer files. **Not kept:** issues, merge requests, reviews, releases, permissions, hooks and CI settings, which belong to the old host; LFS contents until step 5; notes, reflogs, stashes, and commits that nothing reaches. Shallow clones and SHA-256 repositories are refused.

## Ways of working

The server fits trunk-based work best. Styles built on long-lived branches work through `git push`, so from step 4. The rules were tried in an emulation on git 2.43 (`research/dev-styles.md`).

| Way of working | How it would work | What is missing |
|---|---|---|
| Trunk-based, by agents or people | `changeset_create` then `land` from step 2; `refs/for/main` from step 4 | Tests before the land (step 5). A tool to revert. |
| Feature branches with merge requests | Push a branch. The forge product merges by landing it (rebase), or pushes a merge commit made in a clone | A merge commit through the tool API. Approval before a land comes in step 5, as a check the forge product reports. |
| Release and hotfix branches | Ordinary branches; cherry-picks and merge-backs made in a clone and pushed | A cherry-pick tool. |
| Stacked changes | A chain of changesets; `land` takes the whole chain or its lower part | A name for a change that survives edits. Review of a stack before it lands. |
| Ownership by path | Path rules on who may write where | "An owner must approve". The rule tests only the token that lands. |
| Forks | `repo_fork`, then `git push` or `changeset_create` in the fork, then `land` into the source | Built in step 5; the tables allow it from step 1. Sign-in for outside contributors (step 5). |

## Alternatives

Staying on a forge's API costs no work, but the APIs differ per vendor, are rate-limited, and are no base of our own. Waiting for GitLab or Pando, buying Code Storage, running Mononoke and extending a Scion reimplementation are ruled out by the table under Why; Mononoke and the most complete reimplementation are also in Rust, against the Go requirement.

| Alternative | For | Against |
|---|---|---|
| The same tool API over plain git repositories | The smallest build. One store: no second copy and no lag. Every git tool works, and content merge comes from git on the first day. | The primary data stays in git repositories on a server's disk, which is what the large users are leaving. History and blame need an index beside git. |
| An open git server with an MCP adapter: Gitaly, or git-ai, a public fork of it | They exist, in Go. git-ai is MIT, and Gitaly is MIT outside its `ee/` directory. GitLab runs on Gitaly. git-ai adds landing and computed history over git repositories. | Gitaly's interface is shaped for GitLab. git-ai is young and tested on one machine. Neither was evaluated in depth. |

The first row is the fallback, and the research behind this proposal first recommended it: at small scale the value is the tool API and not the storage engine, and git is already right for small repositories (`research/assessment.md`). The owner of this proposal prefers the Scion model and chose the native store. Decision 1 records that choice.

- **Only the native store gives:** primary data in SQL and object storage, so that several servers can share one store, backup needs only the database and the file contents, and the git copy is disposable. History, branch moves and verified identity are rows written in one transaction. None of this helps git users or CI before step 6; until then the fallback serves them equally well.
- **It costs:** a permanent format of our own, a second copy of each repository for git, and the import and push work of steps 3 and 4.
- **The fallback is not a dead end:** its repositories can enter a native store later, through an importer like that of step 3.

## Plan

| Step | Built | Shown working |
|---|---|---|
| 0 | The format as a draft: encoding, ids, the mapping to git ids, test vectors checked with git. The repository model of `research/repositories.md`, as tables and tests of who can read what. A few days on Gitaly and git-ai, to settle whether either can be the base of the fallback. | The vectors pass |
| 1 | Store on SQLite and PostgreSQL, the tools that create and read, each with a repository argument, the same as `tal` commands, `v1beta`, the internal gRPC service, token check, backup and restore | An agent commits and reads over MCP with no checkout |
| 2 | Branches, landing, path rules, history, diff; the git copy, served read-only | An agent lands a change; `git clone`, `git pull` and `git clone --depth 1` show it |
| 3 | Import of existing git repositories, once or following the old host, with annotated tags and submodule entries | The criteria below. **Decision point.** The format is frozen after this step. |
| 4 | `git push` and `refs/for/<branch>`, over HTTPS and SSH; a tool to create, move and delete branches and to create tags; repack and prune timers for the git copy | A push from an editor and an agent's change land on one branch |
| 5 | What a forge needs. Designed: required checks (`proposal-ci.md`), repository management and forks, delivery of branch-move events, snapshots of the git copy, `v1` of the protocol and the client package. Outlined only: removal of leaked secrets. Not designed yet: sign-in and admission callbacks, LFS and work with submodules | An outside program creates a repository, receives the events, and refuses a push |
| 6 | The checkout client, content merge and merge commits through the tool API, indexes for blame and history, object storage with several servers. Measurements set the order. Packs generated from the native store replace the git copy only if measurements call for it. | Two servers answer the tool API over one store; two changes to different parts of one file both land; an agent checks out a tree without git |

Step numbers are this plan's own. `research/design.md`, the tables in `research/git-compat.md` and the reviews of 2026-12-26 use an older numbering, in which the import is step 4.

**Decision point: the end of step 3.** Proposed criteria to continue:

- one of our real repositories and one large public one import, and a rebuild of its git copy gives every branch, tag and commit id of the source;
- `git clone` from the server takes at most twice as long as from the current server;
- an agent reads, commits and lands on that repository without a clone.

If a criterion fails, the fallback takes over: the tool API and its tests stay; the store, the importer and the format go. Step 3 shows that the native store works, not that it beats the fallback; that comparison needs load, which comes in step 6. Push is not tested by then. If the group wants it proven first, the decision point moves to step 4.

**Budget, proposed for discussion:** a time box of six to ten weeks for steps 0 to 3, for one or two engineers working with coding agents. It is not an estimate: nothing is built, and the only size figure for this plan is a guess of about 3,000 lines of Go for the git layer. Steps 4 to 6 get their budget at the decision point, from what steps 0 to 3 cost.

## Risks and open questions

| Risk | What is known | Answer so far |
|---|---|---|
| Two interfaces on one store | The hardest part. Scion has no git interface and Pando has no native store. Mononoke does both, with its own git protocol server and not with a git copy. We do not copy that at first; see Git interface. | Git's own programs serve the git side. Steps 2 to 4 test it. |
| The format is permanent | Ids last for ever, and the commit header is stored in git's own syntax. | Every store is disposable until step 3 passes on real repositories. |
| Several repositories on one server | Designed on 2026-12-27, not built. Forks that share storage are where one repository can leak into another; two such leaks were found in review. | Every read is checked against the repository's own branches, tags and drafts. The git copies share only a frozen base. Step 0 turns both rules into tests. |
| Read permission | Permission by directory conflicts with `git clone` and with fetching by hash. No design reviewed solved it. | Per repository only, checked on every read by id. Permission by directory has no design. |
| Removing a leaked secret | It changes the git id of every later commit. Old clones keep the secret, as with git today. | Pause that repository's git endpoint for the length of a rebuild, then publish the list of old and new ids. |
| The git copy | A second copy of each repository, on local disk. It is an ordinary git repository and needs repack and prune on a timer. A probe exported the git objects of one 12 MiB repository at 105 to 238 commits a second: 1.2 to 2.6 hours for a million commits. A real rebuild also derives trees, which was not measured. | Seed new servers from snapshots. The replacement, if measurements call for it, generates packs from the native store: about 6,700 lines in a design whose review found holes. It changes no id. |
| Scale and availability | Unmeasured. At Anthropic's figures writes are light (0.35 merges a second) and reads are the load (about 290 checkouts a second). CI keeps using git. Until step 6 the server is one node with no failover, like a plain Gitea: one binary, a SQL database for metadata, bare repositories on disk, and the git binary for clone and push. Several Gitea servers need a shared disk for the repositories, which cannot go to object storage. | Git reads scale as git does today. CI load falls only when CI moves to the tool API or the checkout client. PostgreSQL with object storage (step 6) lets several servers answer the tool API. A land always runs on the server that holds the repository's git copy. |
| Path rules and git merges | A token limited to some paths is refused when it pushes a branch that merged main, because the merge carries main's changes. | Open. The reviewers' first fix let such a token restore an old version of any file. With one more condition, that the path is unchanged on the pusher's side since the two branches split, an emulation refused that attack (`research/dev-styles.md`). |

**Limits of the git interface**, for decision 2:

- A push to `refs/for/<branch>` may rebase: ids change and commit signatures are lost. A merge commit pushed there is refused.
- A protected branch accepts only a new tip whose first-parent chain contains the old tip. This is stricter than git's fast-forward: a push after a merging pull (`git pull --no-rebase`) is refused, and the user runs `git pull --rebase`. That merge cannot go to `refs/for/<branch>` either.
- The committer line of a pushed commit is a claim, and the verified pusher is recorded beside it. By default the committer email of each new commit must belong to the pusher. Pushing a colleague's commits, or a fork synced from upstream, needs a token with that right.
- One git server per repository at first. The endpoint refuses, with a request to retry, when the copy is behind after a fault, and answers 503 during the removal of a secret.
- Not supported on purpose: `git push --atomic`, signed pushes, SHA-256 repositories, server hooks supplied by users.
- Proposed for branches that are not protected: force push and deletion are allowed if the token may write the branch. Proposed for tags: they can be created, not moved.
- Not stated yet: how a token's email addresses are registered.

**Not covered yet.** A search for subjects this proposal misses found twelve (`research/gaps.md`). The five rated high, each with the smallest next action:

| Gap | Why it matters | Next action |
|---|---|---|
| Erasing a secret or personal data from a commit message, author line or path | The native id covers those bytes. Removal is outlined for file contents only. Free to decide before the format is frozen, impossible after. | Step 0: decide what an erased message does to the ids, with a test vector. |
| Living beside the current forge | Review and issues stay there after step 4. Two systems that both accept writes give two histories. | One writer per repository at a time: first the forge writes and the importer follows, then the server writes and mirrors out. Add to step 3: importing new commits changes no existing id. |
| Order and replay of events | Every product needs them, and a consumer that was down must not lose one. | Step 2: give the branch row an event number, filled in order once the git copy holds the move, and filled later if a crash left it empty. |
| Drafts are never deleted, and no limit per caller | Every refused land leaves a permanent changeset behind. | Step 0: drafts on no branch expire. Step 1: limits per token. |
| Finding code without a clone | No step has a search, or a read of several files at once. An agent that must search will clone. | Step 2: a bounded search, and several paths in one `file_read`. |

## Decisions

Taken on 2026-12-27, at the owner's request. Each can be reopened in the discussion.

1. **The native store**, with the tool API over plain git as the way back. Everything else depends on this. The goal is a base that several servers can share, and a git directory on one disk is the part the large users are leaving. It is a bet, and the decision point at step 3 limits it.
2. **The git interface stays, served by git's own programs**, with the limits listed above. Without it every person, editor and CI system needs a new client, which is the cost that stops a new system from being adopted.
3. **Git users are first invited after step 4**, with clone, fetch, shallow clone and fetch by commit id, push to branches and tags, over HTTPS and SSH. Partial clone if the check on its ids is fast enough. LFS and submodules follow in step 5, so the first repositories must not need them.
4. **Apache-2.0, public from the first commit.** A permissive licence with a patent grant suits a base that products are built on. The server runs git's programs as separate processes, as Gitea and Gitaly do; a licence review should confirm this. The name `talea` is free on the package registries checked, except PyPI; trademarks were not searched (`research/naming.md`).
5. **The five next actions under "Not covered yet" go into the plan** at the step named. The first is settled before the format is frozen.
6. **First use: this project's own repository**, then one large public repository for size, then one of ours. The thresholds are the criteria under Plan.

Only the group can fill in three things: our own load numbers, which of our repositories comes first, and who maintains the code and runs the server.

## More detail

Detail, sources and reviews are in `docs/research/`, and its `README.md` is the index. `research/proposal-review.md` lists the objections that have no answer yet.
