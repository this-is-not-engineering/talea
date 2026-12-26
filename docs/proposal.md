# Proposal: a source-control server for people and agents

Working name: Talea (command `tal`). Draft for discussion, 2026-12-26.

Nothing is built. The design went through three rounds of independent designs and adversarial review, and a few mechanisms were tried in small probes.

## Summary

This document proposes building an open source-control server, written in Go, for teams where people and AI agents work in the same repositories.

The server keeps history in its own format, chosen so that every operation is a call to the server and needs no local clone: read a file at a revision, list history, diff, commit, merge. Over that one store it offers two interfaces:

- the git protocol, so that people, editors and CI systems keep working with a stock `git`;
- a tool API over MCP (Model Context Protocol, the protocol AI agents use to call tools), for agents and for products built on the server.

The aim is a base that forge products can be built on, as GitHub and GitLab were built on git. The design follows Scion, the system Anthropic described in October 2026 and has not released. It adds what Scion lacks: git compatibility, ordinary branches and an open protocol.

The group is asked to agree on the direction and to decide the five questions at the end.

## Why now

- **Git assumes a full local copy.** An agent that reads three files and changes one still has to clone or fetch. Anthropic reports about 25 million checkouts a day for CI alone, and growth from 2,500 to over 30,000 merged changes a day between May and September 2026.
- **Server-side operations are not part of git.** Every forge offers them (read without a clone, commit by API, merge on the server), each through its own API.
- **The largest users are replacing stock git servers, and nothing that does both jobs is available.**

| System | What it is | Availability |
|---|---|---|
| Scion (Anthropic, October 2026) | A new system with its own format, protocol and client. Git tools do not work with it. | Closed. No release planned. |
| Pando (OpenAI, November 2026) | A new server behind the unchanged git protocol, built after reliability was "at times falling below 90%". | Closed. OpenAI is "exploring ways to share" it. |
| GitLab next-generation SCM (October 2026) | Keeps the git protocol. | Private beta of a product. |
| Mononoke (Meta) | The data model that Scion follows. It also serves git clients. | Open source under GPL-2.0, "not yet supported for external usage". |
| Open reimplementations of Scion | More than 20, mostly in Rust. | The most complete one rules out git protocol support. |

## What would be built

One server binary with these properties:

1. **A native store.** Changesets, file contents addressed by hash, and data computed from them. This is what makes every operation an API call and removes repository maintenance.
2. **Two interfaces on one store.** Git for people and existing tools; the tool API for agents and products. Neither has its own source of truth.
3. **Many repositories and large ones alike.** A repository is a set of rows over a shared content store, so creating or forking one is cheap. A monorepo is a large repository read in parts.
4. **Ordinary branches and tags.** Each is a row, moved one at a time by compare-and-swap.
5. **One path for every write.** People and agents land changes through the same code, with the same rules by path and by branch.
6. **Identity inside the tool.** Every write records a verified principal taken from the caller's token.
7. **Growth by replacing the storage underneath.** An embedded database on one machine first, then PostgreSQL; local disk first, then object storage. Ids, protocol and clients stay the same.
8. **Open.** A published, versioned protocol and a Go client package.

It is not a forge. Review, issues, CI and a web interface are products to build on it.

```
  git, editors, CI                    agents, forge products
        │ git protocol over HTTPS           │ MCP and HTTP
        ▼                                   ▼
  ┌───────────────┐                  ┌───────────────┐
  │ git interface │                  │   tool API    │
  └───────┬───────┘                  └───────┬───────┘
          └───────►  one landing path  ◄─────┘
                            │
      changesets · file contents · computed data · branches
                            │
      metadata: embedded database, later PostgreSQL
      contents: local disk, later object storage
```

## How it works

**Store.** A changeset records its parents, the commit header, and the files that changed against the first parent. File contents are stored once under their SHA-256. Directory trees, history per path and blame are computed from changesets and can be recomputed in a new format without changing any id. The cost of a commit follows the size of the change, not the size of the repository. There are no packfiles to repack.

**Branches and landing.** Moving a branch appends a row `(name, sequence + 1)`. That one insert is the compare-and-swap and the audit log. Landing means the server puts a change on a branch: it rebases the change onto the tip, refuses if both sides changed the same file, checks the path rules, and moves the branch.

**Tool API.** Nine tools in the first version:

```
changeset_get  file_read  dir_list  history  diff
changeset_create  land  wc_checkout  wc_commit
```

Results are capped at 24 KiB and paged. File bytes travel over plain HTTP by hash, never through the tool channel. A conflict is a normal result that names the next step. The command line and the HTTP API call the same handlers.

**Git interface.** For each repository the server keeps a copy in git's format, updated at every branch move, and git's own server programs answer clone, fetch and push from it. The server therefore writes no code for git's wire protocol or packfiles.

