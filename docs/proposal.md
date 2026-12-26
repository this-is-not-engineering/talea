# Proposal: a source-control server for people and agents

Name: Talea (command `tal`). Draft for discussion, 2026-12-26, revised after review.

Nothing is built. The design had three rounds of adversarial review and a few small probes. Four more reviewers then read this proposal; their findings are in `research/proposal-review.md` and are applied here.

## Summary

This document proposes building an open source-control server, written in Go, for teams where people and AI agents work in the same repositories.

The server keeps history in its own format, chosen so that an operation is a call to the server and needs no local clone: read a file at a revision, list history, diff, commit, land a change on a branch. Over that one store it offers two interfaces:

- the git protocol, so that people, editors and CI systems keep working with a stock `git`;
- a tool API over MCP (Model Context Protocol, the protocol AI agents use to call tools), for agents and for products built on the server.

The aim is a base that forge products can be built on, as GitHub and GitLab were built on git. The design follows Scion, the system Anthropic described in October 2026 and has not released. It adds git compatibility and an open protocol, and it treats branches as ordinary, where Scion discourages them.

Go and an MCP-first API are requirements set by the project owner. The group is asked to agree on the direction and to decide the five questions at the end.

Terms: a *changeset* is one commit, stored as the files it changed. To *land* is to have the server put a change on a branch. A *path rule* says who may change which paths.

## Why

> **To fill in before this circulates:** our own numbers: repositories and their sizes, agent sessions and clones a day, CI checkout time, forge API limits we hit. Without them the case rests on the goal, not on a load problem of ours.

- **The goal is a base for forge products.** A product needs operations it can call on the server, and a way for users to get code in and out with the tools they have.
- **Git has almost no way to read or commit on a server without a clone.** Each forge adds its own API for that. It differs per vendor and is rate-limited.
- **The largest users are replacing stock git servers.** Anthropic reports about 25 million CI checkouts a day, and growth from 2,500 to over 30,000 merged changes a day between May and September 2026. Those are their numbers, not ours.
- **Nothing that does both jobs can be adopted as an open base today.** The two jobs: serve git clients, and offer server-side operations without a clone.

| System | What it is | Availability |
|---|---|---|
| Scion (Anthropic) | Its own format, protocol and client. Git tools do not work with it. | Closed. No release planned. |
| Pando (OpenAI) | A new server behind the unchanged git protocol. | Closed. OpenAI is "exploring ways to share" it. |
| GitLab next-generation SCM | Keeps the git protocol and adds "agent-native interfaces" for files and history without a clone. The closest to this proposal. | Private beta of a product. |
| Mononoke (Meta) | The data model Scion follows. It serves git clients and has a service API, but no MCP. | Open source in Rust under GPL-2.0, "not yet supported for external usage". |
| Open reimplementations of Scion | More than 20, mostly in Rust. | The most complete one rules out the git protocol. |

## What would be built

One server binary:

1. **A native store.** Changesets are rows in a SQL database, and file contents are stored by hash. Trees, history and blame are computed from them and can be computed again in a new format without changing an id.
2. **Two interfaces, one source of truth.** Git for people and existing tools; the tool API for agents and products. The git side reads from a copy in git's format, which the server keeps and can rebuild.
3. **Many repositories, large ones included.** A goal that is not designed yet (see risks).
4. **Ordinary branches and tags.** Each is a row, moved by compare-and-swap.
5. **The same checks on every write.** A push and an agent's land go through one function that moves the branch, under the same path rules and branch protection.
6. **Identity inside the tool.** Every write records a verified principal from the caller's token. Version 1 checks static tokens set by the operator.
7. **Growth by replacing the storage underneath.** SQLite inside the binary on one machine, PostgreSQL for more than one server; contents on local disk, then object storage. Ids, protocol and clients stay the same. The git copy does not follow this path (see risks).
8. **Open.** A published, versioned protocol and a Go client package. Not designed yet.

It is not a forge. Review, issues, CI and a web interface are products to build on it.

