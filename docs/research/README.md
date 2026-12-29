# Research

Background research for a from-scratch Go implementation of the server-centric version control system that Anthropic describes in [Redesigning source control at Anthropic](https://www.anthropic.com/research/redesigning-source-control) (published 2026-10-13, updated 2026-10-15). The article itself is not copied here.

It was gathered on 2026-12-26, and the files from `improvements-check.md` down on 2026-12-27. Versions, star counts and release dates are as of those days.

## Files

| File | What it holds |
|---|---|
| `../proposal.md` | The short proposal for discussion. Start here. |
| `../proposal-ci.md` | A separate proposal: tests before a land, with a very small runner. |
| `../design/` | The detailed design, one file per part. It wins over every file here. |
| `design.md` | The first design of the native core. |
| `status.md` | Where Scion stands: not open source, public reimplementations, reactions, criticisms, name collisions. |
| `naming.md` | Name candidates with collision checks. Recommendation: `talea`, binary `tal`. |
| `prior-art.md` | How Mononoke, EdenFS, Piper and Jujutsu work, read from their sources. |
| `go-ecosystem.md` | Go libraries for each building block, with versions, licences and caveats. |
| `candidates/` | Three independent designs (minimal, at scale, API-first) and `review.md`, which scores them and lists their flaws. |
| `mcp-surface.md` | First draft of the MCP tool surface, with a compiled wiring skeleton. |
| `mcp-review.md` | Security and agent-usability review of that draft, with the claims it checked against the specification and the SDK. |
| `pando.md` | OpenAI's Pando, a Git-compatible backend, compared with Scion and with this design. |
| `assessment.md` | Opinion: where Scion falls short, the approach recommended for a mixed team of humans and agents, and whether Pando's approach is worth building. |
| `git-compat.md` | The git compatibility layer: the shape chosen, what it changes in the changeset format, and the order to build it. |
| `storage.md` | The storage decision: SQL tables, SQLite through the Go port when embedded, PostgreSQL in production. The options looked at. |
| `proposal-review.md` | The review of the proposal by four agents, and what was done with each finding. |
| `git-compat/` | The research, the three candidate designs and the review behind `git-compat.md`. |
| `improvements-check.md` | Three reviewers on three improvements suggested from Mononoke, with what was changed and dropped. |
| `merkle.md` | Which structures of the design are Merkle trees, compared with git, Mononoke, Scion and Jujutsu. |
| `dev-styles.md` | Trunk-based, feature branches, release branches, stacks, queues, forks and tags: what works, from which step, and what is missing. |
| `gaps.md` | Twelve subjects the proposal does not cover, ranked, with the smallest next action for each. |
| `ci.md` | The survey of CI engines and runners, the first CI design and its review. |
| `proposal-ci-review.md` | The review of `../proposal-ci.md` and of the changes of 2026-12-27 to `../proposal.md`. |
| `repositories.md` | The repository model: forks, who may read what, the home server of a repository. With probes of a leak between forks. |
| `interfaces.md` | The published protocol and why it is not REST, GraphQL or gRPC; gRPC between our own processes; why MCP does not run over gRPC for now; SSH; the `tal` command for people; import, what it keeps and what it drops. |
| `build-notes.md` | Problems in the design that were found while the code was written, and what the code does for now. |
| `ci-prototype/` | A throwaway prototype of the check table, the gate and the runner. A probe, not product code. |

## Goal

Stated by the project owner on 2026-12-26: "the main goal is to be able to manage what github or gitlab built on top of git." Read here as: the system must be a base that forge-like products can be built on, as GitHub, GitLab and Gitea were built on Git.

`design.md` was written before that goal was stated; see its open questions.

Direction chosen by the project owner on 2026-12-26: the native Scion-style model, with a Git compatibility layer on top. `pando.md` and `assessment.md` record the comparison and the reasoning that came before that choice.

## Conclusions

- Scion runs in production inside Anthropic and is closed source. No specification or protocol is published.
- The project is not named `scion`: two Go projects already ship a `scion` binary. The name is `talea`, with the binary `tal`.
- The design is one Go binary with metadata in SQL tables (SQLite when embedded, PostgreSQL in production), changesets stored as diffs against the first parent, derived trees, refs as append-only rows, and MCP tools as the primary interface.
- A requirement of the project: MCP comes first. The command line and the plain HTTP API reuse the same handlers.

## How to read this

- Most files are reports of a research or review agent, lightly cleaned. They are sources, not decisions, and they disagree with each other in places. `design.md`, `git-compat.md`, `storage.md`, `repositories.md` and `interfaces.md` record what was decided at first; `../design/` is the current state and wins where they differ.
- "Confirmed" in a report means the agent opened the page or ran the test. Two claims in `status.md` were opened a second time and held: the interview details (Rust server and client, no open-source release) and the `GoogleCloudPlatform/scion` collision.
- Nothing was built. The only code kept is the CI prototype in `ci-prototype/` and the one-tool MCP skeleton in `mcp-surface.md`, on Go 1.27.5 against `github.com/modelcontextprotocol/go-sdk` v1.9.1.
- Paths that start with `scratch/` point at temporary files of the research session. They were not kept.
- Not checked anywhere: trademarks for the candidate names, a real MCP host, a load balancer, a second server replica.