- A git commit id never changes once a client has seen it. Imported history keeps its ids. A changeset made through the tool API gets its git id when it is created.
- `git push origin <branch>` keeps the pushed commits and never rebases. Protected branches take fast-forwards only.
- `git push origin HEAD:refs/for/<branch>` asks the server to land, as in Gerrit. The server may rebase, so ids change.
- A pushed commit carries its own committer line, which is a claim. The verified pusher is recorded beside it, and by default the committer email must belong to the pusher.

## Alternatives

| Alternative | For | Against |
|---|---|---|
| Stay on an existing forge | No work. | Agents keep cloning. Server operations stay tied to one vendor's API. Nothing to build products on. |
| The same tool API over plain git repositories | The smallest build. Every git tool works from the first day. | Keeps git's storage: packfiles that need repacking, and history, blame and diff computed again on each request. Git's object format becomes the permanent format. |
| Run Mononoke | In production at Meta. Serves git clients already. | Not supported outside Meta. No tool API. |
| A better client, such as Jujutsu | Better local workflow. | Changes nothing on the server. |

The second row is the fallback if the native store is judged too costly. It delivers the tool API and loses properties 1, 3 and 7.

## Plan

Each step ends with something that can be shown.

| Step | Built | Shown working |
|---|---|---|
| 0 | The permanent format: encoding, ids, the mapping to git ids, test vectors checked with git | The vectors pass |
| 1 | Store, the tools that create and read, token check | An agent commits and reads over MCP with no checkout |
| 2 | Branches, landing, path rules, history, diff; the git copy, served read-only | An agent lands a change; `git clone`, `git pull` and `git clone --depth 1` show it |
| 3 | Import of existing git repositories | A rebuild from the native store gives back the source's branches and commit ids |
| 4 | `git push` and `refs/for/<branch>` | A push from an editor and an agent's change land on one branch |
| 5 | What a forge needs: repository management, an event on every branch move, sign-in and admission callbacks, SSH, removal of leaked secrets, the published protocol and client package | An outside program creates a repository, receives the events, and refuses a push |
| 6 | As measurements require: a sparse checkout client, indexes for blame and history, PostgreSQL, object storage | |

Step 2 is the point to decide whether to continue: it shows both interfaces on one store.

## Risks and open questions

| Risk | What is known | Answer so far |
|---|---|---|
| Two interfaces on one store | The hardest part. Scion has no git interface and Pando has no native store. Mononoke does both. | Git's own programs serve the git side. Steps 2 and 3 test it early. |
| The format is permanent | Ids last for ever, and the commit header is stored in git's own syntax. | Treat every store as disposable until step 3 passes on real repositories. |
| Read permission | Permission by directory conflicts with `git clone` and with fetching by hash. No design reviewed solved it. | Version 1: read permission per repository only. |
| Removing a leaked secret | It changes the git id of every later commit. Old clones keep the secret, as with git today. | Pause that repository's git endpoint, rebuild, publish the list of old and new ids. |
| The git copy | A second copy of each repository. A rebuild ran at 105 to 238 commits a second in a probe: over an hour for a million commits. One server answers git for a repository at first. | Seed from snapshots. Generate packs from the native store later, only if measured; that changes no id. |
| Scale | Unmeasured. The public numbers are two companies' own reports. | 30,000 merges a day is 0.35 writes a second. Storage sits behind three methods, so it can move. |
| Effort | No estimate, except the git layer at about 2,950 lines of Go by its designer's guess. | Decide after step 2. |

Not supported on purpose: `git push --atomic`, signed pushes, rebase inside a plain push, SHA-256 repositories. Submodules and LFS come after step 4.

## Decisions for this discussion

1. **Native store, or the tool API over plain git first?** Everything else depends on this. The proposal chooses the native store with a git interface.
2. **The git interface as described.** Accept its limits: plain push never rebases, no atomic push across branches, read permission per repository.
3. **What must work for git users on the first day.** Proposed: clone, fetch, shallow clone and fetch by commit id over HTTPS; push to branches and tags; token sign-in. Later: SSH, submodules, LFS, partial clone tuning.
4. **Openness.** Licence, who maintains it, and the name. `scion` is taken by two Go projects that ship a `scion` command.
5. **First use.** Which of our repositories go on it first, and what result at step 2 means continue or stop.

## More detail

- `research/design.md`: the native core, the tool list and its rules.
- `research/git-compat.md`: the git interface, what it changes in the format, and its build order.
- `research/assessment.md`: where Scion falls short, and why not Pando first.
- `research/status.md` and `research/pando.md`: the facts about Scion, Pando and the reimplementations, with sources.
- `research/candidates/review.md`, `research/mcp-review.md`, `research/git-compat/review.md`: the three reviews and every flaw they found.