```
 people, editors, CI                    agents, forge products
        │ git over HTTPS                        │ MCP and HTTP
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

Metadata sits in SQL tables: changesets, branches and their log, rules, and the map between native and git ids. The embedded database is SQLite through `modernc.org/sqlite`, a port to Go that needs no C compiler, so the server stays one static binary. PostgreSQL holds the same tables, and both run against one test suite from step 1. The native store has no packfiles; the git copy has them.

**Git ids.** The commit header is kept as the bytes git uses, signatures included, so a git commit can be written out again exactly. Its id is computed once, when the changeset is created or imported, and stored.

**Branches and landing.** Moving a branch appends a row `(name, sequence + 1)`. That insert is the compare-and-swap and the audit log. To land, the server rebases the change onto the tip, checks the path rules and moves the branch, in one transaction.

Version 1 refuses a land when both sides changed the same file, and the caller creates the change again on the new tip. This keeps content merge off the server at first, so a file that many changes touch, such as a lock file, is refused often. Content merge and merge commits through the tool API come later. Required checks, such as tests, attach through a callback in step 5.

**Tool API.** Seven server tools first. `changeset_get`, `file_read`, `dir_list`, `history` and `diff` read. `changeset_create` makes a changeset from edits with no checkout, and `land` puts it on a branch. An agent that fixes a typo calls `file_read`, `changeset_create`, then `land`. On a `conflict` answer it creates the changeset again on the tip it was given. Nothing is cloned.

Results are capped at 24 KiB and paged. Text goes through the tools. Large and binary content travels over HTTP by hash, a path that only the `tal` client uses; that client and its two local tools (`wc_checkout`, `wc_commit`) are step 6. The command line and the HTTP API call the same handlers. Not designed yet: a repository argument on every tool, and tools to create and move branches and tags.

**Git interface.** For each repository the server keeps a copy in git's format, updated at every branch move, and git's own server programs answer clone, fetch and push from it. The server therefore writes no negotiation, delta or shallow-clone code. It does read the wanted ids of each fetch, to refuse ids that no branch reaches, and it speaks git's packet format in the push hooks.

- A git commit id does not change once a client has seen it, except when a leaked secret is removed. Imported history keeps its ids.
- `git push origin <branch>` keeps the pushed commits, never rebases, and passes the same checks as a land.
- `git push origin HEAD:refs/for/<branch>` asks the server to land. The ref name is borrowed from Gerrit, where that push opens a review; here it lands at once.
- The committer line of a pushed commit is a claim. The verified pusher is recorded beside it.

## Alternatives

| Alternative | For | Against |
|---|---|---|
| Stay on a forge and use its API, or wait for GitLab or Pando | No work. Forge APIs already read and commit without a clone. | The APIs differ per vendor and are rate-limited. What is announced is a product or a closed system, with no date. Neither is a base for our own products. |
| The same tool API over plain git repositories | The smallest build. One store: no second copy and no lag. Every git tool works, and content merge comes from git on the first day. | History and blame need an index beside git. Packs stay the primary storage to maintain. A later move to the native store is an import. |
| An open git server with an MCP adapter: Gitaly or git-ai | They exist, in Go, under MIT. GitLab runs on Gitaly. git-ai adds landing and computed history over git repositories. | Gitaly's interface is shaped for GitLab. git-ai is young and tested on one machine. Neither was evaluated in depth. |
| Run Mononoke, or extend a Scion reimplementation | Mononoke is in production at Meta and serves git clients. | It is not supported outside Meta and has no MCP. The most complete reimplementation rules out the git protocol. Both are in Rust, against the Go requirement. |

The second row is the fallback, and the research behind this proposal first recommended it: build the tool API over plain git and decide storage later (`research/pando.md`, `research/assessment.md`). The owner of this proposal prefers the Scion model and chose the native store. Decision 1 puts that choice to the group.

- **Only the native store gives:** history as rows, with computed data that can change format without changing an id; objects that never change and are fetched one at a time, which suits caches and clients that take only what they need.
- **It costs:** a permanent format of our own, a second copy of each repository for git, and the import and push work of steps 3 and 4.
- **The fallback is not a dead end:** its repositories can enter the native store later through the importer of step 3.

## Plan

Each step ends with something that can be shown.

| Step | Built | Shown working |
|---|---|---|
| 0 | The format as a draft: encoding, ids, the mapping to git ids, test vectors checked with git. The repository model: what repositories share, how a fork works. | The vectors pass |
| 1 | Store on SQLite and PostgreSQL, the tools that create and read, token check, backup and restore | An agent commits and reads over MCP with no checkout |
| 2 | Branches, landing, path rules, history, diff; the git copy, served read-only | An agent lands a change; `git clone`, `git pull` and `git clone --depth 1` show it |
| 3 | Import of existing git repositories, with annotated tags and submodule entries | A rebuild from the native store gives back the source's branches, tags and commit ids. **Decision point.** The format is frozen after this step. |
| 4 | `git push` and `refs/for/<branch>` | A push from an editor and an agent's change land on one branch |
| 5 | What a forge needs, not designed yet: repository management, an event on every branch move, sign-in and admission callbacks, SSH, removal of leaked secrets, the published protocol and client package | An outside program creates a repository, receives the events, and refuses a push |
| 6 | As measurements require: the checkout client, indexes for blame and history, content merge, object storage, packs generated from the native store | |

**Decision point: the end of step 3**, when the format and both interfaces have met real history. Proposed criteria to continue:

- one of our real repositories imports, and a rebuild of its git copy gives every branch, tag and commit id of the source;
- `git clone` from the server takes at most twice as long as from the current server;
- an agent reads, commits and lands on that repository without a clone.

Push is not tested by then. If the group wants it proven first, the decision point moves to step 4.

**Budget, proposed for discussion:** six to ten weeks for steps 0 to 3, for one or two engineers working with coding agents. This is a time box to agree on, not an estimate. Nothing is built, and the only size figure is the git layer at about 3,000 lines of Go, by its designer's guess. For reference, OpenAI reports that Pando reached production in ten weeks, designed by one engineer and implemented by agents.

## Risks and open questions

| Risk | What is known | Answer so far |
|---|---|---|
| Two interfaces on one store | The hardest part. Scion has no git interface and Pando has no native store. Mononoke does both, with its own git protocol server and not with a git copy. | Git's own programs serve the git side. Steps 2 to 4 test it. |
| The format is permanent | Ids last for ever, and the commit header is stored in git's own syntax. | Every store is disposable until step 3 passes on real repositories. |
| Several repositories on one server | Not designed. Open: what repositories share, what a fork costs on the git side, and who may fetch an object by hash across repositories. | Decide in step 0. The safe start: repositories share nothing. |
| Read permission | Permission by directory conflicts with `git clone` and with fetching by hash. No design reviewed solved it. | Version 1: per repository only, checked on every read by id. |
| Removing a leaked secret | It changes the git id of every later commit. Old clones keep the secret, as with git today. | Pause that repository's git endpoint for the length of a rebuild, then publish the list of old and new ids. |
| The git copy | A second copy of each repository, on local disk. It is an ordinary git repository and needs repack and prune on a timer. A probe exported the git objects of one 12 MiB repository at 105 to 238 commits a second: 1.2 to 2.6 hours for a million commits. A real rebuild also derives trees, which was not measured. | Seed new servers from snapshots. The replacement, if measurements call for it, generates packs from the native store: about 6,700 lines in a design whose review found holes. It changes no id. |
| Scale and availability | Unmeasured. At Anthropic's figures writes are light (30,000 merges a day is 0.35 a second) and reads are the load (25 million checkouts a day is about 290 a second). CI keeps using git, served by one stock git server per repository. Version 1 is one node with no failover. | Git reads scale as git does today. CI load falls only when CI moves to the tool API or the checkout client. PostgreSQL lets several servers answer the tool API. |
| Path rules and git merges | A token limited to some paths is refused when it pushes a branch that merged main, because the merge carries main's changes. | The reviewers' fix is recorded in `research/git-compat.md` and is not tested. |

**Limits of the git interface**, for decision 2:

- A plain push never rebases. A push to `refs/for/<branch>` may rebase: ids change and commit signatures are lost. A merge commit pushed there is refused.
- A protected branch accepts only a new tip whose first-parent chain contains the old tip. This is stricter than git's fast-forward: a push after `git pull` made a merge is refused, and the user runs `git pull --rebase` or pushes to `refs/for/<branch>`.
- By default the committer email of each new commit must belong to the pusher. Pushing a colleague's commits, or a fork synced from upstream, needs a token with that right.
- Read permission is per repository.
- One git server per repository at first. The endpoint answers 503 while the copy is behind and during the removal of a secret.
- Not supported on purpose: `git push --atomic`, signed pushes, SHA-256 repositories, server hooks supplied by users.
- LFS and work with submodules come after step 4.

## Decisions for this discussion

1. **Native store, or the tool API over plain git first?** Everything else depends on this. The research recommended plain git first. This proposal takes the native store, with the decision point at step 3 as the way out.
2. **The git interface as described**, with the limits listed above.
3. **What must work for git users when they are first invited, after step 4.** Proposed: clone, fetch, shallow clone and fetch by commit id over HTTPS; push to branches and tags; token sign-in. Partial clone is served by git's own programs and was not probed. Later: SSH, LFS, work with submodules. Check first whether the first repositories need any of those.
4. **Openness.** Proposed: Apache-2.0, public from the first commit, because a permissive licence with a patent grant suits a base that products are built on. The server runs git's programs as separate processes, as the MIT-licensed Gitea and Gitaly do; a licence review should confirm this. The name `talea` was checked against package registries (`research/naming.md`). Still open: who maintains the code and who runs the server.
5. **First use.** Which repository is the test at step 3, and the thresholds in the criteria above. To prepare: candidates with their size, length of history and the git features they use.

## More detail

- `research/design.md`: the native core, the tool list and its rules.
- `research/git-compat.md`: the git interface, what it changes in the format, and its build order.
- `research/storage.md`: why SQL, and why SQLite and PostgreSQL.
- `research/assessment.md`: where Scion falls short, and why not Pando first.
- `research/status.md` and `research/pando.md`: the facts about Scion, Pando and the reimplementations, with sources.
- `research/candidates/review.md`, `research/mcp-review.md`, `research/git-compat/review.md`: the three design reviews and every flaw they found.
- `research/proposal-review.md`: the review of this proposal, including the objections that have no answer yet.
