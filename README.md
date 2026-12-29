# Talea

An open source-control server, written in Go, for teams where people and AI agents work in the same repositories. It is meant as a base that forge products can be built on, as GitHub and GitLab were built on git.

**Status: under construction. Step 0 of the plan is built: the permanent format, both databases, the core of the store, and accounts with tokens. There is no server to run yet.**

## What it will be

- **A native store.** History is kept as changesets in SQL: embedded SQLite, or PostgreSQL. Trees, history and blame are computed from them.
- **Git stays the default for people.** Clone, fetch and push work with a stock `git`, over HTTPS and SSH.
- **A tool API over MCP and HTTP.** Agents and products read files, commit and land changes without a clone.
- **One write path.** A push and a tool call pass the same checks.
- **Identities for agents.** An agent works with at most the rights of its owner, or under a shared identity for a role, such as `acme.reviewer`, with rights of its own.
- **`tal`**, an optional command for what git cannot do, such as `tal log` or `tal land` without a clone.

Talea is not a forge: reviews, issues, CI and web pages are products to build on it.

## Where to read

| Document | What it holds |
|---|---|
| [Proposal](docs/proposal.md) | The short version for discussion: why, how, plan, risks and decisions. **Start here.** |
| [CI proposal](docs/proposal-ci.md) | Tests before a change lands |
| [Design](docs/design/README.md) | The detailed design, one file per part, with the SQL schema |
| [Research](docs/research/README.md) | Sources, comparisons and reviews behind the choices |

Where the documents differ, the design wins.

## Plan

| Step | Built |
|---|---|
| 0 | The format and the repository model |
| 1 | The store, and tools to create and read |
| 2 | Branches, landing, history and search; git clone and fetch |
| 3 | Import of git repositories. **Decision point:** go on, or return to plain git |
| 4 | `git push` over HTTPS and SSH |
| 5 | What a forge needs: required checks, forks, sign-in, LFS, removal of secrets |
| 6 | Several servers with object storage |

The [proposal](docs/proposal.md#plan) says what each step must show before the next one starts.

## The name

*Talea* is Latin for a cutting used to grow a new plant, which is also what a scion is. The design grows from Scion, the system that Anthropic described in October 2026.

## License

[Apache License 2.0](LICENSE).
