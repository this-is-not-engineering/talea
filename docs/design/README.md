# Design

The detailed design of the server, one file per part. `../proposal.md` is the short version for discussion. `../research/` holds the sources and the reasoning behind the choices. Where they differ, the files here win.

The code is being written, see `../research/build-notes.md`; a server runs, alone or several over one PostgreSQL and bucket, for the steps that `../../README.md` names. All of it ran on one machine only. Many claims were tried with small programs; each file ends with what was checked and what was not.

## The parts

| File | What it decides | Needed from step |
|---|---|---|
| `format.md`, `format-vectors.json` | The bytes behind every id, the mapping to git ids, what can be erased later | 0 |
| `storage.md`, `schema.sql` | Transactions, history reachability, expiry, backup. `schema.sql` is the one complete schema of all parts | 0 |
| `writing.md` | `changeset_create`: how a change enters without a clone | 1 |
| `reading.md` | All read operations, the text form for agents, the list of MCP tools | 1 |
| `access.md` | Accounts, tokens, rights, branch and path rules, sign-in, signatures, limits | 1 |
| `merging.md` | `land`, content merge, merge, squash, cherry-pick, revert, names of changes | 2 |
| `events.md` | The log of events and how other programs read it (the server itself sends no webhooks), living beside another forge, repository and branch operations, metrics | 2 |
| `git-side.md` | Clone, fetch and push over HTTPS and SSH | 2, push in 4 |
| `import.md` | Import, and the conversion that push and follow share | 3 |
| `checks.md` | Required checks and runners; makes `../proposal-ci.md` exact | 5 |
| `large-files.md` | LFS, submodules, attributes, binary files | 5, some rules from 1 |
| `removal.md` | Removing a leaked secret or personal data | 5, columns from 1 |
| `servers.md`, `internal.proto` | Configuration, first start, git processes, several servers, object storage, upgrades | 1, several servers in 6 |
| `checkout.md` | A checkout client, and the measured condition for building it | 6, perhaps never |
| `fallback.md` | The way back to plain git at the decision point after step 3 | 3 |
| `quality.md` | Packages, tests, gates of each step, load test, releases | 0 |

To read it as a newcomer: `format.md`, `storage.md`, `writing.md`, `merging.md`, then the rest as needed.

## Two choices that shape every part

**`tal` is an extra for people, and git stays the default.** `tal` covers what git cannot do:

- `tal log`, `tal cat`, `tal diff` and `tal land` without a clone;
- `tal import`;
- `tal login`, one login that also covers git;
- perhaps later, `tal checkout`, if the measurements in `checkout.md` ask for it. For large repositories use git's shallow, partial and sparse clone.

It does not copy git's own commands. For the design this means that nothing a person needs every day may depend on `tal`. If a feature works only through `tal`, its file must say so.

**Git compatibility stays, served by git's own programs.** Without it, every person, editor and CI system needs a new client, and that stops adoption. We do not build our own git engine yet: Mononoke's is about 17,000 lines of Rust, while Gitea and GitLab run the git binary. If the git copy becomes the bottleneck, our own engine can replace it without changing any commit id or URL. For the design this means two things. The git copy holds nothing that the native rows cannot rebuild. And no part may depend on the inner layout of the git copy, except the code that keeps and serves it.
